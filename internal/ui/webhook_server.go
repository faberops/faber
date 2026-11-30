package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// WebhookServerConfig configures the dedicated ingest-only webhook HTTP server.
type WebhookServerConfig struct {
	BindAddress    string
	WebhookHandler http.Handler
	Logger         *slog.Logger
}

// WebhookServer serves ONLY POST /webhooks/* and GET /healthz on a dedicated
// port so untrusted webhook ingress can be network-isolated from the admin API,
// embedded GUI, OpenAPI spec and MCP endpoints.
type WebhookServer struct {
	bindAddress string
	logger      *slog.Logger
	handler     http.Handler
}

var _ manager.LeaderElectionRunnable = (*WebhookServer)(nil)

// NewWebhookServer creates a dedicated ingest-only webhook listener.
func NewWebhookServer(cfg WebhookServerConfig) (*WebhookServer, error) {
	addr := strings.TrimSpace(cfg.BindAddress)
	if addr == "" {
		return nil, errors.New("ui: webhook bind address is required")
	}
	if cfg.WebhookHandler == nil {
		return nil, errors.New("ui: webhook handler is required")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(map[string]string{"status": "ok"}); err != nil {
			logger.Warn("encode webhook healthz response failed", slog.Any("error", err))
		}
	})
	mux.Handle("POST /webhooks/{path...}", cfg.WebhookHandler)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		if err := json.NewEncoder(w).Encode(map[string]string{"error": "not found"}); err != nil {
			logger.Warn("encode webhook 404 response failed", slog.Any("error", err))
		}
	})

	return &WebhookServer{
		bindAddress: addr,
		logger:      logger,
		handler:     mux,
	}, nil
}

// NeedLeaderElection returns false so every replica can ingest webhooks in HA mode.
func (s *WebhookServer) NeedLeaderElection() bool {
	return false
}

// Handler returns the dedicated webhook server's HTTP handler for testing.
func (s *WebhookServer) Handler() http.Handler {
	return s.handler
}

// Start runs the dedicated webhook HTTP server until ctx is cancelled.
func (s *WebhookServer) Start(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.bindAddress,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("starting dedicated webhook ingest server", slog.String("addr", s.bindAddress))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("ui: shutdown webhook server: %w", err)
		}
		return <-errCh
	}
}
