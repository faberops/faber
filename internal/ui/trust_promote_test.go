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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
)

func newTrustPromoteTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	sc := runtime.NewScheme()
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return fake.NewClientBuilder().
		WithScheme(sc).
		WithStatusSubresource(&faberv1beta1.Automation{}, &faberv1beta1.Playbook{}, &faberv1beta1.TrustPolicy{}).
		WithObjects(objs...).
		Build()
}

func TestPromoteTrustAPI(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)

	verifiedPB := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "upgrader"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "upgrade deps",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-upgrade-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAITL},
				{Name: "notify-owners", Kind: faberv1beta1.ActionKindNotify, Ceiling: faberv1beta1.TrustLevelAuto},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}
	unverifiedPB := verifiedPB.DeepCopy()
	unverifiedPB.Name = "unverified-upgrader"
	unverifiedPB.Status.VerificationState = faberv1beta1.PlaybookVerificationUnverified

	tp := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "default-trust"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAITL,
			ActionCeilings: []faberv1beta1.ActionCeilingRule{
				{ActionKind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAITL},
			},
		},
	}

	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "upgrader"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "upgrader"},
			Trust:       faberv1beta1.TrustLevelAITL,
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "open-upgrade-pr", Earned: faberv1beta1.TrustLevelHITL, Effective: faberv1beta1.TrustLevelHITL, PromotionEligible: true},
			},
		},
	}
	unverifiedAuto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "faber", Name: "unverified-auto"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "unverified-upgrader"},
			Trust:       faberv1beta1.TrustLevelAITL,
		},
	}

	k8sCl := newTrustPromoteTestClient(t, verifiedPB, unverifiedPB, tp, auto, unverifiedAuto)
	auditLog, err := observability.NewAuditLogger(observability.AuditLoggerConfig{RingSize: 32})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}
	srv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.Audit = auditLog
		cfg.Now = func() time.Time { return now }
	})

	// 1. Promote verified automation to AITL.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/automations/upgrader/trust/promote?namespace=faber", strings.NewReader(`{"action":"open-upgrade-pr","level":"AITL","reason":"customer-zero rollout"}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST trust promote status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp PromoteTrustResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Promoted || len(resp.Actions) != 1 || resp.Actions[0].Earned != faberv1beta1.TrustLevelAITL || resp.Actions[0].PreviousEarned != faberv1beta1.TrustLevelHITL {
		t.Fatalf("unexpected promote response: %+v", resp)
	}

	var updated faberv1beta1.Automation
	if err := k8sCl.Get(context.Background(), types.NamespacedName{Namespace: "faber", Name: "upgrader"}, &updated); err != nil {
		t.Fatalf("Get Automation: %v", err)
	}
	if len(updated.Status.Trust) == 0 || updated.Status.Trust[0].Earned != faberv1beta1.TrustLevelAITL || updated.Status.Trust[0].Effective != faberv1beta1.TrustLevelAITL || updated.Status.Trust[0].PromotionEligible {
		t.Fatalf("unexpected Automation.Status.Trust: %+v", updated.Status.Trust)
	}
	events, err := auditLog.Query(observability.AuditQuery{EventType: observability.AuditEventTrustPromoted})
	if err != nil || len(events) != 1 || events[0].Policy != "upgrader" {
		t.Fatalf("expected 1 trust.promoted audit event, got err=%v events=%+v", err, events)
	}

	// 2. Unverified Playbook refuses promotion above HITL with 409 Conflict.
	unvReq := httptest.NewRequest(http.MethodPost, "/api/v1/automations/unverified-auto/trust/promote?namespace=faber", strings.NewReader(`{"action":"open-upgrade-pr","level":"AITL"}`))
	unvRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unvRec, unvReq)
	if unvRec.Code != http.StatusConflict || !strings.Contains(unvRec.Body.String(), "unverified playbook") {
		t.Fatalf("expected 409 unverified playbook, got %d body=%s", unvRec.Code, unvRec.Body.String())
	}

	// 3. UIReadOnly blocks Proba trust promotion with 403.
	roSrv, _ := newTestServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.K8sClient = k8sCl
		cfg.UIReadOnly = true
	})
	roReq := httptest.NewRequest(http.MethodPost, "/api/v1/automations/upgrader/trust/promote?namespace=faber", strings.NewReader(`{"level":"AITL"}`))
	roReq.Header.Set(HeaderFaberOrigin, string(faberv1beta1.TriggerOriginUI))
	roRec := httptest.NewRecorder()
	roSrv.Handler().ServeHTTP(roRec, roReq)
	if roRec.Code != http.StatusForbidden {
		t.Fatalf("UIReadOnly promote status = %d, want 403, body = %s", roRec.Code, roRec.Body.String())
	}
}
