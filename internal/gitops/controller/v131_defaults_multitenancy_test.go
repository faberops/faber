package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

func TestFluxFailureFixerPresetWithObservabilityReadonlyDeduplicatesToThreeScopes(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "faber"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	mp := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-model", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Default: true,
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.openai.com/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "deepseek-flash",
		},
	}
	obsReadonly := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "observability-readonly", Namespace: "faber"},
		Spec: faberv1alpha1.ToolProfileSpec{
			Kubernetes: []faberv1alpha1.K8sToolScope{
				{
					APIGroups: []string{""},
					Resources: []string{"pods", "pods/log", "events"},
					Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
				},
				{
					APIGroups: []string{"kustomize.toolkit.fluxcd.io"},
					Resources: []string{"kustomizations"},
					Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
				},
				{
					APIGroups: []string{"helm.toolkit.fluxcd.io"},
					Resources: []string{"helmreleases"},
					Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
				},
			},
		},
	}
	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "flux-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetFluxFailureFixer,
			Tools: faberv1alpha1.ToolsConfig{
				ProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "observability-readonly"}},
			},
		},
	}

	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(llmSecret, mp, obsReadonly, policy).
		Build()

	effective, err := ResolveEffectivePolicyConfig(ctx, cl, nil, policy)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicyConfig: %v", err)
	}
	if len(effective.Tools.Kubernetes) != 3 {
		t.Fatalf("merged flux-failure-fixer + observability-readonly scopes = %d, want 3: %+v", len(effective.Tools.Kubernetes), effective.Tools.Kubernetes)
	}

	// Adding a distinct extra scope on the ToolProfile preserves all 4 unique scopes.
	obsReadonly.Spec.Kubernetes = append(obsReadonly.Spec.Kubernetes, faberv1alpha1.K8sToolScope{
		APIGroups: []string{"source.toolkit.fluxcd.io"},
		Resources: []string{"gitrepositories"},
		Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
	})
	if err := cl.Update(ctx, obsReadonly); err != nil {
		t.Fatalf("Update observability-readonly: %v", err)
	}
	effectiveWithExtra, err := ResolveEffectivePolicyConfig(ctx, cl, nil, policy)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicyConfig with extra scope: %v", err)
	}
	if len(effectiveWithExtra.Tools.Kubernetes) != 4 {
		t.Fatalf("merged scopes with distinct extra rule = %d, want 4: %+v", len(effectiveWithExtra.Tools.Kubernetes), effectiveWithExtra.Tools.Kubernetes)
	}
}

