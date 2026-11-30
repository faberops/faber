package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

var testFluxKustomizationGVR = schema.GroupVersionResource{
	Group:    "kustomize.toolkit.fluxcd.io",
	Version:  "v1",
	Resource: "kustomizations",
}

func newTestStormGuardRESTMapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1"},
		{Group: "helm.toolkit.fluxcd.io", Version: "v2"},
	})
	mapper.Add(schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}, meta.RESTScopeNamespace)
	return mapper
}

func makeUnstructuredKustomization(ns, name, readyStatus, reason string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata": map[string]any{
				"name":      name,
				"namespace": ns,
			},
			"status": map[string]any{
				"conditions": []any{
					map[string]any{
						"type":   "Ready",
						"status": readyStatus,
						"reason": reason,
					},
				},
			},
		},
	}
}

func newPostSettleTestPolicy() *faberv1alpha1.MaintenancePolicy {
	return &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-failure-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "api-key"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "flux-kustomization-not-ready",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Match:      `event.type in ["Added", "Modified"] && has(event.object.status) && has(event.object.status.conditions) && event.object.status.conditions.exists(c, c.type == "Ready" && c.status == "False" && !(has(c.reason) && c.reason in ["DependencyNotReady", "Progressing", "ProgressingWithRetry", "WaitingForRevision"]))`,
					},
				},
			},
			Policy: faberv1alpha1.ExecutionPolicy{
				SettleWindow:  &metav1.Duration{Duration: 2 * time.Minute},
				MaxConcurrent: 1,
				MaxQueuedRuns: 5,
			},
			SystemPrompt: "Diagnose flux failure.",
		},
	}
}

func newPostSettleTestRun(name string, createdAt time.Time, sourceName string) *faberv1alpha1.RemediationRun {
	return &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "faber",
			CreationTimestamp: metav1.NewTime(createdAt),
			Annotations: map[string]string{
				faberv1alpha1.AnnotationSourceAPIVersion: "kustomize.toolkit.fluxcd.io/v1",
				faberv1alpha1.AnnotationSourceKind:       "Kustomization",
				faberv1alpha1.AnnotationSourceNamespace:  "flux-system",
				faberv1alpha1.AnnotationSourceName:       sourceName,
				faberv1alpha1.AnnotationTriggerName:      "flux-kustomization-not-ready",
			},
		},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "flux-failure-fixer"},
			TriggerSource: "kubernetes",
			DedupeKey:     "Kustomization/flux-system/" + sourceName,
		},
	}
}

func newPostSettleFixture(ctx context.Context, t *testing.T, policy *faberv1alpha1.MaintenancePolicy, run *faberv1alpha1.RemediationRun) (*fake.ClientBuilder, *store.SQLiteStore) {
	t.Helper()
	scheme := newControllerScheme(t)
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{
		Path: filepath.Join(t.TempDir(), "stormguard.db"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{Owner: "janpuc", Repo: "home-ops"},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "litellm", Namespace: "faber"},
		Data:       map[string][]byte{"api-key": []byte("sk-test")},
	}
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}, &faberv1alpha1.MaintenancePolicy{}).
		WithObjects(repo, secret, policy, run)
	return builder, st
}

