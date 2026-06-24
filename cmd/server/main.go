// Command server is the composition root: parse config, open Postgres and
// Redis, run migrations, register gRPC services, mount the REST gateway,
// expose /healthz /readyz /metrics, run them all until SIGTERM.
package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	pb "github.com/vaibzvb/InventoryManagment/gen/go/v1"
	"github.com/vaibzvb/InventoryManagment/internal/cache"
	"github.com/vaibzvb/InventoryManagment/internal/config"
	"github.com/vaibzvb/InventoryManagment/internal/db"
	"github.com/vaibzvb/InventoryManagment/internal/inventory"
	"github.com/vaibzvb/InventoryManagment/internal/observability"
	"github.com/vaibzvb/InventoryManagment/internal/order"
	"github.com/vaibzvb/InventoryManagment/internal/transport/grpcserver"
	"github.com/vaibzvb/InventoryManagment/internal/transport/httpgateway"
)

func main() {
	if err := run(); err != nil {
		// slog isn't necessarily up yet, so stderr is the safe fallback.
		os.Stderr.WriteString("fatal: " + err.Error() + "\n")
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := observability.NewLogger(os.Stdout, cfg.LogLevel, cfg.LogFormat).With("app", "inventory-mgmt", "env", cfg.AppEnv)

	rootCtx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// --- Postgres ----------------------------------------------------------
	pool, err := db.Open(rootCtx, cfg.PostgresDSN)
	if err != nil {
		return err
	}
	defer pool.Close()
	if cfg.RunMigrations {
		if err := db.EnsureSchema(rootCtx, pool); err != nil {
			return err
		}
	}
	log.Info("postgres connected")

	// --- Redis (optional) --------------------------------------------------
	// Redis is a perf optimisation, not a correctness dependency. If it's
	// down we log and continue without a cache.
	var productCache *cache.ProductCache
	rdb, err := cache.Open(rootCtx, cfg.RedisAddr)
	if err != nil {
		log.Warn("redis unavailable; continuing without cache", "err", err)
	} else {
		defer rdb.Close()
		productCache = cache.NewProductCache(rdb, cfg.CacheTTL, log)
		log.Info("redis connected", "ttl", cfg.CacheTTL.String())
	}

	// --- Services + metrics -----------------------------------------------
	reg := prometheus.NewRegistry()
	reg.MustRegister(prometheus.NewGoCollector(), prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}))
	metrics := observability.NewMetrics(reg)

	var invCache inventory.ProductCache
	if productCache != nil {
		invCache = productCache
	}
	invSvc := inventory.NewService(pool, invCache, log, inventory.DefaultConfig())
	ordSvc := order.NewService(pool, invSvc, log)

	// --- gRPC server -------------------------------------------------------
	grpcSrv := grpc.NewServer(grpc.UnaryInterceptor(metrics.UnaryServerInterceptor()))
	pb.RegisterInventoryServiceServer(grpcSrv, grpcserver.NewInventoryServer(invSvc))
	pb.RegisterOrderServiceServer(grpcSrv, grpcserver.NewOrderServer(ordSvc))
	reflection.Register(grpcSrv)

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		return err
	}

	// --- REST gateway (depends on gRPC being live) -------------------------
	gw, err := httpgateway.New(rootCtx, cfg.GRPCAddr)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/", gw)

	var ready atomic.Bool
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		// Liveness: process is up. Cheap.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		// Readiness: are we able to serve traffic? Ping Postgres. Kube uses
		// this to gate traffic during rollouts.
		if !ready.Load() {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		ctx, c := context.WithTimeout(r.Context(), 1*time.Second)
		defer c()
		if err := pool.Ping(ctx); err != nil {
			http.Error(w, "db: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	})

	httpSrv := &http.Server{Addr: cfg.HTTPAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	// --- Metrics on its own port (so we can scrape it without exposing
	//     business endpoints on the same listener) ----------------------------
	metricsSrv := &http.Server{
		Addr:              cfg.MetricsAddr,
		Handler:           promhttp.HandlerFor(reg, promhttp.HandlerOpts{}),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 3)
	go func() {
		log.Info("grpc listening", "addr", cfg.GRPCAddr)
		errCh <- grpcSrv.Serve(lis)
	}()
	go func() {
		log.Info("http (rest+health) listening", "addr", cfg.HTTPAddr)
		errCh <- httpSrv.ListenAndServe()
	}()
	go func() {
		log.Info("metrics listening", "addr", cfg.MetricsAddr)
		errCh <- metricsSrv.ListenAndServe()
	}()
	ready.Store(true)

	select {
	case <-rootCtx.Done():
		log.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server error", "err", err)
		}
	}

	shutdownCtx, c := context.WithTimeout(context.Background(), 10*time.Second)
	defer c()
	ready.Store(false)
	grpcSrv.GracefulStop()
	_ = httpSrv.Shutdown(shutdownCtx)
	_ = metricsSrv.Shutdown(shutdownCtx)
	log.Info("shutdown complete")
	return nil
}
