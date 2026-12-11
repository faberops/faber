package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/fleet"
	"github.com/faberops/faber/internal/store"
)

func newACLTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sch := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sch); err != nil {
		t.Fatalf("add faberv1beta1: %v", err)
	}
	return sch
}

func TestTrustedProxyWhoAmIAndVerifiedIdentityEnforcement(t *testing.T) {
	st, err := store.Open(context.Background(), store.Config{Driver: store.DriverSQLite, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	if err := st.CreateRun(ctx, &store.Run{
		ID: "run-tp-1", Namespace: "faber", Name: "run-tp-1", PolicyName: "open-pol",
		Phase: string(faberv1beta1.RunPhaseWaitingApproval), StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := st.SaveCheckpoint(ctx, &store.Checkpoint{
		RunID: "run-tp-1", PolicyNamespace: "faber", PolicyName: "open-pol",
		Decision: store.ApprovalDecisionPending, RequiredApprovals: 1,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}

	srv, err := NewServer(ServerConfig{
		Store: st,
		Auth: AuthConfig{
			Mode:                     AuthModeNone,
			TrustedProxyUserHeader:   "X-Remote-User",
			TrustedProxyGroupsHeader: "X-Remote-Groups",
		},
		FleetRole: fleet.RoleStandalone,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. GET /api/v1/whoami with trusted proxy headers.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("X-Remote-User", "alice@example.com")
	req.Header.Set("X-Remote-Groups", "platform-sre, devops")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("whoami status=%d body=%s", rr.Code, rr.Body.String())
	}
	var who WhoAmIResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &who); err != nil {
		t.Fatalf("decode whoami: %v", err)
	}
	if !who.Authenticated || !who.TrustedProxy || who.AuthMode != AuthModeTrustedProxy || who.Subject != "alice@example.com" || who.FleetRole != "standalone" {
		t.Fatalf("unexpected whoami: %+v", who)
	}
	if len(who.Groups) != 2 || who.Groups[0] != "platform-sre" || who.Groups[1] != "devops" {
		t.Fatalf("unexpected groups: %+v", who.Groups)
	}

	// 2. Mutation with missing trusted proxy user header fails closed with HTTP 401.
	reqNoUser := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-tp-1/approve", bytes.NewBufferString(`{"actor":"spoofed-actor"}`))
	rrNoUser := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrNoUser, reqNoUser)
	if rrNoUser.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on missing trusted proxy header, got %d body=%s", rrNoUser.Code, rrNoUser.Body.String())
	}

	// 3. Mutation with trusted proxy header ignores spoofed JSON actor.
	reqApprove := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-tp-1/approve", bytes.NewBufferString(`{"actor":"spoofed-actor","comment":"lgtm"}`))
	reqApprove.Header.Set("X-Remote-User", "alice@example.com")
	rrApprove := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rrApprove, reqApprove)
	if rrApprove.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", rrApprove.Code, rrApprove.Body.String())
	}
	var dec ApprovalDecisionResponse
	if err := json.Unmarshal(rrApprove.Body.Bytes(), &dec); err != nil {
		t.Fatalf("decode decision: %v", err)
	}
	if dec.DecidedBy != "alice@example.com" {
		t.Fatalf("expected verified decidedBy=alice@example.com, got %q", dec.DecidedBy)
	}
}

func TestOwnerACLProtectsMCPAndUpgradeTriggers(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		discoverUpgrade  bool
		allowedStatus    int
	}{
		{"MCP", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"faber_invoke_ops_hygiene","arguments":{"target":"health.yaml","timeoutSeconds":1}}}`, false, http.StatusOK},
		{"direct upgrade", "/api/v1/upgrades/trigger", `{"namespace":"faber","automation":"ops-hygiene","packageName":"example","targetVersion":"2"}`, false, http.StatusCreated},
		{"discovered upgrade", "/api/v1/upgrades/trigger", `{"namespace":"faber","packageName":"example","targetVersion":"2"}`, true, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := samplePolicyWithSchemas("faber", "ops-hygiene")
			objects = append(objects, &faberv1beta1.TrustPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "owners", Namespace: "faber"},
				Spec:       faberv1beta1.TrustPolicySpec{Approvers: &faberv1beta1.TrustPolicyApprovers{AllowedActors: []string{"alice@example.com"}}},
			})
			cl := newFakeK8sClient(t, objects...)
			upgrades := &stubUpgradeTriggerer{}
			srv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
				cfg.K8sClient = cl
				cfg.Auth = AuthConfig{Mode: AuthModeNone, TrustedProxyUserHeader: "X-Remote-User"}
				if tc.discoverUpgrade {
					cfg.UpgradeTriggerer = upgrades
				}
			})
			call := func(actor string) *httptest.ResponseRecorder {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Remote-User", actor)
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)
				return rec
			}
			if rec := call("bob@example.com"); rec.Code != http.StatusForbidden {
				t.Errorf("non-owner status = %d, want 403: %s", rec.Code, rec.Body.String())
			}
			var runs faberv1beta1.AutomationRunList
			if err := cl.List(t.Context(), &runs); err != nil {
				t.Fatal(err)
			}
			if len(runs.Items) != 0 || len(upgrades.triggered) != 0 {
				t.Fatal("non-owner triggered an AutomationRun")
			}
			if rec := call("alice@example.com"); rec.Code != tc.allowedStatus {
				t.Errorf("owner status = %d, want %d: %s", rec.Code, tc.allowedStatus, rec.Body.String())
			}
			if err := cl.List(t.Context(), &runs); err != nil {
				t.Fatal(err)
			}
			if len(runs.Items)+len(upgrades.triggered) != 1 {
				t.Error("owner did not trigger an AutomationRun")
			}
		})
	}
}

func TestOwnerACLAndMultiApprovalQuorum(t *testing.T) {
	sch := newACLTestScheme(t)
	now := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "payments-fix", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "payments-pb"},
			Trust:       faberv1beta1.TrustLevelHITL,
		},
	}
	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "payments-trust", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			Selector: &faberv1beta1.TrustPolicySelector{
				MatchAutomations: []string{"payments-fix"},
			},
			Approvers: &faberv1beta1.TrustPolicyApprovers{
				AllowedActors:           []string{"alice@example.com"},
				AllowedGroups:           []string{"payments-team"},
				RequireDistinctApprover: true,
				MinVotes:                2,
			},
		},
	}
	runCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "payments-run-1",
			Namespace: "faber",
			Annotations: map[string]string{
				faberv1beta1.AnnotationRunID: "run-multi-1",
			},
		},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: "payments-fix"},
			TriggerSource: "gui",
			Actor:         "alice@example.com",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase: faberv1beta1.RunPhaseWaitingApproval,
		},
	}

	k8sClient := ctrlfake.NewClientBuilder().
		WithScheme(sch).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(auto, tp, runCR).
		Build()

	st, err := store.Open(context.Background(), store.Config{Driver: store.DriverSQLite, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	ctx := context.Background()
	if err := st.CreateRun(ctx, &store.Run{
		ID: "run-multi-1", Namespace: "faber", Name: "payments-run-1", PolicyName: "payments-fix",
		Phase: string(faberv1beta1.RunPhaseWaitingApproval), StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := st.SaveCheckpoint(ctx, &store.Checkpoint{
		RunID: "run-multi-1", PolicyNamespace: "faber", PolicyName: "payments-fix",
		Decision: store.ApprovalDecisionPending, RequiredApprovals: 2,
		ExpiresAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}

	metrics := observability.NewMetrics()
	audit, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		t.Fatalf("audit logger: %v", err)
	}

	// 1. Without auth/trusted-proxy, policy with Owners fails closed with 403.
	unauthSrv, err := NewServer(ServerConfig{
		Store:     st,
		K8sReader: k8sClient,
		K8sClient: k8sClient,
		Metrics:   metrics,
		Audit:     audit,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer unauth: %v", err)
	}
	rrUnauth := httptest.NewRecorder()
	unauthSrv.Handler().ServeHTTP(rrUnauth, httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-multi-1/approve", bytes.NewBufferString(`{"actor":"alice@example.com"}`)))
	if rrUnauth.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when ACL active without auth, got %d body=%s", rrUnauth.Code, rrUnauth.Body.String())
	}

	// 2. With trusted proxy headers, enforce ACL, distinct approver, and 2-of-N voting.
	srv, err := NewServer(ServerConfig{
		Store:     st,
		K8sReader: k8sClient,
		K8sClient: k8sClient,
		Metrics:   metrics,
		Audit:     audit,
		Auth: AuthConfig{
			Mode:                     AuthModeNone,
			TrustedProxyUserHeader:   "X-Remote-User",
			TrustedProxyGroupsHeader: "X-Remote-Groups",
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer trusted proxy: %v", err)
	}

	doPost := func(path, user, groups, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		if user != "" {
			req.Header.Set("X-Remote-User", user)
		}
		if groups != "" {
			req.Header.Set("X-Remote-Groups", groups)
		}
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		return rr
	}

	// Non-owner cannot trigger or approve.
	if rr := doPost("/api/v1/policies/faber/payments-fix/run", "mallory@example.com", "other-team", `{}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner trigger, got %d body=%s", rr.Code, rr.Body.String())
	}
	if rr := doPost("/api/v1/runs/run-multi-1/approve", "mallory@example.com", "other-team", `{}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner approve, got %d body=%s", rr.Code, rr.Body.String())
	}

	// Triggering user "alice@example.com" is blocked by RequireDistinctApprover.
	if rr := doPost("/api/v1/runs/run-multi-1/approve", "alice@example.com", "payments-team", `{}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for self-approval, got %d body=%s", rr.Code, rr.Body.String())
	}

	// First authorized distinct voter ("bob" in payments-team) -> 200 PendingQuorum=true.
	rr1 := doPost("/api/v1/runs/run-multi-1/approve", "bob@example.com", "payments-team", `{"comment":"looks safe"}`)
	if rr1.Code != http.StatusOK {
		t.Fatalf("vote 1 failed: %d body=%s", rr1.Code, rr1.Body.String())
	}
	var resp1 ApprovalDecisionResponse
	if err := json.Unmarshal(rr1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	if !resp1.PendingQuorum || resp1.RequiredApprovals != 2 || len(resp1.Approvals) != 1 || resp1.State != "Pending" {
		t.Fatalf("unexpected vote 1 response: %+v", resp1)
	}

	// CR status.approval was synced with 1/2 approvals.
	var syncedCR faberv1beta1.AutomationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "payments-run-1"}, &syncedCR); err != nil {
		t.Fatalf("get synced CR: %v", err)
	}
	if syncedCR.Status.Approval == nil || syncedCR.Status.Approval.RequiredApprovals != 2 || len(syncedCR.Status.Approval.Approvals) != 1 {
		t.Fatalf("expected CR status.approval synced after vote 1, got %+v", syncedCR.Status.Approval)
	}

	// Duplicate vote by bob -> 409 Conflict.
	rrDup := doPost("/api/v1/runs/run-multi-1/approve", "bob@example.com", "payments-team", `{}`)
	if rrDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate vote, got %d body=%s", rrDup.Code, rrDup.Body.String())
	}

	// Second distinct authorized voter ("carol" in payments-team) -> quorum reached!
	rr2 := doPost("/api/v1/runs/run-multi-1/approve", "carol@example.com", "payments-team", `{"comment":"ship it"}`)
	if rr2.Code != http.StatusOK {
		t.Fatalf("vote 2 failed: %d body=%s", rr2.Code, rr2.Body.String())
	}
	var resp2 ApprovalDecisionResponse
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode resp2: %v", err)
	}
	if resp2.PendingQuorum || resp2.Decision != "approved" || resp2.State != "Approved" || len(resp2.Approvals) != 2 {
		t.Fatalf("unexpected vote 2 response: %+v", resp2)
	}

	// CR annotations patched to resume execution.
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "payments-run-1"}, &syncedCR); err != nil {
		t.Fatalf("get synced CR after quorum: %v", err)
	}
	if syncedCR.Annotations[faberv1beta1.AnnotationApprovalDecision] != "approved" ||
		syncedCR.Annotations[faberv1beta1.AnnotationApprovalActor] != "carol@example.com" {
		t.Fatalf("expected CR approval annotations patched, got %+v", syncedCR.Annotations)
	}
}

