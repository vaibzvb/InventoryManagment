package observability

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

// Metrics is the registry of app-level metrics. They're all exposed on
// /metrics by promhttp.Handler() — wired in cmd/server.
type Metrics struct {
	GRPCRequests   *prometheus.CounterVec
	GRPCDuration   *prometheus.HistogramVec
	StockCASRetries prometheus.Counter
	StockReserved  *prometheus.CounterVec
	OrderState     *prometheus.CounterVec
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	factory := promauto.With(reg)
	return &Metrics{
		GRPCRequests: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "inventory_grpc_requests_total",
			Help: "Count of gRPC requests by method and code.",
		}, []string{"method", "code"}),
		GRPCDuration: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "inventory_grpc_request_duration_seconds",
			Help:    "Latency distribution of gRPC requests.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method"}),
		StockCASRetries: factory.NewCounter(prometheus.CounterOpts{
			Name: "inventory_stock_cas_retries_total",
			Help: "Total CAS retries triggered by version mismatch during ReserveStock.",
		}),
		StockReserved: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "inventory_stock_reserved_total",
			Help: "Successful stock reservations by product_id.",
		}, []string{"product_id"}),
		OrderState: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "inventory_order_state_transitions_total",
			Help: "Count of order state transitions by from→to.",
		}, []string{"from", "to"}),
	}
}

// UnaryServerInterceptor records request count and duration for every RPC.
func (m *Metrics) UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		code := status.Code(err).String()
		m.GRPCRequests.WithLabelValues(info.FullMethod, code).Inc()
		m.GRPCDuration.WithLabelValues(info.FullMethod).Observe(time.Since(start).Seconds())
		return resp, err
	}
}
