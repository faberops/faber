package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/effective"
)

func TestAdaptV1Alpha1ToEffectiveAutomationNilInputs(t *testing.T) {
	t.Parallel()

	if got := AdaptV1Alpha1ToEffectiveAutomation(nil, nil); got != nil {
		t.Fatalf("AdaptV1Alpha1ToEffectiveAutomation(nil, nil) = %+v, want nil", got)
	}
	if got := AdaptV1Alpha1ToEffectiveAutomation(&EffectivePolicyConfig{}, nil); got != nil {
		t.Fatalf("AdaptV1Alpha1ToEffectiveAutomation(empty, nil) = %+v, want nil", got)
	}
}

func TestResolveEffectivePolicyConfigPopulatesEffectiveAutomation(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := faberv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	minRep := int32(1)
	maxRep := int32(4)
	maxFiles := int32(4)
	maxLines := int32(120)

	mp := &faberv1alpha1.ModelProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "default-llm", Namespace: "faber"},
		Spec: faberv1alpha1.ModelProfileSpec{
			Default: true,
			Endpoint: faberv1alpha1.ModelEndpointConfig{
				BaseURL:  "http://litellm.ai.svc.cluster.local:4000/v1",
				Protocol: faberv1alpha1.ModelProtocolOpenAI,
				APIKeySecretRef: faberv1alpha1.SecretKeyRef{
					Name: "faber-llm",
					Key:  "api-key",
				},
			},
			Primary:         "deepseek-v4.1-flash",
			Fallback:        "MiniMax-M3.1-Flash",
			Verifier:        "gemini-4-neon",
			MaxOutputTokens: 4096,
			DefaultLimits: &faberv1alpha1.RunLimits{
				MaxSteps:       15,
				MaxInputTokens: 120000,
				MaxCostUSD:     "0.30",
				Timeout:        &metav1.Duration{Duration: 3 * time.Minute},
			},
		},
	}

	tp := &faberv1alpha1.ToolProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "ops-tools", Namespace: "faber"},
		Spec: faberv1alpha1.ToolProfileSpec{
			Default: true,
			MCP: []faberv1alpha1.MCPServerConfig{
				{
					Name:       "prometheus",
					URL:        "http://prometheus-mcp:8080/mcp",
					AllowTools: []string{"query_range"},
				},
			},
			Kubernetes: []faberv1alpha1.K8sToolScope{
				{
					Namespaces: []string{"media"},
					APIGroups:  []string{"", "apps"},
					Resources:  []string{"pods", "deployments"},
				},
				{
					Cluster:    "eu-west-1",
					Namespaces: []string{"payments"},
					APIGroups:  []string{"apps"},
					Resources:  []string{"deployments"},
				},
			},
			TargetClusterRefs: []faberv1alpha1.ObjectRef{
				{Name: "eu-west-1", Namespace: "faber"},
				{Name: "us-east-1", Namespace: "fleet-system"},
			},
			Sandbox: &faberv1alpha1.SandboxVariantConfig{
				Variant: "security",
				TemplateRef: &faberv1alpha1.ObjectRef{
					Name:      "faber-validator-security",
					Namespace: "faber",
				},
			},
		},
	}

	np := &faberv1alpha1.NotificationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "matrix-default", Namespace: "faber"},
		Spec: faberv1alpha1.NotificationProfileSpec{
			Default: true,
			Targets: []faberv1alpha1.NotificationTarget{
				{
					Name:   "ops-room",
					Type:   faberv1alpha1.NotificationTargetMatrix,
					URL:    "https://matrix.example.com",
					RoomID: "!ops:example.com",
					SecretRef: &faberv1alpha1.SecretKeyRef{
						Name: "matrix-secret",
						Key:  "token",
					},
					Events: []faberv1alpha1.NotificationEvent{
						faberv1alpha1.NotificationEventPROpened,
						faberv1alpha1.NotificationEventWaitingApproval,
					},
				},
			},
		},
	}

	ap := &faberv1alpha1.ActionProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "bounded-actions", Namespace: "faber"},
		Spec: faberv1alpha1.ActionProfileSpec{
			TrustMode: faberv1alpha1.TrustModeAITL,
			ChangeFreeze: &faberv1alpha1.ChangeFreezeConfig{
				Windows: []faberv1alpha1.ChangeFreezeWindow{
					{
						Name:       "weekend-freeze",
						DaysOfWeek: []string{"Sat", "Sun"},
						StartHour:  0,
						EndHour:    23,
						Timezone:   "Europe/Warsaw",
						Mode:       faberv1alpha1.ChangeFreezeModeDowngradeToHITL,
					},
				},
			},
			OpenPR: &faberv1alpha1.OpenPRActionConfig{
				Draft:     true,
				AutoMerge: false,
				PushToPR: &faberv1alpha1.PushToPRActionConfig{
					Enabled:        true,
					AllowedAuthors: []string{"renovate[bot]"},
				},
			},
			K8sAction: &faberv1alpha1.K8sActionConfig{
				Enabled:           true,
				AllowedOperations: []faberv1alpha1.K8sActionOperation{faberv1alpha1.K8sActionOperationRolloutRestart, faberv1alpha1.K8sActionOperationDeletePod},
				AllowedNamespaces: []string{"media"},
				AllowedKinds:      []string{"Deployment", "Pod"},
				MaxTargets:        2,
				MinReplicas:       &minRep,
				MaxReplicas:       &maxRep,
			},
			PostCheck: &faberv1alpha1.PostCheckConfig{
				Enabled:   true,
				Delay:     &metav1.Duration{Duration: 30 * time.Second},
				Timeout:   &metav1.Duration{Duration: 2 * time.Minute},
				OnFailure: faberv1alpha1.PostCheckFailureRollbackAndDemote,
			},
			Webhook: &faberv1alpha1.WebhookActionConfig{
				Enabled:        true,
				URL:            "https://hooks.example.com/faber",
				Method:         "POST",
				HMACHeader:     "X-Faber-Signature-256",
				CloudEventType: "dev.faberops.action",
				SecretRef:      &faberv1alpha1.SecretKeyRef{Name: "webhook-hmac", Key: "secret"},
			},
			Approvers: &faberv1alpha1.OwnerACLConfig{
				Users:                   []string{"jan@example.com"},
				Groups:                  []string{"sre"},
				RequireDistinctApprover: true,
				MinApprovals:            2,
			},
		},
	}

	repo := &faberv1alpha1.GitOpsRepository{
		ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
		Spec: faberv1alpha1.GitOpsRepositorySpec{
			GitHub: &faberv1alpha1.GitHubConfig{
				Owner:          "janpuc",
				Repo:           "home-ops",
				DefaultBranch:  "main",
				BranchPrefix:   "agent/",
				AppID:          5966491,
				InstallationID: 186824143,
				PrivateKeySecretRef: faberv1alpha1.SecretKeyRef{
					Name: "faber-github-app",
					Key:  "private-key.pem",
				},
			},
			Validation: &faberv1alpha1.ValidationConfig{
				ValidationProfiles: []faberv1alpha1.ValidatorProfile{faberv1alpha1.ValidatorProfileKubeconform},
			},
			Guardrails: faberv1alpha1.RepoGuardrails{
				MaxChangedFiles: 10,
				MaxChangedLines: 300,
				ProtectedPodSelectors: []faberv1alpha1.ProtectedPodSelector{
					{Name: "igpu-workloads"},
				},
			},
		},
	}

	policy := &faberv1alpha1.MaintenancePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "oomkill-fixer", Namespace: "faber"},
		Spec: faberv1alpha1.MaintenancePolicySpec{
			RepositoryRef:     faberv1alpha1.LocalObjectRef{Name: "home-ops"},
			SystemPrompt:      "Investigate OOMKilled pods and propose bounded memory adjustments.",
			ActionProfileRefs: []faberv1alpha1.LocalObjectRef{{Name: "bounded-actions"}},
			TrustMode:         faberv1alpha1.TrustModeAITL,
			Policy: faberv1alpha1.ExecutionPolicy{
				DedupeKey:     "input.workload",
				SettleWindow:  &metav1.Duration{Duration: 45 * time.Second},
				Cooldown:      &metav1.Duration{Duration: 15 * time.Minute},
				MaxConcurrent: 2,
				MaxRunsPerKey: 3,
				MaxQueuedRuns: 8,
				CloseStalePRs: true,
			},
			Tools: faberv1alpha1.ToolsConfig{
				Sandbox: &faberv1alpha1.SandboxToolConfig{
					Enabled:            true,
					ValidationProfiles: []faberv1alpha1.ValidatorProfile{faberv1alpha1.ValidatorProfileHelmTemplate},
				},
			},
			DiffPolicy: &faberv1alpha1.DiffPolicyConfig{
				AllowPaths:      []string{"kubernetes/apps/**"},
				DenyPaths:       []string{"kubernetes/apps/secrets/**"},
				MaxChangedFiles: &maxFiles,
				MaxChangedLines: &maxLines,
			},
			Routes: []faberv1alpha1.RouteRule{
				{
					Name:            "open-fix-pr",
					When:            "output.needs_fix == true",
					Action:          faberv1alpha1.RouteActionOpenPR,
					RequireApproval: true,
					Labels:          []string{"automated"},
				},
				{
					Name:   "restart-workload",
					When:   "output.needs_restart == true",
					Action: faberv1alpha1.RouteActionK8sAction,
				},
				{
					Name:   "push-renovate-fix",
					When:   "output.fix_pr == true",
					Action: faberv1alpha1.RouteActionPushToPR,
				},
			},
		},
	}

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mp, tp, np, ap, repo, policy).Build()
	cfg, err := ResolveEffectivePolicyConfig(context.Background(), cl, repo, policy)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicyConfig: %v", err)
	}

	auto := cfg.Automation
	if auto == nil {
		t.Fatal("expected cfg.Automation to be populated")
	}
	if err := auto.Validate(); err != nil {
		t.Fatalf("auto.Validate(): %v", err)
	}

	if auto.SourceAPIVersion != "faberops.dev/v1alpha1" || auto.Name != "oomkill-fixer" || auto.Namespace != "faber" {
		t.Fatalf("unexpected identity: %+v", auto)
	}
	if auto.Model.Primary != "deepseek-v4.1-flash" || auto.Model.Verifier != "gemini-4-neon" || auto.Model.ConnectorName != "default-llm" {
		t.Fatalf("unexpected model: %+v", auto.Model)
	}

	// Connectors: LLM + MCP + Matrix notify + action webhook.
	if len(auto.Connectors) != 4 {
		t.Fatalf("len(Connectors) = %d, want 4: %+v", len(auto.Connectors), auto.Connectors)
	}
	if len(auto.ConnectorsByType(effective.ConnectorTypeLLM)) != 1 ||
		len(auto.ConnectorsByType(effective.ConnectorTypeMCP)) != 1 ||
		len(auto.ConnectorsByType(effective.ConnectorTypeMatrix)) != 1 ||
		len(auto.ConnectorsByType(effective.ConnectorTypeWebhook)) != 1 {
		t.Fatalf("unexpected connector breakdown: %+v", auto.Connectors)
	}

	// Repository + narrowed diff caps + merged validation profiles.
	gotRepo := auto.PrimaryRepository()
	if gotRepo == nil {
		t.Fatal("expected primary repository")
	}
	if gotRepo.AuthMode != "github_app" || gotRepo.MaxChangedFiles != 4 || gotRepo.MaxChangedLines != 120 {
		t.Fatalf("unexpected repo: %+v", gotRepo)
	}
	if !gotRepo.SandboxEnabled || gotRepo.SandboxVariant != "security" || gotRepo.SandboxTemplateName != "faber-validator-security" {
		t.Fatalf("unexpected sandbox config on repo: %+v", gotRepo)
	}
	if !slices.Contains(gotRepo.ValidationProfiles, "kubeconform") || !slices.Contains(gotRepo.ValidationProfiles, "helm-template") {
		t.Fatalf("expected merged validation profiles, got %v", gotRepo.ValidationProfiles)
	}
	if !slices.Contains(gotRepo.DenyPaths, "talos/**") || !slices.Contains(gotRepo.DenyPaths, "kubernetes/apps/secrets/**") {
		t.Fatalf("expected merged deny paths, got %v", gotRepo.DenyPaths)
	}

	// Trust: Policy requested AITL, destructive k8s op caps automation ceiling to AITL.
	if auto.Trust.Requested != effective.TrustLevelAITL || auto.Trust.Ceiling != effective.TrustLevelAITL || auto.Trust.Effective != effective.TrustLevelAITL {
		t.Fatalf("unexpected trust: %+v", auto.Trust)
	}
	if len(auto.Trust.FreezeWindows) != 1 || auto.Trust.FreezeWindows[0].Name != "weekend-freeze" {
		t.Fatalf("unexpected freeze windows: %+v", auto.Trust.FreezeWindows)
	}
	if !auto.Trust.Approvers.RequireDistinctApprover || auto.Trust.Approvers.MinApprovals != 2 {
		t.Fatalf("unexpected approvers: %+v", auto.Trust.Approvers)
	}

	// Actions: requireApproval maps to HITL ceiling, destructive k8s_action maps to AITL + rollback contract.
	openPR, ok := auto.ActionByName("open-fix-pr")
	if !ok {
		t.Fatal("missing open-fix-pr action")
	}
	if openPR.Ceiling != effective.TrustLevelHITL || !openPR.Draft || openPR.BlastRadius.MaxFiles != 4 {
		t.Fatalf("unexpected open-fix-pr action: %+v", openPR)
	}
	if got := auto.EffectiveTrustForAction("open-fix-pr"); got != effective.TrustLevelHITL {
		t.Fatalf("EffectiveTrustForAction(open-fix-pr) = %q, want HITL", got)
	}

	restart, ok := auto.ActionByName("restart-workload")
	if !ok {
		t.Fatal("missing restart-workload action")
	}
	if restart.Ceiling != effective.TrustLevelAITL || !restart.Rollback.Required || !restart.Rollback.SnapshotRequired || !restart.Rollback.PostCheckEnabled {
		t.Fatalf("unexpected restart-workload action: %+v", restart)
	}
	if restart.BlastRadius.MaxObjects != 2 || restart.BlastRadius.MinReplicas == nil || *restart.BlastRadius.MinReplicas != 1 {
		t.Fatalf("unexpected restart-workload blast radius: %+v", restart.BlastRadius)
	}

	pushPR, ok := auto.ActionByName("push-renovate-fix")
	if !ok {
		t.Fatal("missing push-renovate-fix action")
	}
	if !slices.Contains(pushPR.AllowedAuthors, "renovate[bot]") {
		t.Fatalf("expected renovate[bot] allowedAuthor, got %v", pushPR.AllowedAuthors)
	}

	// Targets: local + eu-west-1 scope + us-east-1 TargetClusterRef.
	if len(auto.Targets) != 3 {
		t.Fatalf("len(Targets) = %d, want 3: %+v", len(auto.Targets), auto.Targets)
	}
	if !auto.Targets[0].IsLocal() || auto.Targets[1].Cluster != "eu-west-1" || auto.Targets[2].Cluster != "us-east-1" || auto.Targets[2].ClusterNamespace != "fleet-system" {
		t.Fatalf("unexpected targets: %+v", auto.Targets)
	}

	// Limits & misc.
	if auto.Limits.MaxSteps != 15 || auto.Limits.EffectiveMaxConcurrent() != 2 || auto.Limits.Cooldown != 15*time.Minute || auto.Limits.SettleWindow != 45*time.Second {
		t.Fatalf("unexpected limits: %+v", auto.Limits)
	}
	if !auto.CloseStalePRs || auto.DedupeKeyExpr != "input.workload" || !slices.Contains(auto.ProtectedWorkloads, "igpu-workloads") {
		t.Fatalf("unexpected metadata fields: %+v", auto)
	}
}

