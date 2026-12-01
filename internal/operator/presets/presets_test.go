package presets_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	sigsyaml "sigs.k8s.io/yaml"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/operator/presets"
	"github.com/faberops/faber/internal/operator/trigger"
)

func TestBuiltinPresetsValidAndRenderable(t *testing.T) {
	celEval, err := trigger.NewCELEvaluator()
	if err != nil {
		t.Fatalf("NewCELEvaluator: %v", err)
	}

	all := presets.List()
	if len(all) != 5 {
		t.Fatalf("len(List()) = %d, want 5", len(all))
	}

	wantNames := []faberv1alpha1.PolicyPreset{
		faberv1alpha1.PolicyPresetCertAndSecretWatch,
		faberv1alpha1.PolicyPresetFluxFailureFixer,
		faberv1alpha1.PolicyPresetArgoCDSyncFixer,
		faberv1alpha1.PolicyPresetOpsHygiene,
		faberv1alpha1.PolicyPresetRenovateCochangeFixer,
	}

	for i, want := range wantNames {
		if all[i].Name != want {
			t.Fatalf("List()[%d].Name = %q, want %q", i, all[i].Name, want)
		}
		p, ok := presets.Get(want)
		if !ok {
			t.Fatalf("Get(%q) returned false", want)
		}
		if strings.TrimSpace(p.Title) == "" || strings.TrimSpace(p.Description) == "" {
			t.Fatalf("preset %q missing title or description", want)
		}
		if strings.TrimSpace(p.DefaultSpec.SystemPrompt) == "" {
			t.Fatalf("preset %q missing systemPrompt", want)
		}
		if err := faberv1alpha1.ValidateK8sToolScopes(p.DefaultSpec.Tools.Kubernetes); err != nil {
			t.Fatalf("preset %q invalid k8s tool scopes: %v", want, err)
		}
		if err := celEval.ValidateDedupeKey(p.DefaultSpec.Policy.DedupeKey); err != nil {
			t.Fatalf("preset %q invalid dedupeKey CEL: %v", want, err)
		}
		for ti, trig := range p.DefaultSpec.Triggers {
			if trig.Cron != nil {
				if _, err := trigger.ParseCronSchedule(trig.Cron.Schedule, trig.Cron.TimeZone); err != nil {
					t.Fatalf("preset %q trigger[%d] cron invalid: %v", want, ti, err)
				}
			}
			if trig.Webhook != nil {
				if err := celEval.ValidateMatch(trig.Webhook.Match); err != nil {
					t.Fatalf("preset %q trigger[%d] webhook match invalid: %v", want, ti, err)
				}
				if err := celEval.ValidateInput(trig.Webhook.Input); err != nil {
					t.Fatalf("preset %q trigger[%d] webhook input invalid: %v", want, ti, err)
				}
			}
			if trig.Kubernetes != nil {
				if err := trigger.ValidateKubernetesTrigger(trig.Kubernetes, nil, celEval); err != nil {
					t.Fatalf("preset %q trigger[%d] kubernetes invalid: %v", want, ti, err)
				}
			}
		}
		pol := &faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: string(want), Namespace: "faber"},
			Spec:       p.DefaultSpec,
		}
		outSchema, routes := faberv1alpha1.ResolveEffectiveOutputSchemaAndRoutes(pol)
		if _, err := schema.Compile(outSchema); err != nil {
			t.Fatalf("preset %q outputSchema invalid: %v", want, err)
		}
		for ri, route := range routes {
			if err := celEval.ValidateRouteWhen(route.When); err != nil {
				t.Fatalf("preset %q route[%d] invalid: %v", want, ri, err)
			}
		}
		var timeout time.Duration
		if p.DefaultSpec.Limits.Timeout != nil {
			timeout = p.DefaultSpec.Limits.Timeout.Duration
		}
		if _, err := governor.ConfigFromLimits(governor.LimitsSpec{
			MaxSteps:        p.DefaultSpec.Limits.MaxSteps,
			MaxInputTokens:  p.DefaultSpec.Limits.MaxInputTokens,
			MaxOutputTokens: p.DefaultSpec.Limits.MaxOutputTokens,
			MaxCostUSD:      p.DefaultSpec.Limits.MaxCostUSD,
			Timeout:         timeout,
			ToolOutputBytes: p.DefaultSpec.Limits.ToolOutputBytes,
		}); err != nil {
			t.Fatalf("preset %q limits invalid: %v", want, err)
		}

		// Verify minimal and expanded YAML round-trip cleanly with strict unmarshaling.
		for _, expanded := range []bool{false, true} {
			repo := "cluster-gitops"
			if p.Tier == 0 {
				repo = ""
			}
			rendered, err := presets.RenderYAML(want, presets.RenderOptions{
				Namespace: "faber",
				Repo:      repo,
				Expanded:  expanded,
			})
			if err != nil {
				t.Fatalf("RenderYAML(%q, expanded=%t): %v", want, expanded, err)
			}
			var decoded faberv1alpha1.MaintenancePolicy
			if err := sigsyaml.UnmarshalStrict([]byte(rendered), &decoded); err != nil {
				t.Fatalf("UnmarshalStrict(%q, expanded=%t): %v\n%s", want, expanded, err, rendered)
			}
			if !expanded && decoded.Spec.Preset != want {
				t.Fatalf("minimal render %q missing spec.preset, got %q", want, decoded.Spec.Preset)
			}
			if expanded && decoded.Spec.Preset != "" {
				t.Fatalf("expanded render %q should omit spec.preset, got %q", want, decoded.Spec.Preset)
			}
			if !expanded && p.Tier == 0 && strings.Contains(rendered, "repositoryRef") {
				t.Fatalf("Tier 0 minimal render without --repo should omit repositoryRef:\n%s", rendered)
			}
		}
	}
}

