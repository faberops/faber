package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

func TestV140GlobalKillSwitchSkipsRunWithoutLLMCall(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	if err := st.SetSystemPauseState(context.Background(), store.SystemPauseState{
		Paused:    true,
		Reason:    "active cluster incident",
		Actor:     "oncall@example.com",
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("set system pause state: %v", err)
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-pause"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-pause"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-paused", UID: "uid-paused"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}

	llmClient := &scriptLLMClient{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, run)
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		LLMClientFactory: staticLLMFactory(llmClient),
		Now:              fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if llmClient.CallCount() != 0 {
		t.Fatalf("expected 0 LLM calls when global kill switch is paused, got %d", llmClient.CallCount())
	}
	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseSkipped {
		t.Fatalf("expected Skipped phase, got %s", got.Status.Phase)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, conditionTypeReady)
	if cond == nil || cond.Reason != reasonSystemPaused || !strings.Contains(cond.Message, "active cluster incident") {
		t.Fatalf("expected SystemPaused condition with pause reason, got %+v", cond)
	}
}

func TestV140PreCheckShortCircuitHealthyAndAnomalyEvidenceInjection(t *testing.T) {
	statusCode := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		if statusCode == http.StatusOK {
			if _, wErr := w.Write([]byte(`{"healthy":true}`)); wErr != nil {
				t.Errorf("write healthy response: %v", wErr)
			}
		} else {
			if _, wErr := w.Write([]byte(`{"healthy":false,"reason":"db down"}`)); wErr != nil {
				t.Errorf("write unhealthy response: %v", wErr)
			}
		}
	}))
	defer srv.Close()

	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	healthConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "health-api"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:    faberv1beta1.ConnectorTypeWebhook,
			URL:     srv.URL,
			Default: true,
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-precheck"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Investigate health failure.",
			PreChecks: []faberv1beta1.PlaybookPreCheck{
				{
					Name: "http-health",
					Connector: &faberv1beta1.ConnectorPreCheck{
						ConnectorType: faberv1beta1.ConnectorTypeWebhook,
						ConnectorRef:  &faberv1beta1.LocalObjectRef{Name: healthConn.Name},
						Query:         "/healthz",
						PassWhen:      `statusCode == 200`,
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-precheck"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:   &faberv1beta1.LocalObjectRef{Name: pb.Name},
			ConnectorRefs: []faberv1beta1.LocalObjectRef{{Name: healthConn.Name}},
		},
	}
	runHealthy := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-pc-healthy", UID: "uid-pc-h"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}
	runFailing := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-pc-failing", UID: "uid-pc-f"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}

	var capturedUserPrompt string
	llmClient := &scriptLLMClient{
		onCall: func(_ context.Context, req llm.Request) (*llm.Response, error) {
			for _, msg := range req.Messages {
				if msg.Role == llm.RoleUser {
					capturedUserPrompt += msg.Content
				}
			}
			return &llm.Response{Content: `{"action":"noop","summary":"investigated"}`}, nil
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), healthConn, pb, auto, runHealthy, runFailing)
	rec := &AutomationRunReconciler{
		Client:           cl,
		Scheme:           sc,
		Store:            st,
		HTTPClient:       srv.Client(),
		LLMClientFactory: staticLLMFactory(llmClient),
		Now:              fixedClock(now),
	}

	// 1. Healthy pre-check short-circuits at $0.00 with 0 LLM calls.
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runHealthy.Name}}); err != nil {
		t.Fatalf("reconcile healthy: %v", err)
	}
	if llmClient.CallCount() != 0 {
		t.Fatalf("expected 0 LLM calls on healthy preCheck, got %d", llmClient.CallCount())
	}
	var gotH faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: runHealthy.Name}, &gotH); err != nil {
		t.Fatalf("get healthy run: %v", err)
	}
	cond := meta.FindStatusCondition(gotH.Status.Conditions, conditionTypeReady)
	if gotH.Status.Phase != faberv1beta1.RunPhaseSucceeded || cond == nil || cond.Reason != reasonPreCheckHealthy {
		t.Fatalf("expected Succeeded/PreCheckHealthy, got phase=%s cond=%+v", gotH.Status.Phase, cond)
	}

	// 2. Failing pre-check wakes LLM with anomaly evidence injected in Turn 1 prompt.
	statusCode = http.StatusServiceUnavailable
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: runFailing.Name}}); err != nil {
		t.Fatalf("reconcile failing: %v", err)
	}
	if llmClient.CallCount() != 1 {
		t.Fatalf("expected 1 LLM call when preCheck fails, got %d", llmClient.CallCount())
	}
	if !strings.Contains(capturedUserPrompt, "Deterministic pre-check anomaly evidence") {
		t.Fatalf("expected pre-check anomaly evidence injected into LLM prompt, got %q", capturedUserPrompt)
	}
}

func TestV140ObserveModeRecordsObserveActionWithoutMutating(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-obs"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Check.",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelHITL},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-observe"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelObserve,
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-observe", UID: "uid-obs"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	fc := &fakeForgeClient{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, run)
	rec := &AutomationRunReconciler{
		Client:          cl,
		Scheme:          sc,
		Store:           st,
		SandboxProvider: &fakeSandboxProvider{session: &fakeTier1Session{diff: validSampleDiff()}},
		ForgeFactory:    func(context.Context, *faberv1beta1.Repository) (forge.Forge, error) { return fc, nil },
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{Content: `{"action":"fix","title":"Would fix","summary":"plan only"}`}},
		}),
		Now: fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile observe: %v", err)
	}
	if len(fc.prCalls) != 0 {
		t.Fatalf("expected 0 PR calls in Observe mode, got %d", len(fc.prCalls))
	}
	var got faberv1beta1.AutomationRun
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: run.Name}, &got); err != nil {
		t.Fatalf("get observe run: %v", err)
	}
	if got.Status.Phase != faberv1beta1.RunPhaseSucceeded || len(got.Status.ActionResults) != 1 || got.Status.ActionResults[0].Status != "observe" {
		t.Fatalf("expected Succeeded with observe action result, got phase=%s results=%+v", got.Status.Phase, got.Status.ActionResults)
	}
	if got.Status.TrustDecision == nil || got.Status.TrustDecision.Effective != faberv1beta1.TrustLevelObserve {
		t.Fatalf("expected TrustDecision.Effective=Observe, got %+v", got.Status.TrustDecision)
	}
}
