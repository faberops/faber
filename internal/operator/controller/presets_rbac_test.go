package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

type stubRBACChecker struct {
	allow map[string]bool
	calls []string
}

func (s *stubRBACChecker) Check(_ context.Context, namespace, group, resource, verb string) (bool, error) {
	key := group + "/" + resource + "/" + verb
	if namespace != "" {
		key = namespace + ":" + key
	}
	s.calls = append(s.calls, key)
	if s.allow == nil {
		return true, nil
	}
	return s.allow[key], nil
}

func TestMaintenancePolicyPresetTier0NoRepoAndRBACPreflight(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	apiSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	modelProfile := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-model", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.openai.com/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary:  "gpt-5-mini",
			Verifier: "gpt-5-verifier",
		},
	}
	tier0Preset := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-and-secret-watch", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetCertAndSecretWatch,
			Model: faberv1alpha1.ModelConfig{
				ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "default-model"},
			},
		},
	}
	tier1NoRepo := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-no-repo", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetFluxFailureFixer,
			Model: faberv1alpha1.ModelConfig{
				ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "default-model"},
			},
		},
	}

	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}).
		WithObjects(apiSecret, modelProfile, tier0Preset, tier1NoRepo).
		Build()

	cronSched, err := trigger.NewCronScheduler(trigger.CronSchedulerConfig{K8sClient: cl})
	if err != nil {
		t.Fatalf("NewCronScheduler: %v", err)
	}

	// 1. All RBAC checks allowed: Tier 0 preset without repositoryRef reconciles Ready=True,
	//    auto-skips verifier, sets status.activePreset, and syncs its cron trigger.
	allowChecker := &stubRBACChecker{
		allow: map[string]bool{
			"external-secrets.io/externalsecrets/get":  true,
			"external-secrets.io/externalsecrets/list": true,
			"cert-manager.io/certificates/get":         true,
			"cert-manager.io/certificates/list":        true,
			"/events/get":                              true,
			"/events/list":                             true,
		},
	}
	rec := &MaintenancePolicyReconciler{
		Client:      cl,
		Scheme:      scheme,
		Cron:        cronSched,
		RBACChecker: allowChecker,
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cert-and-secret-watch"}}); err != nil {
		t.Fatalf("Reconcile tier0Preset (allowed): %v", err)
	}
	var got faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "cert-and-secret-watch"}, &got); err != nil {
		t.Fatalf("Get tier0Preset: %v", err)
	}
	if !got.Status.Ready {
		t.Fatalf("expected tier0Preset Ready=true, got conditions=%+v", got.Status.Conditions)
	}
	if got.Status.ActivePreset != string(faberv1alpha1.PolicyPresetCertAndSecretWatch) {
		t.Fatalf("ActivePreset = %q, want cert-and-secret-watch", got.Status.ActivePreset)
	}
	if got.Status.EffectiveModel != "gpt-5-mini" {
		t.Fatalf("EffectiveModel = %q, want gpt-5-mini", got.Status.EffectiveModel)
	}
	if got.Status.EffectiveVerifier != "" {
		t.Fatalf("expected Tier 0 EffectiveVerifier auto-skipped, got %q", got.Status.EffectiveVerifier)
	}
	if cronSched.EntryCount("faber", "cert-and-secret-watch") != 1 {
		t.Fatalf("cron entries = %d, want 1", cronSched.EntryCount("faber", "cert-and-secret-watch"))
	}

	// 2. Missing RBAC: Missing external-secrets.io/externalsecrets causes Ready=False with Reason MissingRBAC.
	rec.RBACChecker = &stubRBACChecker{
		allow: map[string]bool{
			"external-secrets.io/externalsecrets/get":  false,
			"external-secrets.io/externalsecrets/list": false,
			"cert-manager.io/certificates/get":         true,
			"cert-manager.io/certificates/list":        true,
			"/events/get":                              true,
			"/events/list":                             true,
		},
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cert-and-secret-watch"}}); err != nil {
		t.Fatalf("Reconcile tier0Preset (denied): %v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "cert-and-secret-watch"}, &got); err != nil {
		t.Fatalf("Get tier0Preset after denied: %v", err)
	}
	if got.Status.Ready {
		t.Fatal("expected Ready=false when RBAC is missing")
	}
	if len(got.Status.Conditions) == 0 || got.Status.Conditions[0].Reason != reasonMissingRBAC {
		t.Fatalf("expected Reason %q, got %+v", reasonMissingRBAC, got.Status.Conditions)
	}
	msg := got.Status.Conditions[0].Message
	for _, want := range []string{"external-secrets.io/externalsecrets", "values.rbac.extraClusterRules"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("MissingRBAC message %q missing %q", msg, want)
		}
	}

	// 3. Tier 1 preset without repositoryRef fails validation clearly.
	rec.RBACChecker = nil
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "flux-no-repo"}}); err != nil {
		t.Fatalf("Reconcile flux-no-repo: %v", err)
	}
	var gotTier1 faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "flux-no-repo"}, &gotTier1); err != nil {
		t.Fatalf("Get flux-no-repo: %v", err)
	}
	if gotTier1.Status.Ready {
		t.Fatal("expected Tier 1 policy without repositoryRef to fail validation")
	}
	if len(gotTier1.Status.Conditions) == 0 || !strings.Contains(gotTier1.Status.Conditions[0].Message, "repositoryRef.name is required") {
		t.Fatalf("unexpected condition for Tier 1 missing repositoryRef: %+v", gotTier1.Status.Conditions)
	}
}