func TestExpandPolicySpecOverridesAndIdempotency(t *testing.T) {
	base := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "my-flux-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset:        faberv1alpha1.PolicyPresetFluxFailureFixer,
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Limits: faberv1alpha1.RunLimits{
				MaxCostUSD: "0.35",
			},
			Tools: faberv1alpha1.ToolsConfig{
				ProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "observability-readonly"}},
				Sandbox: &faberv1alpha1.SandboxToolConfig{
					Enabled:            true,
					ValidationCommands: []string{"kubeconform -strict kubernetes/apps"},
				},
			},
			DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
				AllowPaths: []string{"clusters/prod/**"},
			},
			Notifications: []faberv1alpha1.NotificationTarget{
				{Name: "ops-webhook", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://hooks.example.com/faber"},
			},
		},
	}

	expanded, err := presets.ExpandPolicy(base)
	if err != nil {
		t.Fatalf("ExpandPolicy: %v", err)
	}
	if expanded.Spec.Preset != faberv1alpha1.PolicyPresetFluxFailureFixer {
		t.Fatalf("Preset = %q, want flux-failure-fixer", expanded.Spec.Preset)
	}
	if expanded.Spec.SystemPrompt == "" {
		t.Fatal("expected preset systemPrompt populated")
	}
	if len(expanded.Spec.Triggers) != 2 {
		t.Fatalf("len(Triggers) = %d, want 2", len(expanded.Spec.Triggers))
	}
	if expanded.Spec.Limits.MaxCostUSD != "0.35" || expanded.Spec.Limits.MaxSteps != 30 {
		t.Fatalf("unexpected merged limits: %+v", expanded.Spec.Limits)
	}
	if len(expanded.Spec.Tools.ProfileRefs) != 1 || expanded.Spec.Tools.ProfileRefs[0].Name != "observability-readonly" {
		t.Fatalf("expected ProfileRefs preserved: %+v", expanded.Spec.Tools.ProfileRefs)
	}
	if len(expanded.Spec.Tools.Kubernetes) != 3 {
		t.Fatalf("expected preset Kubernetes scopes retained when only ProfileRefs set, got %d", len(expanded.Spec.Tools.Kubernetes))
	}
	if expanded.Spec.Tools.Sandbox == nil || len(expanded.Spec.Tools.Sandbox.ValidationCommands) != 1 || len(expanded.Spec.Tools.Sandbox.ValidationProfiles) != 0 {
		t.Fatalf("expected explicit ValidationCommands to replace preset ValidationProfiles: %+v", expanded.Spec.Tools.Sandbox)
	}
	if expanded.Spec.DiffPolicy == nil || len(expanded.Spec.DiffPolicy.AllowPaths) != 1 || expanded.Spec.DiffPolicy.AllowPaths[0] != "clusters/prod/**" {
		t.Fatalf("expected explicit AllowPaths override: %+v", expanded.Spec.DiffPolicy)
	}
	if expanded.Spec.DiffPolicy.MaxChangedFiles == nil || *expanded.Spec.DiffPolicy.MaxChangedFiles != 5 {
		t.Fatalf("expected preset MaxChangedFiles retained: %+v", expanded.Spec.DiffPolicy)
	}
	if len(expanded.Spec.Notifications) != 1 {
		t.Fatalf("expected explicit Notifications preserved: %+v", expanded.Spec.Notifications)
	}

	// Idempotency check: expanding an already-expanded policy produces an identical spec.
	expandedTwice, err := presets.ExpandPolicy(expanded)
	if err != nil {
		t.Fatalf("second ExpandPolicy: %v", err)
	}
	if !reflect.DeepEqual(expanded.Spec, expandedTwice.Spec) {
		t.Fatalf("ExpandPolicy is not idempotent:\nfirst:  %+v\nsecond: %+v", expanded.Spec, expandedTwice.Spec)
	}

	// Unknown preset fails cleanly.
	if _, err := presets.ExpandPolicySpec(faberv1alpha1.MaintenancePolicySpec{Preset: "does-not-exist"}); err == nil {
		t.Fatal("expected error for unknown preset")
	}
}