func TestClustersEndpointAndFleetHubAPI(t *testing.T) {
	sch := newACLTestScheme(t)
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	checkedAt := metav1.NewTime(now)

	tc := &faberv1beta1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-eu", Namespace: "faber"},
		Spec: faberv1beta1.TargetClusterSpec{
			APIServer: &faberv1beta1.TargetClusterAPIServer{
				URL:                  "https://prod-eu.internal:6443",
				BearerTokenSecretRef: &faberv1beta1.SecretKeyRef{Name: "super-secret-name", Key: "token"},
			},
			AllowedNamespaces: []string{"apps"},
			Labels:            map[string]string{"env": "prod"},
		},
		Status: faberv1beta1.TargetClusterStatus{
			Ready:             true,
			KubernetesVersion: "v1.34.12",
			LastCheckedAt:     &checkedAt,
		},
	}

	k8sClient := ctrlfake.NewClientBuilder().WithScheme(sch).WithObjects(tc).Build()
	st, err := store.Open(context.Background(), store.Config{Driver: store.DriverSQLite, SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	// 1. Standalone server returns 501 for /api/v1/fleet/*.
	standaloneSrv, err := NewServer(ServerConfig{
		Store:     st,
		K8sReader: k8sClient,
		FleetRole: fleet.RoleStandalone,
	})
	if err != nil {
		t.Fatalf("NewServer standalone: %v", err)
	}
	rrNotHub := httptest.NewRecorder()
	standaloneSrv.Handler().ServeHTTP(rrNotHub, httptest.NewRequest(http.MethodGet, "/api/v1/fleet/clusters", nil))
	if rrNotHub.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 on standalone fleet endpoint, got %d", rrNotHub.Code)
	}

	// 2. Hub server mounts clusters, fleet ingest/ack, clusters/runs list, remote approve/reject, and OpenAPI.
	hubSvc, err := fleet.NewHubService(fleet.HubConfig{
		Store:         st,
		ClusterTokens: map[string]string{"spoke-eu": "spoke-secret-eu"},
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}

	hubSrv, err := NewServer(ServerConfig{
		Store:      st,
		K8sReader:  k8sClient,
		FleetRole:  fleet.RoleHub,
		FleetHub:   hubSvc,
		UIReadOnly: true,
		Auth: AuthConfig{
			Mode:                     AuthModeNone,
			TrustedProxyUserHeader:   "X-Remote-User",
			TrustedProxyGroupsHeader: "X-Remote-Groups",
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer hub: %v", err)
	}

	// GET /api/v1/clusters never leaks secret references.
	rrClusters := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrClusters, httptest.NewRequest(http.MethodGet, "/api/v1/clusters", nil))
	if rrClusters.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/clusters status=%d body=%s", rrClusters.Code, rrClusters.Body.String())
	}
	if strings.Contains(rrClusters.Body.String(), "super-secret-name") {
		t.Fatalf("clusters endpoint leaked secret name: %s", rrClusters.Body.String())
	}
	var clusters []ClusterView
	if err := json.Unmarshal(rrClusters.Body.Bytes(), &clusters); err != nil || len(clusters) != 1 || clusters[0].Name != "prod-eu" || !clusters[0].ReadOnly {
		t.Fatalf("unexpected clusters response: %+v err=%v", clusters, err)
	}

	// POST /api/v1/fleet/ingest fails closed 401 with bad token (even without trusted proxy header!).
	ingestPayload := fleet.IngestRequest{
		ClusterID:   "spoke-eu",
		DisplayName: "EU Prod",
		Region:      "eu-central-1",
		Version:     "v1.6.0",
		Runs: []store.FleetRunSummary{
			{
				ClusterID:     "spoke-eu",
				RunID:         "remote-run-1",
				Namespace:     "payments",
				PolicyName:    "drift-fix",
				Phase:         "WaitingApproval",
				ApprovalState: "pending",
				StartedAt:     now,
				UpdatedAt:     now,
			},
		},
		SentAt: now,
	}
	ingestBytes, err := json.Marshal(ingestPayload)
	if err != nil {
		t.Fatalf("marshal ingest payload: %v", err)
	}

	reqBad := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/ingest", bytes.NewReader(ingestBytes))
	reqBad.Header.Set("Authorization", "Bearer wrong-token")
	rrBad := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrBad, reqBad)
	if rrBad.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad spoke token, got %d body=%s", rrBad.Code, rrBad.Body.String())
	}

	// Valid spoke Bearer token succeeds with 200.
	reqGood := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/ingest", bytes.NewReader(ingestBytes))
	reqGood.Header.Set("Authorization", "Bearer spoke-secret-eu")
	rrGood := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrGood, reqGood)
	if rrGood.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid spoke ingest, got %d body=%s", rrGood.Code, rrGood.Body.String())
	}

	// GET /api/v1/fleet/clusters returns spoke-eu online.
	rrFC := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrFC, httptest.NewRequest(http.MethodGet, "/api/v1/fleet/clusters", nil))
	if rrFC.Code != http.StatusOK || !strings.Contains(rrFC.Body.String(), `"spoke-eu"`) {
		t.Fatalf("unexpected fleet clusters response: %d %s", rrFC.Code, rrFC.Body.String())
	}

	// GET /api/v1/fleet/runs with policy & namespace filters.
	rrFR := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrFR, httptest.NewRequest(http.MethodGet, "/api/v1/fleet/runs?cluster=spoke-eu&status=WaitingApproval&policy=drift-fix&namespace=payments&limit=10", nil))
	if rrFR.Code != http.StatusOK || !strings.Contains(rrFR.Body.String(), `"remote-run-1"`) {
		t.Fatalf("unexpected fleet runs response: %d %s", rrFR.Code, rrFR.Body.String())
	}

	// POST /api/v1/fleet/clusters/{clusterId}/runs/{runId}/approve blocks uiReadOnly on X-Faber-Origin: ui.
	reqUIBlocked := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/clusters/spoke-eu/runs/remote-run-1/approve", bytes.NewBufferString(`{"reason":"ok"}`))
	reqUIBlocked.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginUI))
	reqUIBlocked.Header.Set("X-Remote-User", "alice@example.com")
	rrUIBlocked := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrUIBlocked, reqUIBlocked)
	if rrUIBlocked.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for uiReadOnly fleet mutation, got %d", rrUIBlocked.Code)
	}

	// CLI/API fleet approve queues command with 202 Accepted and verified actor.
	reqQueue := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/clusters/spoke-eu/runs/remote-run-1/approve", bytes.NewBufferString(`{"actor":"spoof","reason":"approved by sre"}`))
	reqQueue.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginCLI))
	reqQueue.Header.Set("X-Remote-User", "alice@example.com")
	reqQueue.Header.Set("X-Remote-Groups", "sre")
	rrQueue := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrQueue, reqQueue)
	if rrQueue.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for fleet approve, got %d body=%s", rrQueue.Code, rrQueue.Body.String())
	}
	var queuedCmd store.FleetCommand
	if err := json.Unmarshal(rrQueue.Body.Bytes(), &queuedCmd); err != nil {
		t.Fatalf("decode queuedCmd: %v", err)
	}
	if queuedCmd.Actor != "alice@example.com" || queuedCmd.Action != store.FleetCommandActionApprove {
		t.Fatalf("unexpected queued command: %+v", queuedCmd)
	}

	// Spoke ack endpoint authenticates via spoke Bearer token.
	ackBody, err := json.Marshal(fleet.AckRequest{
		ClusterID:     "spoke-eu",
		Action:        store.FleetCommandActionApprove,
		Status:        store.FleetCommandStatusAcked,
		ResultMessage: "approved",
	})
	if err != nil {
		t.Fatalf("marshal ack request: %v", err)
	}
	reqAck := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/commands/"+queuedCmd.ID+"/ack", bytes.NewReader(ackBody))
	reqAck.Header.Set("Authorization", "Bearer spoke-secret-eu")
	rrAck := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrAck, reqAck)
	if rrAck.Code != http.StatusOK {
		t.Fatalf("expected 200 on fleet command ack, got %d body=%s", rrAck.Code, rrAck.Body.String())
	}

	// OpenAPI document includes new paths and schemas.
	rrOAPI := httptest.NewRecorder()
	hubSrv.Handler().ServeHTTP(rrOAPI, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rrOAPI.Code != http.StatusOK {
		t.Fatalf("openapi status=%d", rrOAPI.Code)
	}
	oapi := rrOAPI.Body.String()
	for _, needle := range []string{"/api/v1/clusters", "/api/v1/fleet/ingest", "/api/v1/fleet/clusters", "/api/v1/fleet/runs", "pendingQuorum", "trustedProxy", "fleetRole"} {
		if !strings.Contains(oapi, needle) {
			t.Fatalf("openapi.json missing %q", needle)
		}
	}
}
