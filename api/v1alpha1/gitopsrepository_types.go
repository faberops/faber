package v1alpha1

import (
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// DefaultLearningRulesFile is the default repository-relative path for active learning rules.
	DefaultLearningRulesFile = ".faber/rules.md"
	// DefaultLearningCooldown is the default minimum interval between automated learning rule pull requests.
	DefaultLearningCooldown = 24 * time.Hour
	// DefaultLearningMinSignals is the default minimum qualifying feedback signals before opening a learning PR.
	DefaultLearningMinSignals int32 = 2
	// DefaultLearningMaxRules is the default maximum number of learned rules retained in rulesFile.
	DefaultLearningMaxRules int32 = 100
)

// ForgeProvider selects the Git hosting forge API driver for a GitOpsRepository.
// +kubebuilder:validation:Enum=github;gitlab;gitea;forgejo
type ForgeProvider string

const (
	// ForgeProviderGitHub targets GitHub (or GitHub Enterprise) using GitHub App credentials.
	ForgeProviderGitHub ForgeProvider = "github"
	// ForgeProviderGitLab targets GitLab (SaaS or self-hosted) using GitLab REST API v4.
	ForgeProviderGitLab ForgeProvider = "gitlab"
	// ForgeProviderGitea targets self-hosted Gitea using REST API v1.
	ForgeProviderGitea ForgeProvider = "gitea"
	// ForgeProviderForgejo targets self-hosted Forgejo using Gitea-compatible REST API v1.
	ForgeProviderForgejo ForgeProvider = "forgejo"
)

// IsValid reports whether p is a supported ForgeProvider value.
func (p ForgeProvider) IsValid() bool {
	switch p {
	case ForgeProviderGitHub, ForgeProviderGitLab, ForgeProviderGitea, ForgeProviderForgejo:
		return true
	default:
		return false
	}
}

// DisplayName returns the human-readable forge name for UI and CLI display.
func (p ForgeProvider) DisplayName() string {
	switch p {
	case ForgeProviderGitHub:
		return "GitHub"
	case ForgeProviderGitLab:
		return "GitLab"
	case ForgeProviderGitea:
		return "Gitea"
	case ForgeProviderForgejo:
		return "Forgejo"
	default:
		return string(p)
	}
}

// ForgeConfig configures a Git hosting forge provider (GitHub, GitLab, Gitea, or Forgejo).
type ForgeConfig struct {
	// Provider selects the forge API driver (github, gitlab, gitea, or forgejo).
	Provider ForgeProvider `json:"provider"`

	// BaseURL is the forge instance base URL (for example https://gitlab.com,
	// https://git.example.com, or a GitHub Enterprise API URL).
	// Optional for github (defaults to https://api.github.com) and gitlab
	// (defaults to https://gitlab.com). Required for gitea and forgejo.
	// +optional
	BaseURL string `json:"baseUrl,omitempty"`

	// Owner is the organization, user, or GitLab group path owning the repository.
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`

	// Repo is the repository or project name within Owner.
	// +kubebuilder:validation:MinLength=1
	Repo string `json:"repo"`

	// DefaultBranch is the target base branch for pull or merge requests.
	// +kubebuilder:default="main"
	// +kubebuilder:validation:MinLength=1
	// +optional
	DefaultBranch string `json:"defaultBranch,omitempty"`

	// BranchPrefix prefixes branches created by faber for pull or merge requests.
	// +kubebuilder:default="agent/"
	// +kubebuilder:validation:MinLength=1
	// +optional
	BranchPrefix string `json:"branchPrefix,omitempty"`

	// TokenSecretRef points to the Secret key holding the API token for github
	// (optional fine-grained PAT quickstart mode), gitlab, gitea, or forgejo.
	// +optional
	TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`
}

