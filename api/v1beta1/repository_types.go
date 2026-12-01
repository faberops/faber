package v1beta1

import (
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RepositoryKind classifies the role of a bound Git repository.
// +kubebuilder:validation:Enum=gitops;app;iac;helm
type RepositoryKind string

const (
	// RepositoryKindGitOps holds Kubernetes GitOps manifests managed by Flux or Argo CD.
	RepositoryKindGitOps RepositoryKind = "gitops"
	// RepositoryKindApp holds application source code.
	RepositoryKindApp RepositoryKind = "app"
	// RepositoryKindIaC holds OpenTofu or Terraform infrastructure-as-code modules.
	RepositoryKindIaC RepositoryKind = "iac"
	// RepositoryKindHelm holds Helm chart sources and values files.
	RepositoryKindHelm RepositoryKind = "helm"
)

// ForgeProvider selects the Git hosting forge API driver for a Repository.
// +kubebuilder:validation:Enum=github;gitlab;gitea;forgejo
type ForgeProvider string

const (
	// ForgeProviderGitHub targets GitHub or GitHub Enterprise.
	ForgeProviderGitHub ForgeProvider = "github"
	// ForgeProviderGitLab targets GitLab SaaS or self-hosted GitLab.
	ForgeProviderGitLab ForgeProvider = "gitlab"
	// ForgeProviderGitea targets self-hosted Gitea.
	ForgeProviderGitea ForgeProvider = "gitea"
	// ForgeProviderForgejo targets self-hosted Forgejo.
	ForgeProviderForgejo ForgeProvider = "forgejo"
)

// IsValid reports whether p is a recognized ForgeProvider.
func (p ForgeProvider) IsValid() bool {
	switch p {
	case ForgeProviderGitHub, ForgeProviderGitLab, ForgeProviderGitea, ForgeProviderForgejo:
		return true
	default:
		return false
	}
}

// DisplayName returns the human-readable forge provider name.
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

// Default learning parameters used when RepositorySpec.Learning omits fields.
const (
	DefaultLearningRulesFile  = ".faber/rules.md"
	DefaultLearningCooldown   = 24 * time.Hour
	DefaultLearningMinSignals = 2
	DefaultLearningMaxRules   = 100
)

// ResolvedLearning holds normalized active learning settings for a Repository.
type ResolvedLearning struct {
	Enabled    bool
	RulesFile  string
	Cooldown   time.Duration
	MinSignals int32
	MaxRules   int32
	Draft      bool
	PRLabels   []string
}

// EffectiveLearning returns normalized active learning settings for s.
func (s RepositorySpec) EffectiveLearning() ResolvedLearning {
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
		res.PRLabels = append([]string(nil), s.Learning.PRLabels...)
	}
	return res
}

// ResolvedForge holds normalized Git forge coordinates and credentials for a Repository.
type ResolvedForge struct {
	Provider       ForgeProvider
	BaseURL        string
	Owner          string
	Repo           string
	DefaultBranch  string
	BranchPrefix   string
	TokenSecretRef *SecretKeyRef
	GitHubApp      *GitHubAppAuth
	WebURL         string
}

// EffectiveForge returns normalized forge coordinates derived from s.Forge.
func (s RepositorySpec) EffectiveForge() ResolvedForge {
	res := ResolvedForge{
		Provider:      s.Forge.Provider,
		BaseURL:       strings.TrimRight(strings.TrimSpace(s.Forge.BaseURL), "/"),
		Owner:         strings.Trim(strings.TrimSpace(s.Forge.Owner), "/"),
		Repo:          strings.Trim(strings.TrimSpace(s.Forge.Repo), "/"),
		DefaultBranch: "main",
		BranchPrefix:  "agent/",
	}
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
	if s.Forge.GitHubApp != nil {
		cp := *s.Forge.GitHubApp
		res.GitHubApp = &cp
	}
	if u := strings.TrimSpace(s.URL); u != "" {
		res.WebURL = u
	} else {
		res.WebURL = computeForgeWebURL(res.Provider, res.BaseURL, res.Owner, res.Repo)
	}
	return res
}

