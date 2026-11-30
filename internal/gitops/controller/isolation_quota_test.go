package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

func TestCrossNamespaceSandboxTemplateRefIsolation(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a-repo", Namespace: "team-a"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:               "org",
				Repo:                "team-a",
				AppID:               1,
				InstallationID:      2,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "gh-key", Key: "pem"},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "litellm", Namespace: "team-a"},
		Data:       map[string][]byte{"api-key": []byte("sk-test")},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-apps", Namespace: "team-a"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "team-a-repo"},
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "http://litellm.local",
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "api-key"},
				},
				Primary: "deepseek-v4.1-flash",
			},
			SystemPrompt: "Fix broken manifests.",
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{
					Enabled: true,
					TemplateRef: &faberv1alpha1.ObjectRef{
						Name:      "faber-validator",
						Namespace: "shared-sandboxes",
					},
				},
			},
		},
	}
	runObj := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-apps-1", Namespace: "team-a"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "fix-apps"},
			TriggerSource: "manual",
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.RemediationRun{}).
		WithObjects(repo, secret, policy, runObj).
		Build()

	// 1. Default (AllowCrossNamespaceRefs=false): MaintenancePolicy Ready=False with CrossNamespaceRefDenied.
	mpRec := &MaintenancePolicyReconciler{
		Client:                  k8sClient,
		Scheme:                  scheme,
		AllowCrossNamespaceRefs: false,
	}
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "fix-apps"}}); err != nil {
		t.Fatalf("MaintenancePolicyReconcile denied: %v", err)
	}
	var updatedPol faberv1alpha1.MaintenancePolicy
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "fix-apps"}, &updatedPol); err != nil {
		t.Fatalf("get MaintenancePolicy: %v", err)
	}
	if updatedPol.Status.Ready {
		t.Fatalf("expected Ready=false for cross-namespace templateRef")
	}
	cond := meta.FindStatusCondition(updatedPol.Status.Conditions, conditionTypeReady)
	if cond == nil || cond.Reason != reasonCrossNamespaceRefDenied {
		t.Fatalf("expected Ready condition reason %q, got %+v", reasonCrossNamespaceRefDenied, cond)
	}

	// 2. RemediationRunReconciler also denies execution with zero LLM/sandbox calls.
	llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"ok"}`}}
	sbProv := &failingSandboxProvider{}
	runRec := &RemediationRunReconciler{
		Client:                  k8sClient,
		Scheme:                  scheme,
		AllowCrossNamespaceRefs: false,
		SandboxProvider:         sbProv,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmStub, nil
		},
	}
	if _, err := runRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "fix-apps-1"}}); err != nil {
		t.Fatalf("RemediationRunReconcile denied: %v", err)
	}
	if llmStub.Calls() != 0 || sbProv.calls != 0 {
		t.Fatalf("expected 0 LLM and sandbox calls when cross-namespace ref denied, got llm=%d sb=%d", llmStub.Calls(), sbProv.calls)
	}
	var updatedRun faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "fix-apps-1"}, &updatedRun); err != nil {
		t.Fatalf("get RemediationRun: %v", err)
	}
	if updatedRun.Status.Phase != faberv1alpha1.RunPhaseFailed {
		t.Fatalf("run phase = %q, want Failed", updatedRun.Status.Phase)
	}
	runCond := meta.FindStatusCondition(updatedRun.Status.Conditions, conditionTypeReady)
	if runCond == nil || runCond.Reason != reasonCrossNamespaceRefDenied {
		t.Fatalf("expected run Ready condition reason %q, got %+v", reasonCrossNamespaceRefDenied, runCond)
	}

	// 3. When AllowCrossNamespaceRefs=true, MaintenancePolicy validates Ready=true.
	mpRec.AllowCrossNamespaceRefs = true
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "fix-apps"}}); err != nil {
		t.Fatalf("MaintenancePolicyReconcile allowed: %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "fix-apps"}, &updatedPol); err != nil {
		t.Fatalf("get MaintenancePolicy allowed: %v", err)
	}
	if !updatedPol.Status.Ready {
		t.Fatalf("expected Ready=true when AllowCrossNamespaceRefs=true, cond=%+v", updatedPol.Status.Conditions)
	}
}

func TestNamespaceCostQuotaCircuitBreakerAndAudit(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "nsquota.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})

	auditLog, err := observability.NewAuditLogger(observability.AuditLoggerConfig{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewAuditLogger: %v", err)
	}

	scheme := newControllerScheme(t)
	newTenantObjects := func(ns string) (*faberv1alpha1.GitOpsRepository, *corev1.Secret, *faberv1alpha1.MaintenancePolicy, *faberv1alpha1.RemediationRun) {
		return &faberv1alpha1.GitOpsRepository{
				ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: ns},
				Spec: faberv1alpha1.GitOpsRepositorySpec{
					GitHub: &faberv1alpha1.GitHubConfig{Owner: "org", Repo: ns},
				},
			},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "litellm", Namespace: ns},
				Data:       map[string][]byte{"api-key": []byte("k")},
			},
			&faberv1alpha1.MaintenancePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "pol", Namespace: ns},
				Spec: faberv1alpha1.MaintenancePolicySpec{
					RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "repo"},
					Model: faberv1alpha1.ModelConfig{
						EndpointRef: &faberv1alpha1.ModelEndpointConfig{
							BaseURL:         "http://litellm.local",
							APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "litellm", Key: "api-key"},
						},
						Primary: "deepseek-v4.1-flash",
					},
					SystemPrompt: "Check hygiene.",
				},
			},
			&faberv1alpha1.RemediationRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-1", Namespace: ns},
				Spec: faberv1alpha1.RemediationRunSpec{
					PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "pol"},
					TriggerSource: "cron",
				},
			}
	}

	repoA, secA, polA, runA := newTenantObjects("team-a")
	repoB, secB, polB, runB := newTenantObjects("team-b")

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}, &faberv1alpha1.RemediationRun{}).
		WithObjects(repoA, secA, polA, runA, repoB, secB, polB, runB).
		Build()

	// Seed 24h spend >= $1.00 ONLY in team-a; team-b has $0.10.
	fin := now.Add(-1 * time.Hour)
	for _, r := range []*store.Run{
		{ID: "a-prev", Namespace: "team-a", Name: "a-prev", PolicyName: "pol", RepoName: "repo", Phase: "Succeeded", CostUSD: 1.20, StartedAt: now.Add(-2 * time.Hour), FinishedAt: &fin},
		{ID: "b-prev", Namespace: "team-b", Name: "b-prev", PolicyName: "pol", RepoName: "repo", Phase: "Succeeded", CostUSD: 0.10, StartedAt: now.Add(-2 * time.Hour), FinishedAt: &fin},
	} {
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatalf("seed run %s: %v", r.ID, err)
		}
	}

	metrics := observability.NewMetrics()
	llmStub := &cbCountingLLMClient{resp: &llm.Response{Content: `{"action":"noop","summary":"ok"}`}}
	rec := &RemediationRunReconciler{
		Client:                 k8sClient,
		Scheme:                 scheme,
		Store:                  st,
		Metrics:                metrics,
		Audit:                  auditLog,
		NamespaceMaxCostUSD24h: 1.00,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return llmStub, nil
		},
		Now: func() time.Time { return now },
	}

	// team-a must be skipped with NamespaceCostCapExceeded and 0 LLM calls.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "run-1"}}); err != nil {
		t.Fatalf("Reconcile team-a: %v", err)
	}
	if llmStub.Calls() != 0 {
		t.Fatalf("expected 0 LLM calls for team-a, got %d", llmStub.Calls())
	}
	var gotA faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "run-1"}, &gotA); err != nil {
		t.Fatalf("get runA: %v", err)
	}
	if gotA.Status.Phase != faberv1alpha1.RunPhaseSkipped {
		t.Fatalf("team-a phase = %q, want Skipped", gotA.Status.Phase)
	}
	condA := meta.FindStatusCondition(gotA.Status.Conditions, conditionTypeReady)
	if condA == nil || condA.Status != metav1.ConditionFalse || condA.Reason != reasonNamespaceCostCapExceeded || !strings.Contains(condA.Message, "namespace_spend_cap") {
		t.Fatalf("unexpected team-a Ready condition: %+v", condA)
	}

	trips := testutil.ToFloat64(metrics.CircuitBreakerTripsTotal.WithLabelValues(
		"pol",
		observability.CircuitBreakerScopeNamespace,
		observability.CircuitBreakerReasonSpendCap24h,
	))
	if trips != 1 {
		t.Fatalf("faber_circuit_breaker_trips_total(namespace) = %v, want 1", trips)
	}

	auditEvents, err := auditLog.Query(observability.AuditQuery{
		Namespace: "team-a",
		EventType: observability.AuditEventCircuitBreakerTripped,
	})
	if err != nil {
		t.Fatalf("audit Query: %v", err)
	}
	if len(auditEvents) != 1 || auditEvents[0].Reason != reasonNamespaceCostCapExceeded {
		t.Fatalf("expected 1 NamespaceCostCapExceeded audit event, got %+v", auditEvents)
	}

	// team-b is below its $1.00 namespace cap and MUST execute normally.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-b", Name: "run-1"}}); err != nil {
		t.Fatalf("Reconcile team-b: %v", err)
	}
	if llmStub.Calls() != 1 {
		t.Fatalf("expected 1 LLM call for team-b, got %d", llmStub.Calls())
	}
	var gotB faberv1alpha1.RemediationRun
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: "team-b", Name: "run-1"}, &gotB); err != nil {
		t.Fatalf("get runB: %v", err)
	}
	if gotB.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("team-b phase = %q, want Succeeded", gotB.Status.Phase)
	}
}
