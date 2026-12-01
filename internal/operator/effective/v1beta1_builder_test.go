package effective_test

import (
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/effective"
)

func TestBuildFromV1Beta1EndToEnd(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	connectors := []faberv1beta1.Connector{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "litellm-default", Namespace: "faber"},
			Spec: faberv1beta1.ConnectorSpec{
				Type:         faberv1beta1.ConnectorTypeLLM,
				URL:          "http://litellm.ai.svc.cluster.local:4000/v1",
				SecretRef:    &faberv1beta1.SecretKeyRef{Name: "litellm-key", Key: "api-key"},
				Capabilities: []faberv1beta1.ConnectorCapability{faberv1beta1.ConnectorCapabilityRead},
				Default:      true,
				Config: map[string]string{
					"protocol": "openai",
					"model":    "deepseek-v4.1-flash",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "matrix-default", Namespace: "faber"},
			Spec: faberv1beta1.ConnectorSpec{
				Type:    faberv1beta1.ConnectorTypeMatrix,
				URL:     "https://matrix.example.com",
				Default: true,
				Config:  map[string]string{"roomId": "!ops:example.com"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "hubble-relay", Namespace: "faber"},
			Spec: faberv1beta1.ConnectorSpec{
				Type:    faberv1beta1.ConnectorTypeHubble,
				URL:     "grpc://hubble-relay.kube-system.svc.cluster.local:80",
				Default: true,
			},
		},
	}

	repos := []faberv1beta1.Repository{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "home-ops", Namespace: "faber"},
			Spec: faberv1beta1.RepositorySpec{
				Kind: faberv1beta1.RepositoryKindGitOps,
				URL:  "https://github.com/janpuc/home-ops",
				Forge: faberv1beta1.ForgeConfig{
					Provider:      faberv1beta1.ForgeProviderGitHub,
					Owner:         "janpuc",
					Repo:          "home-ops",
					DefaultBranch: "main",
					BranchPrefix:  "agent/",
					GitHubApp: &faberv1beta1.GitHubAppAuth{
						AppID:          5966491,
						InstallationID: 186824143,
						SecretRef:      faberv1beta1.SecretKeyRef{Name: "gh-app", Key: "private-key.pem"},
					},
				},
				Validator: &faberv1beta1.RepositoryValidator{
					Mode:     faberv1beta1.ValidatorModeImage,
					Profiles: []faberv1beta1.ValidatorProfile{faberv1beta1.ValidatorProfileKubeconform},
				},
				Guardrails: faberv1beta1.RepositoryGuardrails{
					AllowPaths:      []string{"kubernetes/apps/**"},
					MaxChangedFiles: 5,
					MaxChangedLines: 120,
					ProtectedWorkloads: []faberv1beta1.ProtectedWorkloadSelector{
						{Name: "gpu-workloads"},
					},
				},
			},
		},
	}

	clusters := []faberv1beta1.TargetCluster{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "prod-eu", Namespace: "faber"},
			Spec: faberv1beta1.TargetClusterSpec{
				KubeconfigSecretRef: &faberv1beta1.SecretKeyRef{Name: "prod-eu-kc", Key: "kubeconfig"},
				AllowedNamespaces:   []string{"media", "apps"},
			},
		},
	}

	playbook := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "oomkill-rightsizer", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Version:      "2.0.0",
			Prompt:       "Investigate OOMKilled pods.",
			OutputSchema: &apiextensionsv1.JSON{Raw: []byte(`{"type":"object"}`)},
			Actions: []faberv1beta1.PlaybookAction{
				{
					Name:    "open-fix-pr",
					Kind:    faberv1beta1.ActionKindOpenPR,
					Ceiling: faberv1beta1.TrustLevelAITL,
					BlastRadius: &faberv1beta1.BlastRadius{
						Paths:    []string{"kubernetes/apps/**"},
						MaxFiles: 3,
						MaxLines: 60,
					},
				},
				{
					Name:    "notify-ops",
					Kind:    faberv1beta1.ActionKindNotify,
					Ceiling: faberv1beta1.TrustLevelAuto,
				},
			},
			Routes: []faberv1beta1.PlaybookRoute{
				{Name: "pr-route", When: "output.needs_fix == true", Action: "open-fix-pr"},
				{Name: "brief-route", When: "true", Action: "notify-ops"},
			},
			Requires: &faberv1beta1.PlaybookRequirements{
				Connectors: []faberv1beta1.ConnectorType{faberv1beta1.ConnectorTypeLLM, faberv1beta1.ConnectorTypeHubble},
				K8sReadScopes: []faberv1beta1.K8sReadScope{
					{APIGroups: []string{""}, Resources: []string{"pods", "events"}, Verbs: []string{"get", "list"}},
				},
			},
			Limits: &faberv1beta1.RunLimits{
				MaxSteps:   12,
				MaxCostUSD: "0.25",
				Timeout:    &metav1.Duration{Duration: 3 * time.Minute},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationVerified,
		},
	}

	trustPolicy := &faberv1beta1.TrustPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-security", Namespace: "faber"},
		Spec: faberv1beta1.TrustPolicySpec{
			DefaultCeiling: faberv1beta1.TrustLevelAITL,
			Approvers: &faberv1beta1.TrustPolicyApprovers{
				MinVotes:      2,
				AllowedActors: []string{"jan@example.com"},
				AllowedGroups: []string{"platform"},
			},
		},
	}

	automation := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "oomkill", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef:    &faberv1beta1.LocalObjectRef{Name: "oomkill-rightsizer"},
			TargetClusters: []faberv1beta1.LocalObjectRef{{Name: "prod-eu"}},
			RepositoryRefs: []faberv1beta1.LocalObjectRef{{Name: "home-ops"}},
			Trust:          faberv1beta1.TrustLevelAuto,
			Overrides: &faberv1beta1.AutomationOverrides{
				Model:      "gemini-4-neon",
				Namespaces: []string{"media", "forbidden-ns"},
			},
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "open-fix-pr", Earned: faberv1beta1.TrustLevelAITL},
				{Action: "notify-ops", Earned: faberv1beta1.TrustLevelAuto},
			},
		},
	}

	eff, err := effective.BuildFromV1Beta1(effective.V1Beta1BuildInput{
		Now:            now,
		Automation:     automation,
		Playbook:       playbook,
		Connectors:     connectors,
		Repositories:   repos,
		TrustPolicy:    trustPolicy,
		TargetClusters: clusters,
	})
	if err != nil {
		t.Fatalf("BuildFromV1Beta1 failed: %v", err)
	}

	if eff.SourceAPIVersion != "faberops.dev/v1beta1" {
		t.Fatalf("SourceAPIVersion = %q, want faberops.dev/v1beta1", eff.SourceAPIVersion)
	}
	if !eff.PlaybookVerified {
		t.Fatal("expected PlaybookVerified == true")
	}
	if eff.Model.Primary != "gemini-4-neon" || eff.Model.ConnectorName != "litellm-default" {
		t.Fatalf("Model = %+v, want gemini-4-neon via litellm-default", eff.Model)
	}
	if len(eff.Connectors) != 3 {
		t.Fatalf("len(Connectors) = %d, want 3 (llm + default notify + required hubble)", len(eff.Connectors))
	}
	if len(eff.ConnectorsByType(effective.ConnectorTypeHubble)) != 1 {
		t.Fatal("expected required hubble connector to be resolved from namespace default")
	}
	if repo := eff.PrimaryRepository(); repo == nil || repo.AuthMode != "github_app" || !repo.SandboxEnabled {
		t.Fatalf("PrimaryRepository = %+v", repo)
	}
	if !eff.HasMutatingAction() {
		t.Fatal("expected HasMutatingAction == true for open_pr")
	}
	if got := eff.EffectiveTrustForAction("open-fix-pr"); got != effective.TrustLevelAITL {
		t.Fatalf("EffectiveTrustForAction(open-fix-pr) = %q, want AITL", got)
	}
	if eff.Trust.Effective != effective.TrustLevelAITL {
		t.Fatalf("Trust.Effective = %q (%s), want AITL", eff.Trust.Effective, eff.Trust.DecisionSummary)
	}
	if eff.Trust.Approvers.MinApprovals != 2 || !eff.Trust.Approvers.Configured {
		t.Fatalf("Approvers = %+v, want MinApprovals=2", eff.Trust.Approvers)
	}
	if len(eff.Targets) != 1 || eff.Targets[0].Cluster != "prod-eu" || len(eff.Targets[0].Namespaces) != 1 || eff.Targets[0].Namespaces[0] != "media" {
		t.Fatalf("Targets = %+v, want prod-eu intersected to [media]", eff.Targets)
	}
	if len(eff.ProtectedWorkloads) != 1 || eff.ProtectedWorkloads[0] != "gpu-workloads" {
		t.Fatalf("ProtectedWorkloads = %v, want [gpu-workloads]", eff.ProtectedWorkloads)
	}
}

