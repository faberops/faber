package trigger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

var (
	fluxKustomizationGVR = schema.GroupVersionResource{
		Group:    "kustomize.toolkit.fluxcd.io",
		Version:  "v1",
		Resource: "kustomizations",
	}
	fluxHelmReleaseGVR = schema.GroupVersionResource{
		Group:    "helm.toolkit.fluxcd.io",
		Version:  "v2",
		Resource: "helmreleases",
	}
)

func newTestRESTMapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "", Version: "v1"},
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1"},
		{Group: "helm.toolkit.fluxcd.io", Version: "v2"},
	})
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Secret"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}, meta.RESTScopeNamespace)
	return mapper
}

func makeFluxKustomization(ns, name, uid, readyStatus, message string, labels map[string]string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata": map[string]any{
				"name":      name,
				"namespace": ns,
				"uid":       uid,
			},
			"spec": map[string]any{
				"path": "./kubernetes/apps/" + ns + "/" + name,
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":    "Ready",
						"status":  readyStatus,
						"message": message,
					},
				},
			},
		},
	}
	if labels != nil {
		obj.SetLabels(labels)
	}
	return obj
}

func waitForRunCount(t *testing.T, ctx context.Context, c client.Client, ns string, want int) []faberv1alpha1.RemediationRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var list faberv1alpha1.RemediationRunList
		if err := c.List(ctx, &list, client.InNamespace(ns)); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(list.Items) == want {
			return list.Items
		}
		time.Sleep(20 * time.Millisecond)
	}
	var list faberv1alpha1.RemediationRunList
	if err := c.List(ctx, &list, client.InNamespace(ns)); err != nil {
		t.Fatalf("timed out waiting for %d RemediationRuns (final list err=%v)", want, err)
	}
	t.Fatalf("timed out waiting for %d RemediationRuns, got %d", want, len(list.Items))
	return nil
}

func TestK8sWatchManagerRejectsSecrets(t *testing.T) {
	celEval, err := NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}
	mapper := newTestRESTMapper()
	err = ValidateKubernetesTrigger(&faberv1alpha1.KubernetesTrigger{
		APIVersion: "v1",
		Kind:       "Secret",
	}, mapper, celEval)
	if err == nil {
		t.Fatal("expected Secret watch trigger to be rejected")
	}
}

