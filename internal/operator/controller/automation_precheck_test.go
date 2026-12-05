package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

func TestAutomationPreCheckWithoutLLMConnector(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/healthy" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	for _, healthy := range []bool{true, false} {
		t.Run(fmt.Sprintf("healthy=%t", healthy), func(t *testing.T) {
			ctx := context.Background()
			sc := newTestScheme(t)
			ns := "faber"
			health := &faberv1beta1.Connector{
				ObjectMeta: metav1.ObjectMeta{Name: "health", Namespace: ns},
				Spec:       faberv1beta1.ConnectorSpec{Type: faberv1beta1.ConnectorTypeWebhook, URL: srv.URL},
			}
			path := "/unhealthy"
			if healthy {
				path = "/healthy"
			}
			pb := &faberv1beta1.Playbook{
				ObjectMeta: metav1.ObjectMeta{Name: "health", Namespace: ns},
				Spec: faberv1beta1.PlaybookSpec{
					Version:  "1.0.0",
					Prompt:   "Investigate the failed check.",
					Requires: &faberv1beta1.PlaybookRequirements{Connectors: []faberv1beta1.ConnectorType{faberv1beta1.ConnectorTypeLLM}},
					PreChecks: []faberv1beta1.PlaybookPreCheck{{
						Name: "health",
						Connector: &faberv1beta1.ConnectorPreCheck{
							ConnectorType: faberv1beta1.ConnectorTypeWebhook,
							ConnectorRef:  &faberv1beta1.LocalObjectRef{Name: health.Name},
							Query:         path,
							PassWhen:      "statusCode == 200",
						},
					}},
				},
			}
			auto := &faberv1beta1.Automation{
				ObjectMeta: metav1.ObjectMeta{Name: "health", Namespace: ns},
				Spec:       faberv1beta1.AutomationSpec{PlaybookRef: &faberv1beta1.LocalObjectRef{Name: pb.Name}, Trust: faberv1beta1.TrustLevelObserve},
			}
			run := &faberv1beta1.AutomationRun{
				ObjectMeta: metav1.ObjectMeta{Name: "health-run", Namespace: ns},
				Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name}, TriggerSource: "manual"},
			}
			cl := newFakeClient(t, sc, pb, auto, run, health)
			st := newTestStore(t)
			autoRec := &AutomationReconciler{Client: cl}
			runRec := &AutomationRunReconciler{Client: cl, Scheme: sc, Store: st, HTTPClient: srv.Client()}
			autoKey, runKey := client.ObjectKeyFromObject(auto), client.ObjectKeyFromObject(run)
			if _, err := autoRec.Reconcile(ctx, ctrl.Request{NamespacedName: autoKey}); err != nil {
				t.Fatal(err)
			}
			if err := cl.Get(ctx, autoKey, auto); err != nil || !auto.Status.Ready {
				t.Fatalf("Automation not ready: %+v, %v", auto.Status.Conditions, err)
			}
			if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: runKey}); err != nil {
				t.Fatal(err)
			}
			if err := cl.Get(ctx, runKey, run); err != nil {
				t.Fatal(err)
			}
			if healthy {
				cond := meta.FindStatusCondition(run.Status.Conditions, conditionTypeReady)
				if run.Status.Phase != faberv1beta1.RunPhaseSucceeded || cond == nil || cond.Reason != reasonPreCheckHealthy || run.Status.Usage == nil || run.Status.Usage.CostUSD != "0.0000" || run.Status.Output == nil || !strings.Contains(string(run.Status.Output.Raw), `"action":"noop"`) {
					t.Fatalf("want a Succeeded, zero-cost pre-check noop, got %+v", run.Status)
				}
			} else if run.Status.Phase != faberv1beta1.RunPhaseFailed || !strings.Contains(run.Status.Error, "run requires a model, but no llm Connector") {
				t.Fatalf("want missing-model failure after the failed check, got %+v", run.Status)
			}
		})
	}
}
