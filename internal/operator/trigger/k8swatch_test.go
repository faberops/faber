package trigger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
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

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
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

func waitForRunCount(t *testing.T, ctx context.Context, c client.Client, ns string, want int) []faberv1beta1.AutomationRun {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var list faberv1beta1.AutomationRunList
		if err := c.List(ctx, &list, client.InNamespace(ns)); err != nil {
			t.Fatalf("list runs: %v", err)
		}
		if len(list.Items) == want {
			return list.Items
		}
		time.Sleep(20 * time.Millisecond)
	}
	var list faberv1beta1.AutomationRunList
	if err := c.List(ctx, &list, client.InNamespace(ns)); err != nil {
		t.Fatalf("timed out waiting for %d AutomationRuns (final list err=%v)", want, err)
	}
	t.Fatalf("timed out waiting for %d AutomationRuns, got %d", want, len(list.Items))
	return nil
}

func TestKubernetesTriggerCELPodWatcher(t *testing.T) {
	celEval, err := NewCELEvaluator()
	if err != nil {
		t.Fatal(err)
	}
	spec := &faberv1beta1.KubernetesTrigger{
		APIVersion: "v1",
		Kind:       "Pod",
		Match:      `has(object.status.containerStatuses) && object.status.containerStatuses.exists(c, has(c.state.waiting) && (c.state.waiting.reason == "ImagePullBackOff" || c.state.waiting.reason == "ErrImagePull"))`,
		Input:      `{"pod": object.metadata.name, "eventType": event.type}`,
	}
	if err := ValidateKubernetesTrigger(spec, newTestRESTMapper(), celEval); err != nil {
		t.Fatal(err)
	}
	obj := map[string]any{
		"metadata": map[string]any{"name": "checkout-api"},
		"status": map[string]any{"containerStatuses": []any{
			map[string]any{"state": map[string]any{"waiting": map[string]any{"reason": "ErrImagePull"}}},
		}},
	}
	event := map[string]any{"type": K8sEventModified, "object": obj}
	if matched, err := celEval.EvalMatch(spec.Match, event, nil); err != nil || !matched {
		t.Fatalf("match = %t, %v", matched, err)
	}
	if input, err := celEval.EvalInput(spec.Input, event, nil); err != nil || string(input) != `{"eventType":"Modified","pod":"checkout-api"}` {
		t.Fatalf("input = %s, %v", input, err)
	}
}