func computeForgeWebURL(provider ForgeProvider, baseURL, owner, repo string) string {
	if owner == "" || repo == "" {
		return ""
	}
	repoPath := owner + "/" + repo
	cleanBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")

	switch provider {
	case ForgeProviderGitHub:
		if cleanBase == "" || strings.EqualFold(cleanBase, "https://api.github.com") {
			return "https://github.com/" + repoPath
		}
		host := strings.TrimSuffix(cleanBase, "/api/v3")
		return strings.TrimRight(host, "/") + "/" + repoPath
	case ForgeProviderGitLab:
		if cleanBase == "" {
			return "https://gitlab.com/" + repoPath
		}
		host := strings.TrimSuffix(cleanBase, "/api/v4")
		return strings.TrimRight(host, "/") + "/" + repoPath
	case ForgeProviderGitea, ForgeProviderForgejo:
		if cleanBase == "" {
			return ""
		}
		host := strings.TrimSuffix(cleanBase, "/api/v1")
		return strings.TrimRight(host, "/") + "/" + repoPath
	default:
		return ""
	}
}

// ValidatorMode selects how the ephemeral sandbox acquires dependencies during validation.
// +kubebuilder:validation:Enum=image;mirror
type ValidatorMode string

const (
	// ValidatorModeImage runs validation inside a pre-built zero-egress image with baked dependencies.
	ValidatorModeImage ValidatorMode = "image"
	// ValidatorModeMirror allows egress strictly to a declared in-cluster package mirror Connector.
	ValidatorModeMirror ValidatorMode = "mirror"
)

// GitHubAppAuth configures GitHub App authentication for minting short-lived
// installation tokens and creating verified GraphQL commits.
type GitHubAppAuth struct {
	// AppID is the optional numeric GitHub App identifier. When omitted, the controller
	// reads appId from the referenced Secret.
	// +kubebuilder:validation:Minimum=1
	// +optional
	AppID int64 `json:"appId,omitempty"`

	// InstallationID is the optional numeric GitHub App installation identifier.
	// When omitted, the controller reads installationId from the referenced Secret.
	// +kubebuilder:validation:Minimum=1
	// +optional
	InstallationID int64 `json:"installationId,omitempty"`

	// SecretRef references the same-namespace Secret key holding the GitHub App PEM private key.
	SecretRef SecretKeyRef `json:"secretRef"`
}

