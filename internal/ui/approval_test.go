package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/store"
)

func TestApproveAndRejectRunEndpoints(t *testing.T) {
	now := time.Date(2026, 11, 28, 21, 30, 0, 0, time.UTC)
	cr1 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-wait-1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "flux-fixer"}, TriggerSource: "gui"},
	}
	cr2 := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-wait-2", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "flux-fixer"}, TriggerSource: "gui"},
	}
	k8sCl := newFakeK8sClient(t, cr1, cr2)

	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Now = func() time.Time { return now }
	})

	for _, r := range []*store.Run{
		{ID: "run-wait-1", Namespace: "faber", Name: "run-wait-1", PolicyName: "flux-fixer", RepoName: "home-ops", Phase: "WaitingApproval", Tier: 1, StartedAt: now},
		{ID: "run-wait-2", Namespace: "faber", Name: "run-wait-2", PolicyName: "flux-fixer", RepoName: "home-ops", Phase: "WaitingApproval", Tier: 1, StartedAt: now},
		{ID: "run-no-cp", Namespace: "faber", Name: "run-no-cp", PolicyName: "flux-fixer", RepoName: "home-ops", Phase: "Succeeded", Tier: 0, StartedAt: now},
	} {
		if err := st.CreateRun(context.Background(), r); err != nil {
			t.Fatalf("CreateRun %s: %v", r.ID, err)
		}
	}
	for _, id := range []string{"run-wait-1", "run-wait-2"} {
		if err := st.SaveCheckpoint(context.Background(), &store.Checkpoint{
			RunID:           id,
			PolicyNamespace: "faber",
			PolicyName:      "flux-fixer",
			RepoName:        "home-ops",
			CheckpointBlob:  []byte(`{"tier":1}`),
			Decision:        store.ApprovalDecisionPending,
			ExpiresAt:       now.Add(24 * time.Hour),
			CreatedAt:       now,
		}); err != nil {
			t.Fatalf("SaveCheckpoint %s: %v", id, err)
		}
	}

	// 1. GET /api/v1/runs/{id} returns approval block for WaitingApproval run and omits it when absent.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/runs/run-wait-1", nil)
	getRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET run-wait-1 status = %d", getRec.Code)
	}
	var detailWithApproval struct {
		Run      store.Run        `json:"run"`
		Approval *RunApprovalView `json:"approval"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &detailWithApproval); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detailWithApproval.Approval == nil || detailWithApproval.Approval.State != "Pending" || !detailWithApproval.Approval.Required {
		t.Fatalf("unexpected approval view: %+v", detailWithApproval.Approval)
	}

	getNoCP := httptest.NewRequest(http.MethodGet, "/api/v1/runs/run-no-cp", nil)
	getNoCPRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(getNoCPRec, getNoCP)
	if strings.Contains(getNoCPRec.Body.String(), `"approval"`) {
		t.Fatalf("expected no approval field when checkpoint is absent: %s", getNoCPRec.Body.String())
	}

	// 2. POST /api/v1/runs/run-wait-1/approve -> 200 OK + CR annotations patched.
	appReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-wait-1/approve", strings.NewReader(`{"actor":"jan","comment":"ship it"}`))
	appRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(appRec, appReq)
	if appRec.Code != http.StatusOK {
		t.Fatalf("POST approve status = %d, body = %s", appRec.Code, appRec.Body.String())
	}
	var appResp ApprovalDecisionResponse
	if err := json.Unmarshal(appRec.Body.Bytes(), &appResp); err != nil {
		t.Fatalf("decode approve resp: %v", err)
	}
	if appResp.RunID != "run-wait-1" || appResp.Decision != "approved" || appResp.DecidedBy != "jan" || appResp.Comment != "ship it" || appResp.DecidedAt == nil {
		t.Fatalf("unexpected approve response: %+v", appResp)
	}

	var patched faberv1alpha1.RemediationRun
	if err := k8sCl.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "run-wait-1"}, &patched); err != nil {
		t.Fatalf("Get patched CR: %v", err)
	}
	if patched.Annotations[faberv1alpha1.AnnotationApprovalDecision] != "approved" ||
		patched.Annotations[faberv1alpha1.AnnotationApprovalActor] != "jan" ||
		patched.Annotations[faberv1alpha1.AnnotationApprovalComment] != "ship it" {
		t.Fatalf("unexpected patched annotations: %v", patched.Annotations)
	}

	// 3. Second approve/reject on already decided run -> 409 Conflict.
	dupReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-wait-1/approve", strings.NewReader(`{"actor":"jan"}`))
	dupRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate approve status = %d, want 409 (body=%s)", dupRec.Code, dupRec.Body.String())
	}

	// 4. Reject run-wait-2 -> 200 OK.
	rejReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-wait-2/reject", strings.NewReader(`{"actor":"jan","comment":"too risky"}`))
	rejRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rejRec, rejReq)
	if rejRec.Code != http.StatusOK {
		t.Fatalf("POST reject status = %d, body = %s", rejRec.Code, rejRec.Body.String())
	}
	var rejResp ApprovalDecisionResponse
	if err := json.Unmarshal(rejRec.Body.Bytes(), &rejResp); err != nil {
		t.Fatalf("decode reject resp: %v", err)
	}
	if rejResp.Decision != "rejected" || rejResp.State != "Rejected" || rejResp.Comment != "too risky" {
		t.Fatalf("unexpected reject response: %+v", rejResp)
	}

	// 5. Non-pending run without checkpoint -> 409 Conflict.
	noCPReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/run-no-cp/approve", nil)
	noCPRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(noCPRec, noCPReq)
	if noCPRec.Code != http.StatusConflict {
		t.Fatalf("approve run without checkpoint status = %d, want 409", noCPRec.Code)
	}

	// 6. Missing run -> 404 Not Found.
	missReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/does-not-exist/approve", nil)
	missRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(missRec, missReq)
	if missRec.Code != http.StatusNotFound {
		t.Fatalf("approve missing run status = %d, want 404", missRec.Code)
	}

	// 7. Pure-store server (K8sClient == nil) still approves cleanly.
	pureSrv, pureStore := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = nil
		cfg.Now = func() time.Time { return now }
	})
	if err := pureStore.CreateRun(context.Background(), &store.Run{
		ID: "pure-run", Namespace: "faber", Name: "pure-run", PolicyName: "flux-fixer", RepoName: "home-ops", Phase: "WaitingApproval", StartedAt: now,
	}); err != nil {
		t.Fatalf("CreateRun pure: %v", err)
	}
	if err := pureStore.SaveCheckpoint(context.Background(), &store.Checkpoint{
		RunID: "pure-run", PolicyNamespace: "faber", PolicyName: "flux-fixer", RepoName: "home-ops", CheckpointBlob: []byte(`{}`), ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveCheckpoint pure: %v", err)
	}
	pureReq := httptest.NewRequest(http.MethodPost, "/api/v1/runs/pure-run/approve", nil)
	pureRec := httptest.NewRecorder()
	pureSrv.Handler().ServeHTTP(pureRec, pureReq)
	if pureRec.Code != http.StatusOK {
		t.Fatalf("pure-store approve status = %d, want 200 (body=%s)", pureRec.Code, pureRec.Body.String())
	}
}

func TestSyncInvokeReturns202OnWaitingApprovalAndOpenAPIDocumentsApprovals(t *testing.T) {
	now := time.Date(2026, 11, 28, 21, 45, 0, 0, time.UTC)
	k8sCl := newFakeK8sClient(t, samplePolicyWithSchemas("faber", "ops-hygiene"))
	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Now = func() time.Time { return now }
	})

	evCh, unsub := st.Subscribe(context.Background(), store.EventFilter{PolicyName: "ops-hygiene"})
	defer unsub()

	go func() {
		ev := <-evCh
		if ev.Type != "run.created" {
			return
		}
		time.Sleep(25 * time.Millisecond)
		run, err := st.GetRun(context.Background(), ev.RunID)
		if err != nil {
			return
		}
		run.Phase = string(faberv1alpha1.RunPhaseWaitingApproval)
		run.Steps = 2
		run.OutputJSON = `{"action":"open_pr","summary":"Propose silence removal"}`
		if err := st.UpdateRun(context.Background(), run); err != nil {
			t.Errorf("UpdateRun: %v", err)
			return
		}
		if err := st.SaveCheckpoint(context.Background(), &store.Checkpoint{
			RunID:           run.ID,
			PolicyNamespace: run.Namespace,
			PolicyName:      run.PolicyName,
			RepoName:        run.RepoName,
			CheckpointBlob:  []byte(`{"tier":1}`),
			Decision:        store.ApprovalDecisionPending,
			ExpiresAt:       now.Add(24 * time.Hour),
			CreatedAt:       now,
		}); err != nil {
			t.Errorf("SaveCheckpoint: %v", err)
			return
		}
		if _, err := st.Publish(context.Background(), store.RunEvent{
			RunID:       run.ID,
			PolicyName:  run.PolicyName,
			Type:        store.EventRunWaitingApproval,
			PayloadJSON: `{"phase":"WaitingApproval"}`,
		}); err != nil {
			t.Errorf("Publish: %v", err)
		}
	}()

	req := httptest.NewRequest(http.MethodPost, "/v1/invoke/ops-hygiene", strings.NewReader(`{"input":{"target":"silences.yaml"},"dryRun":false,"timeoutSeconds":5}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/invoke/ops-hygiene WaitingApproval status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}

	var invResp InvokeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &invResp); err != nil {
		t.Fatalf("decode 202 invoke response: %v", err)
	}
	if invResp.Phase != "WaitingApproval" || invResp.Approval == nil || invResp.Approval.State != "Pending" {
		t.Fatalf("unexpected WaitingApproval invoke response: %+v", invResp)
	}
	wantApprove := "/api/v1/runs/" + invResp.RunID + "/approve"
	wantReject := "/api/v1/runs/" + invResp.RunID + "/reject"
	if invResp.Approval.ApproveURL != wantApprove || invResp.Approval.RejectURL != wantReject {
		t.Fatalf("unexpected approval URLs: approve=%q reject=%q", invResp.Approval.ApproveURL, invResp.Approval.RejectURL)
	}

	// OpenAPI 3.1 validation for approve/reject paths and 202 WaitingApproval response.
	oaReq := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	oaRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(oaRec, oaReq)
	if oaRec.Code != http.StatusOK {
		t.Fatalf("GET /openapi.json status = %d, want 200", oaRec.Code)
	}
	raw := oaRec.Body.String()
	if strings.Contains(raw, "faber.home-operations.com") {
		t.Fatal("openapi.json must never contain faber.home-operations.com")
	}
	for _, want := range []string{
		`"/api/v1/runs/{id}/approve"`,
		`"/api/v1/runs/{id}/reject"`,
		`"ApprovalDecisionResponse"`,
		`"InvokeApprovalResponse"`,
		`"202"`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("openapi.json missing %s", want)
		}
	}
}