func TestPostSettleLiveObjectRecheck(t *testing.T) {
	ctx := context.Background()
	createdAt := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

	t.Run("recovered during settleWindow skips with zero LLM or sandbox calls", func(t *testing.T) {
		curTime := createdAt.Add(30 * time.Second)
		policy := newPostSettleTestPolicy()
		run := newPostSettleTestRun("run-recovered", createdAt, "app-recovered")
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		k8sClient := builder.Build()

		dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			runtime.NewScheme(),
			map[schema.GroupVersionResource]string{testFluxKustomizationGVR: "KustomizationList"},
			makeUnstructuredKustomization("flux-system", "app-recovered", "False", "ReconciliationFailed"),
		)

		eventsCh, unsub := st.Subscribe(ctx, store.EventFilter{PolicyName: policy.Name})
		defer unsub()

		llmStub := &cbCountingLLMClient{
			resp: &llm.Response{Content: `{"action":"noop","summary":"ok"}`},
		}
		sbProv := &failingSandboxProvider{}
		metrics := observability.NewMetrics()

		rec := &RemediationRunReconciler{
			Client:          k8sClient,
			Scheme:          k8sClient.Scheme(),
			RESTMapper:      newTestStormGuardRESTMapper(),
			DynamicClient:   dynClient,
			Store:           st,
			Metrics:         metrics,
			SandboxProvider: sbProv,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return curTime },
		}

		// 1. Before settleWindow expires -> Settling and RequeueAfter > 0.
		res, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}})
		if err != nil {
			t.Fatalf("Reconcile settling: %v", err)
		}
		if res.RequeueAfter <= 0 {
			t.Fatalf("expected positive RequeueAfter during settleWindow, got %v", res.RequeueAfter)
		}
		var settling faberv1alpha1.RemediationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: run.Name}, &settling); err != nil {
			t.Fatalf("get settling run: %v", err)
		}
		if settling.Status.Phase != faberv1alpha1.RunPhaseSettling {
			t.Fatalf("phase = %q, want Settling", settling.Status.Phase)
		}

		// 2. Kustomization recovers to Ready=True during settleWindow.
		recoveredObj := makeUnstructuredKustomization("flux-system", "app-recovered", "True", "ReconciliationSucceeded")
		if _, err := dynClient.Resource(testFluxKustomizationGVR).Namespace("flux-system").Update(ctx, recoveredObj, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("update kustomization to Ready=True: %v", err)
		}

		// 3. Advance clock past settleWindow -> post-settle re-check marks run Skipped (ConditionCleared).
		curTime = createdAt.Add(3 * time.Minute)
		res, err = rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}})
		if err != nil {
			t.Fatalf("Reconcile post-settle: %v", err)
		}
		if res.RequeueAfter != 0 {
			t.Fatalf("expected no requeue after ConditionCleared skip, got %v", res.RequeueAfter)
		}
		if llmStub.Calls() != 0 {
			t.Fatalf("expected 0 LLM calls when condition cleared, got %d", llmStub.Calls())
		}
		if sbProv.calls != 0 {
			t.Fatalf("expected 0 sandbox calls when condition cleared, got %d", sbProv.calls)
		}

		var updated faberv1alpha1.RemediationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: run.Name}, &updated); err != nil {
			t.Fatalf("get updated run: %v", err)
		}
		if updated.Status.Phase != faberv1alpha1.RunPhaseSkipped {
			t.Fatalf("phase = %q, want Skipped", updated.Status.Phase)
		}
		cond := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeReady)
		if cond == nil || cond.Reason != reasonConditionCleared || cond.Message != messageConditionCleared {
			t.Fatalf("unexpected Ready condition: %+v", cond)
		}
		if updated.Status.TranscriptRef == "" {
			t.Fatal("expected TranscriptRef to point to persisted skipped store run")
		}

		stRun, err := st.GetRun(ctx, updated.Status.TranscriptRef)
		if err != nil {
			t.Fatalf("GetRun(%s): %v", updated.Status.TranscriptRef, err)
		}
		if stRun.Phase != string(faberv1alpha1.RunPhaseSkipped) {
			t.Fatalf("store run phase = %q, want Skipped", stRun.Phase)
		}

		select {
		case ev := <-eventsCh:
			if ev.Type != "run.skipped" || ev.RunID != updated.Status.TranscriptRef {
				t.Fatalf("unexpected event: %+v", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected run.skipped lifecycle event")
		}

		dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
			policy.Name,
			observability.TriggerDropReasonConditionCleared,
		))
		if dropped != 1 {
			t.Fatalf("faber_triggers_dropped_total{condition_cleared} = %v, want 1", dropped)
		}
	})

	t.Run("deleted object during settleWindow skips with ConditionCleared", func(t *testing.T) {
		curTime := createdAt.Add(3 * time.Minute)
		policy := newPostSettleTestPolicy()
		run := newPostSettleTestRun("run-deleted", createdAt, "app-deleted")
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		k8sClient := builder.Build()

		// Object absent from dynamic client simulates deletion during settleWindow.
		dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			runtime.NewScheme(),
			map[schema.GroupVersionResource]string{testFluxKustomizationGVR: "KustomizationList"},
		)

		llmStub := &cbCountingLLMClient{
			resp: &llm.Response{Content: `{"action":"noop","summary":"ok"}`},
		}
		sbProv := &failingSandboxProvider{}
		metrics := observability.NewMetrics()

		rec := &RemediationRunReconciler{
			Client:          k8sClient,
			Scheme:          k8sClient.Scheme(),
			DynamicClient:   dynClient,
			Store:           st,
			Metrics:         metrics,
			SandboxProvider: sbProv,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return curTime },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile deleted source: %v", err)
		}
		if llmStub.Calls() != 0 || sbProv.calls != 0 {
			t.Fatalf("expected 0 LLM and 0 sandbox calls, got llm=%d sb=%d", llmStub.Calls(), sbProv.calls)
		}

		var updated faberv1alpha1.RemediationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: run.Name}, &updated); err != nil {
			t.Fatalf("get updated run: %v", err)
		}
		if updated.Status.Phase != faberv1alpha1.RunPhaseSkipped {
			t.Fatalf("phase = %q, want Skipped", updated.Status.Phase)
		}
		cond := meta.FindStatusCondition(updated.Status.Conditions, conditionTypeReady)
		if cond == nil || cond.Reason != reasonConditionCleared {
			t.Fatalf("unexpected Ready condition: %+v", cond)
		}

		dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
			policy.Name,
			observability.TriggerDropReasonConditionCleared,
		))
		if dropped != 1 {
			t.Fatalf("faber_triggers_dropped_total{condition_cleared} = %v, want 1", dropped)
		}
	})

	t.Run("object still Ready=False after settleWindow proceeds normally", func(t *testing.T) {
		curTime := createdAt.Add(3 * time.Minute)
		policy := newPostSettleTestPolicy()
		run := newPostSettleTestRun("run-still-failing", createdAt, "app-broken")
		builder, st := newPostSettleFixture(ctx, t, policy, run)
		k8sClient := builder.Build()

		dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
			runtime.NewScheme(),
			map[schema.GroupVersionResource]string{testFluxKustomizationGVR: "KustomizationList"},
			makeUnstructuredKustomization("flux-system", "app-broken", "False", "ReconciliationFailed"),
		)

		llmStub := &cbCountingLLMClient{
			resp: &llm.Response{
				Content: `{"action":"noop","summary":"verified real failure"}`,
				ToolCalls: []llm.ToolCall{
					{
						ID:        "tc-1",
						Name:      "submit_result",
						Arguments: json.RawMessage(`{"action":"noop","summary":"verified real failure"}`),
					},
				},
			},
		}
		metrics := observability.NewMetrics()

		rec := &RemediationRunReconciler{
			Client:        k8sClient,
			Scheme:        k8sClient.Scheme(),
			RESTMapper:    newTestStormGuardRESTMapper(),
			DynamicClient: dynClient,
			Store:         st,
			Metrics:       metrics,
			LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
				return llmStub, nil
			},
			Now: func() time.Time { return curTime },
		}

		if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: run.Name}}); err != nil {
			t.Fatalf("Reconcile failing source: %v", err)
		}
		if llmStub.Calls() != 1 {
			t.Fatalf("expected 1 LLM call when object is still Ready=False, got %d", llmStub.Calls())
		}

		var updated faberv1alpha1.RemediationRun
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: run.Name}, &updated); err != nil {
			t.Fatalf("get updated run: %v", err)
		}
		if updated.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
			t.Fatalf("phase = %q, want Succeeded (err=%q)", updated.Status.Phase, updated.Status.Error)
		}

		dropped := testutil.ToFloat64(metrics.TriggersDroppedTotal.WithLabelValues(
			policy.Name,
			observability.TriggerDropReasonConditionCleared,
		))
		if dropped != 0 {
			t.Fatalf("faber_triggers_dropped_total{condition_cleared} = %v, want 0", dropped)
		}
	})
}