func TestNamespaceDefaultProfileResolutionAndPrecedence(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "team-a"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	ghSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "gh-pat", Namespace: "team-a"},
		Data:       map[string][]byte{"token": []byte("ghp-test")},
	}

	nsDefaultMP := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-default-mp", Namespace: "team-a"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Default: true,
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://ns-default.example/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "ns-default-model",
		},
	}
	repoMP := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-mp", Namespace: "team-a"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://repo.example/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "repo-model",
		},
	}
	explicitMP := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "explicit-mp", Namespace: "team-a"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://explicit.example/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "explicit-model",
		},
	}

	nsDefaultTP := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-default-tp", Namespace: "team-a"},
		Spec: faberv1alpha1.ToolProfileSpec{
			MCP: []faberv1alpha1.MCPServerConfig{{Name: "ns-mcp", URL: "http://ns-mcp:8080/mcp"}},
		},
	}
	repoTP := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-tp", Namespace: "team-a"},
		Spec: faberv1alpha1.ToolProfileSpec{
			MCP: []faberv1alpha1.MCPServerConfig{{Name: "repo-mcp", URL: "http://repo-mcp:8080/mcp"}},
		},
	}
	explicitTP := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "explicit-tp", Namespace: "team-a"},
		Spec: faberv1alpha1.ToolProfileSpec{
			MCP: []faberv1alpha1.MCPServerConfig{{Name: "explicit-mcp", URL: "http://explicit-mcp:8080/mcp"}},
		},
	}

	nsDefaultNP := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "ns-default-np", Namespace: "team-a"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Default: true,
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "ns-hook", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://ns.example/hook"},
			},
		},
	}
	nsDefaultTP.Spec.Default = true

	repoNP := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-np", Namespace: "team-a"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "repo-hook", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://repo.example/hook"},
			},
		},
	}
	explicitNP := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "explicit-np", Namespace: "team-a"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "explicit-hook", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://explicit.example/hook"},
			},
		},
	}

	repoWithDefaults := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-with-defaults", Namespace: "team-a"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			Forge: &faberv1alpha1.ForgeConfig{
				Provider:       faberv1alpha1.ForgeProviderGitHub,
				Owner:          "acme",
				Repo:           "ops",
				TokenSecretRef: &faberv1alpha1.SecretKeyRef{Name: "gh-pat", Key: "token"},
			},
			DefaultModelProfileRef:         &faberv1alpha1.LocalObjectRef{Name: "repo-mp"},
			DefaultToolProfileRefs:         []faberv1alpha1.LocalObjectRef{{Name: "repo-tp"}},
			DefaultNotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "repo-np"}},
		},
	}

	// 1. Tier 0 zero-Git policy resolves ModelProfile, ToolProfile, and NotificationProfile from namespace defaults.
	tier0ZeroGit := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "tier0-zero-git", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetCertAndSecretWatch,
		},
	}

	// 2. Policy attached to repoWithDefaults uses repo defaults over namespace defaults.
	repoDefaultPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "uses-repo-defaults", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "repo-with-defaults"},
			SystemPrompt:  "Audit repo.",
		},
	}

	// 3. Policy with explicit refs overrides both repo defaults and namespace defaults.
	explicitPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "uses-explicit", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "repo-with-defaults"},
			Model: faberv1alpha1.ModelConfig{
				ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "explicit-mp"},
			},
			Tools: faberv1alpha1.ToolsConfig{
				ProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "explicit-tp"}},
			},
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "explicit-np"}},
			SystemPrompt:            "Explicit audit.",
		},
	}

	// 4. Policy with inline model endpoint and inline notifications skips namespace defaults for those kinds.
	inlinePol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "uses-inline", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Model: faberv1alpha1.ModelConfig{
				EndpointRef: &faberv1alpha1.ModelEndpointConfig{
					BaseURL:         "https://inline.example/v1",
					Protocol:        faberv1alpha1.ModelProtocolOpenAI,
					APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
				},
				Primary: "inline-model",
			},
			Notifications: []faberv1alpha1.NotificationTarget{
				{Name: "inline-hook", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://inline.example/hook"},
			},
			SystemPrompt: "Inline audit.",
		},
	}

	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}).
		WithObjects(
			llmSecret, ghSecret,
			nsDefaultMP, repoMP, explicitMP,
			nsDefaultTP, repoTP, explicitTP,
			nsDefaultNP, repoNP, explicitNP,
			repoWithDefaults,
			tier0ZeroGit, repoDefaultPol, explicitPol, inlinePol,
		).
		Build()

	rec := &MaintenancePolicyReconciler{Client: cl, Scheme: scheme}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "tier0-zero-git"}}); err != nil {
		t.Fatalf("Reconcile tier0-zero-git: %v", err)
	}
	var gotZeroGit faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "tier0-zero-git"}, &gotZeroGit); err != nil {
		t.Fatalf("Get tier0-zero-git: %v", err)
	}
	if !gotZeroGit.Status.Ready || gotZeroGit.Status.ModelProfile != "ns-default-mp" || gotZeroGit.Status.EffectiveModel != "ns-default-model" {
		t.Fatalf("unexpected tier0-zero-git status: %+v", gotZeroGit.Status)
	}

	effZeroGit, err := ResolveEffectivePolicyConfig(ctx, cl, nil, tier0ZeroGit)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicyConfig(tier0-zero-git): %v", err)
	}
	if effZeroGit.Model.ProfileName != "ns-default-mp" {
		t.Fatalf("zero-git model profile = %q, want ns-default-mp", effZeroGit.Model.ProfileName)
	}
	if !slices.Equal(effZeroGit.Tools.ProfileNames, []string{"ns-default-tp"}) {
		t.Fatalf("zero-git tool profiles = %v, want [ns-default-tp]", effZeroGit.Tools.ProfileNames)
	}
	if !slices.Equal(effZeroGit.Notifications.ProfileNames, []string{"ns-default-np"}) {
		t.Fatalf("zero-git notification profiles = %v, want [ns-default-np]", effZeroGit.Notifications.ProfileNames)
	}

	// Repo defaults beat namespace defaults.
	effRepo, err := ResolveEffectivePolicyConfig(ctx, cl, repoWithDefaults, repoDefaultPol)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicyConfig(uses-repo-defaults): %v", err)
	}
	if effRepo.Model.ProfileName != "repo-mp" {
		t.Fatalf("repo default model profile = %q, want repo-mp", effRepo.Model.ProfileName)
	}
	if !slices.Equal(effRepo.Tools.ProfileNames, []string{"repo-tp"}) {
		t.Fatalf("repo default tool profiles = %v, want [repo-tp]", effRepo.Tools.ProfileNames)
	}
	if !slices.Equal(effRepo.Notifications.ProfileNames, []string{"repo-np"}) {
		t.Fatalf("repo default notification profiles = %v, want [repo-np]", effRepo.Notifications.ProfileNames)
	}

	// Policy explicit refs override repo defaults and namespace defaults.
	effExplicit, err := ResolveEffectivePolicyConfig(ctx, cl, repoWithDefaults, explicitPol)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicyConfig(uses-explicit): %v", err)
	}
	if effExplicit.Model.ProfileName != "explicit-mp" {
		t.Fatalf("explicit model profile = %q, want explicit-mp", effExplicit.Model.ProfileName)
	}
	if !slices.Contains(effExplicit.Tools.ProfileNames, "explicit-tp") || slices.Contains(effExplicit.Tools.ProfileNames, "ns-default-tp") {
		t.Fatalf("explicit tool profiles = %v, expected explicit-tp and not ns-default-tp", effExplicit.Tools.ProfileNames)
	}
	if !slices.Contains(effExplicit.Notifications.ProfileNames, "explicit-np") || slices.Contains(effExplicit.Notifications.ProfileNames, "ns-default-np") {
		t.Fatalf("explicit notification profiles = %v, expected explicit-np and not ns-default-np", effExplicit.Notifications.ProfileNames)
	}

	// Inline model endpoint and inline notifications take precedence over namespace defaults.
	effInline, err := ResolveEffectivePolicyConfig(ctx, cl, nil, inlinePol)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicyConfig(uses-inline): %v", err)
	}
	if effInline.Model.ProfileName != "" || effInline.Model.Primary != "inline-model" {
		t.Fatalf("inline model = %+v, want inline-model without profile", effInline.Model)
	}
	if len(effInline.Notifications.Targets) != 1 || effInline.Notifications.Targets[0].Name != "inline-hook" {
		t.Fatalf("inline notifications = %+v, want only inline-hook", effInline.Notifications)
	}
}