func TestK8sWatchManagerTransitionsNamespacesAndLabelSelector(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := newTriggerTestScheme(t)
	mapper := newTestRESTMapper()

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-failure-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt: "fix flux failures",
			Policy: faberv1alpha1.ExecutionPolicy{
				DedupeKey: `input.namespace + "/" + input.name`,
			},
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "ks-ready-false",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Namespaces: []string{"flux-system"},
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"app.kubernetes.io/managed-by": "flux"},
						},
						Match: `event.type in ["Added", "Modified"] && has(event.object.status) && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
						Input: `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name, "path": event.object.spec.path, "eventType": event.type}`,
					},
				},
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(pol).
		Build()

	dynScheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(dynScheme, map[schema.GroupVersionResource]string{
		fluxKustomizationGVR: "KustomizationList",
		fluxHelmReleaseGVR:   "HelmReleaseList",
	})

	mgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynClient,
		RESTMapper:    mapper,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}

	if err := mgr.SyncPolicy(pol); err != nil {
		t.Fatalf("SyncPolicy: %v", err)
	}
	if mgr.ActiveWatchCount("faber", "flux-failure-fixer") != 1 {
		t.Fatalf("ActiveWatchCount = %d, want 1", mgr.ActiveWatchCount("faber", "flux-failure-fixer"))
	}

	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()
	// Wait until Start initializes and syncs caches.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.WaitForSync(ctx) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	matchingLabels := map[string]string{"app.kubernetes.io/managed-by": "flux"}

	// 1. Object in a different namespace must be ignored.
	otherNSObj := makeFluxKustomization("default", "ignored-ns", "uid-other-ns", "False", "broken", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("default").Create(ctx, otherNSObj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create other-ns ks: %v", err)
	}

	// 2. Object in watched namespace without matching label must be ignored.
	unlabeledObj := makeFluxKustomization("flux-system", "ignored-label", "uid-unlabeled", "False", "broken", map[string]string{"other": "true"})
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, unlabeledObj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create unlabeled ks: %v", err)
	}

	// 3. Healthy object added -> no run yet.
	ks := makeFluxKustomization("flux-system", "app-alpha", "uid-alpha", "True", "Applied revision", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, ks, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create healthy ks: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	var list faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("expected 0 runs for healthy/out-of-scope objects, got %d", len(list.Items))
	}

	// 4. Healthy -> Ready=False transition fires exactly 1 RemediationRun.
	ksFail1 := makeFluxKustomization("flux-system", "app-alpha", "uid-alpha", "False", "kustomize build failed", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Update(ctx, ksFail1, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update ks to failed: %v", err)
	}
	runs := waitForRunCount(t, ctx, k8sClient, "faber", 1)
	if runs[0].Spec.TriggerSource != "kubernetes" || runs[0].Spec.DedupeKey != "flux-system/app-alpha" {
		t.Fatalf("unexpected run metadata: %+v", runs[0].Spec)
	}
	var parsedInput map[string]any
	if err := json.Unmarshal(runs[0].Spec.Input.Raw, &parsedInput); err != nil {
		t.Fatalf("unmarshal run input: %v", err)
	}
	if parsedInput["name"] != "app-alpha" || parsedInput["eventType"] != "Modified" {
		t.Fatalf("unexpected CEL input: %+v", parsedInput)
	}

	// Complete run 1 so active-run dedupe does not mask transition guard behavior.
	nowMeta := metav1.NewTime(time.Now().UTC())
	runs[0].Status.Phase = faberv1alpha1.RunPhaseSucceeded
	runs[0].Status.FinishedAt = &nowMeta
	if err := k8sClient.Status().Update(ctx, &runs[0]); err != nil {
		t.Fatalf("mark run 1 succeeded: %v", err)
	}

	// 5. Repeated Modified while still Ready=False (true -> true) must NOT fire a duplicate run.
	ksFail2 := makeFluxKustomization("flux-system", "app-alpha", "uid-alpha", "False", "still failing retry 2", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Update(ctx, ksFail2, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update ks still failed: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs after repeat failure: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected transition guard to suppress true->true update, got %d runs", len(list.Items))
	}

	// 6. Recovery (Ready=True) followed by a new Ready=False transition fires a 2nd run.
	ksHealthy := makeFluxKustomization("flux-system", "app-alpha", "uid-alpha", "True", "recovered", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Update(ctx, ksHealthy, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update ks recovered: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	ksFail3 := makeFluxKustomization("flux-system", "app-alpha", "uid-alpha", "False", "new regression", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Update(ctx, ksFail3, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update ks regressed: %v", err)
	}
	waitForRunCount(t, ctx, k8sClient, "faber", 2)

	// 7. Suspending the policy stops watchers and prevents any further runs.
	pol.Spec.Suspended = true
	if err := k8sClient.Update(ctx, pol); err != nil {
		t.Fatalf("suspend policy: %v", err)
	}
	if err := mgr.SyncPolicy(pol); err != nil {
		t.Fatalf("SyncPolicy suspended: %v", err)
	}
	if mgr.ActiveWatchCount("faber", "flux-failure-fixer") != 0 {
		t.Fatalf("expected 0 active watches when suspended, got %d", mgr.ActiveWatchCount("faber", "flux-failure-fixer"))
	}

	ksBeta := makeFluxKustomization("flux-system", "app-beta", "uid-beta", "False", "failed while suspended", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, ksBeta, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create beta ks: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs after suspend: %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("suspended policy must not create new runs, got %d", len(list.Items))
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestK8sWatchManagerRestartStormCooldownAndDeleteTrigger(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := newTriggerTestScheme(t)
	mapper := newTestRESTMapper()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "k8swatch.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	now := time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC)
	finishedRecently := now.Add(-10 * time.Minute)
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "recent-cooled-run",
		Namespace:  "faber",
		Name:       "recent-cooled-run",
		PolicyName: "flux-failure-fixer",
		RepoName:   "home-ops",
		DedupeKey:  "flux-system/cooled-ks",
		Phase:      "Succeeded",
		FinishedAt: &finishedRecently,
	}); err != nil {
		t.Fatalf("seed cooled store run: %v", err)
	}

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-failure-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt: "fix flux failures",
			Policy: faberv1alpha1.ExecutionPolicy{
				DedupeKey:     `input.namespace + "/" + input.name`,
				Cooldown:      &metav1.Duration{Duration: time.Hour},
				MaxRunsPerKey: 1,
			},
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "ks-failing",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Match:      `event.type in ["Added", "Modified"] && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
						Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name}`,
					},
				},
				{
					Name: "hr-deleted",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "helm.toolkit.fluxcd.io/v2",
						Kind:       "HelmRelease",
						Match:      `event.type == "Deleted"`,
						Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name, "deleted": true}`,
					},
				},
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(pol).
		Build()

	// Pre-populate cluster with 2 already-failing Kustomizations (one cooled down, one fresh)
	// plus a HelmRelease we will delete after start.
	cooledKS := makeFluxKustomization("flux-system", "cooled-ks", "uid-cooled", "False", "old failure", nil)
	freshKS := makeFluxKustomization("flux-system", "fresh-ks", "uid-fresh", "False", "fresh failure", nil)
	hr := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata": map[string]any{
				"name":      "app-del",
				"namespace": "apps",
				"uid":       string(types.UID("uid-hr-del")),
			},
		},
	}

	dynScheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(dynScheme, map[schema.GroupVersionResource]string{
		fluxKustomizationGVR: "KustomizationList",
		fluxHelmReleaseGVR:   "HelmReleaseList",
	}, cooledKS, freshKS, hr)

	mgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynClient,
		RESTMapper:    mapper,
		Store:         st,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	if err := mgr.SyncPolicy(pol); err != nil {
		t.Fatalf("SyncPolicy: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()

	// Only fresh-ks should fire on initial list; cooled-ks is suppressed by cooldown.
	runs := waitForRunCount(t, ctx, k8sClient, "faber", 1)
	if runs[0].Spec.DedupeKey != "flux-system/fresh-ks" {
		t.Fatalf("expected only fresh-ks to fire on startup, got %q", runs[0].Spec.DedupeKey)
	}

	// Deleting hr should trigger the Deleted watch rule once.
	if err := dynClient.Resource(fluxHelmReleaseGVR).Namespace("apps").Delete(ctx, "app-del", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete helmrelease: %v", err)
	}
	runs = waitForRunCount(t, ctx, k8sClient, "faber", 2)
	foundDel := false
	for _, r := range runs {
		if r.Spec.DedupeKey == "apps/app-del" {
			foundDel = true
		}
	}
	if !foundDel {
		t.Fatalf("expected Deleted trigger run for apps/app-del, got %+v", runs)
	}

	mgr.RemovePolicy("faber", "flux-failure-fixer")
	if mgr.ActiveWatchCount("faber", "flux-failure-fixer") != 0 {
		t.Fatalf("expected 0 watches after RemovePolicy")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestK8sWatchManagerEmitsInfoStartAndStopLogs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := newTriggerTestScheme(t)
	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-watch-log", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "flux-ks",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Namespaces: []string{"flux-system"},
					},
				},
			},
		},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pol).Build()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			fluxKustomizationGVR: "KustomizationList",
		},
	)

	var logBuf syncLogBuffer
	logger := observability.NewLogger(&logBuf, slog.LevelInfo)
	mgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynClient,
		RESTMapper:    newTestRESTMapper(),
		Logger:        logger,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	if err := mgr.SyncPolicy(pol); err != nil {
		t.Fatalf("SyncPolicy: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()

	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !mgr.WaitForSync(syncCtx) {
		t.Fatalf("WaitForSync timed out")
	}

	mgr.RemovePolicy("faber", "flux-watch-log")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}

	var sawStart, sawStop bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON log %q: %v", line, err)
		}
		if rec["level"] != "INFO" || rec["policy"] != "flux-watch-log" || rec["gvr"] != fluxKustomizationGVR.String() {
			continue
		}
		if _, hasNS := rec["namespaces"]; !hasNS {
			t.Errorf("log %q missing namespaces field", rec["msg"])
		}
		switch rec["msg"] {
		case "k8s informer watch started":
			sawStart = true
		case "k8s informer watch stopped":
			sawStop = true
		}
	}
	if !sawStart || !sawStop {
		t.Fatalf("expected both k8s informer watch started and stopped INFO logs (start=%v stop=%v), got:\n%s", sawStart, sawStop, logBuf.String())
	}
}

