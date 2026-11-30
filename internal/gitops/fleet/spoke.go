package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

// CommandExecutor executes remote commands pulled by a SpokeSyncer from its Fleet Hub.
type CommandExecutor interface {
	Approve(ctx context.Context, cmd store.FleetCommand) (string, error)
	Reject(ctx context.Context, cmd store.FleetCommand) (string, error)
	Pause(ctx context.Context, cmd store.FleetCommand) (string, error)
	Resume(ctx context.Context, cmd store.FleetCommand) (string, error)
}

// CommandExecutorFuncs adapts plain callback functions into a CommandExecutor.
type CommandExecutorFuncs struct {
	ApproveFunc func(ctx context.Context, cmd store.FleetCommand) (string, error)
	RejectFunc  func(ctx context.Context, cmd store.FleetCommand) (string, error)
	PauseFunc   func(ctx context.Context, cmd store.FleetCommand) (string, error)
	ResumeFunc  func(ctx context.Context, cmd store.FleetCommand) (string, error)
}

// Approve invokes ApproveFunc if set.
func (f CommandExecutorFuncs) Approve(ctx context.Context, cmd store.FleetCommand) (string, error) {
	if f.ApproveFunc == nil {
		return "", errors.New("approve handler not configured")
	}
	return f.ApproveFunc(ctx, cmd)
}

// Reject invokes RejectFunc if set.
func (f CommandExecutorFuncs) Reject(ctx context.Context, cmd store.FleetCommand) (string, error) {
	if f.RejectFunc == nil {
		return "", errors.New("reject handler not configured")
	}
	return f.RejectFunc(ctx, cmd)
}

// Pause invokes PauseFunc if set.
func (f CommandExecutorFuncs) Pause(ctx context.Context, cmd store.FleetCommand) (string, error) {
	if f.PauseFunc == nil {
		return "", errors.New("pause handler not configured")
	}
	return f.PauseFunc(ctx, cmd)
}

// Resume invokes ResumeFunc if set.
func (f CommandExecutorFuncs) Resume(ctx context.Context, cmd store.FleetCommand) (string, error) {
	if f.ResumeFunc == nil {
		return "", errors.New("resume handler not configured")
	}
	return f.ResumeFunc(ctx, cmd)
}

// SpokeSyncerConfig configures the leader-elected SpokeSyncer runnable.
type SpokeSyncerConfig struct {
	ClusterID   string
	DisplayName string
	Region      string
	Version     string
	HubURL      string
	Token       string
	Store       store.Store
	Executor    CommandExecutor
	Interval    time.Duration
	HTTPTimeout time.Duration
	RunLimit    int
	HTTPClient  *http.Client
	Metrics     *observability.Metrics
	Audit       *observability.AuditLogger
	Logger      *slog.Logger
	Now         func() time.Time
}

// SpokeSyncer periodically pushes local cluster summaries and recent runs to a
// remote Fleet Hub over outbound HTTPS and executes pulled control commands.
type SpokeSyncer struct {
	clusterID   string
	displayName string
	region      string
	version     string
	hubBaseURL  string
	hubHost     string
	token       string
	store       store.Store
	executor    CommandExecutor
	interval    time.Duration
	httpTimeout time.Duration
	runLimit    int
	httpClient  *http.Client
	metrics     *observability.Metrics
	audit       *observability.AuditLogger
	logger      *slog.Logger
	now         func() time.Time
}

var (
	_ manager.Runnable               = (*SpokeSyncer)(nil)
	_ manager.LeaderElectionRunnable = (*SpokeSyncer)(nil)
)

// NewSpokeSyncer constructs a validated SpokeSyncer.
func NewSpokeSyncer(cfg SpokeSyncerConfig) (*SpokeSyncer, error) {
	clusterID := strings.TrimSpace(cfg.ClusterID)
	if clusterID == "" {
		return nil, errors.New("fleet: spoke clusterId is required")
	}
	rawURL := strings.TrimRight(strings.TrimSpace(cfg.HubURL), "/")
	if rawURL == "" {
		return nil, errors.New("fleet: hubURL is required")
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, errors.New("fleet: hubURL must be a valid http or https URL")
	}
	// Strip any embedded userinfo from URL for safety.
	parsedURL.User = nil
	cleanBaseURL := strings.TrimRight(parsedURL.String(), "/")

	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("fleet: spoke bearer token is required")
	}
	if cfg.Store == nil {
		return nil, errors.New("fleet: store is required for spoke syncer")
	}

	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultSyncInterval
	}
	httpTimeout := cfg.HTTPTimeout
	if httpTimeout <= 0 {
		httpTimeout = DefaultHTTPTimeout
	}
	runLimit := cfg.RunLimit
	if runLimit <= 0 {
		runLimit = DefaultRunSyncLimit
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: httpTimeout}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &SpokeSyncer{
		clusterID:   clusterID,
		displayName: strings.TrimSpace(cfg.DisplayName),
		region:      strings.TrimSpace(cfg.Region),
		version:     strings.TrimSpace(cfg.Version),
		hubBaseURL:  cleanBaseURL,
		hubHost:     parsedURL.Host,
		token:       token,
		store:       cfg.Store,
		executor:    cfg.Executor,
		interval:    interval,
		httpTimeout: httpTimeout,
		runLimit:    runLimit,
		httpClient:  httpClient,
		metrics:     cfg.Metrics,
		audit:       cfg.Audit,
		logger:      logger,
		now:         nowFn,
	}, nil
}

