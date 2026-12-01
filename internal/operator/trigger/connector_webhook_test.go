package trigger

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/connector"
)

func TestWebhookHandlerNormalizedAlertConnectors(t *testing.T) {
	sc := runtime.NewScheme()
	if err := corev1.AddToScheme(sc); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := faberv1beta1.AddToScheme(sc); err != nil {
		t.Fatalf("add v1beta1: %v", err)
	}

	pdSecret := []byte("pd-shared-hmac-secret")
	secretObj := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "pd-webhook-secret"},
		Data:       map[string][]byte{"signingSecret": pdSecret},
	}
	pdConn := &faberv1beta1.Connector{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "pagerduty-in"},
		Spec: faberv1beta1.ConnectorSpec{
			Type:      faberv1beta1.ConnectorTypePagerDuty,
			URL:       "https://api.pagerduty.com",
			SecretRef: &faberv1beta1.SecretKeyRef{Name: "pd-webhook-secret", Key: "signingSecret"},
		},
	}

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "alert-triage"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "Triage incoming alert.",
			Triggers: []faberv1beta1.PlaybookTrigger{
				{
					Name: "am-hook",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:  "/webhooks/alertmanager",
						Match: `event.source == "alertmanager" && event.status == "firing"`,
					},
				},
				{
					Name: "graf-hook",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:  "/webhooks/grafana",
						Match: `event.source == "grafana" && event.severity == "high"`,
					},
				},
				{
					Name: "pd-hook",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:         "/webhooks/pagerduty",
						ConnectorRef: &faberv1beta1.LocalObjectRef{Name: "pagerduty-in"},
						Match:        `event.source == "pagerduty" && event.status == "firing"`,
					},
				},
				{
					Name: "tet-hook",
					Webhook: &faberv1beta1.WebhookTrigger{
						Path:  "/webhooks/tetragon",
						Match: `event.source == "tetragon" && event.severity == "critical"`,
					},
				},
			},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ops", Name: "triage-auto"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name},
			Trust:       faberv1beta1.TrustLevelObserve,
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(sc).WithObjects(secretObj, pdConn, pb, auto).Build()
	wh, err := NewWebhookHandler(WebhookHandlerConfig{
		K8sClient: k8sClient,
		APIReader: k8sClient,
	})
	if err != nil {
		t.Fatalf("NewWebhookHandler: %v", err)
	}
	wh.SyncAutomation(context.Background(), auto, pb)

	// 1. Alertmanager webhook -> normalized AlertEnvelope + dedupeKey.
	amBody := []byte(`{
		"version": "4",
		"status": "firing",
		"receiver": "faber",
		"alerts": [{
			"status": "firing",
			"fingerprint": "am-fp-1",
			"labels": {"alertname": "CrashLoop", "namespace": "payments", "deployment": "checkout", "severity": "critical"},
			"annotations": {"summary": "checkout crash looping"}
		}]
	}`)
	rec := httptest.NewRecorder()
	wh.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/alertmanager", bytes.NewReader(amBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("alertmanager status = %d, want 201: %s", rec.Code, rec.Body.String())
	}

	// 2. Grafana webhook.
	grafBody := []byte(`{
		"orgId": 1,
		"status": "firing",
		"alerts": [{
			"status": "firing",
			"fingerprint": "gf-fp-2",
			"labels": {"alertname": "High5xx", "namespace": "web", "deployment": "frontend", "severity": "high"},
			"annotations": {"summary": "frontend 5xx"}
		}]
	}`)
	rec = httptest.NewRecorder()
	wh.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/grafana", bytes.NewReader(grafBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("grafana status = %d, want 201: %s", rec.Code, rec.Body.String())
	}

	// 3. PagerDuty v3 webhook: bad signature rejected fail-closed, valid signature accepted.
	pdBody := []byte(`{
		"event": {
			"id": "ev-1",
			"event_type": "incident.triggered",
			"occurred_at": "2026-12-01T14:00:00Z",
			"data": {
				"id": "PINC99",
				"status": "triggered",
				"title": "Checkout down",
				"urgency": "high",
				"body": {"details": {"namespace": "payments", "deployment": "checkout"}}
			}
		}
	}`)
	badReq := httptest.NewRequest(http.MethodPost, "/webhooks/pagerduty", bytes.NewReader(pdBody))
	badReq.Header.Set(connector.HeaderPagerDutySignature, "v1=bad")
	rec = httptest.NewRecorder()
	wh.ServeHTTP(rec, badReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("pagerduty invalid sig status = %d, want 401", rec.Code)
	}

	mac := hmac.New(sha256.New, pdSecret)
	mac.Write(pdBody)
	goodReq := httptest.NewRequest(http.MethodPost, "/webhooks/pagerduty", bytes.NewReader(pdBody))
	goodReq.Header.Set(connector.HeaderPagerDutySignature, "v1="+hex.EncodeToString(mac.Sum(nil)))
	rec = httptest.NewRecorder()
	wh.ServeHTTP(rec, goodReq)
	if rec.Code != http.StatusCreated {
		t.Fatalf("pagerduty valid sig status = %d, want 201: %s", rec.Code, rec.Body.String())
	}

	// 4. Tetragon kernel runtime security event.
	tetBody := []byte(`{
		"node_name": "k8s-1",
		"time": "2026-12-01T14:05:00Z",
		"process_kprobe": {
			"process": {"pid": 99, "binary": "/bin/sh", "pod": {"namespace": "payments", "name": "checkout-1", "workload": "checkout"}},
			"policy_name": "block-shell",
			"action": "SIGKILL"
		}
	}`)
	rec = httptest.NewRecorder()
	wh.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/tetragon", bytes.NewReader(tetBody)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("tetragon status = %d, want 201: %s", rec.Code, rec.Body.String())
	}

	var runs faberv1beta1.AutomationRunList
	if err := k8sClient.List(context.Background(), &runs, client.InNamespace("ops")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(runs.Items) != 4 {
		t.Fatalf("expected 4 AutomationRuns created, got %d", len(runs.Items))
	}

	sourcesSeen := map[string]bool{}
	for _, r := range runs.Items {
		sourcesSeen[r.Spec.TriggerSource] = true
		var in map[string]any
		if err := json.Unmarshal(r.Spec.Input.Raw, &in); err != nil {
			t.Fatalf("unmarshal run input: %v", err)
		}
		if _, ok := in["alert"]; !ok {
			t.Fatalf("expected normalized alert field in run %s input: %+v", r.Name, in)
		}
	}
	for _, want := range []string{"alertmanager", "grafana", "pagerduty", "tetragon"} {
		if !sourcesSeen[want] {
			t.Fatalf("missing triggerSource %q in created runs: %+v", want, sourcesSeen)
		}
	}
}
