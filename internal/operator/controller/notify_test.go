package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/store"
)

func TestWaitingApprovalPauseTriggersNotifierWithVerdictDigest(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	repo := makeTestRepository(ns, "home-ops")
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "fix-pr"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Fix.",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelHITL},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "pr", When: `output.action == "fix"`, Action: "open-pr"},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-notify-hitl"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: repo.Name}},
			Trust:          faberv1beta1.TrustLevelHITL,
		},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-notify-1", UID: "uid-n1"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	notifier := &fakeEventNotifier{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), makeForgeSecret(ns), repo, pb, auto, run)
	rec := &AutomationRunReconciler{
		Client:          cl,
		Scheme:          sc,
		Store:           st,
		Notifier:        notifier,
		SandboxProvider: &fakeSandboxProvider{session: &fakeTier1Session{diff: validSampleDiff()}},
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{Content: `{"action":"fix","title":"Fix","summary":"patch"}`}},
		}),
		Now: fixedClock(now),
	}

	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	events := notifier.Events()
	if len(events) != 1 || events[0].Event != notify.EventWaitingApproval {
		t.Fatalf("expected 1 waiting_approval notification, got %+v", events)
	}
	if events[0].Namespace != ns || events[0].Details["diffSummary"] != "1 file, +1/-0 lines" {
		t.Fatalf("expected run namespace and diff counts, got %+v", events[0])
	}
	if _, ok := events[0].Details["verdictDigest"]; !ok {
		t.Fatalf("expected verdictDigest included in waiting_approval notification details, got %+v", events[0].Details)
	}
}

func TestCircuitBreakerTripsTriggerNotifierRateLimited(t *testing.T) {
	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	if err := st.CreateRun(context.Background(), &store.Run{
		ID:         "prior-spend",
		Namespace:  ns,
		Name:       "prior",
		PolicyName: "auto-cb-notify",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		CostUSD:    5.00,
		StartedAt:  now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("seed spend run: %v", err)
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-cb-n"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-cb-notify"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}
	r1 := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-cb-1", UID: "uid-cb-1"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}
	r2 := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-cb-2", UID: "uid-cb-2"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "cron"},
	}

	notifier := &fakeEventNotifier{}
	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), pb, auto, r1, r2)
	rec := &AutomationRunReconciler{
		Client:                     cl,
		Scheme:                     sc,
		Store:                      st,
		Notifier:                   notifier,
		GlobalMaxCostUSD24h:        1.00,
		GlobalCircuitAlertCooldown: 15 * time.Minute,
		LLMClientFactory:           staticLLMFactory(&scriptLLMClient{}),
		Now:                        fixedClock(now),
	}

	for _, name := range []string{r1.Name, r2.Name} {
		if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}); err != nil {
			t.Fatalf("reconcile %s: %v", name, err)
		}
	}
	events := notifier.Events()
	if len(events) != 1 || events[0].Event != notify.EventCircuitOpen {
		t.Fatalf("expected exactly 1 rate-limited circuit_open notification across 2 trips, got %+v", events)
	}
}

func TestNotifyRouteDispatchesViaTwoLayerConnectorResolution(t *testing.T) {
	var mu sync.Mutex
	var received []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if dErr := json.NewDecoder(r.Body).Decode(&body); dErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	sc := newTestScheme(t)
	ns := "ops"
	st := newTestStore(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	webhookConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "ops-webhook"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:         faberv1beta1.ConnectorTypeWebhook,
			URL:          srv.URL,
			Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityNotify},
			Default:      true,
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-notify"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Report status.",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "alert-ops", Kind: faberv1beta1.ActionKindNotify, Ceiling: faberv1beta1.TrustLevelAuto},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "notify-route", When: `output.action == "notify"`, Action: "alert-ops", Target: "ops-webhook"},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-notify"},
		Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}},
	}
	run := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "run-notify-route", UID: "uid-nr"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), webhookConn, pb, auto, run)
	router, err := notify.NewRouter(notify.RouterConfig{
		K8sReader:  cl,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("new notify router: %v", err)
	}

	rec := &AutomationRunReconciler{
		Client:   cl,
		Scheme:   sc,
		Store:    st,
		Notifier: router,
		LLMClientFactory: staticLLMFactory(&scriptLLMClient{
			responses: []*llm.Response{{Content: `{"action":"notify","summary":"cluster healthy"}`}},
		}),
		Now: fixedClock(now),
	}
	if _, err := rec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: run.Name}}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	mu.Lock()
	count := len(received)
	mu.Unlock()
	if count != 1 {
		t.Fatalf("expected 1 webhook notification delivered via Connector, got %d", count)
	}
}
