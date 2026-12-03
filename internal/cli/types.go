// Package cli implements the faberctl operator CLI and HTTP API client.
package cli

import (
	"encoding/json"
	"fmt"
	"time"
)

// DefaultServerURL is the default faber HTTP API base URL.
const DefaultServerURL = "https://faber.example.com"

// DefaultTimeout is the default HTTP request timeout for faberctl calls.
const DefaultTimeout = 30 * time.Second

// HealthResponse represents GET /api/v1/health.
type HealthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	Error   string `json:"error,omitempty"`
}

// VersionReport is the structured payload emitted by "faberctl version --json".
type VersionReport struct {
	CLIVersion string          `json:"cliVersion"`
	Server     string          `json:"server"`
	Health     *HealthResponse `json:"health,omitempty"`
}

// WindowStats summarizes run counts, phase distribution, tokens and spend over a window.
type WindowStats struct {
	Total           int            `json:"total"`
	ByPhase         map[string]int `json:"byPhase"`
	CostUSD         float64        `json:"costUsd"`
	InputTokens     int64          `json:"inputTokens"`
	CachedTokens    int64          `json:"cachedTokens"`
	OutputTokens    int64          `json:"outputTokens"`
	ReasoningTokens int64          `json:"reasoningTokens"`
	CacheHitRatio   float64        `json:"cacheHitRatio"`
}

// PRStats summarizes pull request outcomes across stored runs.
type PRStats struct {
	Opened   int `json:"opened"`
	Open     int `json:"open"`
	Merged   int `json:"merged"`
	Closed   int `json:"closed"`
	Skipped  int `json:"skipped"`
	Failed   int `json:"failed"`
	Verified int `json:"verified"`
}

// PolicySummary aggregates health, run volume, spend and PR outcomes for one policy.
type PolicySummary struct {
	PolicyName    string     `json:"policyName"`
	RepoName      string     `json:"repoName,omitempty"`
	ActiveRuns    int        `json:"activeRuns"`
	Runs7d        int        `json:"runs7d"`
	Runs30d       int        `json:"runs30d"`
	Succeeded30d  int        `json:"succeeded30d"`
	Failed30d     int        `json:"failed30d"`
	Skipped30d    int        `json:"skipped30d"`
	CostUSD7d     float64    `json:"costUsd7d"`
	CostUSD30d    float64    `json:"costUsd30d"`
	InputTokens   int64      `json:"inputTokens"`
	CachedTokens  int64      `json:"cachedTokens"`
	CacheHitRatio float64    `json:"cacheHitRatio"`
	PRsOpened     int        `json:"prsOpened"`
	PRsMerged     int        `json:"prsMerged"`
	PRsClosed     int        `json:"prsClosed"`
	PRsVerified   int        `json:"prsVerified"`
	PolicyDenials int        `json:"policyDenials"`
	LastPhase     string     `json:"lastPhase,omitempty"`
	LastRunAt     *time.Time `json:"lastRunAt,omitempty"`
}

// OverviewStats represents GET /api/v1/overview.
type OverviewStats struct {
	GeneratedAt        time.Time       `json:"generatedAt"`
	ActiveRuns         int             `json:"activeRuns"`
	ActiveByTier       map[string]int  `json:"activeByTier"`
	Runs7d             WindowStats     `json:"runs7d"`
	Runs30d            WindowStats     `json:"runs30d"`
	PRs                PRStats         `json:"prs"`
	TotalRuns          int             `json:"totalRuns"`
	TotalCostUSD       float64         `json:"totalCostUsd"`
	TotalInputTokens   int64           `json:"totalInputTokens"`
	TotalCachedTokens  int64           `json:"totalCachedTokens"`
	CacheHitRatio      float64         `json:"cacheHitRatio"`
	PolicyDenialsTotal int             `json:"policyDenialsTotal"`
	PolicyDenials      map[string]int  `json:"policyDenials"`
	Policies           []PolicySummary `json:"policies"`
}

