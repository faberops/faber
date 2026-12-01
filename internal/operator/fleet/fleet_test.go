package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func openFleetTestStore(t *testing.T, name string) *store.SQLiteStore {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), name+".db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite(%s): %v", name, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store %s: %v", name, err)
		}
	})
	return st
}

func TestParseRole(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in      string
		want    Role
		wantErr bool
	}{
		{"", RoleStandalone, false},
		{"standalone", RoleStandalone, false},
		{"HUB", RoleHub, false},
		{" spoke ", RoleSpoke, false},
		{"mesh", "", true},
	}
	for _, tc := range cases {
		got, err := ParseRole(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseRole(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ParseRole(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
}

func TestHubSpokeEndToEndSyncApprovePauseAndAck(t *testing.T) {
	ctx := context.Background()
	hubStore := openFleetTestStore(t, "hub")
	spokeStore := openFleetTestStore(t, "spoke")

	hubMetrics := observability.NewMetrics()
	hubAudit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{RingSize: 32})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	t.Cleanup(func() {
		if err := hubAudit.Close(); err != nil {
			t.Errorf("close hub audit: %v", err)
		}
	})

	baseTime := time.Date(2026, 11, 30, 18, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowTime := baseTime
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}

	const spokeToken = "faber-spoke-secret-token-9f4e2a"
	hub, err := NewHubService(HubConfig{
		Store:      hubStore,
		Tokens:     []string{spokeToken},
		StaleAfter: 2 * time.Minute,
		Metrics:    hubMetrics,
		Audit:      hubAudit,
		Now:        clock,
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}

	srv := httptest.NewServer(hub.HTTPHandler())
	t.Cleanup(srv.Close)

	// Seed local spoke store with one WaitingApproval run + checkpoint and one Succeeded run.
	if err := spokeStore.CreateRun(ctx, &store.Run{
		ID:         "spoke-run-1",
		Namespace:  "payments",
		Name:       "db-healer-001",
		PolicyName: "db-healer",
		RepoName:   "payments-gitops",
		Phase:      "WaitingApproval",
		Tier:       1,
		CostUSD:    0.018,
		StartedAt:  baseTime.Add(-2 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun spoke-run-1: %v", err)
	}
	if err := spokeStore.SaveCheckpoint(ctx, &store.RunCheckpoint{
		RunID:             "spoke-run-1",
		PolicyNamespace:   "payments",
		PolicyName:        "db-healer",
		RepoName:          "payments-gitops",
		CheckpointBlob:    []byte(`{"diff":"+memory: 1Gi"}`),
		RequiredApprovals: 1,
		ExpiresAt:         baseTime.Add(6 * time.Hour),
		CreatedAt:         baseTime.Add(-1 * time.Minute),
	}); err != nil {
		t.Fatalf("SaveCheckpoint spoke-run-1: %v", err)
	}
	if err := spokeStore.CreateRun(ctx, &store.Run{
		ID:         "spoke-run-2",
		Namespace:  "payments",
		Name:       "ops-hygiene-002",
		PolicyName: "ops-hygiene",
		RepoName:   "payments-gitops",
		Phase:      "Succeeded",
		Tier:       0,
		CostUSD:    0.003,
		PRURL:      "https://github.com/faberops/payments-gitops/pull/12",
		StartedAt:  baseTime.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateRun spoke-run-2: %v", err)
	}

	var (
		execMu       sync.Mutex
		executedCmds []string
	)
	executor := CommandExecutorFuncs{
		ApproveFunc: func(execCtx context.Context, cmd store.FleetCommand) (string, error) {
			execMu.Lock()
			executedCmds = append(executedCmds, "approve:"+cmd.RunID+":"+cmd.Actor)
			execMu.Unlock()
			cp, completed, voteErr := spokeStore.RecordApprovalVote(execCtx, cmd.RunID, store.ApprovalVote{
				Actor:     cmd.Actor,
				DecidedAt: clock(),
				Comment:   cmd.Comment,
			}, 1)
			if voteErr != nil {
				return "", voteErr
			}
			if !completed || cp.Decision != store.ApprovalDecisionApproved {
				return "", errors.New("checkpoint did not reach approved decision")
			}
			return "approved locally", nil
		},
		RejectFunc: func(_ context.Context, cmd store.FleetCommand) (string, error) {
			execMu.Lock()
			executedCmds = append(executedCmds, "reject:"+cmd.RunID)
			execMu.Unlock()
			return "", errors.New("checkpoint already decided")
		},
		PauseFunc: func(execCtx context.Context, cmd store.FleetCommand) (string, error) {
			execMu.Lock()
			executedCmds = append(executedCmds, "pause:"+cmd.Reason)
			execMu.Unlock()
			if err := spokeStore.SetSystemPauseState(execCtx, store.SystemPauseState{
				Paused:    true,
				Reason:    cmd.Reason,
				Actor:     cmd.Actor,
				Origin:    "fleet-hub",
				UpdatedAt: clock(),
			}); err != nil {
				return "", err
			}
			return "cluster paused", nil
		},
		ResumeFunc: func(execCtx context.Context, cmd store.FleetCommand) (string, error) {
			execMu.Lock()
			executedCmds = append(executedCmds, "resume:"+cmd.Actor)
			execMu.Unlock()
			if err := spokeStore.SetSystemPauseState(execCtx, store.SystemPauseState{
				Paused:    false,
				Actor:     cmd.Actor,
				Origin:    "fleet-hub",
				UpdatedAt: clock(),
			}); err != nil {
				return "", err
			}
			return "cluster resumed", nil
		},
	}

	spoke, err := NewSpokeSyncer(SpokeSyncerConfig{
		ClusterID:   "eu-prod-1",
		DisplayName: "EU Prod 1",
		Region:      "eu-west-1",
		Version:     "v1.6.0",
		HubURL:      srv.URL,
		Token:       spokeToken,
		Store:       spokeStore,
		Executor:    executor,
		Interval:    50 * time.Millisecond,
		HTTPTimeout: 3 * time.Second,
		Now:         clock,
	})
	if err != nil {
		t.Fatalf("NewSpokeSyncer: %v", err)
	}
	if !spoke.NeedLeaderElection() {
		t.Fatalf("expected SpokeSyncer.NeedLeaderElection() == true")
	}

	// First sync: pushes cluster heartbeat + 2 runs to Hub.
	if err := spoke.SyncOnce(ctx); err != nil {
		t.Fatalf("first SyncOnce: %v", err)
	}

	clusters, err := hub.ListClusters(ctx)
	if err != nil {
		t.Fatalf("hub.ListClusters: %v", err)
	}
	if len(clusters) != 1 || clusters[0].ClusterID != "eu-prod-1" || clusters[0].Status != store.FleetClusterStatusOnline {
		t.Fatalf("unexpected hub clusters: %+v", clusters)
	}
	if got := testutil.ToFloat64(hubMetrics.FleetClustersOnline); got != 1 {
		t.Fatalf("faber_fleet_clusters_online = %v, want 1", got)
	}

	var summary ClusterSummary
	if err := json.Unmarshal([]byte(clusters[0].SummaryJSON), &summary); err != nil {
		t.Fatalf("unmarshal cluster summary: %v", err)
	}
	if summary.PendingApprovals != 1 || summary.TotalRuns != 2 {
		t.Fatalf("unexpected cluster summary: %+v", summary)
	}

	hubRuns, err := hub.ListRuns(ctx, store.FleetRunFilter{ClusterID: "eu-prod-1", ApprovalState: "pending"})
	if err != nil {
		t.Fatalf("hub.ListRuns pending: %v", err)
	}
	if len(hubRuns) != 1 || hubRuns[0].RunID != "spoke-run-1" {
		t.Fatalf("unexpected hub pending runs: %+v", hubRuns)
	}

	// Queue remote approve, pause, and a failing reject command on the Hub.
	approveCmd := &store.FleetCommand{
		ID:         "cmd-approve-1",
		ClusterID:  "eu-prod-1",
		RunID:      "spoke-run-1",
		Action:     store.FleetCommandActionApprove,
		Actor:      "jan@faberops.dev",
		GroupsJSON: `["platform-owners"]`,
		Comment:    "approved via fleet hub",
	}
	pauseCmd := &store.FleetCommand{
		ID:        "cmd-pause-1",
		ClusterID: "eu-prod-1",
		Action:    store.FleetCommandActionPause,
		Actor:     "jan@faberops.dev",
		Reason:    "db failover drill",
	}
	rejectCmd := &store.FleetCommand{
		ID:        "cmd-reject-fail",
		ClusterID: "eu-prod-1",
		RunID:     "spoke-run-1",
		Action:    store.FleetCommandActionReject,
		Actor:     "jan@faberops.dev",
	}
	for _, cmd := range []*store.FleetCommand{approveCmd, pauseCmd, rejectCmd} {
		if err := hub.QueueCommand(ctx, cmd); err != nil {
			t.Fatalf("hub.QueueCommand(%s): %v", cmd.ID, err)
		}
	}

	// Second sync: spoke pulls all 3 commands, executes them locally, and posts acks.
	if err := spoke.SyncOnce(ctx); err != nil {
		t.Fatalf("second SyncOnce: %v", err)
	}

	// Local spoke checkpoint is now approved and system pause state is paused.
	localCP, err := spokeStore.GetCheckpoint(ctx, "spoke-run-1")
	if err != nil {
		t.Fatalf("GetCheckpoint local: %v", err)
	}
	if localCP.Decision != store.ApprovalDecisionApproved || localCP.DecidedBy != "jan@faberops.dev" {
		t.Fatalf("unexpected local checkpoint after remote approve: %+v", localCP)
	}
	pauseState, err := spokeStore.GetSystemPauseState(ctx)
	if err != nil {
		t.Fatalf("GetSystemPauseState local: %v", err)
	}
	if !pauseState.Paused || pauseState.Reason != "db failover drill" {
		t.Fatalf("unexpected local pause state: %+v", pauseState)
	}

	// Hub should have zero pending commands remaining.
	remaining, err := hubStore.ListPendingFleetCommands(ctx, "eu-prod-1", 10)
	if err != nil {
		t.Fatalf("ListPendingFleetCommands: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected 0 pending commands after ack, got %+v", remaining)
	}

	// Verify hub audit log recorded both queued and executed events and metrics updated.
	queuedAudit, err := hubAudit.Query(observability.AuditQuery{EventType: observability.AuditEventFleetCommandQueued})
	if err != nil || len(queuedAudit) != 3 {
		t.Fatalf("queued audit events = (%d, %v), want 3", len(queuedAudit), err)
	}
	execAudit, err := hubAudit.Query(observability.AuditQuery{EventType: observability.AuditEventFleetCommandExecuted})
	if err != nil || len(execAudit) != 3 {
		t.Fatalf("executed audit events = (%d, %v), want 3", len(execAudit), err)
	}
	if got := testutil.ToFloat64(hubMetrics.FleetCommandsTotal.WithLabelValues("approve", "acked")); got != 1 {
		t.Fatalf("faber_fleet_commands_total{approve,acked} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(hubMetrics.FleetCommandsTotal.WithLabelValues("reject", "failed")); got != 1 {
		t.Fatalf("faber_fleet_commands_total{reject,failed} = %v, want 1", got)
	}

	// Queue resume and verify next sync unpauses spoke.
	if err := hub.QueueCommand(ctx, &store.FleetCommand{
		ID:        "cmd-resume-1",
		ClusterID: "eu-prod-1",
		Action:    store.FleetCommandActionResume,
		Actor:     "jan@faberops.dev",
	}); err != nil {
		t.Fatalf("QueueCommand resume: %v", err)
	}
	if err := spoke.SyncOnce(ctx); err != nil {
		t.Fatalf("third SyncOnce: %v", err)
	}
	pauseStateAfter, err := spokeStore.GetSystemPauseState(ctx)
	if err != nil {
		t.Fatalf("GetSystemPauseState after resume: %v", err)
	}
	if pauseStateAfter.Paused {
		t.Fatalf("expected spoke to be resumed, got %+v", pauseStateAfter)
	}

	execMu.Lock()
	gotExecCount := len(executedCmds)
	execMu.Unlock()
	if gotExecCount != 4 {
		t.Fatalf("executed command count = %d, want 4 (%v)", gotExecCount, executedCmds)
	}
}

func TestHubAuthFailClosedTokenRejectionAndClusterOwnership(t *testing.T) {
	ctx := context.Background()
	hubStore := openFleetTestStore(t, "hub-auth")

	// Empty token config MUST fail closed (401 for every request).
	emptyHub, err := NewHubService(HubConfig{Store: hubStore})
	if err != nil {
		t.Fatalf("NewHubService empty tokens: %v", err)
	}
	if emptyHub.Authenticate("anything") || emptyHub.Authenticate("") {
		t.Fatalf("expected fail-closed Authenticate when no tokens configured")
	}
	emptySrv := httptest.NewServer(emptyHub.HTTPHandler())
	t.Cleanup(emptySrv.Close)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, emptySrv.URL+IngestPath, strings.NewReader(`{"clusterId":"c1"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer some-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request to emptyHub: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Errorf("close emptyHub response body: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("emptyHub status = %d, want 401", resp.StatusCode)
	}

	// Per-cluster tokens enforce constant-time validation and prevent cross-cluster spoofing.
	hub, err := NewHubService(HubConfig{
		Store: hubStore,
		ClusterTokens: map[string]string{
			"cluster-a": "token-alpha-super-secret",
			"cluster-b": "token-beta-super-secret",
		},
	})
	if err != nil {
		t.Fatalf("NewHubService per-cluster: %v", err)
	}
	srv := httptest.NewServer(hub.HTTPHandler())
	t.Cleanup(srv.Close)

	postJSON := func(path, authHeader string, body any) int {
		t.Helper()
		b, mErr := json.Marshal(body)
		if mErr != nil {
			t.Fatalf("marshal: %v", mErr)
		}
		r, rErr := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, bytes.NewReader(b))
		if rErr != nil {
			t.Fatalf("new request: %v", rErr)
		}
		if authHeader != "" {
			r.Header.Set("Authorization", authHeader)
		}
		r.Header.Set("Content-Type", "application/json")
		res, dErr := http.DefaultClient.Do(r)
		if dErr != nil {
			t.Fatalf("do request: %v", dErr)
		}
		if err := res.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
		return res.StatusCode
	}

	// Missing, malformed, wrong, and cross-cluster tokens all return 401.
	if code := postJSON(IngestPath, "", IngestRequest{ClusterID: "cluster-a"}); code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", code)
	}
	if code := postJSON(IngestPath, "Basic abc", IngestRequest{ClusterID: "cluster-a"}); code != http.StatusUnauthorized {
		t.Fatalf("non-bearer auth status = %d, want 401", code)
	}
	if code := postJSON(IngestPath, "Bearer wrong-token", IngestRequest{ClusterID: "cluster-a"}); code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", code)
	}
	if code := postJSON(IngestPath, "Bearer token-beta-super-secret", IngestRequest{ClusterID: "cluster-a"}); code != http.StatusUnauthorized {
		t.Fatalf("cross-cluster token status = %d, want 401", code)
	}
	if code := postJSON(IngestPath, "Bearer token-alpha-super-secret", IngestRequest{ClusterID: "cluster-a"}); code != http.StatusOK {
		t.Fatalf("valid cluster-a token status = %d, want 200", code)
	}

	// Queue command for cluster-a; cluster-b cannot ack it (404), cluster-a can (200), duplicate ack is 409.
	if err := hub.QueueCommand(ctx, &store.FleetCommand{
		ID:        "cmd-owned-by-a",
		ClusterID: "cluster-a",
		Action:    store.FleetCommandActionPause,
		Actor:     "ops",
	}); err != nil {
		t.Fatalf("QueueCommand: %v", err)
	}
	if code := postJSON(CommandAckPathPrefix+"cmd-owned-by-a/ack", "Bearer token-beta-super-secret", AckRequest{
		ClusterID: "cluster-b",
		Status:    store.FleetCommandStatusAcked,
	}); code != http.StatusNotFound {
		t.Fatalf("cross-cluster ack status = %d, want 404", code)
	}
	if code := postJSON(CommandAckPathPrefix+"cmd-owned-by-a/ack", "Bearer token-alpha-super-secret", AckRequest{
		ClusterID:     "cluster-a",
		Action:        store.FleetCommandActionPause,
		Status:        store.FleetCommandStatusAcked,
		ResultMessage: "paused",
	}); code != http.StatusOK {
		t.Fatalf("owner ack status = %d, want 200", code)
	}
	if code := postJSON(CommandAckPathPrefix+"cmd-owned-by-a/ack", "Bearer token-alpha-super-secret", AckRequest{
		ClusterID: "cluster-a",
		Status:    store.FleetCommandStatusAcked,
	}); code != http.StatusConflict {
		t.Fatalf("duplicate ack status = %d, want 409", code)
	}
}

func TestHubStaleClusterDetection(t *testing.T) {
	ctx := context.Background()
	hubStore := openFleetTestStore(t, "hub-stale")
	metrics := observability.NewMetrics()

	current := time.Date(2026, 11, 30, 19, 0, 0, 0, time.UTC)
	hub, err := NewHubService(HubConfig{
		Store:      hubStore,
		Tokens:     []string{"tok"},
		StaleAfter: 2 * time.Minute,
		Metrics:    metrics,
		Now:        func() time.Time { return current },
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}

	if _, err := hub.HandleIngest(ctx, IngestRequest{
		ClusterID:   "edge-1",
		DisplayName: "Edge 1",
	}); err != nil {
		t.Fatalf("HandleIngest initial: %v", err)
	}

	// Within 2m -> online.
	current = current.Add(90 * time.Second)
	clusters, err := hub.ListClusters(ctx)
	if err != nil {
		t.Fatalf("ListClusters at +90s: %v", err)
	}
	if len(clusters) != 1 || clusters[0].Status != store.FleetClusterStatusOnline {
		t.Fatalf("status at +90s = %+v, want online", clusters)
	}
	if got := testutil.ToFloat64(metrics.FleetClustersOnline); got != 1 {
		t.Fatalf("online gauge at +90s = %v, want 1", got)
	}

	// Past 2m -> stale and gauge drops to 0.
	current = current.Add(60 * time.Second) // +150s total
	clusters, err = hub.ListClusters(ctx)
	if err != nil {
		t.Fatalf("ListClusters at +150s: %v", err)
	}
	if len(clusters) != 1 || clusters[0].Status != store.FleetClusterStatusStale {
		t.Fatalf("status at +150s = %+v, want stale", clusters)
	}
	if got := testutil.ToFloat64(metrics.FleetClustersOnline); got != 0 {
		t.Fatalf("online gauge at +150s = %v, want 0", got)
	}

	// Fresh heartbeat restores online status.
	if _, err := hub.HandleIngest(ctx, IngestRequest{ClusterID: "edge-1"}); err != nil {
		t.Fatalf("HandleIngest recovery: %v", err)
	}
	clusters, err = hub.ListClusters(ctx)
	if err != nil {
		t.Fatalf("ListClusters after recovery: %v", err)
	}
	if len(clusters) != 1 || clusters[0].Status != store.FleetClusterStatusOnline {
		t.Fatalf("status after recovery = %+v, want online", clusters)
	}
	if got := testutil.ToFloat64(metrics.FleetClustersOnline); got != 1 {
		t.Fatalf("online gauge after recovery = %v, want 1", got)
	}
}

func TestSpokeSyncerStartGracefulShutdownAndNoSecretLeakage(t *testing.T) {
	hubStore := openFleetTestStore(t, "hub-run")
	spokeStore := openFleetTestStore(t, "spoke-run")

	const validToken = "hub-valid-token-xyz"
	const wrongToken = "spoke-wrong-secret-leak-check-999"

	hub, err := NewHubService(HubConfig{
		Store:  hubStore,
		Tokens: []string{validToken},
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}

	var ingestCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == IngestPath {
			ingestCalls.Add(1)
		}
		hub.HTTPHandler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	// 1. Verify wrong token produces 401 error and never leaks the token in errors or logs.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	badSpoke, err := NewSpokeSyncer(SpokeSyncerConfig{
		ClusterID:   "bad-spoke",
		HubURL:      srv.URL,
		Token:       wrongToken,
		Store:       spokeStore,
		Interval:    20 * time.Millisecond,
		HTTPTimeout: 2 * time.Second,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewSpokeSyncer bad: %v", err)
	}
	syncErr := badSpoke.SyncOnce(context.Background())
	if syncErr == nil || !strings.Contains(syncErr.Error(), "401") {
		t.Fatalf("badSpoke SyncOnce err = %v, want 401 error", syncErr)
	}
	if strings.Contains(syncErr.Error(), wrongToken) {
		t.Fatalf("SyncOnce error leaked bearer token: %v", syncErr)
	}
	badSpoke.runTick(context.Background())
	if strings.Contains(logBuf.String(), wrongToken) {
		t.Fatalf("SpokeSyncer logs leaked bearer token: %s", logBuf.String())
	}

	// 2. Verify Start runs periodic syncs and exits cleanly on context cancel.
	ingestCalls.Store(0)
	goodSpoke, err := NewSpokeSyncer(SpokeSyncerConfig{
		ClusterID:   "good-spoke",
		HubURL:      srv.URL,
		Token:       validToken,
		Store:       spokeStore,
		Interval:    25 * time.Millisecond,
		HTTPTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSpokeSyncer good: %v", err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- goodSpoke.Start(runCtx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ingestCalls.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if ingestCalls.Load() < 2 {
		cancel()
		t.Fatalf("expected >= 2 periodic ingest calls, got %d", ingestCalls.Load())
	}

	cancel()
	select {
	case startErr := <-doneCh:
		if startErr != nil {
			t.Fatalf("Start returned unexpected error on shutdown: %v", startErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SpokeSyncer.Start did not shut down cleanly after context cancel")
	}
}
