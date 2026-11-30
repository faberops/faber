package controller

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func TestResolveTier1ConfigAndCrossNamespaceToolProfileSandboxVariant(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 scheme: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("faber scheme: %v", err)
	}

	// 1. Variant mapping: security -> faber-validator-security, iac -> faber-validator-iac, base -> faber-validator.
	for _, tc := range []struct {
		variant string
		want    string
	}{
		{faberv1alpha1.SandboxVariantBase, "faber-validator"},
		{faberv1alpha1.SandboxVariantSecurity, "faber-validator-security"},
		{faberv1alpha1.SandboxVariantIaC, "faber-validator-iac"},
	} {
		tp := &faberv1alpha1.ToolProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "tp-" + tc.variant, Namespace: "faber"},
			Spec: faberv1alpha1.ToolProfileSpec{
				Sandbox: &faberv1alpha1.SandboxVariantConfig{Variant: tc.variant},
			},
		}
		pol := &faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "pol-" + tc.variant, Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				Tools: faberv1alpha1.ToolsConfig{
					ProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: tp.Name}},
					Sandbox:     &faberv1alpha1.SandboxToolConfig{Enabled: true},
				},
			},
		}
		cfg := resolveTier1Config(nil, pol, tp)
		if !cfg.enabled || cfg.templateName != tc.want || cfg.templateNamespace != "faber" {
			t.Fatalf("variant %q -> cfg=%+v, want templateName=%q namespace=faber", tc.variant, cfg, tc.want)
		}
	}

	// 2. Cross-namespace ToolProfile.spec.sandbox.templateRef denied when AllowCrossNamespaceRefs=false.
	crossTP := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "cross-tp", Namespace: "team-a"},
		Spec: faberv1alpha1.ToolProfileSpec{
			Sandbox: &faberv1alpha1.SandboxVariantConfig{
				Variant: faberv1alpha1.SandboxVariantSecurity,
				TemplateRef: &faberv1alpha1.ObjectRef{
					Name:      "faber-validator-security",
					Namespace: "other-ns",
				},
			},
		},
	}
	modelSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "team-a"},
		Data:       map[string][]byte{"apiKey": []byte("test-key")},
	}
	teamRepo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "team-repo", Namespace: "team-a"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{Provider: faberv1alpha1.ForgeProviderGitHub, Owner: "org", Repo: "team-repo"},
		},
	}
	crossPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "sec-pol", Namespace: "team-a"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "team-repo"},
			Model: faberv1alpha1.ModelConfig{
				Primary: "gpt-test",
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "https://llm.example.com/v1",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
				},
			},
			SystemPrompt: "Scan manifests.",
			Tools: faberv1alpha1.ToolsConfig{
				ProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "cross-tp"}},
				Sandbox:     &faberv1alpha1.SandboxToolConfig{Enabled: true},
			},
		},
	}
	crossRun := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "sec-run-1", Namespace: "team-a"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "sec-pol"},
			TriggerSource: "manual",
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.ToolProfile{}, &faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.RemediationRun{}).
		WithObjects(crossTP, modelSecret, teamRepo, crossPol, crossRun).
		Build()

	tpRec := &ToolProfileReconciler{Client: k8sClient, Scheme: scheme, AllowCrossNamespaceRefs: false}
	if _, err := tpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "cross-tp"}}); err != nil {
		t.Fatalf("ToolProfileReconciler denied: %v", err)
	}
	var updatedTP faberv1alpha1.ToolProfile
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "cross-tp"}, &updatedTP); err != nil {
		t.Fatalf("get ToolProfile: %v", err)
	}
	tpCond := meta.FindStatusCondition(updatedTP.Status.Conditions, conditionTypeReady)
	if updatedTP.Status.Ready || tpCond == nil || tpCond.Reason != reasonCrossNamespaceRefDenied {
		t.Fatalf("expected ToolProfile CrossNamespaceRefDenied, got ready=%v cond=%+v", updatedTP.Status.Ready, tpCond)
	}

	mpRec := &MaintenancePolicyReconciler{Client: k8sClient, Scheme: scheme, AllowCrossNamespaceRefs: false}
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sec-pol"}}); err != nil {
		t.Fatalf("MaintenancePolicyReconciler denied: %v", err)
	}
	var updatedPol faberv1alpha1.MaintenancePolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "sec-pol"}, &updatedPol); err != nil {
		t.Fatalf("get MaintenancePolicy: %v", err)
	}
	polCond := meta.FindStatusCondition(updatedPol.Status.Conditions, conditionTypeReady)
	if updatedPol.Status.Ready || polCond == nil || polCond.Reason != reasonCrossNamespaceRefDenied {
		t.Fatalf("expected MaintenancePolicy CrossNamespaceRefDenied, got ready=%v cond=%+v", updatedPol.Status.Ready, polCond)
	}

	runRec := &RemediationRunReconciler{Client: k8sClient, Scheme: scheme, AllowCrossNamespaceRefs: false}
	if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sec-run-1"}}); err != nil {
		t.Fatalf("RemediationRunReconciler denied: %v", err)
	}
	var updatedRun faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "sec-run-1"}, &updatedRun); err != nil {
		t.Fatalf("get RemediationRun: %v", err)
	}
	runCond := meta.FindStatusCondition(updatedRun.Status.Conditions, conditionTypeReady)
	if updatedRun.Status.Phase != faberv1alpha1.RunPhaseFailed || runCond == nil || runCond.Reason != reasonCrossNamespaceRefDenied {
		t.Fatalf("expected RemediationRun CrossNamespaceRefDenied, got phase=%s cond=%+v", updatedRun.Status.Phase, runCond)
	}

	// 3. When AllowCrossNamespaceRefs=true, ToolProfile reconciles Ready=True.
	tpRecAllow := &ToolProfileReconciler{Client: k8sClient, Scheme: scheme, AllowCrossNamespaceRefs: true}
	if _, err := tpRecAllow.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "cross-tp"}}); err != nil {
		t.Fatalf("ToolProfileReconciler allowed: %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "cross-tp"}, &updatedTP); err != nil {
		t.Fatalf("get ToolProfile allowed: %v", err)
	}
	if !updatedTP.Status.Ready {
		t.Fatalf("expected ToolProfile Ready=true when AllowCrossNamespaceRefs=true, conds=%+v", updatedTP.Status.Conditions)
	}
}

