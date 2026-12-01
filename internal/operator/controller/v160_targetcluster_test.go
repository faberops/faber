package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/multicluster"
)

func TestTargetClusterReconcilerAndAutomationValidation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			w.Header().Set("Content-Type", "application/json")
			if _, wErr := w.Write([]byte(`{"major":"1","minor":"32","gitVersion":"v1.32.1"}`)); wErr != nil {
				t.Errorf("write version response: %v", wErr)
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	sc := newTestScheme(t)
	ns := "ops"
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	tokenSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "remote-token"},
		Data:       map[string][]byte{"token": []byte("bearer-test-token")},
	}
	tc := &faberv1beta1.TargetCluster{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "prod-eu"},
		Spec: faberv1beta1.TargetClusterSpec{
			APIServer: &faberv1beta1.TargetClusterAPIServer{
				URL:                   srv.URL,
				BearerTokenSecretRef:  &faberv1beta1.SecretKeyRef{Name: tokenSec.Name, Key: "token"},
				InsecureSkipTLSVerify: true,
			},
			AllowedNamespaces: []string{"apps"},
			DefaultNamespace:  "apps",
		},
	}
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "pb-mc"},
		Spec:       faberv1beta1.PlaybookSpec{Prompt: "Check remote cluster."},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auto-mc"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: pb.Name},
			TargetClusters: []faberv1beta1.LocalObjectRef{{Name: tc.Name}},
		},
	}

	cl := newFakeClient(t, sc, makeLLMKeySecret(ns, "llm-secret"), makeDefaultLLMConnector(ns), tokenSec, tc, pb, auto)

	// 1. Before TargetCluster is Ready, AutomationReconciler reports TargetClusterNotReady.
	autoRec := &AutomationReconciler{Client: cl, Scheme: sc, Now: fixedClock(now)}
	if _, err := autoRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: auto.Name}}); err != nil {
		t.Fatalf("reconcile auto before tc ready: %v", err)
	}
	var gotAuto faberv1beta1.Automation
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get auto: %v", err)
	}
	cond := meta.FindStatusCondition(gotAuto.Status.Conditions, conditionTypeReady)
	if gotAuto.Status.Ready || cond == nil || cond.Reason != reasonTargetClusterNotReady {
		t.Fatalf("expected TargetClusterNotReady before tc reconcile, got ready=%v cond=%+v", gotAuto.Status.Ready, cond)
	}

	// 2. Reconcile TargetCluster -> connects to fake /version and marks Ready=true.
	pool, err := multicluster.NewPool(multicluster.PoolConfig{Reader: cl})
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	tcRec := &TargetClusterReconciler{Client: cl, Scheme: sc, Pool: pool, Now: fixedClock(now)}
	if _, err := tcRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: tc.Name}}); err != nil {
		t.Fatalf("reconcile targetcluster: %v", err)
	}
	var gotTC faberv1beta1.TargetCluster
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: tc.Name}, &gotTC); err != nil {
		t.Fatalf("get targetcluster: %v", err)
	}
	if !gotTC.Status.Ready || gotTC.Status.KubernetesVersion != "v1.32.1" {
		t.Fatalf("expected TargetCluster ready with v1.32.1, got %+v", gotTC.Status)
	}

	// 3. Reconcile Automation again -> Ready=true.
	if _, err := autoRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: auto.Name}}); err != nil {
		t.Fatalf("reconcile auto after tc ready: %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: auto.Name}, &gotAuto); err != nil {
		t.Fatalf("get auto ready: %v", err)
	}
	if !gotAuto.Status.Ready {
		t.Fatalf("expected Automation ready once TargetCluster is ready, conditions=%+v", gotAuto.Status.Conditions)
	}
}