// RunRecord represents a stored RemediationRun record returned by the HTTP API.
type RunRecord struct {
	ID              string     `json:"id"`
	Namespace       string     `json:"namespace"`
	Name            string     `json:"name"`
	PolicyName      string     `json:"policyName"`
	RepoName        string     `json:"repoName"`
	DedupeKey       string     `json:"dedupeKey,omitempty"`
	TargetPath      string     `json:"targetPath,omitempty"`
	RootCause       string     `json:"rootCause,omitempty"`
	TriggerSource   string     `json:"triggerSource,omitempty"`
	Phase           string     `json:"phase"`
	Tier            int        `json:"tier"`
	DryRun          bool       `json:"dryRun"`
	InputJSON       string     `json:"inputJson,omitempty"`
	OutputJSON      string     `json:"outputJson,omitempty"`
	ModelPrimary    string     `json:"modelPrimary,omitempty"`
	ModelVerifier   string     `json:"modelVerifier,omitempty"`
	Steps           int        `json:"steps"`
	InputTokens     int64      `json:"inputTokens"`
	CachedTokens    int64      `json:"cachedTokens"`
	OutputTokens    int64      `json:"outputTokens"`
	ReasoningTokens int64      `json:"reasoningTokens"`
	CostUSD         float64    `json:"costUsd"`
	PRURL           string     `json:"prUrl,omitempty"`
	PRNumber        int        `json:"prNumber,omitempty"`
	PRBranch        string     `json:"prBranch,omitempty"`
	PRCommitSHA     string     `json:"prCommitSha,omitempty"`
	PRVerified      bool       `json:"prVerified,omitempty"`
	PRState         string     `json:"prState,omitempty"`
	Lesson          string     `json:"lesson,omitempty"`
	SuggestedRule   string     `json:"suggestedRule,omitempty"`
	Error           string     `json:"error,omitempty"`
	StartedAt       time.Time  `json:"startedAt"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

// RunStep represents a chronological execution step in a run.
type RunStep struct {
	ID           string    `json:"id"`
	RunID        string    `json:"runId"`
	Seq          int       `json:"seq"`
	Kind         string    `json:"kind"`
	Model        string    `json:"model,omitempty"`
	Name         string    `json:"name,omitempty"`
	PayloadJSON  string    `json:"payloadJson,omitempty"`
	Truncated    bool      `json:"truncated,omitempty"`
	RawBlobID    string    `json:"rawBlobId,omitempty"`
	DurationMs   int64     `json:"durationMs,omitempty"`
	InputTokens  int64     `json:"inputTokens,omitempty"`
	CachedTokens int64     `json:"cachedTokens,omitempty"`
	OutputTokens int64     `json:"outputTokens,omitempty"`
	CostUSD      float64   `json:"costUsd,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

// ArtifactMeta describes one stored run artifact without its body.
type ArtifactMeta struct {
	ID          string    `json:"id"`
	RunID       string    `json:"runId"`
	Kind        string    `json:"kind"`
	ContentType string    `json:"contentType"`
	SizeBytes   int64     `json:"sizeBytes"`
	CreatedAt   time.Time `json:"createdAt"`
}

// RunApprovalView represents the optional approval object returned by GET /api/v1/runs/{id}.
type RunApprovalView struct {
	Required  bool       `json:"required"`
	State     string     `json:"state"`
	Decision  string     `json:"decision"`
	DecidedBy string     `json:"decidedBy,omitempty"`
	DecidedAt *time.Time `json:"decidedAt,omitempty"`
	Comment   string     `json:"comment,omitempty"`
	ExpiresAt time.Time  `json:"expiresAt"`
}

// RunDetailResponse represents GET /api/v1/runs/{id}.
type RunDetailResponse struct {
	Run       RunRecord        `json:"run"`
	Steps     []RunStep        `json:"steps"`
	Artifacts []ArtifactMeta   `json:"artifacts"`
	Approval  *RunApprovalView `json:"approval,omitempty"`
}

// ListRunsResponse represents GET /api/v1/runs.
type ListRunsResponse struct {
	Items []RunRecord `json:"items"`
	Count int         `json:"count"`
}

// RunListFilter configures query parameters for GET /api/v1/runs.
type RunListFilter struct {
	Policy  string
	Phase   string
	Tier    *int
	PRState string
	Since   string
	Limit   int
}

// RunEvent represents a single SSE event streamed by GET /api/v1/events.
type RunEvent struct {
	ID          int64     `json:"id"`
	RunID       string    `json:"runId"`
	PolicyName  string    `json:"policyName,omitempty"`
	Type        string    `json:"type"`
	PayloadJSON string    `json:"payloadJson,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// RunDiffResult represents the resolved git_diff artifact for a run.
type RunDiffResult struct {
	RunID       string `json:"runId"`
	ArtifactID  string `json:"artifactId"`
	Kind        string `json:"kind"`
	ContentType string `json:"contentType"`
	SizeBytes   int64  `json:"sizeBytes"`
	Diff        string `json:"diff"`
}

// TriggerRunRequest is the JSON payload for POST /api/v1/policies/{name}/runs.
type TriggerRunRequest struct {
	Namespace string          `json:"namespace,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	DryRun    bool            `json:"dryRun,omitempty"`
	DedupeKey string          `json:"dedupeKey,omitempty"`
}

// TriggerRunResponse is returned by POST /api/v1/policies/{name}/runs.
type TriggerRunResponse struct {
	RunID      string `json:"runId"`
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	PolicyName string `json:"policyName"`
	DedupeKey  string `json:"dedupeKey,omitempty"`
	DryRun     bool   `json:"dryRun"`
	Phase      string `json:"phase"`
}

// InvokeRequest is the JSON payload for POST /v1/invoke/{policy}.
type InvokeRequest struct {
	Namespace      string          `json:"namespace,omitempty"`
	Input          json.RawMessage `json:"input,omitempty"`
	DryRun         bool            `json:"dryRun,omitempty"`
	DedupeKey      string          `json:"dedupeKey,omitempty"`
	TimeoutSeconds int             `json:"timeoutSeconds,omitempty"`
}

// InvokePRResponse summarizes pull request metadata from synchronous invoke.
type InvokePRResponse struct {
	URL       string `json:"url,omitempty"`
	Number    int    `json:"number,omitempty"`
	Branch    string `json:"branch,omitempty"`
	CommitSHA string `json:"commitSha,omitempty"`
	Verified  bool   `json:"verified,omitempty"`
	State     string `json:"state,omitempty"`
}

// InvokeApprovalResponse carries approval details returned by synchronous invoke.
type InvokeApprovalResponse struct {
	Required   bool       `json:"required"`
	State      string     `json:"state"`
	Decision   string     `json:"decision"`
	DecidedBy  string     `json:"decidedBy,omitempty"`
	DecidedAt  *time.Time `json:"decidedAt,omitempty"`
	Comment    string     `json:"comment,omitempty"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	ApproveURL string     `json:"approveUrl,omitempty"`
	RejectURL  string     `json:"rejectUrl,omitempty"`
}

// InvokeUsageResponse summarizes token and USD accounting from synchronous invoke.
type InvokeUsageResponse struct {
	InputTokens     int64   `json:"inputTokens"`
	CachedTokens    int64   `json:"cachedTokens"`
	OutputTokens    int64   `json:"outputTokens"`
	ReasoningTokens int64   `json:"reasoningTokens"`
	CostUSD         float64 `json:"costUsd"`
}

// InvokeResponse represents POST /v1/invoke/{policy}.
type InvokeResponse struct {
	RunID         string                  `json:"runId"`
	RunName       string                  `json:"runName"`
	Namespace     string                  `json:"namespace"`
	Policy        string                  `json:"policy"`
	Phase         string                  `json:"phase"`
	Tier          int                     `json:"tier"`
	DryRun        bool                    `json:"dryRun"`
	Steps         int                     `json:"steps"`
	Output        json.RawMessage         `json:"output,omitempty"`
	PR            *InvokePRResponse       `json:"pr,omitempty"`
	Approval      *InvokeApprovalResponse `json:"approval,omitempty"`
	Usage         InvokeUsageResponse     `json:"usage"`
	SuggestedRule string                  `json:"suggestedRule,omitempty"`
	Error         string                  `json:"error,omitempty"`
	DurationMs    int64                   `json:"durationMs"`
}

// CancelRunResponse represents POST /api/v1/runs/{id}/cancel.
type CancelRunResponse struct {
	RunID           string `json:"runId"`
	Phase           string `json:"phase"`
	CancelRequested bool   `json:"cancelRequested"`
}

// ApprovalDecisionRequest is the JSON payload for approve and reject endpoints.
type ApprovalDecisionRequest struct {
	Actor   string `json:"actor,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// ApprovalDecisionResponse represents POST /api/v1/runs/{id}/approve and /reject.
type ApprovalDecisionResponse struct {
	RunID     string     `json:"runId"`
	Decision  string     `json:"decision"`
	State     string     `json:"state"`
	DecidedBy string     `json:"decidedBy"`
	DecidedAt *time.Time `json:"decidedAt,omitempty"`
	Comment   string     `json:"comment,omitempty"`
	ExpiresAt time.Time  `json:"expiresAt"`
}

// PolicyView is the compact view of a MaintenancePolicy returned by GET /api/v1/policies.
type PolicyView struct {
	Name              string    `json:"name"`
	Namespace         string    `json:"namespace"`
	CreationTimestamp time.Time `json:"creationTimestamp"`
	EffectiveModel    *struct {
		ProfileName string `json:"profileName,omitempty"`
		Primary     string `json:"primary"`
		Fallback    string `json:"fallback,omitempty"`
		Verifier    string `json:"verifier,omitempty"`
	} `json:"effectiveModel,omitempty"`
	Spec   PolicySpecView   `json:"spec"`
	Status PolicyStatusView `json:"status"`
}

// PolicySpecView holds the subset of MaintenancePolicySpec needed for table formatting.
type PolicySpecView struct {
	Suspended     bool `json:"suspended"`
	RepositoryRef struct {
		Name string `json:"name"`
	} `json:"repositoryRef"`
	Model struct {
		Primary  string `json:"primary"`
		Verifier string `json:"verifier,omitempty"`
	} `json:"model"`
	Tools struct {
		Sandbox *struct {
			Enabled bool `json:"enabled"`
		} `json:"sandbox,omitempty"`
	} `json:"tools"`
}

// PolicyStatusView holds the subset of MaintenancePolicyStatus needed for table formatting.
type PolicyStatusView struct {
	Ready             bool       `json:"ready"`
	ActiveRuns        int32      `json:"activeRuns"`
	EffectiveModel    string     `json:"effectiveModel,omitempty"`
	EffectiveVerifier string     `json:"effectiveVerifier,omitempty"`
	ModelProfile      string     `json:"modelProfile,omitempty"`
	LastRunTime       *time.Time `json:"lastRunTime,omitempty"`
}

// ListPoliciesResponse represents GET /api/v1/policies.
type ListPoliciesResponse struct {
	Items []PolicyView `json:"items"`
	Count int          `json:"count"`
}

// RepositoryView is the compact view of a GitOpsRepository returned by GET /api/v1/repositories.
type RepositoryView struct {
	Name               string               `json:"name"`
	Namespace          string               `json:"namespace"`
	CreationTimestamp  time.Time            `json:"creationTimestamp"`
	EffectiveDenyPaths []string             `json:"effectiveDenyPaths"`
	Forge              RepositoryForgeView  `json:"forge,omitempty"`
	Spec               RepositorySpecView   `json:"spec"`
	Status             RepositoryStatusView `json:"status"`
}

// RepositoryForgeView holds resolved forge coordinates returned by GET /api/v1/repositories.
type RepositoryForgeView struct {
	Provider      string `json:"provider,omitempty"`
	BaseURL       string `json:"baseUrl,omitempty"`
	WebURL        string `json:"webUrl,omitempty"`
	Owner         string `json:"owner,omitempty"`
	Repo          string `json:"repo,omitempty"`
	DefaultBranch string `json:"defaultBranch,omitempty"`
	BranchPrefix  string `json:"branchPrefix,omitempty"`
}

// RepositorySpecView holds the subset of GitOpsRepositorySpec needed for table formatting.
type RepositorySpecView struct {
	GitHub struct {
		Owner         string `json:"owner"`
		Repo          string `json:"repo"`
		DefaultBranch string `json:"defaultBranch,omitempty"`
		BranchPrefix  string `json:"branchPrefix,omitempty"`
	} `json:"github"`
	Forge *RepositoryForgeView `json:"forge,omitempty"`
}

// RepositoryStatusView holds the subset of GitOpsRepositoryStatus needed for table formatting.
type RepositoryStatusView struct {
	Ready bool `json:"ready"`
}

// ListRepositoriesResponse represents GET /api/v1/repositories.
type ListRepositoriesResponse struct {
	Items []RepositoryView `json:"items"`
	Count int              `json:"count"`
}

// AuditEvent represents one immutable governance audit record returned by GET /api/v1/audit.
type AuditEvent struct {
	Timestamp time.Time      `json:"timestamp"`
	EventType string         `json:"eventType"`
	Namespace string         `json:"namespace,omitempty"`
	Policy    string         `json:"policy,omitempty"`
	RunID     string         `json:"runId,omitempty"`
	Actor     string         `json:"actor,omitempty"`
	Outcome   string         `json:"outcome,omitempty"`
	Reason    string         `json:"reason,omitempty"`
	CommitSHA string         `json:"commitSha,omitempty"`
	PRURL     string         `json:"prUrl,omitempty"`
	CostUSD   float64        `json:"costUsd,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

// AuditListResponse represents the JSON envelope returned by GET /api/v1/audit.
type AuditListResponse struct {
	Items []AuditEvent `json:"items"`
	Count int          `json:"count"`
}

// AuditFilter configures query parameters for GET /api/v1/audit.
type AuditFilter struct {
	Policy    string
	Namespace string
	EventType string
	Since     string
	Limit     int
}

// SystemPauseState represents the global kill switch state returned by /api/v1/system/pause.
type SystemPauseState struct {
	Paused    bool      `json:"paused"`
	Reason    string    `json:"reason,omitempty"`
	Actor     string    `json:"actor,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// SystemPauseRequest is the payload sent to POST /api/v1/system/pause.
type SystemPauseRequest struct {
	Paused bool   `json:"paused"`
	Reason string `json:"reason,omitempty"`
}

// ResetCircuitResponse is returned by POST /api/v1/policies/{name}/circuit/reset.
type ResetCircuitResponse struct {
	Reset      bool   `json:"reset"`
	Automation string `json:"automation"`
	Namespace  string `json:"namespace"`
	WasOpen    bool   `json:"wasOpen"`
}

// PolicyShadowSummary aggregates Shadow Mode runs, proposed actions and cost for one policy.
type PolicyShadowSummary struct {
	PolicyName      string  `json:"policyName"`
	Namespace       string  `json:"namespace"`
	Runs            int     `json:"runs"`
	ProposedActions int     `json:"proposedActions"`
	CostUSD         float64 `json:"costUsd"`
}

// ShadowScorecard summarizes Shadow Mode execution metrics returned by GET /api/v1/scorecard.
type ShadowScorecard struct {
	WindowDays               int                   `json:"windowDays"`
	TotalRuns                int                   `json:"totalRuns"`
	ShadowRuns               int                   `json:"shadowRuns"`
	ProposedActions          int                   `json:"proposedActions"`
	TotalCostUSD             float64               `json:"totalCostUsd"`
	ModelSpendUSD            float64               `json:"modelSpendUsd"`
	CostPerRunUSD            float64               `json:"costPerRunUsd"`
	SaaSBenchmarkPerRunUSD   float64               `json:"saasBenchmarkPerRunUsd"`
	SaaSBenchmarkTotalUSD    float64               `json:"saasBenchmarkTotalUsd"`
	EstimatedSavingsUSD      float64               `json:"estimatedSavingsUsd"`
	VerifiedRuns             int                   `json:"verifiedRuns"`
	VerifiedOutcomes         int                   `json:"verifiedOutcomes"`
	VerifiedPrecision        float64               `json:"verifiedPrecision"`
	MedianTimeToBriefSeconds float64               `json:"medianTimeToBriefSeconds"`
	HumanAckBaselineSeconds  float64               `json:"humanAckBaselineSeconds"`
	TimeSavedVsHumanSeconds  float64               `json:"timeSavedVsHumanSeconds"`
	PreCheckSkippedTriggers  int                   `json:"preCheckSkippedTriggers"`
	PreCheckSkipRate         float64               `json:"preCheckSkipRate"`
	ByPolicy                 []PolicyShadowSummary `json:"byPolicy"`
}

// LearningSignal represents one active learning feedback signal returned by GET /api/v1/learning.
type LearningSignal struct {
	ID                   string    `json:"id"`
	RepoNamespace        string    `json:"repoNamespace"`
	RepoName             string    `json:"repoName"`
	PolicyName           string    `json:"policyName,omitempty"`
	RunID                string    `json:"runId,omitempty"`
	Source               string    `json:"source"`
	PRNumber             int       `json:"prNumber,omitempty"`
	Actor                string    `json:"actor,omitempty"`
	Summary              string    `json:"summary"`
	RuleCandidate        string    `json:"ruleCandidate,omitempty"`
	Fingerprint          string    `json:"fingerprint"`
	CreatedAt            time.Time `json:"createdAt"`
	ConsumedByProposalID string    `json:"consumedByProposalId,omitempty"`
}

// LearningProposal represents a synthesized rules update proposal returned by learning endpoints.
type LearningProposal struct {
	ID            string    `json:"id"`
	RepoNamespace string    `json:"repoNamespace"`
	RepoName      string    `json:"repoName"`
	RulesFile     string    `json:"rulesFile"`
	RulesMarkdown string    `json:"rulesMarkdown"`
	SignalIDs     []string  `json:"signalIds"`
	PRNumber      int       `json:"prNumber,omitempty"`
	PRURL         string    `json:"prUrl,omitempty"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// LearningResponse is returned by GET /api/v1/learning.
type LearningResponse struct {
	Enabled   bool               `json:"enabled"`
	Signals   []LearningSignal   `json:"signals"`
	Proposals []LearningProposal `json:"proposals"`
}

// MemoryEntry represents one operational memory record returned by /api/v1/memory.
type MemoryEntry struct {
	ID                 string    `json:"id"`
	TenantNamespace    string    `json:"tenantNamespace"`
	AutomationName     string    `json:"automationName,omitempty"`
	Tier               string    `json:"tier"`
	Source             string    `json:"source"`
	Summary            string    `json:"summary"`
	Content            string    `json:"content"`
	ReinforcementCount int       `json:"reinforcementCount"`
	VerifiedRunID      string    `json:"verifiedRunId,omitempty"`
	ParentID           string    `json:"parentId,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	UpdatedAt          time.Time `json:"updatedAt"`
}

// MemoryListResponse is returned by GET /api/v1/memory.
type MemoryListResponse struct {
	Enabled bool          `json:"enabled"`
	Entries []MemoryEntry `json:"entries"`
}

// MemoryDeleteResponse is returned by DELETE /api/v1/memory/{id}.
type MemoryDeleteResponse struct {
	Status string `json:"status"`
	ID     string `json:"id"`
}

// MemoryQueryOptions filters GET /api/v1/memory list and search requests.
type MemoryQueryOptions struct {
	Namespace     string
	Query         string
	Tier          string
	Automation    string
	IncludeBronze *bool
	Limit         int
}

// LearningListOptions filters GET /api/v1/learning.
type LearningListOptions struct {
	Namespace  string
	Repo       string
	Unconsumed bool
	Limit      int
}

// LearningProposeRequest is sent to POST /api/v1/learning/propose.
type LearningProposeRequest struct {
	Namespace string `json:"namespace,omitempty"`
	Repo      string `json:"repo"`
	Force     bool   `json:"force,omitempty"`
}

// LearningProposeResponse represents either an opened LearningProposal or a noop response.
type LearningProposeResponse struct {
	ID            string    `json:"id,omitempty"`
	RepoNamespace string    `json:"repoNamespace,omitempty"`
	RepoName      string    `json:"repoName,omitempty"`
	RulesFile     string    `json:"rulesFile,omitempty"`
	RulesMarkdown string    `json:"rulesMarkdown,omitempty"`
	SignalIDs     []string  `json:"signalIds,omitempty"`
	PRNumber      int       `json:"prNumber,omitempty"`
	PRURL         string    `json:"prUrl,omitempty"`
	Status        string    `json:"status"`
	Reason        string    `json:"reason,omitempty"`
	CreatedAt     time.Time `json:"createdAt,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt,omitempty"`
}

// ClusterView represents one TargetCluster entry returned by GET /api/v1/clusters.
type ClusterView struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	Mode              string            `json:"mode"`
	Endpoint          string            `json:"endpoint,omitempty"`
	ReadOnly          bool              `json:"readOnly"`
	DefaultNamespace  string            `json:"defaultNamespace,omitempty"`
	AllowedNamespaces []string          `json:"allowedNamespaces,omitempty"`
	Ready             bool              `json:"ready"`
	KubernetesVersion string            `json:"kubernetesVersion,omitempty"`
	LastCheckedAt     *time.Time        `json:"lastCheckedAt,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
}

// FleetCluster represents one federated spoke cluster returned by GET /api/v1/fleet/clusters.
type FleetCluster struct {
	ClusterID       string    `json:"clusterId"`
	DisplayName     string    `json:"displayName,omitempty"`
	Region          string    `json:"region,omitempty"`
	Version         string    `json:"version,omitempty"`
	Status          string    `json:"status"`
	SummaryJSON     string    `json:"summaryJson,omitempty"`
	LastHeartbeatAt time.Time `json:"lastHeartbeatAt"`
}

// FleetRunSummary represents one aggregated spoke run returned by GET /api/v1/fleet/runs.
type FleetRunSummary struct {
	ClusterID     string    `json:"clusterId"`
	RunID         string    `json:"runId"`
	Namespace     string    `json:"namespace"`
	PolicyName    string    `json:"policyName"`
	Phase         string    `json:"phase"`
	Tier          int       `json:"tier"`
	CostUSD       float64   `json:"costUsd"`
	PRURL         string    `json:"prUrl,omitempty"`
	ApprovalState string    `json:"approvalState,omitempty"`
	StartedAt     time.Time `json:"startedAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// FleetRunsFilter configures query parameters for GET /api/v1/fleet/runs.
type FleetRunsFilter struct {
	Cluster   string
	Status    string
	Policy    string
	Namespace string
	Limit     int
}

// FleetDecisionRequest is sent to POST /api/v1/fleet/clusters/{clusterId}/runs/{runId}/approve or /reject.
type FleetDecisionRequest struct {
	Reason  string `json:"reason,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// FleetCommand represents a queued Hub-to-Spoke control command.
type FleetCommand struct {
	ID        string    `json:"id"`
	ClusterID string    `json:"clusterId"`
	RunID     string    `json:"runId,omitempty"`
	Action    string    `json:"action"`
	Actor     string    `json:"actor"`
	Reason    string    `json:"reason,omitempty"`
	Comment   string    `json:"comment,omitempty"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
}

// APIError represents an HTTP error response returned by the faber API.
type APIError struct {
	StatusCode int
	Message    string
}

// Error implements the error interface.
func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("server returned HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("server returned HTTP %d", e.StatusCode)
}

func isTerminalPhase(phase string) bool {
	switch phase {
	case "Succeeded", "Failed", "Skipped", "Cancelled":
		return true
	default:
		return false
	}
}

func isWatchStopPhase(phase string) bool {
	return isTerminalPhase(phase) || phase == "WaitingApproval"
}