// ResolvedForge holds normalized forge coordinates resolved from spec.forge
// or backwards-compatible spec.github.
type ResolvedForge struct {
	Provider       ForgeProvider `json:"provider"`
	BaseURL        string        `json:"baseUrl,omitempty"`
	WebURL         string        `json:"webUrl,omitempty"`
	Owner          string        `json:"owner"`
	Repo           string        `json:"repo"`
	DefaultBranch  string        `json:"defaultBranch"`
	BranchPrefix   string        `json:"branchPrefix"`
	TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`
}

// DefaultHardDenyPaths returns the baseline repository path globs that the
// operator unconditionally blocks regardless of CR configuration.
func DefaultHardDenyPaths() []string {
	return []string{
		"talos/**",
		".github/workflows/**",
		"flux/**",
	}
}

// GitHubConfig defines GitHub App credentials and repository coordinates used
// to mint 1-hour installation tokens and create verified GraphQL commits.
type GitHubConfig struct {
	// Owner is the GitHub organization or user owning the repository.
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`

	// Repo is the GitHub repository name.
	// +kubebuilder:validation:MinLength=1
	Repo string `json:"repo"`

	// DefaultBranch is the target base branch for pull requests.
	// +kubebuilder:default="main"
	// +kubebuilder:validation:MinLength=1
	// +optional
	DefaultBranch string `json:"defaultBranch,omitempty"`

	// AppID is the numeric GitHub App identifier.
	// +kubebuilder:validation:Minimum=1
	AppID int64 `json:"appId"`

	// InstallationID is the numeric GitHub App installation identifier for the repository.
	// +kubebuilder:validation:Minimum=1
	InstallationID int64 `json:"installationId"`

	// PrivateKeySecretRef points to the Secret key holding the GitHub App PEM private key.
	PrivateKeySecretRef SecretKeyRef `json:"privateKeySecretRef"`

	// BranchPrefix prefixes branches created by faber for pull requests.
	// +kubebuilder:default="agent/"
	// +kubebuilder:validation:MinLength=1
	// +optional
	BranchPrefix string `json:"branchPrefix,omitempty"`

	// APIBaseURL overrides the GitHub API endpoint (optional, for testing or GitHub Enterprise).
	// +optional
	APIBaseURL string `json:"apiBaseUrl,omitempty"`
}

// RepoContextConfig holds curated repository standards pinned into the cached
// prompt prefix (layer 1 of the three-layer context model).
type RepoContextConfig struct {
	// Inline holds concise repository conventions directly in the CR (~1 to 2 KiB recommended).
	// +optional
	// +kubebuilder:validation:MaxLength=8192
	Inline string `json:"inline,omitempty"`

	// ConfigMapRef loads curated repository conventions from a ConfigMap in the same namespace.
	// +optional
	ConfigMapRef *ConfigMapKeyRef `json:"configMapRef,omitempty"`
}

