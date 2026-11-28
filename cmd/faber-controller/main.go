// Command faber-controller runs the faber GitOps Kubernetes operator,
// Prometheus metrics endpoint, health probes and embedded HTTP/SSE API server.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/observability"
	"github.com/janpuc/faber/internal/store"
	"github.com/janpuc/faber/internal/ui"
)

var (
	scheme  = runtime.NewScheme()
	version = "dev"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(faberv1alpha1.AddToScheme(scheme))
}

type config struct {
	healthProbeAddr  string
	metricsAddr      string
	apiAddr          string
	storePath        string
	logLevel         string
	otelEndpoint     string
	leaderElect      bool
	leaderElectionID string
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "faber-controller: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := parseFlags(args)
	if err != nil {
		return err
	}

	level, err := observability.ParseLogLevel(cfg.logLevel)
	if err != nil {
		return err
	}
	logger := observability.NewLogger(os.Stdout, level)
	slog.SetDefault(logger)
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))

	ctx := ctrl.SetupSignalHandler()

	_, shutdownTracer, err := observability.InitTracer(ctx, observability.TracerConfig{
		ServiceName:    "faber-controller",
		ServiceVersion: version,
		Endpoint:       cfg.otelEndpoint,
	})
	if err != nil {
		return fmt.Errorf("init tracer: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTracer(shutdownCtx); err != nil {
			logger.Error("shutdown tracer failed", slog.Any("error", err))
		}
	}()

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: cfg.storePath})
	if err != nil {
		return fmt.Errorf("open sqlite store: %w", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Error("close sqlite store failed", slog.Any("error", err))
		}
	}()

	if _, err := observability.NewMetricsFor(ctrlmetrics.Registry); err != nil {
		return fmt.Errorf("register faber metrics: %w", err)
	}

	apiSrv, err := ui.NewServer(ui.ServerConfig{
		BindAddress: cfg.apiAddr,
		Version:     version,
		Store:       st,
		Logger:      logger,
	})
	if err != nil {
		return fmt.Errorf("create API server: %w", err)
	}

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load kubernetes config: %w", err)
	}

	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		HealthProbeBindAddress: cfg.healthProbeAddr,
		Metrics:                metricsserver.Options{BindAddress: cfg.metricsAddr},
		LeaderElection:         cfg.leaderElect,
		LeaderElectionID:       cfg.leaderElectionID,
	})
	if err != nil {
		return fmt.Errorf("create controller manager: %w", err)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add healthz check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", func(req *http.Request) error {
		return st.Ping(req.Context())
	}); err != nil {
		return fmt.Errorf("add readyz check: %w", err)
	}

	if err := mgr.Add(apiSrv); err != nil {
		return fmt.Errorf("register API server: %w", err)
	}

	logger.Info("starting faber-controller",
		slog.String("version", version),
		slog.String("health_addr", cfg.healthProbeAddr),
		slog.String("metrics_addr", cfg.metricsAddr),
		slog.String("api_addr", cfg.apiAddr),
		slog.String("store_path", cfg.storePath),
	)
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("run controller manager: %w", err)
	}
	return nil
}

func parseFlags(args []string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("faber-controller", flag.ContinueOnError)
	fs.StringVar(&cfg.healthProbeAddr, "health-probe-bind-address", ":8081", "Address for /healthz and /readyz probes.")
	fs.StringVar(&cfg.metricsAddr, "metrics-bind-address", ":9090", "Address for Prometheus /metrics endpoint.")
	fs.StringVar(&cfg.apiAddr, "api-bind-address", ":8080", "Address for HTTP JSON and SSE API server.")
	fs.StringVar(&cfg.storePath, "store-path", envOrDefault("FABER_STORE_PATH", "faber.db"), "SQLite database path.")
	fs.StringVar(&cfg.logLevel, "log-level", envOrDefault("FABER_LOG_LEVEL", "info"), "Log level (debug, info, warn, error).")
	fs.StringVar(&cfg.otelEndpoint, "otel-endpoint", "", "Optional OTLP HTTP endpoint (defaults to OTEL_EXPORTER_OTLP_ENDPOINT).")
	fs.BoolVar(&cfg.leaderElect, "leader-elect", false, "Enable leader election for controller manager.")
	fs.StringVar(&cfg.leaderElectionID, "leader-election-id", "faber.home-operations.com", "Leader election lock name.")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	return cfg, nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
