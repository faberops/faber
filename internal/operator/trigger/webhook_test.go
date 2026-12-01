package trigger

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func newTriggerTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(s); err != nil {
		t.Fatalf("add faber v1beta1: %v", err)
	}
	return s
}

func makeAutoAndPlaybook(ns, name string, triggers []faberv1beta1.PlaybookTrigger, ov *faberv1beta1.AutomationOverrides) (*faberv1beta1.Playbook, *faberv1beta1.Automation) {
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-pb", Namespace: ns},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt:   "audit",
			Triggers: triggers,
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Overrides:   ov,
		},
	}
	return pb, auto
}

func TestCELEvaluatorAllModes(t *testing.T) {
	eval, err := NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	ev := map[string]any{
		"type":   "flux.kustomization.failed",
		"source": "flux/notification-controller",
		"data": map[string]any{
			"namespace": "media",
			"name":      "plex",
		},
	}

	ok, err := eval.EvalMatch(`event.type == "flux.kustomization.failed" && event.data.namespace == "media"`, ev, nil)
	if err != nil || !ok {
		t.Fatalf("EvalMatch = %v, err = %v", ok, err)
	}

	rawInput, err := eval.EvalInput(`{"ns": event.data.namespace, "target": event.data.name}`, ev, nil)
	if err != nil {
		t.Fatalf("EvalInput: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawInput, &parsed); err != nil {
		t.Fatalf("unmarshal transformed input: %v", err)
	}
	if parsed["ns"] != "media" || parsed["target"] != "plex" {
		t.Fatalf("unexpected transformed input: %+v", parsed)
	}

	key, err := eval.EvalDedupeKey(`input.ns + "/" + input.target`, parsed)
	if err != nil || key != "media/plex" {
		t.Fatalf("EvalDedupeKey = %q, err = %v", key, err)
	}

	routeHit, err := eval.EvalRouteWhen(`output.action == "notify" && status.output.severity == "high"`, map[string]any{
		"action":   "notify",
		"severity": "high",
	})
	if err != nil || !routeHit {
		t.Fatalf("EvalRouteWhen = %v, err = %v", routeHit, err)
	}

	if err := eval.ValidateMatch(`invalid === syntax`); err == nil {
		t.Error("expected compile error for invalid CEL")
	}
}

func TestCronSchedulerTimeZoneAndConcurrency(t *testing.T) {
	if _, err := ParseCronSchedule("0 6 * * 1", "Europe/Warsaw"); err != nil {
		t.Fatalf("valid IANA timezone failed: %v", err)
	}
	if _, err := ParseCronSchedule("0 6 * * 1", "Mars/Olympus"); err == nil {
		t.Fatal("expected invalid timezone error")
	}

	scheme := newTriggerTestScheme(t)
	pb, auto := makeAutoAndPlaybook("faber", "ops-hygiene", []faberv1beta1.PlaybookTrigger{
		{
			Name: "weekly",
			Cron: &faberv1beta1.CronTrigger{
				Schedule:          "0 6 * * 1",
				TimeZone:          "Europe/Warsaw",
				ConcurrencyPolicy: faberv1beta1.CronConcurrencyForbid,
			},
		},
	}, nil)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
		Build()

	sched, err := NewCronScheduler(CronSchedulerConfig{K8sClient: k8sClient})
	if err != nil {
		t.Fatalf("NewCronScheduler: %v", err)
	}

	if err := sched.SyncAutomation(context.Background(), auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
	}
	if sched.EntryCount("faber", "ops-hygiene") != 1 {
		t.Fatalf("expected 1 cron entry, got %d", sched.EntryCount("faber", "ops-hygiene"))
	}

	run1, created, err := sched.Fire(context.Background(), "faber", "ops-hygiene", "weekly", *pb.Spec.Triggers[0].Cron)
	if err != nil || !created || run1 == nil {
		t.Fatalf("first Fire failed: created=%v err=%v", created, err)
	}

	_, created, err = sched.Fire(context.Background(), "faber", "ops-hygiene", "weekly", *pb.Spec.Triggers[0].Cron)
	if err != nil || created {
		t.Fatalf("Forbid should skip while active run exists: created=%v err=%v", created, err)
	}

	replaceTrig := *pb.Spec.Triggers[0].Cron
	replaceTrig.ConcurrencyPolicy = faberv1beta1.CronConcurrencyReplace
	run2, created, err := sched.Fire(context.Background(), "faber", "ops-hygiene", "weekly", replaceTrig)
	if err != nil || !created || run2 == nil {
		t.Fatalf("Replace fire failed: created=%v err=%v", created, err)
	}

	var refreshed faberv1beta1.AutomationRun
	if err := k8sClient.Get(context.Background(), clientKey("faber", run1.Name), &refreshed); err != nil {
		t.Fatalf("get run1: %v", err)
	}
	if refreshed.Status.Phase != faberv1beta1.RunPhaseCancelled {
		t.Errorf("run1 phase = %q, want Cancelled", refreshed.Status.Phase)
	}

	allowTrig := *pb.Spec.Triggers[0].Cron
	allowTrig.ConcurrencyPolicy = faberv1beta1.CronConcurrencyAllow
	run3, created, err := sched.Fire(context.Background(), "faber", "ops-hygiene", "weekly", allowTrig)
	if err != nil || !created || run3 == nil {
		t.Fatalf("Allow fire failed: created=%v err=%v", created, err)
	}
}

func TestWebhookCloudEventsAuthCoalesceAndCooldown(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "wh.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wh-auth", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("super-secret")},
	}
	whConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Name: "wh-auth-conn", Namespace: "faber"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypeWebhook,
			URL:       "https://webhook.local/alert-triage",
			SecretRef: &faberv1beta1.SecretKeyRef{Name: "wh-auth", Key: "token"},
		},
	}
	pb, auto := makeAutoAndPlaybook("faber", "alert-triage", []faberv1beta1.PlaybookTrigger{
		{
			Name: "ce",
			Webhook: &faberv1beta1.WebhookTrigger{
				Path:         "/alert-triage",
				CloudEvent:   true,
				ConnectorRef: &faberv1beta1.LocalObjectRef{Name: "wh-auth-conn"},
				Match:        `event.type == "alert.firing"`,
				Input:        `{"alert": event.data.name, "ns": event.data.ns}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.alert`,
		Limits: &faberv1beta1.RunLimits{
			SettleWindow: &metav1.Duration{Duration: 30 * time.Second},
			Cooldown:     &metav1.Duration{Duration: 10 * time.Minute},
		},
	})

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(secret, whConn, pb, auto).
		Build()

	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		Store:     st,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(ctx, auto, pb)

	// 1. Missing auth returns 401.
	structuredBody := []byte(`{"specversion":"1.0","id":"ev-1","source":"alertmanager","type":"alert.firing","data":{"name":"HighMem","ns":"observability"}}`)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/alert-triage", bytes.NewReader(structuredBody))
	req.Header.Set("Content-Type", "application/cloudevents+json")
	rec := httptest.NewRecorder()
	wh.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rec.Code)
	}

	// 2. Valid HMAC-SHA256 structured CloudEvent creates AutomationRun (201).
	mac := hmac.New(sha256.New, []byte("super-secret"))
	mac.Write(structuredBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req = httptest.NewRequest(http.MethodPost, "/webhooks/alert-triage", bytes.NewReader(structuredBody))
	req.Header.Set("Content-Type", "application/cloudevents+json")
	req.Header.Set("X-Hub-Signature-256", sig)
	rec = httptest.NewRecorder()
	wh.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid HMAC structured CE status = %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Duplicate event during settleWindow coalesces (202 status=coalesced).
	req = httptest.NewRequest(http.MethodPost, "/webhooks/alert-triage", bytes.NewReader(structuredBody))
	req.Header.Set("Content-Type", "application/cloudevents+json")
	req.Header.Set("Authorization", "Bearer super-secret")
	rec = httptest.NewRecorder()
	wh.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || !bytes.Contains(rec.Body.Bytes(), []byte(`"coalesced"`)) {
		t.Fatalf("expected coalesced 202, got %d %s", rec.Code, rec.Body.String())
	}

	// 4. Binary CloudEvent suppressed by cooldown.
	finishedAt := now.Add(-2 * time.Minute)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "cooled-run",
		Namespace:  "faber",
		Name:       "cooled-run",
		PolicyName: "alert-triage",
		RepoName:   "home-ops",
		DedupeKey:  "DiskFull",
		Phase:      "Succeeded",
		FinishedAt: &finishedAt,
	}); err != nil {
		t.Fatalf("seed cooled run: %v", err)
	}

	binReq := httptest.NewRequest(http.MethodPost, "/alert-triage", bytes.NewReader([]byte(`{"name":"DiskFull","ns":"storage"}`)))
	binReq.Header.Set("Authorization", "Bearer super-secret")
	binReq.Header.Set("ce-specversion", "1.0")
	binReq.Header.Set("ce-id", "ev-2")
	binReq.Header.Set("ce-source", "alertmanager")
	binReq.Header.Set("ce-type", "alert.firing")
	binRec := httptest.NewRecorder()
	wh.ServeHTTP(binRec, binReq)
	if binRec.Code != http.StatusAccepted || !bytes.Contains(binRec.Body.Bytes(), []byte(`"cooldown"`)) {
		t.Fatalf("expected cooldown 202 for binary CE, got %d %s", binRec.Code, binRec.Body.String())
	}

	// 5. Non-matching event returns 202 ignored.
	ignoreReq := httptest.NewRequest(http.MethodPost, "/alert-triage", bytes.NewReader([]byte(`{"name":"DiskFull","ns":"storage"}`)))
	ignoreReq.Header.Set("Authorization", "Bearer super-secret")
	ignoreReq.Header.Set("ce-specversion", "1.0")
	ignoreReq.Header.Set("ce-id", "ev-3")
	ignoreReq.Header.Set("ce-source", "alertmanager")
	ignoreReq.Header.Set("ce-type", "alert.resolved")
	ignoreRec := httptest.NewRecorder()
	wh.ServeHTTP(ignoreRec, ignoreReq)
	if ignoreRec.Code != http.StatusAccepted || !bytes.Contains(ignoreRec.Body.Bytes(), []byte(`"ignored"`)) {
		t.Fatalf("expected ignored 202, got %d %s", ignoreRec.Code, ignoreRec.Body.String())
	}
}

