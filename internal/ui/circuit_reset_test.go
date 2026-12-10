package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func newCircuitTestK8sClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	sc := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1beta1.Automation{}, &faberv1beta1.AutomationRun{}).
		WithObjects(objs...).
		Build()
}

type denyMutationK8sAuth struct{}

func (denyMutationK8sAuth) ReviewToken(_ context.Context, _ string) (*authenticationv1.TokenReviewStatus, error) {
	return &authenticationv1.TokenReviewStatus{
		Authenticated: true,
		User:          authenticationv1.UserInfo{Username: "alice"},
	}, nil
}

func (denyMutationK8sAuth) CheckAccess(_ context.Context, _ authorizationv1.SubjectAccessReviewSpec) (bool, string, error) {
	return false, "denied by RBAC", nil
}

func TestResetCircuitAPI(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 3, 22, 0, 0, 0, time.UTC)
	trippedAt := now.Add(-10 * time.Minute)

	openAuto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "cert-watch", Generation: 3},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "cert-watch-pb"},
			Trust:       faberv1beta1.TrustLevelObserve,
		},
		Status: faberv1beta1.AutomationStatus{
			Ready:       false,
			LastRunName: "cert-watch-run-1",
			Conditions: []metav1.Condition{
				{
					Type:               circuitConditionTypeReady,
					Status:             metav1.ConditionFalse,
					ObservedGeneration: 3,
					Reason:             circuitReasonOpen,
					Message:            "circuit open",
					LastTransitionTime: metav1.NewTime(trippedAt),
				},
				{
					Type:               circuitConditionTypeOpen,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 3,
					Reason:             circuitReasonOpen,
					Message:            "automation circuit breaker open after 5 consecutive failures",
					LastTransitionTime: metav1.NewTime(trippedAt),
				},
			},
		},
	}
	aliasAuto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "flux-fixer", Generation: 2},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "flux-fixer-pb"},
		},
		Status: faberv1beta1.AutomationStatus{
			Ready: true,
			Conditions: []metav1.Condition{
				{
					Type:               circuitConditionTypeOpen,
					Status:             metav1.ConditionTrue,
					ObservedGeneration: 2,
					Reason:             "PostCheckFailed",
					Message:            "postCheck regression tripped circuit",
					LastTransitionTime: metav1.NewTime(trippedAt),
				},
			},
		},
	}

	k8sCl := newCircuitTestK8sClient(t, openAuto, aliasAuto)
	auditLog, err := observability.NewAuditLogger(observability.AuditLoggerConfig{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	srv, st := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Audit = auditLog
		cfg.Now = func() time.Time { return now }
	})

	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "run-cert-1",
		Namespace:  "faber",
		Name:       "cert-watch-run-1",
		PolicyName: "cert-watch",
		Phase:      string(faberv1beta1.RunPhaseFailed),
		StartedAt:  trippedAt,
		UpdatedAt:  trippedAt,
	}); err != nil {
		t.Fatalf("seed store run: %v", err)
	}

	evCh, unsub := st.Subscribe(context.Background(), store.EventFilter{PolicyName: "cert-watch"})
	defer unsub()

	// 1. Reset open circuit via /api/v1/policies/{name}/circuit/reset.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/policies/cert-watch/circuit/reset?namespace=faber", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/policies/cert-watch/circuit/reset status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp ResetCircuitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Reset || !resp.WasOpen || resp.Automation != "cert-watch" || resp.Namespace != "faber" {
		t.Fatalf("unexpected reset response: %+v", resp)
	}

	var updated faberv1beta1.Automation
	if err := k8sCl.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "cert-watch"}, &updated); err != nil {
		t.Fatalf("get updated Automation: %v", err)
	}
	cond := meta.FindStatusCondition(updated.Status.Conditions, circuitConditionTypeOpen)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != circuitReasonManualReset {
		t.Fatalf("expected CircuitOpen=False/ManualReset, got %+v", cond)
	}
	if !cond.LastTransitionTime.Time.Equal(now) {
		t.Fatalf("LastTransitionTime = %v, want %v", cond.LastTransitionTime.Time, now)
	}
	readyCond := meta.FindStatusCondition(updated.Status.Conditions, circuitConditionTypeReady)
	if !updated.Status.Ready || readyCond == nil || readyCond.Status != metav1.ConditionTrue {
		t.Fatalf("expected Ready=True after resetting CircuitOpen Ready failure, got ready=%v cond=%+v", updated.Status.Ready, readyCond)
	}

	select {
	case ev := <-evCh:
		if ev.Type != "automation.updated" || ev.PolicyName != "cert-watch" {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for automation.updated SSE event")
	}

	auditEvents, err := auditLog.Query(observability.AuditQuery{Policy: "cert-watch"})
	if err != nil {
		t.Fatalf("query audit log: %v", err)
	}
	if len(auditEvents) != 1 || auditEvents[0].EventType != observability.AuditEventCircuitBreakerTripped || auditEvents[0].Outcome != "reset" {
		t.Fatalf("unexpected audit events: %+v", auditEvents)
	}

	// 2. Idempotent reset when already closed returns 200 with wasOpen=false.
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/policies/cert-watch/circuit/reset?namespace=faber", nil)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("idempotent reset status = %d, body = %s", rec2.Code, rec2.Body.String())
	}
	var resp2 ResetCircuitResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode idempotent response: %v", err)
	}
	if !resp2.Reset || resp2.WasOpen || resp2.Automation != "cert-watch" || resp2.Namespace != "faber" {
		t.Fatalf("unexpected idempotent response: %+v", resp2)
	}

	// 3. Reset via /api/v1/automations/{name}/circuit/reset alias with JSON body namespace.
	req3 := httptest.NewRequest(http.MethodPost, "/api/v1/automations/flux-fixer/circuit/reset", strings.NewReader(`{"namespace":"ops"}`))
	rec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/automations/flux-fixer/circuit/reset status = %d, body = %s", rec3.Code, rec3.Body.String())
	}
	var resp3 ResetCircuitResponse
	if err := json.Unmarshal(rec3.Body.Bytes(), &resp3); err != nil {
		t.Fatalf("decode alias response: %v", err)
	}
	if !resp3.Reset || !resp3.WasOpen || resp3.Automation != "flux-fixer" || resp3.Namespace != "ops" {
		t.Fatalf("unexpected alias response: %+v", resp3)
	}

	// 4. 404 when Automation does not exist.
	req404 := httptest.NewRequest(http.MethodPost, "/api/v1/policies/missing-auto/circuit/reset?namespace=faber", nil)
	rec404 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("missing automation status = %d, want 404, body = %s", rec404.Code, rec404.Body.String())
	}
}