func TestK8sWatchManagerSourceAnnotationsAndMaxQueuedRunsBurst(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := newTriggerTestScheme(t)
	mapper := newTestRESTMapper()

	pol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-failure-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt: "fix flux failures",
			Policy: faberv1alpha1.ExecutionPolicy{
				DedupeKey:     `input.namespace + "/" + input.name`,
				MaxQueuedRuns: 5,
			},
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "flux-kustomization-not-ready",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Namespaces: []string{"flux-system"},
						Match:      `event.type in ["Added", "Modified"] && has(event.object.status) && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
						Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name}`,
					},
				},
			},
		},
	}

	// Seed one Succeeded run and one WaitingApproval run to confirm neither counts
	// against maxQueuedRuns (which counts only Pending, Settling, Running, Verifying).
	succeededRun := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "prior-succeeded", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "flux-failure-fixer"}, TriggerSource: "kubernetes", DedupeKey: "prior/done"},
		Status:     faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhaseSucceeded},
	}
	waitingRun := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "prior-waiting", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "flux-failure-fixer"}, TriggerSource: "kubernetes", DedupeKey: "prior/wait"},
		Status:     faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhaseWaitingApproval},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(pol, succeededRun, waitingRun).
		Build()

	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			fluxKustomizationGVR: "KustomizationList",
		},
	)

	metrics := observability.NewMetrics()
	mgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynClient,
		RESTMapper:    mapper,
		Metrics:       metrics,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	if err := mgr.SyncPolicy(pol); err != nil {
		t.Fatalf("SyncPolicy: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()

	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !mgr.WaitForSync(syncCtx) {
		t.Fatal("WaitForSync timed out")
	}

	// Burst 20 distinct failing Kustomizations simultaneously.
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("app-%02d", i)
		ks := makeFluxKustomization("flux-system", name, fmt.Sprintf("uid-%02d", i), "False", "reconcile failed", nil)
		if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, ks, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create ks %s: %v", name, err)
		}
	}

	// Wait until all 15 excess triggers are recorded as dropped (5 created + 15 dropped = 20).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
			"flux-failure-fixer",
			observability.TriggerDropReasonQueueFull,
		))
		if dropped >= 15 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	var list faberv1alpha1.RemediationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}

	newRuns := make([]faberv1alpha1.RemediationRun, 0)
	for _, r := range list.Items {
		if r.Name == "prior-succeeded" || r.Name == "prior-waiting" {
			continue
		}
		newRuns = append(newRuns, r)
	}
	if len(newRuns) != 5 {
		t.Fatalf("expected exactly 5 new RemediationRuns under maxQueuedRuns=5, got %d", len(newRuns))
	}

	for _, r := range newRuns {
		ann := r.Annotations
		if ann[faberv1alpha1.AnnotationSourceAPIVersion] != "kustomize.toolkit.fluxcd.io/v1" {
			t.Errorf("run %s source-apiversion = %q", r.Name, ann[faberv1alpha1.AnnotationSourceAPIVersion])
		}
		if ann[faberv1alpha1.AnnotationSourceKind] != "Kustomization" {
			t.Errorf("run %s source-kind = %q", r.Name, ann[faberv1alpha1.AnnotationSourceKind])
		}
		if ann[faberv1alpha1.AnnotationSourceNamespace] != "flux-system" {
			t.Errorf("run %s source-namespace = %q", r.Name, ann[faberv1alpha1.AnnotationSourceNamespace])
		}
		if !strings.HasPrefix(ann[faberv1alpha1.AnnotationSourceName], "app-") {
			t.Errorf("run %s source-name = %q", r.Name, ann[faberv1alpha1.AnnotationSourceName])
		}
		if ann[faberv1alpha1.AnnotationTriggerName] != "flux-kustomization-not-ready" {
			t.Errorf("run %s trigger-name = %q", r.Name, ann[faberv1alpha1.AnnotationTriggerName])
		}
	}

	dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
		"flux-failure-fixer",
		observability.TriggerDropReasonQueueFull,
	))
	if dropped != 15 {
		t.Fatalf("faber_triggers_dropped_total{queue_full} = %v, want 15", dropped)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestK8sWatchCooldownIgnoresSkippedAndCancelledRuns(t *testing.T) {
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

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flux-failure-fixer",
			Namespace: "faber",
		},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Policy: faberv1alpha1.ExecutionPolicy{
				Cooldown:      &metav1.Duration{Duration: 30 * time.Minute},
				MaxRunsPerKey: 1,
			},
		},
	}

	finishedAt := now.Add(-2 * time.Minute)
	// Insert both a Skipped (ConditionCleared) and Cancelled run into store.
	for _, tc := range []struct {
		id    string
		phase string
	}{
		{id: "run-skipped-store", phase: string(faberv1alpha1.RunPhaseSkipped)},
		{id: "run-cancelled-store", phase: string(faberv1alpha1.RunPhaseCancelled)},
	} {
		if err := st.CreateRun(ctx, &store.Run{
			ID:         tc.id,
			Name:       tc.id,
			PolicyName: policy.Name,
			Namespace:  policy.Namespace,
			DedupeKey:  "flux-system/app-a",
			Phase:      tc.phase,
			FinishedAt: &finishedAt,
		}); err != nil {
			t.Fatalf("CreateRun %s: %v", tc.id, err)
		}
	}

	// Also create K8s RemediationRun CRs in Skipped and Cancelled phases.
	finishedMeta := metav1.NewTime(finishedAt)
	skippedCR := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cr-skipped", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef: faberv1alpha1.LocalObjectRef{Name: policy.Name},
			DedupeKey: "flux-system/app-a",
		},
		Status: faberv1alpha1.RemediationRunStatus{
			Phase:      faberv1alpha1.RunPhaseSkipped,
			FinishedAt: &finishedMeta,
		},
	}
	cancelledCR := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cr-cancelled", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef: faberv1alpha1.LocalObjectRef{Name: policy.Name},
			DedupeKey: "flux-system/app-a",
		},
		Status: faberv1alpha1.RemediationRunStatus{
			Phase:      faberv1alpha1.RunPhaseCancelled,
			FinishedAt: &finishedMeta,
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(policy, skippedCR, cancelledCR).
		Build()

	mgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
		RESTMapper:    meta.NewDefaultRESTMapper(nil),
		Store:         st,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}

	cooled, err := mgr.isCooledDown(ctx, policy, "flux-system/app-a")
	if err != nil {
		t.Fatalf("isCooledDown: %v", err)
	}
	if cooled {
		t.Fatal("expected Skipped and Cancelled runs in store and K8s CRs not to trigger cooldown")
	}

	// Adding a genuine Succeeded run inside cooldown must trigger cooldown.
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "run-succeeded-store",
		Name:       "run-succeeded-store",
		PolicyName: policy.Name,
		Namespace:  policy.Namespace,
		DedupeKey:  "flux-system/app-a",
		Phase:      string(faberv1alpha1.RunPhaseSucceeded),
		FinishedAt: &finishedAt,
	}); err != nil {
		t.Fatalf("CreateRun succeeded: %v", err)
	}
	cooled, err = mgr.isCooledDown(ctx, policy, "flux-system/app-a")
	if err != nil {
		t.Fatalf("isCooledDown after succeeded: %v", err)
	}
	if !cooled {
		t.Fatal("expected Succeeded run inside cooldown window to trigger cooldown")
	}
}