func TestRenderHelmRBACValues(t *testing.T) {
	p, ok := presets.Get(faberv1alpha1.PolicyPresetCertAndSecretWatch)
	if !ok {
		t.Fatal("missing cert-and-secret-watch preset")
	}
	out := presets.RenderHelmRBACValues(p.RBACRules)
	for _, want := range []string{"rbac:", "extraClusterRules:", "external-secrets.io", "externalsecrets", "cert-manager.io", "certificates"} {
		if !strings.Contains(out, want) {
			t.Fatalf("RenderHelmRBACValues missing %q:\n%s", want, out)
		}
	}
	if got := presets.RenderHelmRBACValues(nil); got != "" {
		t.Fatalf("expected empty string for nil rules, got %q", got)
	}
}

func TestExpandTemplateAndResolvePolicyPrecedence(t *testing.T) {
	maxFiles := int32(8)
	tmpl := &faberv1alpha1.PolicyTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "org-flux", Namespace: "faber"},
		Spec: faberv1alpha1.PolicyTemplateSpec{
			Description: "Org Flux template extending built-in preset",
			Preset:      faberv1alpha1.PolicyPresetFluxFailureFixer,
			Model: faberv1alpha1.ModelConfig{
				ProfileRef: &faberv1alpha1.LocalObjectRef{Name: "tmpl-model"},
			},
			Limits: faberv1alpha1.RunLimits{
				MaxSteps:   40,
				MaxCostUSD: "0.30",
			},
			DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
				MaxChangedFiles: &maxFiles,
			},
			NotificationProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "org-notifs"}},
			Notifications: []faberv1alpha1.NotificationTarget{
				{Name: "ops", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://tmpl.example/ops"},
			},
		},
	}

	expandedTmpl, err := presets.ExpandTemplate(tmpl)
	if err != nil {
		t.Fatalf("ExpandTemplate: %v", err)
	}
	if strings.TrimSpace(expandedTmpl.Spec.SystemPrompt) == "" {
		t.Fatal("expected ExpandTemplate to inherit preset systemPrompt")
	}
	if expandedTmpl.Spec.Limits.MaxSteps != 40 || expandedTmpl.Spec.Limits.MaxCostUSD != "0.30" {
		t.Fatalf("expected template limit overrides, got %+v", expandedTmpl.Spec.Limits)
	}
	if expandedTmpl.Spec.DiffPolicy == nil || *expandedTmpl.Spec.DiffPolicy.MaxChangedFiles != 8 {
		t.Fatalf("expected template diffPolicy override, got %+v", expandedTmpl.Spec.DiffPolicy)
	}

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-flux", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			TemplateRef:   &faberv1alpha1.LocalObjectRef{Name: "org-flux"},
			RepositoryRef: faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			Limits: faberv1alpha1.RunLimits{
				MaxCostUSD: "0.45",
			},
			Notifications: []faberv1alpha1.NotificationTarget{
				{Name: "ops", Type: faberv1alpha1.NotificationTargetWebhook, URL: "https://policy.example/ops"},
			},
		},
	}

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tmpl, policy).Build()

	resolved, loadedTmpl, err := presets.ResolvePolicy(context.Background(), cl, policy)
	if err != nil {
		t.Fatalf("ResolvePolicy: %v", err)
	}
	if loadedTmpl == nil || loadedTmpl.Spec.Preset != faberv1alpha1.PolicyPresetFluxFailureFixer {
		t.Fatalf("expected expanded template with preset flux-failure-fixer, got %+v", loadedTmpl)
	}
	if resolved.Spec.Preset != "" {
		t.Fatalf("expected resolved policy Preset empty when TemplateRef set, got %q", resolved.Spec.Preset)
	}
	if resolved.Spec.Model.ProfileRef == nil || resolved.Spec.Model.ProfileRef.Name != "tmpl-model" {
		t.Fatalf("expected template model.profileRef inherited, got %+v", resolved.Spec.Model)
	}
	if resolved.Spec.Limits.MaxSteps != 40 || resolved.Spec.Limits.MaxCostUSD != "0.45" {
		t.Fatalf("expected preset -> template -> policy limits merge, got %+v", resolved.Spec.Limits)
	}
	if len(resolved.Spec.Triggers) == 0 {
		t.Fatal("expected compiled-in preset triggers inherited via PolicyTemplate")
	}
	if len(resolved.Spec.Notifications) != 1 || resolved.Spec.Notifications[0].URL != "https://policy.example/ops" {
		t.Fatalf("expected policy inline notification override, got %+v", resolved.Spec.Notifications)
	}

	resolvedTwice, _, err := presets.ResolvePolicy(context.Background(), cl, resolved)
	if err != nil {
		t.Fatalf("second ResolvePolicy: %v", err)
	}
	if !reflect.DeepEqual(resolved.Spec, resolvedTwice.Spec) {
		t.Fatalf("ResolvePolicy is not idempotent:\nfirst:  %+v\nsecond: %+v", resolved.Spec, resolvedTwice.Spec)
	}

	conflict := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			Preset:      faberv1alpha1.PolicyPresetCertAndSecretWatch,
			TemplateRef: &faberv1alpha1.LocalObjectRef{Name: "org-flux"},
		},
	}
	if _, _, err := presets.ResolvePolicy(context.Background(), cl, conflict); err == nil {
		t.Fatal("expected error when both preset and templateRef are set")
	}
}