// ValidationConfig defines default offline validation commands executed inside
// ephemeral gvisor sandboxes before a diff can be proposed as a PR.
type ValidationConfig struct {
	// SandboxTemplateRef references the default agent-sandbox SandboxTemplate.
	// +optional
	SandboxTemplateRef *ObjectRef `json:"sandboxTemplateRef,omitempty"`

	// Commands lists default validation shell commands run inside the sandbox
	// (for example flate, helm template, kubeconform).
	// +optional
	Commands []string `json:"commands,omitempty"`

	// ValidationProfiles selects built-in deterministic offline validation presets
	// expanded before explicit Commands.
	// +optional
	ValidationProfiles []ValidatorProfile `json:"validationProfiles,omitempty"`

	// Timeout bounds default validation execution time inside the sandbox.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// RepoGuardrails defines repository-wide hard diff gates enforced in operator code.
type RepoGuardrails struct {
	// DenyPaths lists repository path globs that faber may never modify.
	// The operator always enforces talos/**, .github/workflows/** and flux/**
	// in addition to any paths configured here.
	// +kubebuilder:default={"talos/**",".github/workflows/**","flux/**"}
	// +optional
	DenyPaths []string `json:"denyPaths,omitempty"`

	// MaxChangedFiles caps the number of files modified by any single PR.
	// +kubebuilder:default=20
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxChangedFiles int32 `json:"maxChangedFiles,omitempty"`

	// MaxChangedLines caps the total added and removed lines in any single PR.
	// +kubebuilder:default=500
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxChangedLines int32 `json:"maxChangedLines,omitempty"`

	// SecretScan requires scanning proposed diffs for secrets before opening a PR.
	// +kubebuilder:default=true
	// +optional
	SecretScan *bool `json:"secretScan,omitempty"`

	// ProtectedPodSelectors protects sensitive workloads (such as GPU pods)
	// from automated resource reduction or disallowed edits.
	// +optional
	ProtectedPodSelectors []ProtectedPodSelector `json:"protectedPodSelectors,omitempty"`
}

// EffectiveDenyPaths returns the deduplicated union of the hardcoded baseline
// deny paths and any additional paths declared on the repository guardrails.
func (g RepoGuardrails) EffectiveDenyPaths() []string {
	out := DefaultHardDenyPaths()
	for _, p := range g.DenyPaths {
		if p == "" || slices.Contains(out, p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// LearningConfig configures the closed-loop active learning pipeline for a GitOpsRepository.
// Active learning is enabled by default when omitted or when enabled is nil, and can be
// disabled explicitly by setting enabled to false.
// +kubebuilder:validation:XValidation:rule="!has(self.rulesFile) || size(self.rulesFile) == 0 || (!self.rulesFile.startsWith('/') && !self.rulesFile.contains('..') && !self.rulesFile.contains('\\\\'))",message="rulesFile must be a relative path without leading slash or path traversal"
type LearningConfig struct {
	// Enabled toggles active learning for this repository. Defaults to true when omitted or nil.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// RulesFile is the repository-relative path where learned rules are proposed and loaded.
	// Defaults to .faber/rules.md. Leading slashes and path traversal are rejected.
	// +kubebuilder:default=".faber/rules.md"
	// +kubebuilder:validation:MaxLength=256
	// +optional
	RulesFile string `json:"rulesFile,omitempty"`

	// Cooldown enforces a minimum interval between automated learning rule pull requests.
	// Defaults to 24h.
	// +kubebuilder:default="24h"
	// +optional
	Cooldown *metav1.Duration `json:"cooldown,omitempty"`

	// MinSignals sets the minimum number of qualifying feedback signals required before
	// opening a learning rule pull request.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MinSignals int32 `json:"minSignals,omitempty"`

	// MaxRules caps the maximum number of active rules maintained in rulesFile.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +optional
	MaxRules int32 `json:"maxRules,omitempty"`

	// Draft opens automated learning pull requests as drafts when true. Defaults to true when omitted or nil.
	// +optional
	Draft *bool `json:"draft,omitempty"`

	// PRLabels attaches optional forge labels to automated learning pull requests.
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=64
	// +optional
	PRLabels []string `json:"prLabels,omitempty"`
}

// ResolvedLearning holds normalized active learning settings with runtime defaults applied.
type ResolvedLearning struct {
	Enabled    bool          `json:"enabled"`
	RulesFile  string        `json:"rulesFile"`
	Cooldown   time.Duration `json:"cooldown"`
	MinSignals int32         `json:"minSignals"`
	MaxRules   int32         `json:"maxRules"`
	Draft      bool          `json:"draft"`
	PRLabels   []string      `json:"prLabels,omitempty"`
}

// ValidateLearningConfig checks active learning path safety and numeric bounds in Go
// as defense in depth alongside CRD CEL and OpenAPI validation.
func ValidateLearningConfig(cfg *LearningConfig) error {
	if cfg == nil {
		return nil
	}
	if rf := strings.TrimSpace(cfg.RulesFile); rf != "" {
		if len(rf) > 256 {
			return fmt.Errorf("learning.rulesFile exceeds 256 characters")
		}
		if strings.HasPrefix(rf, "/") || strings.Contains(rf, "..") || strings.Contains(rf, `\`) {
			return fmt.Errorf("learning.rulesFile %q must be a relative path without leading slash or path traversal", cfg.RulesFile)
		}
	}
	if cfg.Cooldown != nil && cfg.Cooldown.Duration < 0 {
		return fmt.Errorf("learning.cooldown must not be negative")
	}
	if cfg.MinSignals != 0 && (cfg.MinSignals < 1 || cfg.MinSignals > 100) {
		return fmt.Errorf("learning.minSignals %d must be between 1 and 100", cfg.MinSignals)
	}
	if cfg.MaxRules != 0 && (cfg.MaxRules < 1 || cfg.MaxRules > 500) {
		return fmt.Errorf("learning.maxRules %d must be between 1 and 500", cfg.MaxRules)
	}
	if len(cfg.PRLabels) > 10 {
		return fmt.Errorf("learning.prLabels exceeds maximum of 10 items")
	}
	for i, lbl := range cfg.PRLabels {
		if strings.TrimSpace(lbl) == "" {
			return fmt.Errorf("learning.prLabels[%d]: label must not be empty", i)
		}
		if len(lbl) > 64 {
			return fmt.Errorf("learning.prLabels[%d]: label exceeds 64 characters", i)
		}
	}
	return nil
}

// AttributionConfig controls Co-authored-by commit trailers and PR footer attribution
// for automated commits and pull or merge requests opened for this repository.
type AttributionConfig struct {
	// Enabled overrides the controller-level --attribution default when set.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Name overrides the Co-authored-by trailer author name (defaults to controller --attribution-name).
	// +optional
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name,omitempty"`

	// Email overrides the Co-authored-by trailer email address (defaults to controller --attribution-email).
	// +optional
	// +kubebuilder:validation:MaxLength=254
	Email string `json:"email,omitempty"`
}

// GitOpsRepositorySpec defines the desired state of a GitOpsRepository.
// +kubebuilder:validation:XValidation:rule="has(self.github) || has(self.forge)",message="either github or forge must be configured"
type GitOpsRepositorySpec struct {
	// GitHub configures the target GitHub repository and GitHub App credentials.
	// Retained for full backwards compatibility with existing manifests.
	// +optional
	GitHub *GitHubConfig `json:"github,omitempty"`

	// Forge configures a forge-agnostic Git provider (github, gitlab, gitea, or forgejo).
	// When omitted, GitHub is resolved transparently as provider github.
	// +optional
	Forge *ForgeConfig `json:"forge,omitempty"`

	// Context supplies curated repository standards pinned into the cached prompt prefix.
	// +optional
	Context *RepoContextConfig `json:"context,omitempty"`

	// Validation configures default sandbox validation commands and template.
	// +optional
	Validation *ValidationConfig `json:"validation,omitempty"`

	// Guardrails configures repository-wide hard safety gates enforced by the operator.
	// +optional
	Guardrails RepoGuardrails `json:"guardrails,omitempty"`

	// DefaultModelProfileRef references a default ModelProfile in the same namespace
	// inherited by MaintenancePolicies targeting this repository.
	// +optional
	DefaultModelProfileRef *LocalObjectRef `json:"defaultModelProfileRef,omitempty"`

	// DefaultToolProfileRefs lists default ToolProfiles in the same namespace
	// inherited by MaintenancePolicies targeting this repository.
	// +optional
	DefaultToolProfileRefs []LocalObjectRef `json:"defaultToolProfileRefs,omitempty"`

	// DefaultNotificationProfileRefs lists default NotificationProfiles in the same namespace
	// inherited by MaintenancePolicies targeting this repository.
	// +optional
	DefaultNotificationProfileRefs []LocalObjectRef `json:"defaultNotificationProfileRefs,omitempty"`

	// Attribution overrides controller-level Co-authored-by commit trailer and PR footer settings.
	// +optional
	Attribution *AttributionConfig `json:"attribution,omitempty"`

	// Learning configures closed-loop active learning from PR reviews and HITL approvals.
	// Active learning is enabled by default when omitted and can be opted out with enabled: false.
	// +optional
	Learning *LearningConfig `json:"learning,omitempty"`
}

// EffectiveLearning resolves normalized active learning settings from spec.learning
// with runtime defaults applied (enabled=true, rulesFile=.faber/rules.md, cooldown=24h,
// minSignals=2, maxRules=100, draft=true).
func (s GitOpsRepositorySpec) EffectiveLearning() ResolvedLearning {
	res := ResolvedLearning{
		Enabled:    true,
		RulesFile:  DefaultLearningRulesFile,
		Cooldown:   DefaultLearningCooldown,
		MinSignals: DefaultLearningMinSignals,
		MaxRules:   DefaultLearningMaxRules,
		Draft:      true,
	}
	if s.Learning == nil {
		return res
	}
	if s.Learning.Enabled != nil {
		res.Enabled = *s.Learning.Enabled
	}
	if rf := strings.TrimSpace(s.Learning.RulesFile); rf != "" {
		res.RulesFile = rf
	}
	if s.Learning.Cooldown != nil && s.Learning.Cooldown.Duration > 0 {
		res.Cooldown = s.Learning.Cooldown.Duration
	}
	if s.Learning.MinSignals > 0 {
		res.MinSignals = s.Learning.MinSignals
	}
	if s.Learning.MaxRules > 0 {
		res.MaxRules = s.Learning.MaxRules
	}
	if s.Learning.Draft != nil {
		res.Draft = *s.Learning.Draft
	}
	if len(s.Learning.PRLabels) > 0 {
		res.PRLabels = appendUniqueTrimmedStrings(nil, s.Learning.PRLabels)
	}
	return res
}

// EffectiveForge resolves normalized forge settings from spec.forge or legacy
// spec.github without mutating the spec.
func (s GitOpsRepositorySpec) EffectiveForge() ResolvedForge {
	res := ResolvedForge{
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
	}

	switch {
	case s.Forge != nil:
		res.Provider = ForgeProvider(strings.ToLower(strings.TrimSpace(string(s.Forge.Provider))))
		res.BaseURL = strings.TrimRight(strings.TrimSpace(s.Forge.BaseURL), "/")
		res.Owner = strings.Trim(strings.TrimSpace(s.Forge.Owner), "/")
		res.Repo = strings.Trim(strings.TrimSpace(s.Forge.Repo), "/")
		if b := strings.TrimSpace(s.Forge.DefaultBranch); b != "" {
			res.DefaultBranch = b
		}
		if p := strings.TrimSpace(s.Forge.BranchPrefix); p != "" {
			res.BranchPrefix = p
		}
		if s.Forge.TokenSecretRef != nil {
			cp := *s.Forge.TokenSecretRef
			res.TokenSecretRef = &cp
		}
		if s.GitHub != nil {
			if res.Provider == "" {
				res.Provider = ForgeProviderGitHub
			}
			if res.Owner == "" {
				res.Owner = strings.Trim(strings.TrimSpace(s.GitHub.Owner), "/")
			}
			if res.Repo == "" {
				res.Repo = strings.Trim(strings.TrimSpace(s.GitHub.Repo), "/")
			}
			if strings.TrimSpace(s.Forge.DefaultBranch) == "" && strings.TrimSpace(s.GitHub.DefaultBranch) != "" {
				res.DefaultBranch = strings.TrimSpace(s.GitHub.DefaultBranch)
			}
			if strings.TrimSpace(s.Forge.BranchPrefix) == "" && strings.TrimSpace(s.GitHub.BranchPrefix) != "" {
				res.BranchPrefix = strings.TrimSpace(s.GitHub.BranchPrefix)
			}
			if res.BaseURL == "" && res.Provider == ForgeProviderGitHub {
				res.BaseURL = strings.TrimRight(strings.TrimSpace(s.GitHub.APIBaseURL), "/")
			}
		}
	case s.GitHub != nil:
		res.Provider = ForgeProviderGitHub
		res.BaseURL = strings.TrimRight(strings.TrimSpace(s.GitHub.APIBaseURL), "/")
		res.Owner = strings.Trim(strings.TrimSpace(s.GitHub.Owner), "/")
		res.Repo = strings.Trim(strings.TrimSpace(s.GitHub.Repo), "/")
		if b := strings.TrimSpace(s.GitHub.DefaultBranch); b != "" {
			res.DefaultBranch = b
		}
		if p := strings.TrimSpace(s.GitHub.BranchPrefix); p != "" {
			res.BranchPrefix = p
		}
	}

	res.WebURL = computeForgeWebURL(res.Provider, res.BaseURL, res.Owner, res.Repo)
	return res
}

func computeForgeWebURL(provider ForgeProvider, baseURL, owner, repo string) string {
	if owner == "" || repo == "" {
		return ""
	}
	path := owner + "/" + repo
	cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")

	switch provider {
	case ForgeProviderGitHub:
		if cleanBase == "" || strings.EqualFold(cleanBase, "https://api.github.com") {
			return "https://github.com/" + path
		}
		host := strings.TrimSuffix(cleanBase, "/api/v3")
		return strings.TrimRight(host, "/") + "/" + path
	case ForgeProviderGitLab:
		if cleanBase == "" {
			return "https://gitlab.com/" + path
		}
		host := strings.TrimSuffix(cleanBase, "/api/v4")
		return strings.TrimRight(host, "/") + "/" + path
	case ForgeProviderGitea, ForgeProviderForgejo:
		if cleanBase == "" {
			return ""
		}
		host := strings.TrimSuffix(cleanBase, "/api/v1")
		return strings.TrimRight(host, "/") + "/" + path
	default:
		return ""
	}
}

// GitOpsRepositoryStatus defines the observed state of a GitOpsRepository.
type GitOpsRepositoryStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether repository configuration and credentials are valid.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// Conditions represent the latest available observations of the repository state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=gitopsrepo;grepo
// +kubebuilder:printcolumn:name="Owner",type="string",JSONPath=".spec.github.owner"
// +kubebuilder:printcolumn:name="Repo",type="string",JSONPath=".spec.github.repo"
// +kubebuilder:printcolumn:name="Branch",type="string",JSONPath=".spec.github.defaultBranch"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// GitOpsRepository declares a managed GitOps repository, its curated standards
// and its repository-wide hard guardrails.
type GitOpsRepository struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GitOpsRepositorySpec   `json:"spec,omitempty"`
	Status GitOpsRepositoryStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// GitOpsRepositoryList contains a list of GitOpsRepository.
type GitOpsRepositoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GitOpsRepository `json:"items"`
}