func TestK8sWatchManagerWatchNamespaceEnforcement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	mapper := newTestRESTMapper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		fluxKustomizationGVR: "KustomizationList",
	})
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	mgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:       k8sClient,
		DynamicClient:   dyn,
		RESTMapper:      mapper,
		WatchNamespaces: []string{"team-a", "team-b"},
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}

	// 1. Cluster-wide trigger (empty namespaces) must be refused with NamespaceNotWatchedError.
	clusterWidePol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-wide", Namespace: "team-a"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "flux-all",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Match:      `event.type == "Modified"`,
					},
				},
			},
		},
	}
	err = mgr.SyncPolicy(clusterWidePol)
	var nsErr *NamespaceNotWatchedError
	if !errors.As(err, &nsErr) {
		t.Fatalf("expected NamespaceNotWatchedError for cluster-wide trigger, got %v", err)
	}
	if mgr.ActiveWatchCount("team-a", "cluster-wide") != 0 {
		t.Fatalf("expected 0 active watches after refusal, got %d", mgr.ActiveWatchCount("team-a", "cluster-wide"))
	}

	// 2. Trigger targeting an unwatched namespace must be refused.
	unwatchedPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "unwatched-target", Namespace: "team-a"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "flux-team-c",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Namespaces: []string{"team-a", "team-c"},
						Match:      `event.type == "Modified"`,
					},
				},
			},
		},
	}
	err = mgr.SyncPolicy(unwatchedPol)
	nsErr = nil
	if !errors.As(err, &nsErr) {
		t.Fatalf("expected NamespaceNotWatchedError for unwatched namespace, got %v", err)
	}
	if len(nsErr.Namespaces) != 1 || nsErr.Namespaces[0] != "team-c" {
		t.Fatalf("unwatched namespaces = %v, want [team-c]", nsErr.Namespaces)
	}
	if mgr.ActiveWatchCount("team-a", "unwatched-target") != 0 {
		t.Fatalf("expected 0 active watches after refusal, got %d", mgr.ActiveWatchCount("team-a", "unwatched-target"))
	}

	// 3. Trigger targeting watched namespaces succeeds and starts informers.
	watchedPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "watched-target", Namespace: "team-a"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "flux-team-a",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Namespaces: []string{"team-a"},
						Match:      `event.type == "Modified"`,
					},
				},
			},
		},
	}
	if err := mgr.SyncPolicy(watchedPol); err != nil {
		t.Fatalf("SyncPolicy(watched-target): %v", err)
	}
	if mgr.ActiveWatchCount("team-a", "watched-target") != 1 {
		t.Fatalf("expected 1 active watch for watched-target, got %d", mgr.ActiveWatchCount("team-a", "watched-target"))
	}

	// Start and sync cleanly.
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	syncCtx, syncCancel := context.WithTimeout(ctx, 3*time.Second)
	defer syncCancel()
	if !mgr.WaitForSync(syncCtx) {
		t.Fatal("WaitForSync returned false")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}
