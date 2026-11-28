// Package ui serves the faber HTTP JSON API, live SSE event stream and
// (in Stage 3) the embedded web interface.
package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/janpuc/faber/internal/store"
)

const sseKeepaliveInterval = 15 * time.Second

// ServerConfig configures the faber HTTP API, webhook and GUI server.
type ServerConfig struct {
	BindAddress    string
	Version        string
	Store          store.Store
	WebhookHandler http.Handler
	Logger         *slog.Logger
}

// Server serves /api/v1/* REST and SSE endpoints, optional /webhooks/* trigger
// endpoints and implements controller-runtime's manager.Runnable interface.
type Server struct {
	bindAddress    string
	version        string
	store          store.Store
	webhookHandler http.Handler
	logger         *slog.Logger
	mux            *http.ServeMux
}

// NewServer creates a new HTTP API server backed by Store.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Store == nil {
		return nil, errors.New("ui: store is required")
	}
	addr := cfg.BindAddress
	if addr == "" {
		addr = ":8080"
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	s := &Server{
		bindAddress:    addr,
		version:        cfg.Version,
		store:          cfg.Store,
		webhookHandler: cfg.WebhookHandler,
		logger:         logger,
		mux:            http.NewServeMux(),
	}
	s.registerRoutes()
	return s, nil
}

// Handler returns the HTTP handler for testing or embedding.
func (s *Server) Handler() http.Handler {
	return s.mux
}

// Start runs the HTTP server until ctx is cancelled, then performs a graceful shutdown.
func (s *Server) Start(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.bindAddress,
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("starting HTTP API server", slog.String("addr", s.bindAddress))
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
			return fmt.Errorf("ui: shutdown http server: %w", err)
		}
		return <-errCh
	}
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/runs", s.handleListRuns)
	s.mux.HandleFunc("GET /api/v1/runs/{id}", s.handleGetRun)
	s.mux.HandleFunc("GET /api/v1/events", s.handleEventsSSE)
	if s.webhookHandler != nil {
		s.mux.Handle("/webhooks/", s.webhookHandler)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status":  "degraded",
			"error":   err.Error(),
			"version": s.version,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": s.version,
	})
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.RunFilter{
		PolicyName: q.Get("policy"),
		Phase:      q.Get("phase"),
		DedupeKey:  q.Get("dedupeKey"),
		PRState:    q.Get("prState"),
	}
	if rawTier := q.Get("tier"); rawTier != "" {
		tier, err := strconv.Atoi(rawTier)
		if err != nil {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid tier query parameter"})
			return
		}
		filter.Tier = &tier
	}
	if rawLimit := q.Get("limit"); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit < 1 || limit > 500 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be between 1 and 500"})
			return
		}
		filter.Limit = limit
	}
	if rawOffset := q.Get("offset"); rawOffset != "" {
		offset, err := strconv.Atoi(rawOffset)
		if err != nil || offset < 0 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "offset must be non-negative"})
			return
		}
		filter.Offset = offset
	}

	runs, err := s.store.ListRuns(r.Context(), filter)
	if err != nil {
		s.logger.Error("list runs failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list runs"})
		return
	}
	if runs == nil {
		runs = []store.Run{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"items": runs,
		"count": len(runs),
	})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"error": "run not found"})
		return
	}
	if err != nil {
		s.logger.Error("get run failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch run"})
		return
	}
	steps, err := s.store.ListSteps(r.Context(), id)
	if err != nil {
		s.logger.Error("list steps failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch steps"})
		return
	}
	if steps == nil {
		steps = []store.RunStep{}
	}
	artifacts, err := s.store.ListArtifacts(r.Context(), id)
	if err != nil {
		s.logger.Error("list artifacts failed", slog.String("run_id", id), slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch artifacts"})
		return
	}
	if artifacts == nil {
		artifacts = []store.ArtifactMeta{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"run":       run,
		"steps":     steps,
		"artifacts": artifacts,
	})
}

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}

	q := r.URL.Query()
	filter := store.EventFilter{
		RunID:      q.Get("runId"),
		PolicyName: q.Get("policy"),
	}

	rawAfterID := q.Get("afterId")
	if rawAfterID == "" {
		rawAfterID = r.Header.Get("Last-Event-ID")
	}
	if rawAfterID != "" {
		afterID, err := strconv.ParseInt(rawAfterID, 10, 64)
		if err != nil || afterID < 0 {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid afterId"})
			return
		}
		filter.AfterID = afterID
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// Subscribe before replaying persisted events so nothing published between
	// replay and live delivery is missed.
	liveCh, unsub := s.store.Subscribe(r.Context(), filter)
	defer unsub()

	var lastSentID int64
	if filter.AfterID > 0 {
		replayed, err := s.store.ListEvents(r.Context(), filter)
		if err != nil {
			s.logger.Error("replay sse events failed", slog.Any("error", err))
			return
		}
		for _, ev := range replayed {
			if err := writeSSEEvent(w, ev); err != nil {
				return
			}
			lastSentID = ev.ID
		}
	}
	flusher.Flush()

	keepalive := time.NewTicker(sseKeepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, open := <-liveCh:
			if !open {
				return
			}
			if ev.ID <= lastSentID {
				continue
			}
			if err := writeSSEEvent(w, ev); err != nil {
				return
			}
			lastSentID = ev.ID
			flusher.Flush()
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, ev store.RunEvent) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, payload)
	return err
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		s.logger.Warn("encode json response failed", slog.Any("error", err))
	}
}