func clientKey(ns, name string) types.NamespacedName {
	return types.NamespacedName{Namespace: ns, Name: name}
}

func TestWebhookHandlerMaxQueuedRunsBurst(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pb, auto := makeAutoAndPlaybook("faber", "alert-triage", []faberv1beta1.PlaybookTrigger{
		{
			Name: "alert-webhook",
			Webhook: &faberv1beta1.WebhookTrigger{
				Path:  "/alert-burst",
				Match: `event.status == "firing"`,
				Input: `{"alert": event.name}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.alert`,
		Limits:    &faberv1beta1.RunLimits{MaxQueuedRuns: 5},
	})

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
		Build()

	metrics := observability.NewMetrics()
	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		Metrics:   metrics,
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(ctx, auto, pb)

	created := 0
	droppedHTTP := 0
	for i := 0; i < 20; i++ {
		body := []byte(fmt.Sprintf(`{"status":"firing","name":"alert-%02d"}`, i))
		req := httptest.NewRequest(http.MethodPost, "/webhooks/alert-burst", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		wh.ServeHTTP(rec, req)
		switch rec.Code {
		case http.StatusCreated:
			created++
		case http.StatusTooManyRequests:
			if !bytes.Contains(rec.Body.Bytes(), []byte(`"queue_full"`)) {
				t.Fatalf("429 response missing queue_full reason: %s", rec.Body.String())
			}
			droppedHTTP++
		default:
			t.Fatalf("request %d unexpected status %d body=%s", i, rec.Code, rec.Body.String())
		}
	}

	if created != 5 || droppedHTTP != 15 {
		t.Fatalf("webhook burst created=%d dropped=%d, want 5 and 15", created, droppedHTTP)
	}

	var list faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(list.Items) != 5 {
		t.Fatalf("expected 5 AutomationRuns in cluster, got %d", len(list.Items))
	}

	droppedMetric := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
		"alert-triage",
		observability.TriggerDropReasonQueueFull,
	))
	if droppedMetric != 15 {
		t.Fatalf("faber_triggers_dropped_total{queue_full} = %v, want 15", droppedMetric)
	}
}

func TestWebhookCooldownIgnoresSkippedAndCancelledRuns(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)
	now := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "faber.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	pb, auto := makeAutoAndPlaybook("faber", "alert-triage", []faberv1beta1.PlaybookTrigger{
		{
			Name: "alert-hook",
			Webhook: &faberv1beta1.WebhookTrigger{
				Path:  "/webhooks/cooldown-test",
				Input: `{"name": event.name}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: "input.name",
		Limits:    &faberv1beta1.RunLimits{Cooldown: &metav1.Duration{Duration: 30 * time.Minute}},
	})

	finishedAt := now.Add(-2 * time.Minute)
	for _, tc := range []struct {
		id    string
		phase string
	}{
		{id: "wh-skipped-store", phase: string(faberv1beta1.RunPhaseSkipped)},
		{id: "wh-cancelled-store", phase: string(faberv1beta1.RunPhaseCancelled)},
	} {
		if err := st.CreateRun(ctx, &store.Run{
			ID:         tc.id,
			Name:       tc.id,
			PolicyName: auto.Name,
			Namespace:  auto.Namespace,
			DedupeKey:  "alert-db-high",
			Phase:      tc.phase,
			FinishedAt: &finishedAt,
		}); err != nil {
			t.Fatalf("CreateRun %s: %v", tc.id, err)
		}
	}

	finishedMeta := metav1.NewTime(finishedAt)
	skippedCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "wh-cr-skipped", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			DedupeKey:     "alert-db-high",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:      faberv1beta1.RunPhaseSkipped,
			FinishedAt: &finishedMeta,
		},
	}
	cancelledCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "wh-cr-cancelled", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			DedupeKey:     "alert-db-high",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:      faberv1beta1.RunPhaseCancelled,
			FinishedAt: &finishedMeta,
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto, skippedCR, cancelledCR).
		Build()

	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		Store:     st,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(ctx, auto, pb)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/cooldown-test", bytes.NewReader([]byte(`{"name":"alert-db-high"}`)))
	rec := httptest.NewRecorder()
	wh.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected webhook to create run despite recent Skipped/Cancelled runs, got %d body=%s", rec.Code, rec.Body.String())
	}
}

type laggingListClient struct {
	client.Client
}

func (c *laggingListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if rrList, ok := list.(*faberv1beta1.AutomationRunList); ok {
		rrList.Items = nil
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

func TestPolicyQueueGatePreventsOvershootUnderInformerLag(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pb, auto := makeAutoAndPlaybook("faber", "burst-auto", []faberv1beta1.PlaybookTrigger{
		{
			Name:    "hook",
			Webhook: &faberv1beta1.WebhookTrigger{Path: "/webhooks/lag-burst"},
		},
	}, &faberv1beta1.AutomationOverrides{
		Limits: &faberv1beta1.RunLimits{MaxQueuedRuns: 3},
	})

	baseClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
		Build()
	staleClient := &laggingListClient{Client: baseClient}

	gate := NewPolicyQueueGate(nil, nil)
	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: staleClient,
		QueueGate: gate,
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(ctx, auto, pb)

	created := 0
	dropped := 0
	for i := 0; i < 8; i++ {
		body := []byte(fmt.Sprintf(`{"id":"item-%d"}`, i))
		req := httptest.NewRequest(http.MethodPost, "/webhooks/lag-burst", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		wh.ServeHTTP(rec, req)
		switch rec.Code {
		case http.StatusCreated:
			created++
		case http.StatusTooManyRequests:
			dropped++
		default:
			t.Fatalf("req %d unexpected status %d: %s", i, rec.Code, rec.Body.String())
		}
	}
	if created != 3 || dropped != 5 {
		t.Fatalf("lagging burst created=%d dropped=%d, want 3 and 5", created, dropped)
	}

	var list faberv1beta1.AutomationRunList
	if err := baseClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs on base client: %v", err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("expected exactly 3 AutomationRuns created despite stale List, got %d", len(list.Items))
	}
}

func TestWebhookRouteOwnershipIsolatesCollidingAutomations(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)

	pbA, autoA := makeAutoAndPlaybook("team-a", "auto-a", []faberv1beta1.PlaybookTrigger{
		{Name: "hook-a", Webhook: &faberv1beta1.WebhookTrigger{Path: "/webhooks/shared-deploy"}},
	}, nil)
	pbB, autoB := makeAutoAndPlaybook("team-b", "auto-b", []faberv1beta1.PlaybookTrigger{
		{Name: "hook-b", Webhook: &faberv1beta1.WebhookTrigger{Path: "/webhooks/shared-deploy"}},
	}, nil)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pbA, autoA, pbB, autoB).
		Build()

	wh, err := NewWebhookHandler(WebhookHandlerConfig{K8sClient: k8sClient})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(ctx, autoA, pbA)
	wh.SyncAutomation(ctx, autoB, pbB)

	req1 := httptest.NewRequest(http.MethodPost, "/webhooks/shared-deploy", bytes.NewReader([]byte(`{"seq":1}`)))
	rec1 := httptest.NewRecorder()
	wh.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("expected 201 for autoA route, got %d: %s", rec1.Code, rec1.Body.String())
	}

	var listA faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &listA, client.InNamespace("team-a")); err != nil {
		t.Fatalf("list team-a: %v", err)
	}
	if len(listA.Items) != 1 || listA.Items[0].Spec.AutomationRef.Name != "auto-a" {
		t.Fatalf("expected run in team-a/auto-a, got %+v", listA.Items)
	}

	wh.RemoveAutomation(autoB.Namespace, autoB.Name)

	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/shared-deploy", bytes.NewReader([]byte(`{"seq":2}`)))
	rec2 := httptest.NewRecorder()
	wh.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("expected autoA route to remain active after removing autoB, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestWebhookDropsIndirectLoopDepthHeader(t *testing.T) {
	ctx := context.Background()
	scheme := newTriggerTestScheme(t)
	pb, auto := makeAutoAndPlaybook("faber", "loop-target", []faberv1beta1.PlaybookTrigger{
		{Name: "hook", Webhook: &faberv1beta1.WebhookTrigger{Path: "/webhooks/loop-check"}},
	}, nil)

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
		Build()

	wh, err := NewWebhookHandler(WebhookHandlerConfig{K8sClient: k8sClient})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(ctx, auto, pb)

	req := httptest.NewRequest(http.MethodPost, "/webhooks/loop-check", bytes.NewReader([]byte(`{"msg":"loop"}`)))
	req.Header.Set(HeaderTriggerDepth, "1")
	rec := httptest.NewRecorder()
	wh.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on X-Faber-Trigger-Depth: 1, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"loop_depth_exceeded"`)) {
		t.Fatalf("expected loop_depth_exceeded reason, got %s", rec.Body.String())
	}
}