func TestClientsetRBACCheckerHandlesSubresources(t *testing.T) {
	cs := fake.NewClientset()
	var captured *authorizationv1.ResourceAttributes
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAct, ok := action.(k8stesting.CreateAction)
		if !ok {
			t.Fatalf("expected CreateAction, got %T", action)
		}
		ssar, ok := createAct.GetObject().(*authorizationv1.SelfSubjectAccessReview)
		if !ok {
			t.Fatalf("expected SelfSubjectAccessReview, got %T", createAct.GetObject())
		}
		captured = ssar.Spec.ResourceAttributes
		ssar.Status.Allowed = true
		return true, ssar, nil
	})

	checker := NewClientsetRBACChecker(cs)
	allowed, err := checker.Check(context.Background(), "", "", "pods/log", "get")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !allowed {
		t.Fatal("expected allowed=true")
	}
	if captured == nil || captured.Namespace != "" || captured.Group != "" || captured.Resource != "pods" || captured.Subresource != "log" || captured.Verb != "get" {
		t.Fatalf("unexpected ResourceAttributes: %+v", captured)
	}

	allowedNS, err := checker.Check(context.Background(), "team-a", "", "pods/log", "get")
	if err != nil {
		t.Fatalf("Check namespaced: %v", err)
	}
	if !allowedNS {
		t.Fatal("expected namespaced allowed=true")
	}
	if captured == nil || captured.Namespace != "team-a" || captured.Group != "" || captured.Resource != "pods" || captured.Subresource != "log" || captured.Verb != "get" {
		t.Fatalf("unexpected namespaced ResourceAttributes: %+v", captured)
	}
}