func TestResolveValidationCommandsProfilesAndDedup(t *testing.T) {
	allProfiles := []faberv1alpha1.ValidatorProfile{
		faberv1alpha1.ValidatorProfileKubeconform,
		faberv1alpha1.ValidatorProfileHelmTemplate,
		faberv1alpha1.ValidatorProfileKustomizeBuild,
		faberv1alpha1.ValidatorProfileKyverno,
		faberv1alpha1.ValidatorProfileConftest,
		faberv1alpha1.ValidatorProfileOpenTofu,
	}
	for _, p := range allProfiles {
		if !p.IsValid() {
			t.Fatalf("expected profile %q to be valid", p)
		}
		cmds, ok := ExpandValidatorProfile(p)
		if !ok || len(cmds) == 0 {
			t.Fatalf("ExpandValidatorProfile(%q) = (%v, %v), want non-empty command list", p, cmds, ok)
		}
	}
	if faberv1alpha1.ValidatorProfile("unknown").IsValid() {
		t.Fatal("expected unknown profile to be invalid")
	}

	kubeCmds, _ := ExpandValidatorProfile(faberv1alpha1.ValidatorProfileKubeconform)
	kustomizeCmds, _ := ExpandValidatorProfile(faberv1alpha1.ValidatorProfileKustomizeBuild)
	tofuCmds, _ := ExpandValidatorProfile(faberv1alpha1.ValidatorProfileOpenTofu)

	repo := &faberv1alpha1.GitOpsRepository{
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Validation: &faberv1alpha1.ValidationConfig{
				ValidationProfiles: []faberv1alpha1.ValidatorProfile{
					faberv1alpha1.ValidatorProfileOpenTofu,
				},
				Commands: []string{
					"flate build --path kubernetes/apps",
					tofuCmds[0], // duplicate of opentofu profile
				},
			},
		},
	}

	// 1. Policy without sandbox validation inherits repo profiles + commands deduplicated in order.
	polInherit := &faberv1alpha1.MaintenancePolicy{
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{Enabled: true},
			},
		},
	}
	gotRepo := ResolveValidationCommands(repo, polInherit)
	wantRepo := []string{tofuCmds[0], "flate build --path kubernetes/apps"}
	if !reflect.DeepEqual(gotRepo, wantRepo) {
		t.Fatalf("repo fallback commands = %v, want %v", gotRepo, wantRepo)
	}

	// 2. Policy with explicit validationCommands only preserves exact existing behavior.
	polLegacy := &faberv1alpha1.MaintenancePolicy{
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{
					Enabled:            true,
					ValidationCommands: []string{"kubeconform -strict -ignore-missing-schemas kubernetes/apps"},
				},
			},
		},
	}
	gotLegacy := ResolveValidationCommands(repo, polLegacy)
	wantLegacy := []string{"kubeconform -strict -ignore-missing-schemas kubernetes/apps"}
	if !reflect.DeepEqual(gotLegacy, wantLegacy) {
		t.Fatalf("legacy commands = %v, want %v", gotLegacy, wantLegacy)
	}

	// 3. Policy combining validationProfiles and explicit validationCommands deduplicates and preserves order.
	polMerged := &faberv1alpha1.MaintenancePolicy{
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{
					Enabled: true,
					ValidationProfiles: []faberv1alpha1.ValidatorProfile{
						faberv1alpha1.ValidatorProfileKubeconform,
						faberv1alpha1.ValidatorProfileKustomizeBuild,
						faberv1alpha1.ValidatorProfileKubeconform, // duplicate profile
					},
					ValidationCommands: []string{
						kubeCmds[0], // duplicate of expanded kubeconform command
						"custom-validator --offline",
						"custom-validator --offline", // duplicate explicit command
					},
				},
			},
		},
	}
	gotMerged := ResolveValidationCommands(repo, polMerged)
	wantMerged := []string{kubeCmds[0], kustomizeCmds[0], "custom-validator --offline"}
	if !reflect.DeepEqual(gotMerged, wantMerged) {
		t.Fatalf("merged commands = %v, want %v", gotMerged, wantMerged)
	}
}

