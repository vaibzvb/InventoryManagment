// Package config loads service config from the environment (12-factor).
// No flags, no config files — env vars are what container orchestration
// understands natively.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

type Config struct {
	GRPCAddr      string
	HTTPAddr      string
	MetricsAddr   string
	PostgresDSN   string
	RedisAddr     string
	CacheTTL      time.Duration
	LogLevel      string // debug | info | warn | error
	LogFormat     string // text | json
	AppEnv        string // dev | staging | prod
	RunMigrations bool
}

func Load() (Config, error) {
	cfg := Config{
		GRPCAddr:      getenv("GRPC_ADDR", ":9090"),
		HTTPAddr:      getenv("HTTP_ADDR", ":8080"),
		MetricsAddr:   getenv("METRICS_ADDR", ":9091"),
		PostgresDSN:   getenv("POSTGRES_DSN", "postgres://app:app@localhost:5432/inventory?sslmode=disable"),
		RedisAddr:     getenv("REDIS_ADDR", "redis://localhost:6379/0"),
		LogLevel:      getenv("LOG_LEVEL", "info"),
		LogFormat:     getenv("LOG_FORMAT", "json"),
		AppEnv:        getenv("APP_ENV", "dev"),
		RunMigrations: getenvBool("RUN_MIGRATIONS", true),
		CacheTTL:      getenvDuration("CACHE_TTL", 60*time.Second),
	}
	if cfg.PostgresDSN == "" {
		return cfg, fmt.Errorf("POSTGRES_DSN required")
	}
	return cfg, nil
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
func getenvBool(k string, def bool) bool {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}
func getenvDuration(k string, def time.Duration) time.Duration {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}