func TestRemediationRunCapturesSuggestedRuleAndHydratesCorrelation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "run-learning.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("corev1 scheme: %v", err)
	}
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("faber scheme: %v", err)
	}

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("test-key")},
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{Provider: faberv1alpha1.ForgeProviderGitHub, Owner: "janpuc", Repo: "home-ops"},
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "triage", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Model: faberv1alpha1.ModelConfig{
				Primary: "gpt-test",
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "https://llm.example.com/v1",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
				},
			},
			SystemPrompt: "Diagnose correlated incidents.",
			OutputSchema: &apiextensionsv1.JSON{
				Raw: []byte(`{"type":"object","required":["action","summary"],"properties":{"action":{"type":"string"},"summary":{"type":"string"},"suggestedRule":{"type":"string"}}}`),
			},
		},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-corr-learn", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "triage"},
			TriggerSource: "manual",
			Input: &apiextensionsv1.JSON{
				Raw: []byte(`{"signature":"db-down","correlation":{"groupId":"grp-77","groupBy":"signature","absorbedCount":3,"affectedWorkloads":["apps/Pod/a","apps/Pod/b"],"summary":"4 pods hit db-down"}}`),
			},
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(sec, repo, policy, run).
		Build()

	reg := prometheus.NewRegistry()
	metrics, err := observability.NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	rec := &RemediationRunReconciler{
		Client:          k8sClient,
		Scheme:          scheme,
		Store:           st,
		Metrics:         metrics,
		LearningEnabled: true,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return &stubLLMClient{
				resp: &llm.Response{
					Model:   "gpt-test",
					Content: `{"action":"notify","summary":"Shared Postgres outage","suggestedRule":"Check CNPG primary health before restarting dependent API pods"}`,
					Usage:   llm.Usage{InputTokens: 100, OutputTokens: 40},
				},
			}, nil
		},
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "run-corr-learn"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var updated faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "run-corr-learn"}, &updated); err != nil {
		t.Fatalf("get run: %v", err)
	}
	if updated.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("phase = %s, err = %s", updated.Status.Phase, updated.Status.Error)
	}
	if updated.Status.Correlation == nil || updated.Status.Correlation.GroupID != "grp-77" || updated.Status.Correlation.AbsorbedCount != 3 {
		t.Fatalf("expected hydrated status.correlation, got %+v", updated.Status.Correlation)
	}

	signals, err := st.ListLearningSignals(ctx, store.LearningSignalFilter{RepoNamespace: "faber", RepoName: "home-ops"})
	if err != nil {
		t.Fatalf("ListLearningSignals: %v", err)
	}
	if len(signals) != 1 || signals[0].Source != store.LearningSignalSourceSuggestedRule {
		t.Fatalf("expected 1 suggested_rule learning signal, got %+v", signals)
	}
	if signals[0].RuleCandidate != "Check CNPG primary health before restarting dependent API pods" {
		t.Fatalf("unexpected rule candidate: %q", signals[0].RuleCandidate)
	}
	if got := testutil.ToFloat64(metrics.LearningSignalsTotal.WithLabelValues(store.LearningSignalSourceSuggestedRule)); got != 1 {
		t.Fatalf("suggested_rule metric = %v, want 1", got)
	}
}