func TestRemediationRunPresetTier0WithoutRepository(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "preset.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})

	apiSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	modelProfile := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-model", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.openai.com/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary:  "gpt-5-mini",
			Verifier: "gpt-5-verifier",
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-watch", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetCertAndSecretWatch,
			Model: faberv1alpha1.ModelConfig{
				ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "default-model"},
			},
		},
	}
	run := &faberv1alpha1.RemediationRun{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-watch-run-1", Namespace: "faber"},
		Spec: faberv1alpha1.RemediationRunSpec{
			PolicyRef:     faberv1alpha1.LocalObjectRef{Name: "cert-watch"},
			TriggerSource: "manual",
		},
	}

	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.RemediationRun{}).
		WithObjects(apiSecret, modelProfile, policy, run).
		Build()

	mockLLM := &stubLLMClient{
		resp: &llm.Response{
			Model: "gpt-5-mini",
			ToolCalls: []llm.ToolCall{
				{
					ID:   "call_submit",
					Name: "submit_result",
					Arguments: json.RawMessage(`{
						"action": "noop",
						"summary": "All ExternalSecrets and Certificates are healthy.",
						"unhealthyExternalSecrets": [],
						"expiringCertificates": [],
						"recommendedAction": ""
					}`),
				},
			},
			Usage: llm.Usage{InputTokens: 100, OutputTokens: 30},
		},
	}

	reconciler := &RemediationRunReconciler{
		Client: cl,
		Scheme: scheme,
		Store:  st,
		LLMClientFactory: func(_ llm.ClientConfig) (llm.Client, error) {
			return mockLLM, nil
		},
	}

	if _, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "cert-watch-run-1"}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var updated faberv1alpha1.RemediationRun
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "cert-watch-run-1"}, &updated); err != nil {
		t.Fatalf("Get run: %v", err)
	}
	if updated.Status.Phase != faberv1alpha1.RunPhaseSucceeded {
		t.Fatalf("Phase = %s, want Succeeded (err=%q)", updated.Status.Phase, updated.Status.Error)
	}
	if updated.Status.Tier != 0 {
		t.Fatalf("Tier = %d, want 0", updated.Status.Tier)
	}

	stored, err := st.GetRun(ctx, updated.Status.TranscriptRef)
	if err != nil {
		t.Fatalf("GetRun from store: %v", err)
	}
	if stored.DedupeKey != "cert-watch" {
		t.Fatalf("stored DedupeKey = %q, want cert-watch (smart default)", stored.DedupeKey)
	}
	if stored.RepoName != "" {
		t.Fatalf("stored RepoName = %q, want empty for Tier 0 cluster-only run", stored.RepoName)
	}
}

func TestGitOpsRepositoryReconcilerGitHubTokenSecretRef(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	tokSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "github-pat", Namespace: "faber"},
		Data:       map[string][]byte{"token": []byte("github_pat_example")},
	}
	repoValid := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "pat-repo", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{
				Provider:       faberv1alpha1.ForgeProviderGitHub,
				Owner:          "my-org",
				Repo:           "fleet",
				TokenSecretRef: &faberv1alpha1.SecretKeyRef{Name: "github-pat", Key: "token"},
			},
		},
	}
	repoMissingCreds := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "no-creds-repo", Namespace: "faber", Generation: 1},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{
				Provider: faberv1alpha1.ForgeProviderGitHub,
				Owner:    "my-org",
				Repo:     "fleet",
			},
		},
	}

	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.GitOpsRepository{}).
		WithObjects(tokSecret, repoValid, repoMissingCreds).
		Build()

	rec := &GitOpsRepositoryReconciler{Client: cl, Scheme: scheme}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "pat-repo"}}); err != nil {
		t.Fatalf("Reconcile pat-repo: %v", err)
	}
	var gotValid faberv1alpha1.GitOpsRepository
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "pat-repo"}, &gotValid); err != nil {
		t.Fatalf("Get pat-repo: %v", err)
	}
	if !gotValid.Status.Ready {
		t.Fatalf("expected pat-repo Ready=true, got conditions=%+v", gotValid.Status.Conditions)
	}

	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faber", Name: "no-creds-repo"}}); err != nil {
		t.Fatalf("Reconcile no-creds-repo: %v", err)
	}
	var gotInvalid faberv1alpha1.GitOpsRepository
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "faber", Name: "no-creds-repo"}, &gotInvalid); err != nil {
		t.Fatalf("Get no-creds-repo: %v", err)
	}
	if gotInvalid.Status.Ready {
		t.Fatal("expected no-creds-repo Ready=false")
	}
}