func TestAmbiguousDefaultProfileFailsClosedAndConverges(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "team-a"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	mpZ := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "mp-zeta", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.ModelProfileSpec{
			Default: true,
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.example/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "model-z",
		},
	}
	mpA := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "mp-alpha", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.ModelProfileSpec{
			Default: true,
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.example/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "model-a",
		},
	}
	tpB := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "tp-beta", Namespace: "team-a", Generation: 1},
		Spec:       faberv1alpha1.ToolProfileSpec{Default: true},
	}
	tpA := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "tp-alpha", Namespace: "team-a", Generation: 1},
		Spec:       faberv1alpha1.ToolProfileSpec{Default: true},
	}
	npB := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "np-beta", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Default: true,
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "hook-b", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://b.example/hook"},
			},
		},
	}
	npA := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "np-alpha", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Default: true,
			Targets: []faberv1alpha1.NotificationTarget{
				{Name: "hook-a", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://a.example/hook"},
			},
		},
	}

	affectedPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "uses-default", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetCertAndSecretWatch,
		},
	}
	explicitPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "uses-explicit", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset: faberv1alpha1.PolicyPresetCertAndSecretWatch,
			Model: faberv1alpha1.ModelConfig{
				ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "mp-alpha"},
			},
			Tools: faberv1alpha1.ToolsConfig{
				ProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "tp-alpha"}},
			},
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "np-alpha"}},
		},
	}

	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(
			&faberv1alpha1.ModelProfile{},
			&faberv1alpha1.ToolProfile{},
			&faberv1alpha1.NotificationProfile{},
			&faberv1alpha1.MaintenancePolicy{},
		).
		WithObjects(llmSecret, mpZ, mpA, tpB, tpA, npB, npA, affectedPol, explicitPol).
		Build()

	// 1. Conflicting ModelProfile, ToolProfile, and NotificationProfile reconcilers all mark Ready=False AmbiguousDefaultProfile with sorted names.
	mpRec := &ModelProfileReconciler{Client: cl, Scheme: scheme}
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "mp-alpha"}}); err != nil {
		t.Fatalf("Reconcile mp-alpha: %v", err)
	}
	var gotMP faberv1alpha1.ModelProfile
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "mp-alpha"}, &gotMP); err != nil {
		t.Fatalf("Get mp-alpha: %v", err)
	}
	cond := meta.FindStatusCondition(gotMP.Status.Conditions, conditionTypeReady)
	if gotMP.Status.Ready || cond == nil || cond.Reason != reasonAmbiguousDefaultProfile || !strings.Contains(cond.Message, "mp-alpha, mp-zeta") {
		t.Fatalf("mp-alpha status = %+v, want Ready=false Reason=AmbiguousDefaultProfile listing sorted names", gotMP.Status)
	}

	tpRec := &ToolProfileReconciler{Client: cl, Scheme: scheme}
	if _, err := tpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "tp-beta"}}); err != nil {
		t.Fatalf("Reconcile tp-beta: %v", err)
	}
	var gotTP faberv1alpha1.ToolProfile
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "tp-beta"}, &gotTP); err != nil {
		t.Fatalf("Get tp-beta: %v", err)
	}
	cond = meta.FindStatusCondition(gotTP.Status.Conditions, conditionTypeReady)
	if gotTP.Status.Ready || cond == nil || cond.Reason != reasonAmbiguousDefaultProfile || !strings.Contains(cond.Message, "tp-alpha, tp-beta") {
		t.Fatalf("tp-beta status = %+v, want Ready=false Reason=AmbiguousDefaultProfile listing sorted names", gotTP.Status)
	}

	npRec := &NotificationProfileReconciler{Client: cl, Scheme: scheme}
	if _, err := npRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "np-beta"}}); err != nil {
		t.Fatalf("Reconcile np-beta: %v", err)
	}
	var gotNP faberv1alpha1.NotificationProfile
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "np-beta"}, &gotNP); err != nil {
		t.Fatalf("Get np-beta: %v", err)
	}
	cond = meta.FindStatusCondition(gotNP.Status.Conditions, conditionTypeReady)
	if gotNP.Status.Ready || cond == nil || cond.Reason != reasonAmbiguousDefaultProfile || !strings.Contains(cond.Message, "np-alpha, np-beta") {
		t.Fatalf("np-beta status = %+v, want Ready=false Reason=AmbiguousDefaultProfile listing sorted names", gotNP.Status)
	}

	// 2. Affected MaintenancePolicy fails closed with AmbiguousDefaultProfile while explicit policy remains Ready=true.
	polRec := &MaintenancePolicyReconciler{Client: cl, Scheme: scheme}
	if _, err := polRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "uses-default"}}); err != nil {
		t.Fatalf("Reconcile uses-default: %v", err)
	}
	var gotAffected faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "uses-default"}, &gotAffected); err != nil {
		t.Fatalf("Get uses-default: %v", err)
	}
	cond = meta.FindStatusCondition(gotAffected.Status.Conditions, conditionTypeReady)
	if gotAffected.Status.Ready || cond == nil || cond.Reason != reasonAmbiguousDefaultProfile || !strings.Contains(cond.Message, "mp-alpha, mp-zeta") {
		t.Fatalf("uses-default status = %+v, want Ready=false AmbiguousDefaultProfile listing mp-alpha, mp-zeta", gotAffected.Status)
	}

	if _, err := polRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "uses-explicit"}}); err != nil {
		t.Fatalf("Reconcile uses-explicit: %v", err)
	}
	var gotExplicit faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "uses-explicit"}, &gotExplicit); err != nil {
		t.Fatalf("Get uses-explicit: %v", err)
	}
	if !gotExplicit.Status.Ready {
		t.Fatalf("uses-explicit should stay Ready=true despite conflicting defaults, got %+v", gotExplicit.Status)
	}

	// 3. Resolve all three conflicts by toggling duplicates off -> profiles and affected policy converge to Ready=true.
	mpZ.Spec.Default = false
	if err := cl.Update(ctx, mpZ); err != nil {
		t.Fatalf("Update mp-zeta: %v", err)
	}
	gotTP.Spec.Default = false
	if err := cl.Update(ctx, &gotTP); err != nil {
		t.Fatalf("Update tp-beta: %v", err)
	}
	gotNP.Spec.Default = false
	if err := cl.Update(ctx, &gotNP); err != nil {
		t.Fatalf("Update np-beta: %v", err)
	}
	if _, err := mpRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "mp-alpha"}}); err != nil {
		t.Fatalf("Reconcile mp-alpha after fix: %v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "mp-alpha"}, &gotMP); err != nil {
		t.Fatalf("Get mp-alpha after fix: %v", err)
	}
	if !gotMP.Status.Ready {
		t.Fatalf("mp-alpha should converge to Ready=true, got %+v", gotMP.Status)
	}

	if _, err := polRec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "uses-default"}}); err != nil {
		t.Fatalf("Reconcile uses-default after fix: %v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "uses-default"}, &gotAffected); err != nil {
		t.Fatalf("Get uses-default after fix: %v", err)
	}
	if !gotAffected.Status.Ready || gotAffected.Status.ModelProfile != "mp-alpha" {
		t.Fatalf("uses-default should converge to Ready=true with mp-alpha, got %+v", gotAffected.Status)
	}
}