func TestHITLRejectionCapturesLearningSignal(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "hitl-learning.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close sqlite: %v", closeErr)
		}
	})

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("faber scheme: %v", err)
	}
	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
	}
	runCR := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-hitl-1", Namespace: "faber"},
		Spec:       faberv1alpha1.RemediationRunSpec{PolicyRef: faberv1alpha1.LocalObjectRef{Name: "ops-hygiene"}, TriggerSource: "manual"},
		Status:     faberv1alpha1.RemediationRunStatus{Phase: faberv1alpha1.RunPhaseWaitingApproval},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(repo, runCR).
		Build()

	now := time.Date(2026, 11, 30, 19, 0, 0, 0, time.UTC)
	storeRun := &store.Run{
		ID:            "run-hitl-uuid-1",
		Namespace:     "faber",
		Name:          "run-hitl-1",
		PolicyName:    "ops-hygiene",
		RepoName:      "home-ops",
		Phase:         string(faberv1alpha1.RunPhaseWaitingApproval),
		TriggerSource: "manual",
		StartedAt:     now.Add(-time.Minute),
	}
	if err := st.CreateRun(ctx, storeRun); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	reg := prometheus.NewRegistry()
	metrics, err := observability.NewMetricsFor(reg)
	if err != nil {
		t.Fatalf("NewMetricsFor: %v", err)
	}

	rec := &RemediationRunReconciler{
		Client:          k8sClient,
		Scheme:          scheme,
		Store:           st,
		Metrics:         metrics,
		LearningEnabled: true,
		Now:             func() time.Time { return now },
	}

	cp := &store.Checkpoint{
		RunID:      storeRun.ID,
		PolicyName: "ops-hygiene",
		Decision:   store.ApprovalDecisionRejected,
		DecidedBy:  "jan@example.com",
		Comment:    "Never touch gpu node taints in home-ops",
	}
	if err := rec.finalizeRejectedOrExpiredCheckpoint(ctx, runCR, storeRun, cp, &RunCheckpoint{Tier: 1, Steps: 3}, storeRun.StartedAt, now, rec.logger()); err != nil {
		t.Fatalf("finalizeRejectedOrExpiredCheckpoint: %v", err)
	}

	signals, err := st.ListLearningSignals(ctx, store.LearningSignalFilter{RepoNamespace: "faber", RepoName: "home-ops"})
	if err != nil {
		t.Fatalf("ListLearningSignals: %v", err)
	}
	if len(signals) != 1 || signals[0].Source != store.LearningSignalSourceHITLRejection {
		t.Fatalf("expected 1 hitl_rejection signal, got %+v", signals)
	}
	if signals[0].Actor != "jan@example.com" || signals[0].RuleCandidate != "Never touch gpu node taints in home-ops" {
		t.Fatalf("unexpected hitl_rejection signal: %+v", signals[0])
	}
	if got := testutil.ToFloat64(metrics.LearningSignalsTotal.WithLabelValues(store.LearningSignalSourceHITLRejection)); got != 1 {
		t.Fatalf("hitl_rejection metric = %v, want 1", got)
	}
}
