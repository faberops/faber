package fleet

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

// HubConfig configures a Federated Fleet HubService.
type HubConfig struct {
	Store            store.FleetStore
	Tokens           []string
	ClusterTokens    map[string]string
	StaleAfter       time.Duration
	CommandPullLimit int
	Metrics          *observability.Metrics
	Audit            *observability.AuditLogger
	Logger           *slog.Logger
	Now              func() time.Time
}

// HubService ingests spoke cluster heartbeats and run summaries, computes live
// cluster online/stale status, and queues outbound-pulled remote commands.
type HubService struct {
	store            store.FleetStore
	sharedDigests    [][32]byte
	clusterDigests   map[string][32]byte
	staleAfter       time.Duration
	commandPullLimit int
	metrics          *observability.Metrics
	audit            *observability.AuditLogger
	logger           *slog.Logger
	now              func() time.Time
}

// NewHubService constructs a HubService with pre-hashed bearer token digests.
func NewHubService(cfg HubConfig) (*HubService, error) {
	if cfg.Store == nil {
		return nil, errors.New("fleet: store is required for hub service")
	}
	staleAfter := cfg.StaleAfter
	if staleAfter <= 0 {
		staleAfter = DefaultStaleAfter
	}
	pullLimit := cfg.CommandPullLimit
	if pullLimit <= 0 {
		pullLimit = DefaultCommandPullLimit
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	sharedDigests := make([][32]byte, 0, len(cfg.Tokens))
	for _, raw := range cfg.Tokens {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			sharedDigests = append(sharedDigests, sha256.Sum256([]byte(trimmed)))
		}
	}
	clusterDigests := make(map[string][32]byte, len(cfg.ClusterTokens))
	for rawCluster, rawToken := range cfg.ClusterTokens {
		cid := strings.TrimSpace(rawCluster)
		tok := strings.TrimSpace(rawToken)
		if cid != "" && tok != "" {
			clusterDigests[cid] = sha256.Sum256([]byte(tok))
		}
	}

	return &HubService{
		store:            cfg.Store,
		sharedDigests:    sharedDigests,
		clusterDigests:   clusterDigests,
		staleAfter:       staleAfter,
		commandPullLimit: pullLimit,
		metrics:          cfg.Metrics,
		audit:            cfg.Audit,
		logger:           logger,
		now:              nowFn,
	}, nil
}

// Authenticate validates token in constant time against all configured spoke tokens.
// It fails closed whenever token is empty or no hub tokens are configured.
func (h *HubService) Authenticate(token string) bool {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" || (len(h.sharedDigests) == 0 && len(h.clusterDigests) == 0) {
		return false
	}
	got := sha256.Sum256([]byte(trimmed))
	matched := 0
	for i := range h.sharedDigests {
		matched |= subtle.ConstantTimeCompare(got[:], h.sharedDigests[i][:])
	}
	for _, digest := range h.clusterDigests {
		d := digest
		matched |= subtle.ConstantTimeCompare(got[:], d[:])
	}
	return matched == 1
}

// AuthenticateCluster validates token in constant time for the target clusterID.
// Shared tokens authorize any cluster; per-cluster tokens authorize only their bound clusterID.
// It fails closed when token or configured tokens are empty.
func (h *HubService) AuthenticateCluster(clusterID, token string) bool {
	trimmed := strings.TrimSpace(token)
	cid := strings.TrimSpace(clusterID)
	if trimmed == "" || cid == "" || (len(h.sharedDigests) == 0 && len(h.clusterDigests) == 0) {
		return false
	}
	got := sha256.Sum256([]byte(trimmed))
	matched := 0
	for i := range h.sharedDigests {
		matched |= subtle.ConstantTimeCompare(got[:], h.sharedDigests[i][:])
	}
	if digest, ok := h.clusterDigests[cid]; ok {
		matched |= subtle.ConstantTimeCompare(got[:], digest[:])
	}
	return matched == 1
}

// ExtractBearerToken extracts a Bearer token from the Authorization header.
func ExtractBearerToken(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if authz == "" {
		return "", false
	}
	fields := strings.Fields(authz)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(fields[1])
	if tok == "" {
		return "", false
	}
	return tok, true
}