func TestResetCircuitAPIReadOnlyAndUnauthorized(t *testing.T) {
	t.Parallel()

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "cert-watch"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "pb"}},
	}
	k8sCl := newCircuitTestK8sClient(t, auto)

	// 1. Read-only UI mode blocks Proba mutation with 403.
	roSrv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.UIReadOnly = true
	})
	roReq := httptest.NewRequest(http.MethodPost, "/api/v1/automations/cert-watch/circuit/reset?namespace=faber", nil)
	roReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginUI))
	roRec := httptest.NewRecorder()
	roSrv.Handler().ServeHTTP(roRec, roReq)
	if roRec.Code != http.StatusForbidden {
		t.Fatalf("UIReadOnly circuit reset status = %d, want 403, body = %s", roRec.Code, roRec.Body.String())
	}

	// 2. K8s RBAC denial returns 403.
	rbacSrv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Auth = AuthConfig{
			Mode:             AuthModeK8s,
			K8sAuthenticator: denyMutationK8sAuth{},
		}
	})
	rbacReq := httptest.NewRequest(http.MethodPost, "/api/v1/policies/cert-watch/circuit/reset?namespace=faber", nil)
	rbacReq.Header.Set("Authorization", "Bearer test-token")
	rbacRec := httptest.NewRecorder()
	rbacSrv.Handler().ServeHTTP(rbacRec, rbacReq)
	if rbacRec.Code != http.StatusForbidden {
		t.Fatalf("RBAC denied circuit reset status = %d, want 403, body = %s", rbacRec.Code, rbacRec.Body.String())
	}
}

func TestCircuitResetClearedOnManualReset(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	priorResetAt := now.Add(-15 * time.Minute)
	trippedAt := now.Add(-5 * time.Minute)

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "cap-watch", Generation: 3},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "pb"}},
		Status: faberv1beta1.AutomationStatus{
			Conditions: []metav1.Condition{
				{
					Type:               circuitConditionTypeOpen,
					Status:             metav1.ConditionTrue,
					Reason:             "GlobalCostCapExceeded",
					Message:            "global 24h LLM spend cap exceeded",
					LastTransitionTime: metav1.NewTime(trippedAt),
				},
				{
					Type:               circuitConditionTypeReset,
					Status:             metav1.ConditionTrue,
					Reason:             circuitReasonManualReset,
					Message:            "automation circuit breaker reset by admin",
					LastTransitionTime: metav1.NewTime(priorResetAt),
				},
			},
		},
	}

	k8sCl := newCircuitTestK8sClient(t, auto)
	srv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Now = func() time.Time { return now }
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/automations/cap-watch/circuit/reset?namespace=faber", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/automations/cap-watch/circuit/reset status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var updated faberv1beta1.Automation
	if err := k8sCl.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "cap-watch"}, &updated); err != nil {
		t.Fatalf("get updated Automation: %v", err)
	}
	openCond := meta.FindStatusCondition(updated.Status.Conditions, circuitConditionTypeOpen)
	if openCond == nil || openCond.Status != metav1.ConditionFalse || openCond.Reason != circuitReasonManualReset {
		t.Fatalf("expected CircuitOpen=False/ManualReset, got %+v", openCond)
	}
	if !openCond.LastTransitionTime.Time.Equal(now) {
		t.Fatalf("CircuitOpen LastTransitionTime = %v, want %v", openCond.LastTransitionTime.Time, now)
	}
	if resetCond := meta.FindStatusCondition(updated.Status.Conditions, circuitConditionTypeReset); resetCond != nil {
		t.Fatalf("expected %s condition to be cleared on manual reset, got %+v", circuitConditionTypeReset, resetCond)
	}
}