func TestBuildFromV1Beta1TrustCapsAndErrors(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-pb", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Prompt: "check pods",
			Actions: []faberv1beta1.PlaybookAction{
				{Name: "open-pr", Kind: faberv1beta1.ActionKindOpenPR, Ceiling: faberv1beta1.TrustLevelAuto},
			},
		},
		Status: faberv1beta1.PlaybookStatus{
			VerificationState: faberv1beta1.PlaybookVerificationUnverified,
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "custom", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "custom-pb"},
			Trust:       faberv1beta1.TrustLevelAuto,
		},
		Status: faberv1beta1.AutomationStatus{
			Trust: []faberv1beta1.ActionTrustStatus{
				{Action: "open-pr", Earned: faberv1beta1.TrustLevelAuto},
			},
		},
	}

	// Without a TrustPolicy AND with an unverified playbook, effective trust must fail closed to HITL.
	eff, err := effective.BuildFromV1Beta1(effective.V1Beta1BuildInput{
		Now:        now,
		Automation: auto,
		Playbook:   pb,
	})
	if err != nil {
		t.Fatalf("BuildFromV1Beta1 failed: %v", err)
	}
	if eff.Trust.Effective != effective.TrustLevelHITL {
		t.Fatalf("Trust.Effective = %q (%s), want HITL", eff.Trust.Effective, eff.Trust.DecisionSummary)
	}
	if got := eff.EffectiveTrustForAction("open-pr"); got != effective.TrustLevelHITL {
		t.Fatalf("EffectiveTrustForAction(open-pr) = %q, want HITL", got)
	}

	// Global kill switch must force Observe on both automation and action levels.
	effKill, err := effective.BuildFromV1Beta1(effective.V1Beta1BuildInput{
		Now:              now,
		Automation:       auto,
		Playbook:         pb,
		GlobalKillSwitch: true,
	})
	if err != nil {
		t.Fatalf("BuildFromV1Beta1(killSwitch) failed: %v", err)
	}
	if effKill.Trust.Effective != effective.TrustLevelObserve || !strings.Contains(effKill.Trust.DecisionSummary, "kill switch") {
		t.Fatalf("killSwitch Trust = %+v, want Observe with kill switch summary", effKill.Trust)
	}
	if got := effKill.EffectiveTrustForAction("open-pr"); got != effective.TrustLevelObserve {
		t.Fatalf("killSwitch action trust = %q, want Observe", got)
	}

	// Missing required connector must error.
	pbReq := pb.DeepCopy()
	pbReq.Spec.Requires = &faberv1beta1.PlaybookRequirements{
		Connectors: []faberv1beta1.ConnectorType{faberv1beta1.ConnectorTypeTetragon},
	}
	if _, err := effective.BuildFromV1Beta1(effective.V1Beta1BuildInput{
		Now:        now,
		Automation: auto,
		Playbook:   pbReq,
	}); err == nil {
		t.Fatal("expected error when required connector type is missing")
	}

	// Missing referenced repository must error.
	autoMissingRepo := auto.DeepCopy()
	autoMissingRepo.Spec.RepositoryRefs = []faberv1beta1.LocalObjectRef{{Name: "does-not-exist"}}
	if _, err := effective.BuildFromV1Beta1(effective.V1Beta1BuildInput{
		Now:        now,
		Automation: autoMissingRepo,
		Playbook:   pb,
	}); err == nil {
		t.Fatal("expected error when referenced repository is missing")
	}
}
