package v1alpha1

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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

// GitOpsRepositorySpec defines the desired state of a GitOpsRepository.
type GitOpsRepositorySpec struct {
	// GitHub configures the target GitHub repository and GitHub App credentials.
	GitHub GitHubConfig `json:"github"`

	// Context supplies curated repository standards pinned into the cached prompt prefix.
	// +optional
	Context *RepoContextConfig `json:"context,omitempty"`

	// Validation configures default sandbox validation commands and template.
	// +optional
	Validation *ValidationConfig `json:"validation,omitempty"`

	// Guardrails configures repository-wide hard safety gates enforced by the operator.
	// +optional
	Guardrails RepoGuardrails `json:"guardrails,omitempty"`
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