func TestDefaultProfileWatchFanOutAndSiblingPredicate(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	mp1 := &faberv1alpha1.ModelProfile{ObjectMeta: metav1.ObjectMeta{Name: "mp-1", Namespace: "team-a"}, Spec: faberv1alpha1.ModelProfileSpec{Default: true}}
	mp2 := &faberv1alpha1.ModelProfile{ObjectMeta: metav1.ObjectMeta{Name: "mp-2", Namespace: "team-a"}}
	mpOtherNS := &faberv1alpha1.ModelProfile{ObjectMeta: metav1.ObjectMeta{Name: "mp-other", Namespace: "team-b"}, Spec: faberv1alpha1.ModelProfileSpec{Default: true}}

	tp1 := &faberv1alpha1.ToolProfile{ObjectMeta: metav1.ObjectMeta{Name: "tp-1", Namespace: "team-a"}, Spec: faberv1alpha1.ToolProfileSpec{Default: true}}
	np1 := &faberv1alpha1.NotificationProfile{ObjectMeta: metav1.ObjectMeta{Name: "np-1", Namespace: "team-a"}, Spec: faberv1alpha1.NotificationProfileSpec{Default: true}}

	polA := &faberv1alpha1.MaintenancePolicy{ObjectMeta: metav1.ObjectMeta{Name: "pol-a", Namespace: "team-a"}}
	polB := &faberv1alpha1.MaintenancePolicy{ObjectMeta: metav1.ObjectMeta{Name: "pol-b", Namespace: "team-a"}}
	polOtherNS := &faberv1alpha1.MaintenancePolicy{ObjectMeta: metav1.ObjectMeta{Name: "pol-other", Namespace: "team-b"}}

	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(mp1, mp2, mpOtherNS, tp1, np1, polA, polB, polOtherNS).
		Build()

	polRec := &MaintenancePolicyReconciler{Client: cl, Scheme: scheme}
	for name, reqs := range map[string][]ctrl.Request{
		"ModelProfile":        polRec.enqueuePoliciesForModelProfile(ctx, mp2),
		"ToolProfile":         polRec.enqueuePoliciesForToolProfile(ctx, tp1),
		"NotificationProfile": polRec.enqueuePoliciesForNotificationProfile(ctx, np1),
	} {
		var got []string
		for _, r := range reqs {
			got = append(got, r.Namespace+"/"+r.Name)
		}
		slices.Sort(got)
		want := []string{"team-a/pol-a", "team-a/pol-b"}
		if !slices.Equal(got, want) {
			t.Fatalf("%s fan-out = %v, want %v", name, got, want)
		}
	}

	mpRec := &ModelProfileReconciler{Client: cl, Scheme: scheme}
	siblings := mpRec.enqueueSiblingModelProfiles(ctx, mp1)
	if len(siblings) != 1 || siblings[0].Name != "mp-2" {
		t.Fatalf("enqueueSiblingModelProfiles = %+v, want [team-a/mp-2]", siblings)
	}

	pred := defaultTogglePredicate(func(obj client.Object) bool {
		mp, ok := obj.(*faberv1alpha1.ModelProfile)
		return ok && mp.Spec.Default
	})
	if !pred.Create(event.CreateEvent{Object: mp1}) {
		t.Fatal("expected Create with default=true to match predicate")
	}
	if pred.Create(event.CreateEvent{Object: mp2}) {
		t.Fatal("expected Create with default=false not to match predicate")
	}
	if !pred.Delete(event.DeleteEvent{Object: mp1}) {
		t.Fatal("expected Delete with default=true to match predicate")
	}
	if pred.Update(event.UpdateEvent{ObjectOld: mp1, ObjectNew: mp1.DeepCopy()}) {
		t.Fatal("expected status-only Update with unchanged spec.default not to match predicate")
	}
	if !pred.Update(event.UpdateEvent{ObjectOld: mp1, ObjectNew: mp2}) {
		t.Fatal("expected Update toggling spec.default to match predicate")
	}
}