// NeedLeaderElection returns true so only the active leader replica sends spoke
// heartbeats and executes pulled remote commands in HA deployments.
func (s *SpokeSyncer) NeedLeaderElection() bool {
	return true
}

// Start runs periodic spoke-to-hub sync loops until ctx is cancelled.
func (s *SpokeSyncer) Start(ctx context.Context) error {
	s.runTick(ctx)

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.runTick(ctx)
		}
	}
}

func (s *SpokeSyncer) runTick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	budget := max(s.httpTimeout*3, 30*time.Second)
	tickCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	if err := s.SyncOnce(tickCtx); err != nil && !errors.Is(err, context.Canceled) {
		s.logger.Warn(
			"fleet spoke sync failed; will retry on next interval",
			slog.String("cluster_id", s.clusterID),
			slog.String("hub_host", s.hubHost),
			slog.String("error", s.sanitizeText(err.Error())),
		)
	}
}

// SyncOnce collects local cluster state and recent runs, posts an IngestRequest
// to the Hub, executes any returned FleetCommands, and acknowledges each result.
func (s *SpokeSyncer) SyncOnce(ctx context.Context) error {
	reqPayload, err := s.buildIngestRequest(ctx)
	if err != nil {
		return fmt.Errorf("fleet: build spoke ingest payload: %w", err)
	}

	resp, err := s.postIngest(ctx, reqPayload)
	if err != nil {
		return err
	}

	var errs []error
	for i := range resp.Commands {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		cmd := resp.Commands[i]
		status, msg := s.executeCommand(ctx, cmd)

		s.metrics.IncFleetCommand(cmd.Action, status)
		s.audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventFleetCommandExecuted,
			RunID:     cmd.RunID,
			Actor:     cmd.Actor,
			Outcome:   status,
			Reason:    msg,
			Details: map[string]any{
				"clusterId": s.clusterID,
				"commandId": cmd.ID,
				"action":    cmd.Action,
			},
		})

		if ackErr := s.postAck(ctx, cmd.ID, AckRequest{
			ClusterID:     s.clusterID,
			Action:        cmd.Action,
			Status:        status,
			ResultMessage: msg,
		}); ackErr != nil {
			errs = append(errs, ackErr)
		}
	}
	return errors.Join(errs...)
}

func (s *SpokeSyncer) buildIngestRequest(ctx context.Context) (IngestRequest, error) {
	now := s.now().UTC()

	overview, err := s.store.GetOverviewStats(ctx, now)
	if err != nil {
		return IngestRequest{}, fmt.Errorf("load overview stats: %w", err)
	}
	pauseState, err := s.store.GetSystemPauseState(ctx)
	if err != nil {
		return IngestRequest{}, fmt.Errorf("load system pause state: %w", err)
	}
	pendingCPs, err := s.store.ListPendingApprovals(ctx, "")
	if err != nil {
		return IngestRequest{}, fmt.Errorf("list pending approvals: %w", err)
	}
	runs, err := s.store.ListRuns(ctx, store.RunFilter{Limit: s.runLimit})
	if err != nil {
		return IngestRequest{}, fmt.Errorf("list recent runs: %w", err)
	}

	pendingByRun := make(map[string]store.Checkpoint, len(pendingCPs))
	for i := range pendingCPs {
		pendingByRun[pendingCPs[i].RunID] = pendingCPs[i]
	}

	summary := ClusterSummary{
		PendingApprovals: len(pendingCPs),
		Paused:           pauseState.Paused,
		PauseReason:      pauseState.Reason,
	}
	if overview != nil {
		summary.ActiveRuns = overview.ActiveRuns
		summary.Runs7d = overview.Runs7d.Total
		summary.Runs30d = overview.Runs30d.Total
		summary.TotalRuns = overview.TotalRuns
		summary.CostUSD7d = overview.Runs7d.CostUSD
		summary.CostUSD30d = overview.Runs30d.CostUSD
		summary.TotalCostUSD = overview.TotalCostUSD
	}

	fleetRuns := make([]store.FleetRunSummary, 0, len(runs))
	for i := range runs {
		r := runs[i]
		approvalState := ""
		runMeta := map[string]any{
			"name":          r.Name,
			"repoName":      r.RepoName,
			"triggerSource": r.TriggerSource,
		}
		if cp, ok := pendingByRun[r.ID]; ok {
			approvalState = string(store.ApprovalDecisionPending)
			runMeta["approvalsCount"] = len(cp.Approvals)
			runMeta["requiredApprovals"] = cp.RequiredApprovals
			runMeta["expiresAt"] = cp.ExpiresAt.UTC().Format(time.RFC3339)
		} else if r.Phase == "WaitingApproval" {
			approvalState = string(store.ApprovalDecisionPending)
		}
		metaBytes, marshalErr := json.Marshal(runMeta)
		if marshalErr != nil {
			return IngestRequest{}, fmt.Errorf("marshal run summary %q: %w", r.ID, marshalErr)
		}

		fleetRuns = append(fleetRuns, store.FleetRunSummary{
			ClusterID:     s.clusterID,
			RunID:         r.ID,
			Namespace:     r.Namespace,
			PolicyName:    r.PolicyName,
			Phase:         r.Phase,
			Tier:          r.Tier,
			CostUSD:       r.CostUSD,
			PRURL:         r.PRURL,
			ApprovalState: approvalState,
			SummaryJSON:   string(metaBytes),
			StartedAt:     r.StartedAt.UTC(),
			UpdatedAt:     r.UpdatedAt.UTC(),
		})
	}

	return IngestRequest{
		ClusterID:   s.clusterID,
		DisplayName: s.displayName,
		Region:      s.region,
		Version:     s.version,
		Summary:     summary,
		Runs:        fleetRuns,
		SentAt:      now,
	}, nil
}