// ForgeConfig is the single unified forge block on RepositorySpec.
// +kubebuilder:validation:XValidation:rule="!(has(self.tokenSecretRef) && has(self.githubApp))",message="tokenSecretRef and githubApp are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="!(has(self.githubApp) && self.provider != 'github')",message="githubApp authentication is only valid when provider is github"
// +kubebuilder:validation:XValidation:rule="!(self.provider in ['gitea', 'forgejo'] && (!has(self.baseUrl) || size(self.baseUrl) == 0))",message="baseUrl is required when provider is gitea or forgejo"
type ForgeConfig struct {
	// Provider selects the forge API driver (github, gitlab, gitea, or forgejo).
	Provider ForgeProvider `json:"provider"`

	// BaseURL is the forge API base URL. Optional for github and gitlab, required for gitea and forgejo.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	BaseURL string `json:"baseUrl,omitempty"`

	// Owner is the organization, user, or GitLab group path owning the repository.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Owner string `json:"owner"`

	// Repo is the repository or project name within Owner.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Repo string `json:"repo"`

	// DefaultBranch is the target base branch for pull or merge requests.
	// +kubebuilder:default="main"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	DefaultBranch string `json:"defaultBranch,omitempty"`

	// BranchPrefix prefixes branches created by Faber for pull or merge requests.
	// +kubebuilder:default="agent/"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +optional
	BranchPrefix string `json:"branchPrefix,omitempty"`

	// TokenSecretRef points to a same-namespace Secret key holding a forge API token.
	// Mutually exclusive with githubApp.
	// +optional
	TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`

	// GitHubApp configures GitHub App authentication when Provider is github.
	// Mutually exclusive with tokenSecretRef.
	// +optional
	GitHubApp *GitHubAppAuth `json:"githubApp,omitempty"`
}

// RepoContextConfig holds curated repository standards pinned into the cached prompt prefix.
type RepoContextConfig struct {
	// Inline holds concise repository conventions directly in the CR.
	// +kubebuilder:validation:MaxLength=8192
	// +optional
	Inline string `json:"inline,omitempty"`

	// ConfigMapRef loads curated repository conventions from a ConfigMap in the same namespace.
	// +optional
	ConfigMapRef *ConfigMapKeyRef `json:"configMapRef,omitempty"`
}

// RepositoryValidator defines per-repository sandbox validation mode, image, commands,
// and optional in-cluster mirror connector.
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode != 'mirror' || has(self.mirrorConnectorRef)",message="mirrorConnectorRef is required when validator.mode is mirror"
// +kubebuilder:validation:XValidation:rule="(!has(self.mode) || self.mode == 'image') ? !has(self.mirrorConnectorRef) : true",message="mirrorConnectorRef must be omitted when validator.mode is image"
type RepositoryValidator struct {
	// Mode selects zero-egress pre-baked image validation (image) or in-cluster mirror egress (mirror).
	// +kubebuilder:default="image"
	// +optional
	Mode ValidatorMode `json:"mode,omitempty"`

	// Image is the container image used to run offline validation commands in the sandbox.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Image string `json:"image,omitempty"`

	// Command lists explicit validation shell commands executed inside the sandbox.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=512
	// +optional
	Command []string `json:"command,omitempty"`

	// Profiles selects built-in deterministic offline validation presets expanded before Command.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Profiles []ValidatorProfile `json:"profiles,omitempty"`

	// SandboxTemplateRef references an explicit agent-sandbox SandboxTemplate.
	// +optional
	SandboxTemplateRef *ObjectRef `json:"sandboxTemplateRef,omitempty"`

	// MirrorConnectorRef references a same-namespace Connector providing an in-cluster
	// package mirror (such as Athens, Verdaccio, or devpi) when Mode is mirror.
	// +optional
	MirrorConnectorRef *LocalObjectRef `json:"mirrorConnectorRef,omitempty"`

	// Timeout bounds validation execution time inside the sandbox.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// DefaultHardDenyPaths returns the baseline repository path globs unconditionally
// blocked by Faber regardless of CR configuration.
func DefaultHardDenyPaths() []string {
	return []string{
		"talos/**",
		".github/workflows/**",
		"flux/**",
	}
}

// RepositoryGuardrails defines repository-wide hard diff gates enforced in operator code.
type RepositoryGuardrails struct {
	// AllowPaths restricts repository edits to matching path globs when non-empty.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	AllowPaths []string `json:"allowPaths,omitempty"`

	// DenyPaths lists repository path globs that Faber may never modify.
	// +kubebuilder:default={"talos/**",".github/workflows/**","flux/**"}
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	DenyPaths []string `json:"denyPaths,omitempty"`

	// MaxChangedFiles caps the number of files modified by any single PR.
	// +kubebuilder:default=20
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +optional
	MaxChangedFiles int32 `json:"maxChangedFiles,omitempty"`

	// MaxChangedLines caps the total added and removed lines in any single PR.
	// +kubebuilder:default=500
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	// +optional
	MaxChangedLines int32 `json:"maxChangedLines,omitempty"`

	// SecretScan requires scanning proposed diffs for secrets before opening a PR.
	// +kubebuilder:default=true
	// +optional
	SecretScan *bool `json:"secretScan,omitempty"`

	// RequireValidation requires a passing sandbox validation verdict before opening a PR.
	// +kubebuilder:default=true
	// +optional
	RequireValidation *bool `json:"requireValidation,omitempty"`

	// ProtectedWorkloads protects sensitive workloads from automated resource reduction or edits.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	ProtectedWorkloads []ProtectedWorkloadSelector `json:"protectedWorkloads,omitempty"`
}

// EffectiveDenyPaths returns the deduplicated union of baseline hard-deny paths
// and any additional DenyPaths configured on the repository.
func (g RepositoryGuardrails) EffectiveDenyPaths() []string {
	out := DefaultHardDenyPaths()
	for _, p := range g.DenyPaths {
		if p == "" || slices.Contains(out, p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// RepositoryLearning configures closed-loop active learning rules for a Repository.
// +kubebuilder:validation:XValidation:rule="!has(self.rulesFile) || size(self.rulesFile) == 0 || (!self.rulesFile.startsWith('/') && !self.rulesFile.contains('..') && !self.rulesFile.contains('\\\\'))",message="rulesFile must be a relative path without leading slash or path traversal"
type RepositoryLearning struct {
	// Enabled toggles active learning for this repository. Defaults to true when omitted.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// RulesFile is the repository-relative path where human-reviewed rules live.
	// +kubebuilder:default=".faber/rules.md"
	// +kubebuilder:validation:MaxLength=256
	// +optional
	RulesFile string `json:"rulesFile,omitempty"`

	// Cooldown enforces a minimum interval between automated learning rule pull requests.
	// +kubebuilder:default="24h"
	// +optional
	Cooldown *metav1.Duration `json:"cooldown,omitempty"`

	// MinSignals sets the minimum qualifying verified signals required before proposing a rules PR.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MinSignals int32 `json:"minSignals,omitempty"`

	// MaxRules caps the maximum number of active rules maintained in rulesFile.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=500
	// +optional
	MaxRules int32 `json:"maxRules,omitempty"`

	// Draft opens automated learning pull requests as drafts when true.
	// +optional
	Draft *bool `json:"draft,omitempty"`

	// PRLabels attaches optional forge labels to automated learning pull requests.
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=64
	// +optional
	PRLabels []string `json:"prLabels,omitempty"`
}

// OwnershipOverride maps a specific Kubernetes workload to a repository path,
// overriding automatic Flux, Argo CD, or OCI image label discovery.
// +kubebuilder:validation:XValidation:rule="!has(self.deployPath) || size(self.deployPath) == 0 || (!self.deployPath.startsWith('/') && !self.deployPath.contains('..'))",message="deployPath must be a relative path without leading slash or path traversal"
// +kubebuilder:validation:XValidation:rule="!has(self.sourcePath) || size(self.sourcePath) == 0 || (!self.sourcePath.startsWith('/') && !self.sourcePath.contains('..'))",message="sourcePath must be a relative path without leading slash or path traversal"
type OwnershipOverride struct {
	// WorkloadKind optionally matches the Kubernetes resource kind (for example Deployment or StatefulSet).
	// +kubebuilder:validation:MaxLength=64
	// +optional
	WorkloadKind string `json:"workloadKind,omitempty"`

	// WorkloadName matches the target workload name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	WorkloadName string `json:"workloadName"`

	// Namespace optionally restricts this override to a single namespace.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// DeployPath is the repository-relative path holding deployment manifests for the workload.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	DeployPath string `json:"deployPath,omitempty"`

	// SourcePath is the repository-relative path holding source code for the workload.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	SourcePath string `json:"sourcePath,omitempty"`
}

// RepositorySpec defines forge access, sandbox validation, hard diff guardrails,
// active learning, and workload ownership overrides for a Git repository.
// +kubebuilder:validation:XValidation:rule="!has(self.url) || size(self.url) == 0 || self.url.startsWith('https://') || self.url.startsWith('http://')",message="url must start with https:// or http://"
type RepositorySpec struct {
	// Kind classifies the repository content (gitops, app, iac, or helm).
	// +kubebuilder:default="gitops"
	// +optional
	Kind RepositoryKind `json:"kind,omitempty"`

	// URL is the canonical HTTPS or HTTP repository clone URL used by the ownership resolver.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	URL string `json:"url,omitempty"`

	// Forge configures the unified Git forge provider, coordinates, and credentials.
	Forge ForgeConfig `json:"forge"`

	// Context supplies curated repository conventions pinned in the cached prompt prefix.
	// +optional
	Context *RepoContextConfig `json:"context,omitempty"`

	// Validator configures per-repository sandbox validation (image or mirror mode).
	// +optional
	Validator *RepositoryValidator `json:"validator,omitempty"`

	// Guardrails defines repository-wide hard diff gates enforced in operator code.
	// +optional
	Guardrails RepositoryGuardrails `json:"guardrails,omitempty"`

	// Learning configures closed-loop active learning rules for this repository.
	// +optional
	Learning *RepositoryLearning `json:"learning,omitempty"`

	// OwnershipOverrides explicitly binds Kubernetes workloads to paths in this repository.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	OwnershipOverrides []OwnershipOverride `json:"ownershipOverrides,omitempty"`
}

// RepositoryStatus defines the observed connectivity and sync state of a Repository.
type RepositoryStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Ready indicates whether forge credentials and repository access are healthy.
	// +optional
	Ready bool `json:"ready,omitempty"`

	// DefaultBranchSHA records the latest observed commit SHA on the default branch.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	DefaultBranchSHA string `json:"defaultBranchSha,omitempty"`

	// LastSyncedAt records when repository metadata was last synchronized.
	// +optional
	LastSyncedAt *metav1.Time `json:"lastSyncedAt,omitempty"`

	// Conditions represent the latest available observations of the repository state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=frepo,categories=faber
// +kubebuilder:printcolumn:name="Kind",type="string",JSONPath=".spec.kind"
// +kubebuilder:printcolumn:name="Provider",type="string",JSONPath=".spec.forge.provider"
// +kubebuilder:printcolumn:name="Repo",type="string",JSONPath=".spec.forge.repo"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Repository declares a Git repository, unified forge credentials, sandbox validator,
// hard diff guardrails, active learning configuration, and workload ownership overrides.
type Repository struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RepositorySpec   `json:"spec,omitempty"`
	Status RepositoryStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RepositoryList contains a list of Repository.
type RepositoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Repository `json:"items"`
}