func TestControllersRejectInvalidValidatorProfiles(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "faber"},
		Data:       map[string][]byte{"key": []byte("secret-value")},
	}
	badRepo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-repo", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "janpuc",
				Repo:                "home-ops",
				AppID:               1,
				InstallationID:      1,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "creds", Key: "key"},
			},
			Validation: &faberv1alpha1.ValidationConfig{
				ValidationProfiles: []faberv1alpha1.ValidatorProfile{"bogus-profile"},
			},
		},
	}
	goodRepo := badRepo.DeepCopy()
	goodRepo.Name = "good-repo"
	goodRepo.Spec.Validation = &faberv1alpha1.ValidationConfig{
		ValidationProfiles: []faberv1alpha1.ValidatorProfile{faberv1alpha1.ValidatorProfileKubeconform},
	}
	badPolicy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-policy", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "good-repo"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "creds", Key: "key"},
				},
				Primary: "deepseek",
			},
			SystemPrompt: "test",
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{
					Enabled:            true,
					ValidationProfiles: []faberv1alpha1.ValidatorProfile{"not-a-profile"},
				},
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.GitOpsRepository{}, &faberv1alpha1.MaintenancePolicy{}).
		WithObjects(secret, badRepo, goodRepo, badPolicy).
		Build()

	repoRec := &GitOpsRepositoryReconciler{Client: k8sClient, Scheme: scheme}
	if _, err := repoRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "bad-repo"}}); err != nil {
		t.Fatalf("reconcile bad-repo: %v", err)
	}
	var gotRepo faberv1alpha1.GitOpsRepository
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "bad-repo"}, &gotRepo); err != nil {
		t.Fatalf("get bad-repo: %v", err)
	}
	if gotRepo.Status.Ready {
		t.Fatal("expected bad-repo Ready=false for unsupported validationProfile")
	}
	cond := meta.FindStatusCondition(gotRepo.Status.Conditions, conditionTypeReady)
	if cond == nil || !strings.Contains(cond.Message, "validationProfiles") {
		t.Fatalf("expected validationProfiles error on bad-repo, got %+v", cond)
	}

	polRec := &MaintenancePolicyReconciler{Client: k8sClient, Scheme: scheme}
	if _, err := polRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "bad-policy"}}); err != nil {
		t.Fatalf("reconcile bad-policy: %v", err)
	}
	var gotPol faberv1alpha1.MaintenancePolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "bad-policy"}, &gotPol); err != nil {
		t.Fatalf("get bad-policy: %v", err)
	}
	if gotPol.Status.Ready {
		t.Fatal("expected bad-policy Ready=false for unsupported validationProfile")
	}
	pCond := meta.FindStatusCondition(gotPol.Status.Conditions, conditionTypeReady)
	if pCond == nil || !strings.Contains(pCond.Message, "validationProfiles") {
		t.Fatalf("expected validationProfiles error on bad-policy, got %+v", pCond)
	}
}