func TestAdaptV1Alpha1ShadowModeForcesObserve(t *testing.T) {
	t.Parallel()

	cfg := &EffectivePolicyConfig{
		Policy: &faberv1alpha1.MaintenancePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "shadow-audit", Namespace: "faber"},
			Spec: faberv1alpha1.MaintenancePolicySpec{
				Preset:     faberv1alpha1.PolicyPresetCertAndSecretWatch,
				TrustMode:  faberv1alpha1.TrustModeAuto,
				ShadowMode: true,
			},
		},
		Routes: []faberv1alpha1.RouteRule{
			{
				Name:   "open-pr",
				When:   "true",
				Action: faberv1alpha1.RouteActionOpenPR,
			},
		},
	}

	auto := AdaptV1Alpha1ToEffectiveAutomation(cfg, nil)
	if auto == nil {
		t.Fatal("expected non-nil EffectiveAutomation")
	}
	if auto.PlaybookName != string(faberv1alpha1.PolicyPresetCertAndSecretWatch) {
		t.Fatalf("PlaybookName = %q, want %q", auto.PlaybookName, faberv1alpha1.PolicyPresetCertAndSecretWatch)
	}
	if auto.Trust.Effective != effective.TrustLevelObserve || auto.Trust.Ceiling != effective.TrustLevelObserve {
		t.Fatalf("shadow mode must force Observe, got %+v", auto.Trust)
	}
	if got := auto.EffectiveTrustForAction("open-pr"); got != effective.TrustLevelObserve {
		t.Fatalf("EffectiveTrustForAction(open-pr) = %q, want Observe", got)
	}
}