// HandleIngest upserts a spoke cluster heartbeat and run summary batch, updates
// the online cluster gauge, and returns pending commands queued for that spoke.
func (h *HubService) HandleIngest(ctx context.Context, req IngestRequest) (IngestResponse, error) {
	clusterID := strings.TrimSpace(req.ClusterID)
	if clusterID == "" {
		return IngestResponse{}, errors.New("fleet: clusterId is required")
	}

	summaryBytes, err := json.Marshal(req.Summary)
	if err != nil {
		return IngestResponse{}, fmt.Errorf("fleet: marshal cluster summary: %w", err)
	}

	now := h.now().UTC()
	cluster := &store.FleetCluster{
		ClusterID:       clusterID,
		DisplayName:     strings.TrimSpace(req.DisplayName),
		Region:          strings.TrimSpace(req.Region),
		Version:         strings.TrimSpace(req.Version),
		Status:          store.FleetClusterStatusOnline,
		SummaryJSON:     string(summaryBytes),
		LastHeartbeatAt: now,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := h.store.UpsertFleetCluster(ctx, cluster); err != nil {
		return IngestResponse{}, fmt.Errorf("fleet: upsert cluster %q: %w", clusterID, err)
	}

	normalizedRuns := make([]store.FleetRunSummary, len(req.Runs))
	for i := range req.Runs {
		r := req.Runs[i]
		if r.ClusterID != "" && strings.TrimSpace(r.ClusterID) != clusterID {
			return IngestResponse{}, fmt.Errorf("fleet: run %q clusterId %q does not match spoke %q", r.RunID, r.ClusterID, clusterID)
		}
		r.ClusterID = clusterID
		normalizedRuns[i] = r
	}
	if len(normalizedRuns) > 0 {
		if err := h.store.UpsertFleetRunSummaries(ctx, clusterID, normalizedRuns); err != nil {
			return IngestResponse{}, fmt.Errorf("fleet: upsert run summaries for %q: %w", clusterID, err)
		}
	}

	if _, err := h.ListClusters(ctx); err != nil {
		h.logger.Warn("refresh fleet online cluster gauge failed", slog.String("cluster_id", clusterID), slog.Any("error", err))
	}

	commands, err := h.store.ListPendingFleetCommands(ctx, clusterID, h.commandPullLimit)
	if err != nil {
		return IngestResponse{}, fmt.Errorf("fleet: list pending commands for %q: %w", clusterID, err)
	}
	if commands == nil {
		commands = []store.FleetCommand{}
	}

	return IngestResponse{
		ClusterID:    clusterID,
		AcceptedRuns: len(normalizedRuns),
		ServerTime:   now,
		Commands:     commands,
	}, nil
}

// HandleAck validates spoke cluster ownership of commandID and marks it acked or failed.
func (h *HubService) HandleAck(ctx context.Context, clusterID, commandID string, req AckRequest) error {
	cid := strings.TrimSpace(clusterID)
	cmdID := strings.TrimSpace(commandID)
	if cid == "" {
		return errors.New("fleet: clusterId is required")
	}
	if cmdID == "" {
		return errors.New("fleet: commandId is required")
	}
	if reqCluster := strings.TrimSpace(req.ClusterID); reqCluster != "" && reqCluster != cid {
		return fmt.Errorf("fleet: ack clusterId %q does not match %q", reqCluster, cid)
	}
	status := strings.TrimSpace(req.Status)
	if status != store.FleetCommandStatusAcked && status != store.FleetCommandStatusFailed {
		return fmt.Errorf("fleet: invalid ack status %q (want acked or failed)", status)
	}

	if err := h.store.AckFleetCommand(ctx, cmdID, cid, status, req.ResultMessage); err != nil {
		return err
	}

	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = "unknown"
	}
	h.metrics.IncFleetCommand(action, status)
	h.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventFleetCommandExecuted,
		Actor:     cid,
		Outcome:   status,
		Reason:    req.ResultMessage,
		Details: map[string]any{
			"clusterId": cid,
			"commandId": cmdID,
			"action":    action,
		},
	})
	return nil
}

// ListClusters returns all known spoke clusters with live online vs stale status
// derived from StaleAfter, updating the faber_fleet_clusters_online gauge.
func (h *HubService) ListClusters(ctx context.Context) ([]store.FleetCluster, error) {
	clusters, err := h.store.ListFleetClusters(ctx)
	if err != nil {
		return nil, fmt.Errorf("fleet: list clusters: %w", err)
	}
	now := h.now().UTC()
	onlineCount := 0
	for i := range clusters {
		if clusters[i].Status == store.FleetClusterStatusOffline {
			continue
		}
		if now.Sub(clusters[i].LastHeartbeatAt) > h.staleAfter {
			clusters[i].Status = store.FleetClusterStatusStale
		} else {
			clusters[i].Status = store.FleetClusterStatusOnline
			onlineCount++
		}
	}
	h.metrics.SetFleetClustersOnline(onlineCount)
	return clusters, nil
}

// ListRuns returns rolled-up fleet run summaries matching filter.
func (h *HubService) ListRuns(ctx context.Context, filter store.FleetRunFilter) ([]store.FleetRunSummary, error) {
	return h.store.ListFleetRuns(ctx, filter)
}