func TestK8sWatchManagerRejectsSecrets(t *testing.T) {
	celEval, err := NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}
	mapper := newTestRESTMapper()
	err = ValidateKubernetesTrigger(&faberv1beta1.KubernetesTrigger{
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

	pb, auto := makeAutoAndPlaybook("faber", "flux-failure-fixer", []faberv1beta1.PlaybookTrigger{
		{
			Name: "ks-ready-false",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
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
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.namespace + "/" + input.name`,
	})

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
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

	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
	}
	if mgr.ActiveWatchCount("faber", "flux-failure-fixer") != 1 {
		t.Fatalf("ActiveWatchCount = %d, want 1", mgr.ActiveWatchCount("faber", "flux-failure-fixer"))
	}

	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mgr.WaitForSync(ctx) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	matchingLabels := map[string]string{"app.kubernetes.io/managed-by": "flux"}

	otherNSObj := makeFluxKustomization("default", "ignored-ns", "uid-other-ns", "False", "broken", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("default").Create(ctx, otherNSObj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create other-ns ks: %v", err)
	}

	unlabeledObj := makeFluxKustomization("flux-system", "ignored-label", "uid-unlabeled", "False", "broken", map[string]string{"other": "true"})
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, unlabeledObj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create unlabeled ks: %v", err)
	}

	ks := makeFluxKustomization("flux-system", "app-alpha", "uid-alpha", "True", "Applied revision", matchingLabels)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, ks, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create healthy ks: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	var list faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("expected 0 runs for healthy/out-of-scope objects, got %d", len(list.Items))
	}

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

	nowMeta := metav1.NewTime(time.Now().UTC())
	runs[0].Status.Phase = faberv1beta1.RunPhaseSucceeded
	runs[0].Status.FinishedAt = &nowMeta
	if err := k8sClient.Status().Update(ctx, &runs[0]); err != nil {
		t.Fatalf("mark run 1 succeeded: %v", err)
	}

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

	auto.Spec.Suspended = true
	if err := k8sClient.Update(ctx, auto); err != nil {
		t.Fatalf("suspend automation: %v", err)
	}
	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation suspended: %v", err)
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
		t.Fatalf("suspended automation must not create new runs, got %d", len(list.Items))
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

	pb, auto := makeAutoAndPlaybook("faber", "flux-failure-fixer", []faberv1beta1.PlaybookTrigger{
		{
			Name: "ks-failing",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Match:      `event.type in ["Added", "Modified"] && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
				Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name}`,
			},
		},
		{
			Name: "hr-deleted",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "helm.toolkit.fluxcd.io/v2",
				Kind:       "HelmRelease",
				Match:      `event.type == "Deleted"`,
				Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name, "deleted": true}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.namespace + "/" + input.name`,
		Limits:    &faberv1beta1.RunLimits{Cooldown: &metav1.Duration{Duration: time.Hour}},
	})

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
		Build()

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
	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()

	runs := waitForRunCount(t, ctx, k8sClient, "faber", 1)
	if runs[0].Spec.DedupeKey != "flux-system/fresh-ks" {
		t.Fatalf("expected only fresh-ks to fire on startup, got %q", runs[0].Spec.DedupeKey)
	}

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

	mgr.RemoveAutomation("faber", "flux-failure-fixer")
	if mgr.ActiveWatchCount("faber", "flux-failure-fixer") != 0 {
		t.Fatalf("expected 0 watches after RemoveAutomation")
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
	pb, auto := makeAutoAndPlaybook("faber", "flux-watch-log", []faberv1beta1.PlaybookTrigger{
		{
			Name: "flux-ks",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"flux-system"},
			},
		},
	}, nil)

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pb, auto).Build()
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
	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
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

	mgr.RemoveAutomation("faber", "flux-watch-log")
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
		if rec["level"] != "INFO" || rec["automation"] != "flux-watch-log" || rec["gvr"] != fluxKustomizationGVR.String() {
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

	pb, auto := makeAutoAndPlaybook("faber", "flux-failure-fixer", []faberv1beta1.PlaybookTrigger{
		{
			Name: "flux-kustomization-not-ready",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"flux-system"},
				Match:      `event.type in ["Added", "Modified"] && has(event.object.status) && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
				Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.namespace + "/" + input.name`,
		Limits:    &faberv1beta1.RunLimits{MaxQueuedRuns: 5},
	})

	succeededRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "prior-succeeded", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "flux-failure-fixer"}, TriggerSource: "kubernetes", DedupeKey: "prior/done"},
		Status:     faberv1beta1.AutomationRunStatus{Phase: faberv1beta1.RunPhaseSucceeded},
	}
	waitingRun := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "prior-waiting", Namespace: "faber"},
		Spec:       faberv1beta1.AutomationRunSpec{AutomationRef: faberv1beta1.LocalObjectRef{Name: "flux-failure-fixer"}, TriggerSource: "kubernetes", DedupeKey: "prior/wait"},
		Status:     faberv1beta1.AutomationRunStatus{Phase: faberv1beta1.RunPhaseWaitingApproval},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto, succeededRun, waitingRun).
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
	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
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

	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("app-%02d", i)
		ks := makeFluxKustomization("flux-system", name, fmt.Sprintf("uid-%02d", i), "False", "reconcile failed", nil)
		if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, ks, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create ks %s: %v", name, err)
		}
	}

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

	var list faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}

	newRuns := make([]faberv1beta1.AutomationRun, 0)
	for _, r := range list.Items {
		if r.Name == "prior-succeeded" || r.Name == "prior-waiting" {
			continue
		}
		newRuns = append(newRuns, r)
	}
	if len(newRuns) != 5 {
		t.Fatalf("expected exactly 5 new AutomationRuns under maxQueuedRuns=5, got %d", len(newRuns))
	}

	for _, r := range newRuns {
		ann := r.Annotations
		if ann[faberv1beta1.AnnotationSourceAPIVersion] != "kustomize.toolkit.fluxcd.io/v1" {
			t.Errorf("run %s source-apiversion = %q", r.Name, ann[faberv1beta1.AnnotationSourceAPIVersion])
		}
		if ann[faberv1beta1.AnnotationSourceKind] != "Kustomization" {
			t.Errorf("run %s source-kind = %q", r.Name, ann[faberv1beta1.AnnotationSourceKind])
		}
		if ann[faberv1beta1.AnnotationSourceNamespace] != "flux-system" {
			t.Errorf("run %s source-namespace = %q", r.Name, ann[faberv1beta1.AnnotationSourceNamespace])
		}
		if !strings.HasPrefix(ann[faberv1beta1.AnnotationSourceName], "app-") {
			t.Errorf("run %s source-name = %q", r.Name, ann[faberv1beta1.AnnotationSourceName])
		}
		if ann[faberv1beta1.AnnotationTriggerName] != "flux-kustomization-not-ready" {
			t.Errorf("run %s trigger-name = %q", r.Name, ann[faberv1beta1.AnnotationTriggerName])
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

	pb, auto := makeAutoAndPlaybook("faber", "flux-failure-fixer", nil, &faberv1beta1.AutomationOverrides{
		Limits: &faberv1beta1.RunLimits{Cooldown: &metav1.Duration{Duration: 30 * time.Minute}},
	})
	resolved, err := ResolveAutomationObject(ctx, nil, auto, pb)
	if err != nil {
		t.Fatalf("ResolveAutomationObject: %v", err)
	}

	finishedAt := now.Add(-2 * time.Minute)
	for _, tc := range []struct {
		id    string
		phase string
	}{
		{id: "run-skipped-store", phase: string(faberv1beta1.RunPhaseSkipped)},
		{id: "run-cancelled-store", phase: string(faberv1beta1.RunPhaseCancelled)},
	} {
		if err := st.CreateRun(ctx, &store.Run{
			ID:         tc.id,
			Name:       tc.id,
			PolicyName: auto.Name,
			Namespace:  auto.Namespace,
			DedupeKey:  "flux-system/app-a",
			Phase:      tc.phase,
			FinishedAt: &finishedAt,
		}); err != nil {
			t.Fatalf("CreateRun %s: %v", tc.id, err)
		}
	}

	finishedMeta := metav1.NewTime(finishedAt)
	skippedCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cr-skipped", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			DedupeKey:     "flux-system/app-a",
		},
		Status: faberv1beta1.AutomationRunStatus{
			Phase:      faberv1beta1.RunPhaseSkipped,
			FinishedAt: &finishedMeta,
		},
	}
	cancelledCR := &faberv1beta1.AutomationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cr-cancelled", Namespace: "faber"},
		Spec: faberv1beta1.AutomationRunSpec{
			AutomationRef: faberv1beta1.LocalObjectRef{Name: auto.Name},
			DedupeKey:     "flux-system/app-a",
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

	cooled, err := mgr.isCooledDown(ctx, resolved, "flux-system/app-a")
	if err != nil {
		t.Fatalf("isCooledDown: %v", err)
	}
	if cooled {
		t.Fatal("expected Skipped and Cancelled runs in store and K8s CRs not to trigger cooldown")
	}

	if err := st.CreateRun(ctx, &store.Run{
		ID:         "run-succeeded-store",
		Name:       "run-succeeded-store",
		PolicyName: auto.Name,
		Namespace:  auto.Namespace,
		DedupeKey:  "flux-system/app-a",
		Phase:      string(faberv1beta1.RunPhaseSucceeded),
		FinishedAt: &finishedAt,
	}); err != nil {
		t.Fatalf("CreateRun succeeded: %v", err)
	}
	cooled, err = mgr.isCooledDown(ctx, resolved, "flux-system/app-a")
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
	if err := faberv1beta1.AddToScheme(scheme); err != nil {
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

	pbCW, autoCW := makeAutoAndPlaybook("team-a", "cluster-wide", []faberv1beta1.PlaybookTrigger{
		{
			Name: "flux-all",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Match:      `event.type == "Modified"`,
			},
		},
	}, nil)
	err = mgr.SyncAutomation(ctx, autoCW, pbCW)
	var nsErr *NamespaceNotWatchedError
	if !errors.As(err, &nsErr) {
		t.Fatalf("expected NamespaceNotWatchedError for cluster-wide trigger, got %v", err)
	}
	if mgr.ActiveWatchCount("team-a", "cluster-wide") != 0 {
		t.Fatalf("expected 0 active watches after refusal, got %d", mgr.ActiveWatchCount("team-a", "cluster-wide"))
	}

	pbUW, autoUW := makeAutoAndPlaybook("team-a", "unwatched-target", []faberv1beta1.PlaybookTrigger{
		{
			Name: "flux-team-c",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"team-a", "team-c"},
				Match:      `event.type == "Modified"`,
			},
		},
	}, nil)
	err = mgr.SyncAutomation(ctx, autoUW, pbUW)
	nsErr = nil
	if !errors.As(err, &nsErr) {
		t.Fatalf("expected NamespaceNotWatchedError for unwatched namespace, got %v", err)
	}
	if len(nsErr.Namespaces) != 1 || nsErr.Namespaces[0] != "team-c" {
		t.Fatalf("unwatched namespaces = %v, want [team-c]", nsErr.Namespaces)
	}

	pbW, autoW := makeAutoAndPlaybook("team-a", "watched-target", []faberv1beta1.PlaybookTrigger{
		{
			Name: "flux-team-a",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"team-a"},
				Match:      `event.type == "Modified"`,
			},
		},
	}, nil)
	if err := mgr.SyncAutomation(ctx, autoW, pbW); err != nil {
		t.Fatalf("SyncAutomation(watched-target): %v", err)
	}
	if mgr.ActiveWatchCount("team-a", "watched-target") != 1 {
		t.Fatalf("expected 1 active watch for watched-target, got %d", mgr.ActiveWatchCount("team-a", "watched-target"))
	}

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

