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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func newV140UIScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	sc := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("add faber scheme: %v", err)
	}
	return sc
}

func newV140UIStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), store.SQLiteOptions{Path: t.TempDir() + "/ui-v140.db"})
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite store: %v", err)
		}
	})
	return st
}

func TestV140DedicatedWebhookListenerIsolation(t *testing.T) {
	st := newV140UIStore(t)

	wh := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		if _, err := w.Write([]byte(`{"ingested":true,"path":"` + r.URL.Path + `"}`)); err != nil {
			t.Errorf("write webhook response: %v", err)
		}
	})

	webhookSrv, err := NewWebhookServer(WebhookServerConfig{
		BindAddress:    ":8082",
		WebhookHandler: wh,
	})
	if err != nil {
		t.Fatalf("new dedicated webhook server: %v", err)
	}

	// Dedicated webhook server serves ONLY POST /webhooks/* and GET /healthz.
	rec := httptest.NewRecorder()
	webhookSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/alertmanager", strings.NewReader(`{}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for POST /webhooks/alertmanager on dedicated listener, got %d body=%s", rec.Code, rec.Body.String())
	}

	recHealth := httptest.NewRecorder()
	webhookSrv.Handler().ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recHealth.Code != http.StatusOK {
		t.Fatalf("expected 200 for GET /healthz on dedicated listener, got %d", recHealth.Code)
	}

	for _, blockedPath := range []string{"/api/v1/health", "/api/v1/overview", "/openapi.json", "/mcp", "/"} {
		r := httptest.NewRecorder()
		webhookSrv.Handler().ServeHTTP(r, httptest.NewRequest(http.MethodGet, blockedPath, nil))
		if r.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s on dedicated webhook server, got %d", blockedPath, r.Code)
		}
	}

	// Admin server with WebhookDedicated=true must NOT mount /webhooks/* and reports webhookDedicated=true.
	adminSrv, err := NewServer(ServerConfig{
		Store:            st,
		WebhookHandler:   wh,
		WebhookDedicated: true,
	})
	if err != nil {
		t.Fatalf("new admin server: %v", err)
	}

	recAdminWH := httptest.NewRecorder()
	adminSrv.Handler().ServeHTTP(recAdminWH, httptest.NewRequest(http.MethodPost, "/webhooks/alertmanager", strings.NewReader(`{}`)))
	if recAdminWH.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for /webhooks/* on admin server when dedicated webhook listener is enabled, got %d", recAdminWH.Code)
	}

	recWho := httptest.NewRecorder()
	adminSrv.Handler().ServeHTTP(recWho, httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil))
	var who WhoAmIResponse
	if err := json.Unmarshal(recWho.Body.Bytes(), &who); err != nil {
		t.Fatalf("decode whoami: %v", err)
	}
	if !who.WebhookDedicated || !who.UIEnabled || who.UIReadOnly {
		t.Fatalf("unexpected whoami flags: %+v", who)
	}
}

func TestV140UIEnabledFalseRefusesProbaOriginOnly(t *testing.T) {
	st := newV140UIStore(t)
	srv, err := NewServer(ServerConfig{
		Store:      st,
		UIDisabled: true,
	})
	if err != nil {
		t.Fatalf("new server with UIDisabled: %v", err)
	}

	reqProba := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil)
	reqProba.Header.Set(HeaderFaberOrigin, "ui")
	recProba := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recProba, reqProba)
	if recProba.Code != http.StatusForbidden || !strings.Contains(recProba.Body.String(), "--ui-enabled=false") {
		t.Fatalf("expected 403 for Proba-origin read when ui-enabled=false, got %d body=%s", recProba.Code, recProba.Body.String())
	}

	recCLI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recCLI, httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil))
	if recCLI.Code != http.StatusOK {
		t.Fatalf("expected 200 for non-Proba read when ui-enabled=false, got %d", recCLI.Code)
	}

	recHealth := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if recHealth.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/v1/health when ui-enabled=false, got %d", recHealth.Code)
	}

	recWho := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recWho, httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil))
	var who WhoAmIResponse
	if err := json.Unmarshal(recWho.Body.Bytes(), &who); err != nil {
		t.Fatalf("decode whoami: %v", err)
	}
	if who.UIEnabled {
		t.Fatalf("expected uiEnabled=false, got true")
	}
}

func TestV140UIReadOnlyRejectsUIMutationsAllowsCLIAndPropagatesOrigin(t *testing.T) {
	sc := newV140UIScheme(t)
	st := newV140UIStore(t)
	auditLog, err := observability.NewAuditLogger(observability.AuditLoggerConfig{})
	if err != nil {
		t.Fatalf("new audit logger: %v", err)
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-watch", Namespace: "ops"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "cert-watch-pb"},
			Trust:       faberv1beta1.TrustLevelObserve,
			Overrides: &faberv1beta1.AutomationOverrides{
				Model: "test-model",
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(sc).WithObjects(auto).Build()

	srv, err := NewServer(ServerConfig{
		Store:      st,
		K8sReader:  k8sClient,
		K8sClient:  k8sClient,
		Audit:      auditLog,
		UIReadOnly: true,
	})
	if err != nil {
		t.Fatalf("new read-only server: %v", err)
	}

	// GET /api/v1/whoami reports uiReadOnly=true.
	recWho := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recWho, httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil))
	var who WhoAmIResponse
	if err := json.Unmarshal(recWho.Body.Bytes(), &who); err != nil {
		t.Fatalf("decode whoami: %v", err)
	}
	if !who.UIReadOnly || !who.UIEnabled {
		t.Fatalf("expected uiReadOnly=true uiEnabled=true, got %+v", who)
	}

	// Mutating POST with X-Faber-Origin: ui -> 403 Forbidden.
	reqUI := httptest.NewRequest(http.MethodPost, "/api/v1/policies/cert-watch/runs", bytes.NewBufferString(`{"namespace":"ops"}`))
	reqUI.Header.Set(HeaderFaberOrigin, "ui")
	recUI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recUI, reqUI)
	if recUI.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for UI mutation in read-only mode, got %d body=%s", recUI.Code, recUI.Body.String())
	}
	if !strings.Contains(recUI.Body.String(), "read-only mode") {
		t.Fatalf("expected clear read-only mode error message, got %s", recUI.Body.String())
	}

	// Mutating POST /api/v1/system/pause with X-Faber-Origin: ui -> 403 Forbidden.
	reqPauseUI := httptest.NewRequest(http.MethodPost, "/api/v1/system/pause", bytes.NewBufferString(`{"paused":true,"reason":"ui click"}`))
	reqPauseUI.Header.Set(HeaderFaberOrigin, "ui")
	recPauseUI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPauseUI, reqPauseUI)
	if recPauseUI.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for UI pause in read-only mode, got %d", recPauseUI.Code)
	}

	// Mutating POST with X-Faber-Origin: cli -> 201 Created and populates TriggerOrigin=cli and Actor!
	reqCLI := httptest.NewRequest(http.MethodPost, "/api/v1/policies/cert-watch/runs", bytes.NewBufferString(`{"namespace":"ops"}`))
	reqCLI.Header.Set(HeaderFaberOrigin, "cli")
	recCLI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recCLI, reqCLI)
	if recCLI.Code != http.StatusCreated {
		t.Fatalf("expected 201 for CLI mutation in read-only UI mode, got %d body=%s", recCLI.Code, recCLI.Body.String())
	}
	var runList faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runList); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runList.Items) != 1 {
		t.Fatalf("expected 1 created AutomationRun, got %d", len(runList.Items))
	}
	if runList.Items[0].Spec.TriggerOrigin != faberv1beta1.TriggerOriginCLI {
		t.Fatalf("expected TriggerOrigin=cli, got %q", runList.Items[0].Spec.TriggerOrigin)
	}
	if runList.Items[0].Spec.Actor == "" {
		t.Fatalf("expected non-empty Actor on created AutomationRun")
	}

	// Mutating POST /api/v1/system/pause with X-Faber-Origin: cli succeeds and records audit event.
	reqPauseCLI := httptest.NewRequest(http.MethodPost, "/api/v1/system/pause", bytes.NewBufferString(`{"paused":true,"reason":"maintenance window"}`))
	reqPauseCLI.Header.Set(HeaderFaberOrigin, "cli")
	recPauseCLI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recPauseCLI, reqPauseCLI)
	if recPauseCLI.Code != http.StatusOK {
		t.Fatalf("expected 200 for CLI pause, got %d body=%s", recPauseCLI.Code, recPauseCLI.Body.String())
	}
	var pauseState store.SystemPauseState
	if err := json.Unmarshal(recPauseCLI.Body.Bytes(), &pauseState); err != nil {
		t.Fatalf("decode pause state: %v", err)
	}
	if !pauseState.Paused || pauseState.Reason != "maintenance window" {
		t.Fatalf("unexpected pause state: %+v", pauseState)
	}

	// GET /api/v1/system/pause returns persisted pause state.
	recGetPause := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recGetPause, httptest.NewRequest(http.MethodGet, "/api/v1/system/pause", nil))
	if recGetPause.Code != http.StatusOK {
		t.Fatalf("expected 200 for GET /api/v1/system/pause, got %d", recGetPause.Code)
	}

	// Resume emits system.resumed audit event.
	reqResumeCLI := httptest.NewRequest(http.MethodPost, "/api/v1/system/pause", bytes.NewBufferString(`{"paused":false,"reason":"recovered"}`))
	reqResumeCLI.Header.Set(HeaderFaberOrigin, "cli")
	recResumeCLI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recResumeCLI, reqResumeCLI)
	if recResumeCLI.Code != http.StatusOK {
		t.Fatalf("expected 200 for CLI resume, got %d", recResumeCLI.Code)
	}

	events, err := auditLog.Query(observability.AuditQuery{})
	if err != nil {
		t.Fatalf("query audit log: %v", err)
	}
	var sawPaused, sawResumed bool
	for _, ev := range events {
		if ev.EventType == observability.AuditEventSystemPaused && ev.Details["origin"] == "cli" {
			sawPaused = true
		}
		if ev.EventType == observability.AuditEventSystemResumed && ev.Details["origin"] == "cli" {
			sawResumed = true
		}
	}
	if !sawPaused || !sawResumed {
		t.Fatalf("expected system.paused and system.resumed audit events with origin=cli, got %+v", events)
	}
}

func TestV140TrustPoliciesScorecardAndOpenAPI(t *testing.T) {
	sc := newV140UIScheme(t)
	st := newV140UIStore(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	tpWatched := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-default", Namespace: "team-a"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAITL,
		},
		Status: faberv1beta1.TrustPolicyStatus{
			MatchedAutomations: 2,
		},
	}
	tpOther := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "other-ns-tp", Namespace: "team-b"},
		Spec:       faberv1beta1.TrustPolicySpec{DefaultCeiling: faberv1beta1.TrustLevelObserve},
		Status:     faberv1beta1.TrustPolicyStatus{MatchedAutomations: 1},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(sc).WithObjects(tpWatched, tpOther).Build()

	// Seed one shadow run in team-a and one in team-b.
	for _, r := range []*store.Run{
		{
			ID:         "run-a-1",
			Namespace:  "team-a",
			Name:       "rr-a-1",
			PolicyName: "pol-a",
			Phase:      string(faberv1beta1.RunPhaseSucceeded),
			DryRun:     true,
			OutputJSON: `{"shadowPlan":{"wouldExecute":["webhook","open_pr"],"summary":"plan"}}`,
			CostUSD:    0.12,
			StartedAt:  now.Add(-2 * time.Hour),
		},
		{
			ID:         "run-b-1",
			Namespace:  "team-b",
			Name:       "rr-b-1",
			PolicyName: "pol-b",
			Phase:      string(faberv1beta1.RunPhaseSucceeded),
			DryRun:     true,
			OutputJSON: `{"shadowPlan":{"wouldExecute":["k8s_action"]}}`,
			CostUSD:    0.50,
			StartedAt:  now.Add(-2 * time.Hour),
		},
	} {
		if err := st.CreateRun(context.Background(), r); err != nil {
			t.Fatalf("create store run: %v", err)
		}
	}

	srv, err := NewServer(ServerConfig{
		Store:           st,
		K8sReader:       k8sClient,
		WatchNamespaces: []string{"team-a"},
		Now:             func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	// GET /api/v1/trustpolicies must only return team-a when WatchNamespaces=[team-a].
	recTP := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recTP, httptest.NewRequest(http.MethodGet, "/api/v1/trustpolicies", nil))
	if recTP.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/v1/trustpolicies, got %d body=%s", recTP.Code, recTP.Body.String())
	}
	var tpResp struct {
		Items []TrustPolicyView `json:"items"`
		Count int               `json:"count"`
	}
	if err := json.Unmarshal(recTP.Body.Bytes(), &tpResp); err != nil {
		t.Fatalf("decode trustpolicies: %v", err)
	}
	if tpResp.Count != 1 || tpResp.Items[0].Name != "prod-default" ||
		tpResp.Items[0].Spec.DefaultCeiling != faberv1beta1.TrustLevelAITL || tpResp.Items[0].Status.MatchedAutomations != 2 {
		t.Fatalf("unexpected trustpolicies payload: %+v", tpResp)
	}

	// GET /api/v1/scorecard?days=7 must only aggregate team-a runs.
	recCard := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recCard, httptest.NewRequest(http.MethodGet, "/api/v1/scorecard?days=7", nil))
	if recCard.Code != http.StatusOK {
		t.Fatalf("expected 200 for /api/v1/scorecard, got %d body=%s", recCard.Code, recCard.Body.String())
	}
	var card store.ShadowScorecard
	if err := json.Unmarshal(recCard.Body.Bytes(), &card); err != nil {
		t.Fatalf("decode scorecard: %v", err)
	}
	if card.WindowDays != 7 || card.ShadowRuns != 1 || card.ProposedActions != 2 || len(card.ByPolicy) != 1 || card.ByPolicy[0].Namespace != "team-a" {
		t.Fatalf("unexpected scoped scorecard: %+v", card)
	}

	// GET /api/v1/scorecard?days=0 returns 400.
	recBadDays := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBadDays, httptest.NewRequest(http.MethodGet, "/api/v1/scorecard?days=0", nil))
	if recBadDays.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for days=0, got %d", recBadDays.Code)
	}

	// GET /openapi.json includes the v1beta1 endpoints.
	recOAPI := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recOAPI, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	body := recOAPI.Body.String()
	for _, want := range []string{"/api/v1/trustpolicies", "/api/v1/connectors", "/api/v1/playbooks", "/api/v1/scorecard", "/api/v1/system/pause", "uiReadOnly", "webhookDedicated"} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected OpenAPI spec to contain %q", want)
		}
	}
}