// QueueCommand validates and enqueues a hub-to-spoke command, recording an audit
// event and incrementing faber_fleet_commands_total.
func (h *HubService) QueueCommand(ctx context.Context, cmd *store.FleetCommand) error {
	if cmd == nil {
		return errors.New("fleet: command is nil")
	}
	cmd.ClusterID = strings.TrimSpace(cmd.ClusterID)
	if cmd.ClusterID == "" {
		return errors.New("fleet: command clusterId is required")
	}
	switch cmd.Action {
	case store.FleetCommandActionApprove, store.FleetCommandActionReject:
		if strings.TrimSpace(cmd.RunID) == "" {
			return fmt.Errorf("fleet: command runId is required for action %q", cmd.Action)
		}
	case store.FleetCommandActionPause, store.FleetCommandActionResume:
	default:
		return fmt.Errorf("fleet: invalid command action %q", cmd.Action)
	}
	if cmd.CreatedAt.IsZero() {
		cmd.CreatedAt = h.now().UTC()
	}

	if err := h.store.EnqueueFleetCommand(ctx, cmd); err != nil {
		return err
	}

	h.metrics.IncFleetCommand(cmd.Action, "queued")
	h.audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventFleetCommandQueued,
		RunID:     cmd.RunID,
		Actor:     cmd.Actor,
		Outcome:   "queued",
		Reason:    cmd.Reason,
		Details: map[string]any{
			"clusterId": cmd.ClusterID,
			"commandId": cmd.ID,
			"action":    cmd.Action,
			"comment":   cmd.Comment,
		},
	})
	return nil
}

// HTTPHandler returns an http.Handler mounting the spoke ingest and command ack endpoints.
func (h *HubService) HTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/fleet/ingest", h.ServeIngestHTTP)
	mux.HandleFunc("POST /api/v1/fleet/commands/{id}/ack", h.ServeAckHTTP)
	return mux
}

// ServeIngestHTTP handles POST /api/v1/fleet/ingest with constant-time bearer auth.
func (h *HubService) ServeIngestHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeFleetJSONError(w, http.StatusMethodNotAllowed, "method not allowed", h.logger)
		return
	}
	token, ok := ExtractBearerToken(r)
	if !ok || !h.Authenticate(token) {
		writeFleetJSONError(w, http.StatusUnauthorized, "unauthorized", h.logger)
		return
	}

	var req IngestRequest
	if err := decodeFleetJSON(w, r, &req); err != nil {
		writeFleetJSONError(w, http.StatusBadRequest, err.Error(), h.logger)
		return
	}
	if !h.AuthenticateCluster(req.ClusterID, token) {
		writeFleetJSONError(w, http.StatusUnauthorized, "unauthorized", h.logger)
		return
	}

	resp, err := h.HandleIngest(r.Context(), req)
	if err != nil {
		writeFleetJSONError(w, http.StatusBadRequest, err.Error(), h.logger)
		return
	}
	writeFleetJSON(w, http.StatusOK, resp, h.logger)
}

// ServeAckHTTP handles POST /api/v1/fleet/commands/{id}/ack with constant-time bearer auth.
func (h *HubService) ServeAckHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeFleetJSONError(w, http.StatusMethodNotAllowed, "method not allowed", h.logger)
		return
	}
	token, ok := ExtractBearerToken(r)
	if !ok || !h.Authenticate(token) {
		writeFleetJSONError(w, http.StatusUnauthorized, "unauthorized", h.logger)
		return
	}

	commandID := strings.TrimSpace(r.PathValue("id"))
	if commandID == "" {
		commandID = parseAckCommandID(r.URL.Path)
	}
	if commandID == "" {
		writeFleetJSONError(w, http.StatusBadRequest, "command id is required", h.logger)
		return
	}

	var req AckRequest
	if err := decodeFleetJSON(w, r, &req); err != nil {
		writeFleetJSONError(w, http.StatusBadRequest, err.Error(), h.logger)
		return
	}
	clusterID := strings.TrimSpace(req.ClusterID)
	if !h.AuthenticateCluster(clusterID, token) {
		writeFleetJSONError(w, http.StatusUnauthorized, "unauthorized", h.logger)
		return
	}

	err := h.HandleAck(r.Context(), clusterID, commandID, req)
	switch {
	case err == nil:
		writeFleetJSON(w, http.StatusOK, AckResponse{
			CommandID: commandID,
			ClusterID: clusterID,
			Status:    strings.TrimSpace(req.Status),
		}, h.logger)
	case errors.Is(err, store.ErrNotFound):
		writeFleetJSONError(w, http.StatusNotFound, "command not found", h.logger)
	case errors.Is(err, store.ErrConflict):
		writeFleetJSONError(w, http.StatusConflict, "command already acknowledged", h.logger)
	default:
		writeFleetJSONError(w, http.StatusBadRequest, err.Error(), h.logger)
	}
}

func parseAckCommandID(path string) string {
	if !strings.HasPrefix(path, CommandAckPathPrefix) || !strings.HasSuffix(path, "/ack") {
		return ""
	}
	mid := strings.TrimPrefix(path, CommandAckPathPrefix)
	mid = strings.TrimSuffix(mid, "/ack")
	if strings.Contains(mid, "/") {
		return ""
	}
	return strings.TrimSpace(mid)
}

func decodeFleetJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	limited := http.MaxBytesReader(w, r.Body, maxFleetBodyBytes)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid json payload: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data in json payload")
	}
	return nil
}

func writeFleetJSON(w http.ResponseWriter, status int, payload any, logger *slog.Logger) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil && logger != nil {
		logger.Debug("write fleet http json response failed", slog.Any("error", err))
	}
}

func writeFleetJSONError(w http.ResponseWriter, status int, message string, logger *slog.Logger) {
	writeFleetJSON(w, status, map[string]string{"error": message}, logger)
}