func (s *SpokeSyncer) executeCommand(ctx context.Context, cmd store.FleetCommand) (string, string) {
	if s.executor == nil {
		return store.FleetCommandStatusFailed, "no command executor configured on spoke"
	}

	var (
		msg string
		err error
	)
	switch cmd.Action {
	case store.FleetCommandActionApprove:
		msg, err = s.executor.Approve(ctx, cmd)
	case store.FleetCommandActionReject:
		msg, err = s.executor.Reject(ctx, cmd)
	case store.FleetCommandActionPause:
		msg, err = s.executor.Pause(ctx, cmd)
	case store.FleetCommandActionResume:
		msg, err = s.executor.Resume(ctx, cmd)
	default:
		return store.FleetCommandStatusFailed, fmt.Sprintf("unsupported fleet command action %q", cmd.Action)
	}
	if err != nil {
		return store.FleetCommandStatusFailed, s.sanitizeText(err.Error())
	}
	return store.FleetCommandStatusAcked, s.sanitizeText(msg)
}

func (s *SpokeSyncer) postIngest(ctx context.Context, payload IngestRequest) (out IngestResponse, err error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return IngestResponse{}, fmt.Errorf("fleet: marshal ingest request: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, s.httpTimeout)
	defer cancel()

	endpoint := s.hubBaseURL + IngestPath
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return IngestResponse{}, fmt.Errorf("fleet: create ingest request for %s: %s", s.hubHost, s.sanitizeText(err.Error()))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+s.token)

	resp, err := s.httpClient.Do(httpReq)
	if err != nil {
		return IngestResponse{}, fmt.Errorf("fleet: post ingest to %s: %s", s.hubHost, s.sanitizeText(err.Error()))
	}
	defer func() {
		if _, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); drainErr != nil {
			err = errors.Join(err, drainErr)
		}
		if closeErr := resp.Body.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return IngestResponse{}, fmt.Errorf("fleet: hub %s ingest returned status %d", s.hubHost, resp.StatusCode)
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxFleetBodyBytes)).Decode(&out); err != nil {
		return IngestResponse{}, fmt.Errorf("fleet: decode ingest response from %s: %w", s.hubHost, err)
	}
	return out, nil
}

func (s *SpokeSyncer) postAck(ctx context.Context, commandID string, payload AckRequest) (err error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("fleet: marshal ack request for command %q: %w", commandID, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, s.httpTimeout)
	defer cancel()

	endpoint := s.hubBaseURL + CommandAckPathPrefix + url.PathEscape(commandID) + "/ack"
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("fleet: create ack request for %s: %s", s.hubHost, s.sanitizeText(err.Error()))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+s.token)

	resp, err := s.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("fleet: post ack for command %q to %s: %s", commandID, s.hubHost, s.sanitizeText(err.Error()))
	}
	defer func() {
		if _, drainErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); drainErr != nil {
			err = errors.Join(err, drainErr)
		}
		if closeErr := resp.Body.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fleet: hub %s ack for command %q returned status %d", s.hubHost, commandID, resp.StatusCode)
	}
	return nil
}

func (s *SpokeSyncer) sanitizeText(raw string) string {
	if s.token == "" || raw == "" {
		return raw
	}
	return strings.ReplaceAll(raw, s.token, "[REDACTED]")
}
