package trigger

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

func TestDefaultDedupeKey(t *testing.T) {
	if got := DefaultDedupeKey("cert-watch", map[string]any{"trigger": "daily"}); got != "cert-watch" {
		t.Fatalf("DefaultDedupeKey cron = %q, want cert-watch", got)
	}
	if got := DefaultDedupeKey("flux-fixer", map[string]any{
		"kind":      "Kustomization",
		"namespace": "flux-system",
		"name":      "apps",
	}); got != "Kustomization/flux-system/apps" {
		t.Fatalf("DefaultDedupeKey k8s = %q, want Kustomization/flux-system/apps", got)
	}
	if got := DefaultDedupeKey("node-watch", map[string]any{
		"kind": "Node",
		"name": "k8s-1",
	}); got != "Node/k8s-1" {
		t.Fatalf("DefaultDedupeKey cluster-scoped = %q, want Node/k8s-1", got)
	}

	obj := &unstructured.Unstructured{}
	obj.SetKind("HelmRelease")
	obj.SetNamespace("media")
	obj.SetName("plex")
	if got := defaultK8sWatchDedupeKey("flux-fixer", "HelmRelease", obj, map[string]any{}); got != "HelmRelease/media/plex" {
		t.Fatalf("defaultK8sWatchDedupeKey fallback = %q, want HelmRelease/media/plex", got)
	}
}

func TestCronSchedulerPresetExpansionAndDefaultDedupeKey(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "daily-certs", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetCertAndSecretWatch,
		},
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pol).Build()
	sched, err := NewCronScheduler(CronSchedulerConfig{K8sClient: cl})
	if err != nil {
		t.Fatalf("NewCronScheduler: %v", err)
	}
	if err := sched.SyncPolicy(pol); err != nil {
		t.Fatalf("SyncPolicy preset: %v", err)
	}
	if got := sched.EntryCount("faber", "daily-certs"); got != 1 {
		t.Fatalf("EntryCount = %d, want 1", got)
	}

	run, created, err := sched.Fire(ctx, "faber", "daily-certs", "daily-cert-and-secret-audit", faberv1alpha1.CronTrigger{
		Schedule:          "0 7 * * *",
		ConcurrencyPolicy: faberv1alpha1.CronConcurrencyForbid,
	})
	if err != nil {
		t.Fatalf("Fire: %v", err)
	}
	if !created || run == nil {
		t.Fatal("expected cron run to be created")
	}
	if run.Spec.DedupeKey != "daily-certs" {
		t.Fatalf("run DedupeKey = %q, want daily-certs", run.Spec.DedupeKey)
	}
}