func makeFailingKustomization(ns, name, uid string) *unstructured.Unstructured {
	return makeFluxKustomization(ns, name, uid, "False", "reconcile failed", nil)
}

func TestK8sWatchManagerIgnoresDeletingAndSuspendedObjects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := newTriggerTestScheme(t)
	pb, auto := makeAutoAndPlaybook("faber", "flux-failure-fixer", []faberv1beta1.PlaybookTrigger{
		{
			Name: "ks-failing",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"flux-system"},
				Match:      `event.type in ["Added", "Modified"] && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
				Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.namespace + "/" + input.name`,
	})

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
		Build()

	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			fluxKustomizationGVR: "KustomizationList",
		},
	)

	mgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynClient,
		RESTMapper:    newTestRESTMapper(),
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !mgr.WaitForSync(syncCtx) {
		t.Fatal("WaitForSync timed out")
	}

	// Object with a deletionTimestamp: not actionable.
	deleting := makeFailingKustomization("flux-system", "deleting-ks", "uid-deleting")
	deleting.SetDeletionTimestamp(&metav1.Time{Time: time.Now().UTC()})
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, deleting, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create deleting ks: %v", err)
	}

	// Suspended object: not actionable.
	suspended := makeFailingKustomization("flux-system", "suspended-ks", "uid-suspended")
	if err := unstructured.SetNestedField(suspended.Object, true, "spec", "suspend"); err != nil {
		t.Fatalf("set spec.suspend: %v", err)
	}
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, suspended, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create suspended ks: %v", err)
	}

	time.Sleep(300 * time.Millisecond)
	var list faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("expected no AutomationRun for deleting or suspended objects, got %d", len(list.Items))
	}

	// A healthy object proves the watch itself is live.
	healthy := makeFluxKustomization("flux-system", "healthy-ks", "uid-healthy", "True", "applied", nil)
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, healthy, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create healthy ks: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("expected no AutomationRun for healthy objects, got %d", len(list.Items))
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestK8sWatchManagerObjectCooldownCreatesSingleRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := newTriggerTestScheme(t)
	pb, auto := makeAutoAndPlaybook("faber", "flux-failure-fixer", []faberv1beta1.PlaybookTrigger{
		{
			Name: "ks-failing",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"flux-system"},
				Match:      `event.type in ["Added", "Modified"] && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
				Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.namespace + "/" + input.name`,
	})

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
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
		RESTMapper:    newTestRESTMapper(),
		Metrics:       metrics,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !mgr.WaitForSync(syncCtx) {
		t.Fatal("WaitForSync timed out")
	}

	first := makeFailingKustomization("flux-system", "app-alpha", "uid-alpha")
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, first, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ks: %v", err)
	}
	waitForRunCount(t, ctx, k8sClient, "faber", 1)

	// The first run is finished, so only the object cooldown can suppress the
	// run of the recreated object.
	var firstRun faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &firstRun, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	finished := metav1.NewTime(time.Now().UTC())
	firstRun.Items[0].Status.Phase = faberv1beta1.RunPhaseSucceeded
	firstRun.Items[0].Status.FinishedAt = &finished
	if err := k8sClient.Status().Update(ctx, &firstRun.Items[0]); err != nil {
		t.Fatalf("mark first run succeeded: %v", err)
	}

	// The same object is deleted and recreated with a new UID inside the cooldown
	// window: the object cooldown must suppress the second run.
	if err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Delete(ctx, "app-alpha", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete ks: %v", err)
	}
	recreated := makeFailingKustomization("flux-system", "app-alpha", "uid-alpha-2")
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, recreated, metav1.CreateOptions{}); err != nil {
		t.Fatalf("recreate ks: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
			"flux-failure-fixer",
			observability.TriggerDropReasonCooldown,
		))
		if dropped >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	time.Sleep(200 * time.Millisecond)
	var list faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("expected exactly 1 AutomationRun inside the object cooldown, got %d", len(list.Items))
	}
	dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
		"flux-failure-fixer",
		observability.TriggerDropReasonCooldown,
	))
	if dropped != 1 {
		t.Fatalf("faber_triggers_dropped_total{cooldown} = %v, want 1", dropped)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestK8sWatchManagerCircuitOpenCreatesNoRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := newTriggerTestScheme(t)
	pb, auto := makeAutoAndPlaybook("faber", "flux-failure-fixer", []faberv1beta1.PlaybookTrigger{
		{
			Name: "ks-failing",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"flux-system"},
				Match:      `event.type in ["Added", "Modified"] && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
				Input:      `{"namespace": event.object.metadata.namespace, "name": event.object.metadata.name}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.namespace + "/" + input.name`,
	})
	auto.Status.Conditions = []metav1.Condition{
		{
			Type:               faberv1beta1.ConditionTypeCircuitOpen,
			Status:             metav1.ConditionTrue,
			Reason:             "CircuitOpen",
			Message:            "automation circuit breaker open after 5 consecutive failures",
			LastTransitionTime: metav1.Now(),
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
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
		RESTMapper:    newTestRESTMapper(),
		Metrics:       metrics,
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !mgr.WaitForSync(syncCtx) {
		t.Fatal("WaitForSync timed out")
	}

	ks := makeFailingKustomization("flux-system", "app-alpha", "uid-alpha")
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, ks, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ks: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
			"flux-failure-fixer",
			observability.TriggerDropReasonCircuitOpen,
		))
		if dropped >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	time.Sleep(200 * time.Millisecond)
	var list faberv1beta1.AutomationRunList
	if err := k8sClient.List(ctx, &list, client.InNamespace("faber")); err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(list.Items) != 0 {
		t.Fatalf("expected no AutomationRun while the circuit breaker is open, got %d", len(list.Items))
	}
	dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
		"flux-failure-fixer",
		observability.TriggerDropReasonCircuitOpen,
	))
	if dropped != 1 {
		t.Fatalf("faber_triggers_dropped_total{circuit_open} = %v, want 1", dropped)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}

func TestIgnoreWatchObjectKeepsDeletedEvents(t *testing.T) {
	deleting := makeFailingKustomization("flux-system", "deleting-ks", "uid-deleting")
	deleting.SetDeletionTimestamp(&metav1.Time{Time: time.Now().UTC()})
	suspended := makeFailingKustomization("flux-system", "suspended-ks", "uid-suspended")
	if err := unstructured.SetNestedField(suspended.Object, true, "spec", "suspend"); err != nil {
		t.Fatalf("set spec.suspend: %v", err)
	}
	healthy := makeFailingKustomization("flux-system", "live-ks", "uid-live")

	cases := []struct {
		name      string
		eventType string
		obj       *unstructured.Unstructured
		want      bool
	}{
		{"nil object", K8sEventModified, nil, true},
		{"deleting modified", K8sEventModified, deleting, true},
		{"deleting added", K8sEventAdded, deleting, true},
		{"deleting deleted", K8sEventDeleted, deleting, false},
		{"suspended modified", K8sEventModified, suspended, true},
		{"suspended deleted", K8sEventDeleted, suspended, false},
		{"live modified", K8sEventModified, healthy, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ignoreWatchObject(tc.eventType, tc.obj); got != tc.want {
				t.Fatalf("ignoreWatchObject(%q) = %v, want %v", tc.eventType, got, tc.want)
			}
		})
	}
}

// A controller restart replays Added events for every existing object. Those
// replays carry event.initialList = true so "changed" triggers can skip them.
func TestK8sWatchManagerFlagsInitialListReplays(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := newTriggerTestScheme(t)
	pb, auto := makeAutoAndPlaybook("faber", "flux-failure-fixer", []faberv1beta1.PlaybookTrigger{
		{
			Name: "ks-failing",
			Kubernetes: &faberv1beta1.KubernetesTrigger{
				APIVersion: "kustomize.toolkit.fluxcd.io/v1",
				Kind:       "Kustomization",
				Namespaces: []string{"flux-system"},
				Match:      `event.type in ["Added", "Modified"] && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False")`,
				Input:      `{"name": event.object.metadata.name, "initialList": event.initialList}`,
			},
		},
	}, &faberv1beta1.AutomationOverrides{
		DedupeKey: `input.name`,
	})

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1beta1.AutomationRun{}).
		WithObjects(pb, auto).
		Build()

	existing := makeFailingKustomization("flux-system", "existing-ks", "uid-existing")
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			fluxKustomizationGVR: "KustomizationList",
		},
		existing,
	)

	mgr, err := NewK8sWatchManager(K8sWatchManagerConfig{
		K8sClient:     k8sClient,
		DynamicClient: dynClient,
		RESTMapper:    newTestRESTMapper(),
	})
	if err != nil {
		t.Fatalf("NewK8sWatchManager: %v", err)
	}
	if err := mgr.SyncAutomation(ctx, auto, pb); err != nil {
		t.Fatalf("SyncAutomation: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	syncCtx, syncCancel := context.WithTimeout(ctx, 5*time.Second)
	defer syncCancel()
	if !mgr.WaitForSync(syncCtx) {
		t.Fatal("WaitForSync timed out")
	}
	waitForRunCount(t, ctx, k8sClient, "faber", 1)

	created := makeFailingKustomization("flux-system", "created-ks", "uid-created")
	if _, err := dynClient.Resource(fluxKustomizationGVR).Namespace("flux-system").Create(ctx, created, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ks: %v", err)
	}
	runs := waitForRunCount(t, ctx, k8sClient, "faber", 2)

	got := map[string]bool{}
	for _, run := range runs {
		var in struct {
			Name        string `json:"name"`
			InitialList bool   `json:"initialList"`
		}
		if run.Spec.Input == nil {
			t.Fatalf("run %s has no input", run.Name)
		}
		if err := json.Unmarshal(run.Spec.Input.Raw, &in); err != nil {
			t.Fatalf("decode input of %s: %v", run.Name, err)
		}
		got[in.Name] = in.InitialList
	}
	if want := map[string]bool{"existing-ks": true, "created-ks": false}; !reflect.DeepEqual(got, want) {
		t.Fatalf("initialList by object = %v, want %v", got, want)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
}