func TestMaintenancePolicyWatchNamespaceAndNamespacedRBACPreflight(t *testing.T) {
	ctx := context.Background()
	scheme := newControllerScheme(t)

	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "kustomize.toolkit.fluxcd.io", Version: "v1"},
		{Group: "helm.toolkit.fluxcd.io", Version: "v2"},
	})
	mapper.Add(schema.GroupVersionKind{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Kind: "Kustomization"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"}, meta.RESTScopeNamespace)

	llmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "llm-key", Namespace: "team-a"},
		Data:       map[string][]byte{"apiKey": []byte("sk-test")},
	}
	mp := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-model", Namespace: "team-a"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Default: true,
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:         "https://api.example/v1",
				Protocol:        faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{Name: "llm-key", Key: "apiKey"},
			},
			Primary: "deepseek-flash",
		},
	}

	clusterWideTriggerPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-watch-pol", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt: "Watch Flux.",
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
	unwatchedTriggerPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "unwatched-pol", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt: "Watch other team.",
			Triggers: []faberv1alpha1.TriggerSpec{
				{
					Name: "flux-team-c",
					Kubernetes: &faberv1alpha1.KubernetesTrigger{
						APIVersion: "kustomize.toolkit.fluxcd.io/v1",
						Kind:       "Kustomization",
						Namespaces: []string{"team-c"},
						Match:      `event.type == "Modified"`,
					},
				},
			},
		},
	}
	watchedPol := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "watched-pol", Namespace: "team-a", Generation: 1},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			SystemPrompt: "Watch team-a.",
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
			Tools: faberv1alpha1.ToolsConfig{
				Kubernetes: []faberv1alpha1.K8sToolScope{
					{
						APIGroups: []string{""},
						Resources: []string{"pods"},
						Verbs:     []faberv1alpha1.K8sReadVerb{faberv1alpha1.K8sReadVerbGet, faberv1alpha1.K8sReadVerbList},
					},
				},
			},
		},
	}

	cl := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&faberv1alpha1.MaintenancePolicy{}).
		WithObjects(llmSecret, mp, clusterWideTriggerPol, unwatchedTriggerPol, watchedPol).
		Build()

	// RBAC checker only allows namespaced checks in team-a and team-b (denies cluster-wide empty namespace).
	rbacChecker := &stubRBACChecker{
		allow: map[string]bool{
			"team-a:/pods/get":  true,
			"team-a:/pods/list": true,
			"team-b:/pods/get":  true,
			"team-b:/pods/list": true,
		},
	}
	rec := &MaintenancePolicyReconciler{
		Client:          cl,
		Scheme:          scheme,
		RESTMapper:      mapper,
		RBACChecker:     rbacChecker,
		WatchNamespaces: []string{"team-a", "team-b"},
	}

	// 1. Cluster-wide trigger is refused with Ready=False, Reason: NamespaceNotWatched.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "cluster-watch-pol"}}); err != nil {
		t.Fatalf("Reconcile cluster-watch-pol: %v", err)
	}
	var gotCW faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "cluster-watch-pol"}, &gotCW); err != nil {
		t.Fatalf("Get cluster-watch-pol: %v", err)
	}
	cond := meta.FindStatusCondition(gotCW.Status.Conditions, conditionTypeReady)
	if gotCW.Status.Ready || cond == nil || cond.Reason != reasonNamespaceNotWatched {
		t.Fatalf("cluster-watch-pol status = %+v, want Ready=false Reason=NamespaceNotWatched", gotCW.Status)
	}

	// 2. Unwatched namespace trigger is refused with Ready=False, Reason: NamespaceNotWatched.
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "unwatched-pol"}}); err != nil {
		t.Fatalf("Reconcile unwatched-pol: %v", err)
	}
	var gotUW faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "unwatched-pol"}, &gotUW); err != nil {
		t.Fatalf("Get unwatched-pol: %v", err)
	}
	cond = meta.FindStatusCondition(gotUW.Status.Conditions, conditionTypeReady)
	if gotUW.Status.Ready || cond == nil || cond.Reason != reasonNamespaceNotWatched || !strings.Contains(cond.Message, "team-c") {
		t.Fatalf("unwatched-pol status = %+v, want Ready=false Reason=NamespaceNotWatched mentioning team-c", gotUW.Status)
	}

	// 3. Watched trigger passes and RBAC pre-flight checks ONLY inside watched namespaces (zero cluster-scoped checks).
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "watched-pol"}}); err != nil {
		t.Fatalf("Reconcile watched-pol: %v", err)
	}
	var gotOK faberv1alpha1.MaintenancePolicy
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "watched-pol"}, &gotOK); err != nil {
		t.Fatalf("Get watched-pol: %v", err)
	}
	if !gotOK.Status.Ready {
		t.Fatalf("watched-pol should be Ready=true under namespaced RBAC, got %+v", gotOK.Status)
	}
	if len(rbacChecker.calls) != 4 {
		t.Fatalf("expected 4 namespaced RBAC checks (team-a and team-b x get/list), got %v", rbacChecker.calls)
	}
	for _, call := range rbacChecker.calls {
		if !strings.HasPrefix(call, "team-a:") && !strings.HasPrefix(call, "team-b:") {
			t.Fatalf("unexpected cluster-scoped RBAC check %q under --watch-namespace", call)
		}
	}

	// 4. Denying RBAC in one watched namespace surfaces Ready=False, Reason: MissingRBAC with namespace detail.
	rec.RBACChecker = &stubRBACChecker{
		allow: map[string]bool{
			"team-a:/pods/get":  true,
			"team-a:/pods/list": true,
			"team-b:/pods/get":  true,
			"team-b:/pods/list": false,
		},
	}
	if _, err := rec.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "watched-pol"}}); err != nil {
		t.Fatalf("Reconcile watched-pol missing namespaced RBAC: %v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "watched-pol"}, &gotOK); err != nil {
		t.Fatalf("Get watched-pol after deny: %v", err)
	}
	cond = meta.FindStatusCondition(gotOK.Status.Conditions, conditionTypeReady)
	if gotOK.Status.Ready || cond == nil || cond.Reason != reasonMissingRBAC || !strings.Contains(cond.Message, "team-b") {
		t.Fatalf("watched-pol status = %+v, want Ready=false Reason=MissingRBAC mentioning team-b", gotOK.Status)
	}
}
