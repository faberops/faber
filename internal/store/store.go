// Package store defines persistence interfaces and drivers for faber runs,
// execution steps, compressed artifacts and live SSE events.
package store

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned when a requested record does not exist.
var ErrNotFound = errors.New("store: record not found")

// ErrConflict is returned when an atomic state transition conflicts with existing state.
var ErrConflict = errors.New("store: conflict")

// ErrAlreadyVoted is returned when an actor attempts to cast a duplicate approval vote.
var ErrAlreadyVoted = errors.New("store: actor already voted")

// SSE event types emitted across run approval lifecycle transitions.
const (
	// EventRunWaitingApproval is emitted when a run pauses for human approval.
	EventRunWaitingApproval = "run.waiting_approval"
	// EventRunApproved is emitted when a human approves a waiting run.
	EventRunApproved = "run.approved"
	// EventRunRejected is emitted when a human rejects a waiting run.
	EventRunRejected = "run.rejected"
	// EventRunApprovalExpired is emitted when a waiting approval expires without a decision.
	EventRunApprovalExpired = "run.approval_expired"
)

// ApprovalDecision represents the persisted decision state of a run checkpoint.
type ApprovalDecision string

const (
	// ApprovalDecisionPending indicates the checkpoint is awaiting human approval.
	ApprovalDecisionPending ApprovalDecision = "pending"
	// ApprovalDecisionApproved indicates a human approved resuming the checkpoint.
	ApprovalDecisionApproved ApprovalDecision = "approved"
	// ApprovalDecisionRejected indicates a human rejected the checkpoint.
	ApprovalDecisionRejected ApprovalDecision = "rejected"
	// ApprovalDecisionExpired indicates the checkpoint expired before any human decision.
	ApprovalDecisionExpired ApprovalDecision = "expired"
)

// ApprovalVote records one actor's approval vote on a multi-approval checkpoint.
type ApprovalVote struct {
	Actor     string    `json:"actor"`
	DecidedAt time.Time `json:"decidedAt"`
	Comment   string    `json:"comment,omitempty"`
}

// Checkpoint holds a serialized post-sandbox execution checkpoint awaiting or
// recording a human-in-the-loop approval decision.
type Checkpoint struct {
	RunID             string           `json:"runId"`
	PolicyNamespace   string           `json:"policyNamespace"`
	PolicyName        string           `json:"policyName"`
	RepoName          string           `json:"repoName"`
	CheckpointBlob    []byte           `json:"checkpointBlob,omitempty"`
	Decision          ApprovalDecision `json:"decision"`
	DecidedBy         string           `json:"decidedBy,omitempty"`
	DecidedAt         *time.Time       `json:"decidedAt,omitempty"`
	Comment           string           `json:"comment,omitempty"`
	Approvals         []ApprovalVote   `json:"approvals,omitempty"`
	RequiredApprovals int              `json:"requiredApprovals,omitempty"`
	ExpiresAt         time.Time        `json:"expiresAt"`
	CreatedAt         time.Time        `json:"createdAt"`
	UpdatedAt         time.Time        `json:"updatedAt"`
}

// RunCheckpoint aliases Checkpoint for multi-approval checkpoint callers.
type RunCheckpoint = Checkpoint

// StepKind identifies the kind of step recorded in run_steps.
type StepKind string

const (
	// StepKindLLMTurn represents a model request and response turn.
	StepKindLLMTurn StepKind = "llm_turn"
	// StepKindToolCall represents a model tool invocation.
	StepKindToolCall StepKind = "tool_call"
	// StepKindToolResult represents the result returned from a tool invocation.
	StepKindToolResult StepKind = "tool_result"
	// StepKindSandboxExec represents a command executed inside an ephemeral sandbox.
	StepKindSandboxExec StepKind = "sandbox_exec"
	// StepKindExtractDiff represents operator-side sandbox diff extraction.
	StepKindExtractDiff StepKind = "extract_diff"
	// StepKindDiffGate represents evaluation of hard diff policy gates.
	StepKindDiffGate StepKind = "diff_gate"
	// StepKindPRSync represents creating or updating a GitHub pull request.
	StepKindPRSync StepKind = "pr_sync"
	// StepKindVerifier represents a second-model verification step (v0.2).
	StepKindVerifier StepKind = "verifier"
	// StepKindApproval represents a human-in-the-loop approval transition (v0.3).
	StepKindApproval StepKind = "approval"
	// StepKindPRFeedback represents GitHub PR review feedback ingested for a run (v0.4).
	StepKindPRFeedback StepKind = "pr_feedback"
	// StepKindPreCheck represents a deterministic zero-cost pre-check evaluation (v1.4).
	StepKindPreCheck StepKind = "pre_check"
	// StepKindAction represents a routed or shadow-mode action execution step (v1.4).
	StepKindAction StepKind = "action"
)

// ArtifactKind identifies the kind of compressed blob recorded in artifacts.
type ArtifactKind string

const (
	// ArtifactKindToolStdout holds raw tool stdout and stderr spilled off inline turns.
	ArtifactKindToolStdout ArtifactKind = "tool_stdout"
	// ArtifactKindGitDiff holds a full unified git diff produced by a run.
	ArtifactKindGitDiff ArtifactKind = "git_diff"
	// ArtifactKindValidationLog holds sandbox validation command output.
	ArtifactKindValidationLog ArtifactKind = "validation_log"
	// ArtifactKindPromptSnapshot holds a prompt snapshot for debugging.
	ArtifactKindPromptSnapshot ArtifactKind = "prompt_snapshot"
)

// Run represents a persisted RemediationRun record.
type Run struct {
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
	TrustDecision   string     `json:"effectiveTrust,omitempty"`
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

// RunFilter restricts ListRuns queries.
type RunFilter struct {
	Namespaces []string
	PolicyName string
	Phase      string
	DedupeKey  string
	PRState    string
	Tier       *int
	Since      *time.Time
	Limit      int
	Offset     int
}

// RunHistoryRecord is a compact summary of a past completed run injected into
// layer 3 of the three-layer context model for a matching dedupe key.
type RunHistoryRecord struct {
	RunID         string    `json:"runId"`
	PolicyName    string    `json:"policyName"`
	DedupeKey     string    `json:"dedupeKey"`
	TargetPath    string    `json:"targetPath,omitempty"`
	Phase         string    `json:"phase"`
	RootCause     string    `json:"rootCause,omitempty"`
	PRNumber      int       `json:"prNumber,omitempty"`
	PRState       string    `json:"prState,omitempty"`
	Lesson        string    `json:"lesson,omitempty"`
	SuggestedRule string    `json:"suggestedRule,omitempty"`
	FinishedAt    time.Time `json:"finishedAt"`
}

// RunStep represents a single chronological step inside a RemediationRun.
type RunStep struct {
	ID           string    `json:"id"`
	RunID        string    `json:"runId"`
	Seq          int       `json:"seq"`
	Kind         StepKind  `json:"kind"`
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

// Artifact holds an off-etcd binary or text blob compressed with zstd at rest.
type Artifact struct {
	ID          string       `json:"id"`
	RunID       string       `json:"runId"`
	Kind        ArtifactKind `json:"kind"`
	ContentType string       `json:"contentType"`
	SizeBytes   int64        `json:"sizeBytes"`
	Body        []byte       `json:"body"`
	CreatedAt   time.Time    `json:"createdAt"`
}

// ArtifactMeta describes a stored artifact without loading its body.
type ArtifactMeta struct {
	ID          string       `json:"id"`
	RunID       string       `json:"runId"`
	Kind        ArtifactKind `json:"kind"`
	ContentType string       `json:"contentType"`
	SizeBytes   int64        `json:"sizeBytes"`
	CreatedAt   time.Time    `json:"createdAt"`
}

// RunEvent is an append-only event streamed to live SSE subscribers.
type RunEvent struct {
	ID          int64     `json:"id"`
	RunID       string    `json:"runId"`
	Namespace   string    `json:"namespace,omitempty"`
	PolicyName  string    `json:"policyName,omitempty"`
	Type        string    `json:"type"`
	PayloadJSON string    `json:"payloadJson,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
}

// EventFilter restricts event queries and live subscriptions.
type EventFilter struct {
	Namespaces []string
	RunID      string
	PolicyName string
	AfterID    int64
	Limit      int
}

// WindowStats summarizes run counts, phase distribution, tokens and USD spend
// within a rolling time window.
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

// PolicySummary aggregates health, run volume, spend, cache efficiency and PR
// outcomes for a single MaintenancePolicy.
type PolicySummary struct {
	PolicyName    string     `json:"policyName"`
	RepoName      string     `json:"repoName,omitempty"`
	Configured    *bool      `json:"configured,omitempty"`
	Suspended     bool       `json:"suspended,omitempty"`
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

// OverviewStats aggregates fleet-wide run, PR, cost, cache and denial metrics
// for the read-only HTTP overview endpoint.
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

// PruneStats reports the number of expired rows deleted by PruneExpiredData.
type PruneStats struct {
	RunsDeleted        int64 `json:"runsDeleted"`
	StepsDeleted       int64 `json:"stepsDeleted"`
	ArtifactsDeleted   int64 `json:"artifactsDeleted"`
	EventsDeleted      int64 `json:"eventsDeleted"`
	CheckpointsDeleted int64 `json:"checkpointsDeleted"`
}

// TriggerCursor stores persistent polling cursor and HTTP ETag state for a trigger.
type TriggerCursor struct {
	Key       string    `json:"key"`
	Cursor    string    `json:"cursor,omitempty"`
	ETag      string    `json:"etag,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// SystemPauseState records the global kill switch state persisted across restarts and HA replicas.
type SystemPauseState struct {
	Paused    bool      `json:"paused"`
	Reason    string    `json:"reason,omitempty"`
	Actor     string    `json:"actor,omitempty"`
	Origin    string    `json:"origin,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// PolicyShadowSummary aggregates shadow-mode run volume, proposed actions and cost for one policy.
type PolicyShadowSummary struct {
	PolicyName      string  `json:"policyName"`
	Namespace       string  `json:"namespace"`
	Runs            int     `json:"runs"`
	ProposedActions int     `json:"proposedActions"`
	CostUSD         float64 `json:"costUsd"`
}

// Default scorecard benchmark constants.
const (
	// DefaultSaaSBenchmarkPerRunUSD is the reference SaaS AI SRE cost per incident run.
	DefaultSaaSBenchmarkPerRunUSD = 4.00
	// DefaultHumanAckBaselineSeconds is the 15-minute median human acknowledgement baseline.
	DefaultHumanAckBaselineSeconds = 900.0
)

// ShadowScorecard summarizes shadow-mode and operational scorecard metrics over a lookback window.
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

// Learning signal source values persisted in learning_signals.source.
const (
	// LearningSignalSourcePRReview indicates feedback from a pull request review.
	LearningSignalSourcePRReview = "pr_review"
	// LearningSignalSourcePRClosed indicates a closed unmerged pull request rationale.
	LearningSignalSourcePRClosed = "pr_closed"
	// LearningSignalSourcePRHumanEdit indicates a human commit pushed on top of a Faber PR branch before merge.
	LearningSignalSourcePRHumanEdit = "pr_human_edit"
	// LearningSignalSourceHITLRejection indicates a human rejection comment on a WaitingApproval checkpoint.
	LearningSignalSourceHITLRejection = "hitl_rejection"
	// LearningSignalSourceSuggestedRule indicates an agent-suggested rule from a completed run.
	LearningSignalSourceSuggestedRule = "suggested_rule"
)

// Learning proposal status values persisted in learning_proposals.status.
const (
	// LearningProposalStatusPending indicates a synthesized proposal awaiting PR creation.
	LearningProposalStatusPending = "pending"
	// LearningProposalStatusPROpened indicates a rules update pull request has been opened.
	LearningProposalStatusPROpened = "pr_opened"
	// LearningProposalStatusMerged indicates the rules update pull request was merged.
	LearningProposalStatusMerged = "merged"
	// LearningProposalStatusRejected indicates the rules update pull request was closed without merge.
	LearningProposalStatusRejected = "rejected"
	// LearningProposalStatusSuperseded indicates a newer proposal replaced this one.
	LearningProposalStatusSuperseded = "superseded"
)

// LearningSignal records one human or agent feedback signal for active learning.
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

// LearningProposal records a synthesized repository rules update proposal and its PR lifecycle.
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

// LearningSignalFilter restricts ListLearningSignals queries.
type LearningSignalFilter struct {
	RepoNamespace  string
	RepoName       string
	UnconsumedOnly bool
	Limit          int
}

// LearningProposalFilter restricts ListLearningProposals queries.
type LearningProposalFilter struct {
	RepoNamespace string
	RepoName      string
	Status        string
	Limit         int
}

// RunStore persists and queries RemediationRun records.
type RunStore interface {
	CreateRun(ctx context.Context, run *Run) error
	UpdateRun(ctx context.Context, run *Run) error
	// FinalizeRun atomically transitions a nonterminal run to a terminal phase,
	// optionally appends a final step, and persists any supplied events in the
	// same SQL transaction, broadcasting events in order after commit.
	// It returns (true, nil) when this call performed the transition, (false, nil)
	// when the run was already terminal, or ErrNotFound when the run does not exist.
	FinalizeRun(ctx context.Context, run *Run, step *RunStep, events ...RunEvent) (bool, error)
	GetRun(ctx context.Context, id string) (*Run, error)
	GetRunByNamespacedName(ctx context.Context, namespace, name string) (*Run, error)
	ListRuns(ctx context.Context, filter RunFilter) ([]Run, error)
	// ListRecentByDedupeKey returns the most recent completed runs matching
	// policyName and dedupeKey for deterministic layer 3 context injection.
	ListRecentByDedupeKey(ctx context.Context, policyName, dedupeKey string, limit int) ([]RunHistoryRecord, error)
}

// StepStore persists and lists execution steps for a run.
type StepStore interface {
	AppendStep(ctx context.Context, step *RunStep) error
	ListSteps(ctx context.Context, runID string) ([]RunStep, error)
}

// ArtifactStore persists and retrieves zstd-compressed run artifacts.
type ArtifactStore interface {
	PutArtifact(ctx context.Context, artifact *Artifact) error
	GetArtifact(ctx context.Context, id string) (*Artifact, error)
	ListArtifacts(ctx context.Context, runID string) ([]ArtifactMeta, error)
}

// EventHub persists run events and fans them out to in-process SSE subscribers.
type EventHub interface {
	Publish(ctx context.Context, event RunEvent) (RunEvent, error)
	ListEvents(ctx context.Context, filter EventFilter) ([]RunEvent, error)
	Subscribe(ctx context.Context, filter EventFilter) (<-chan RunEvent, func())
}

// StatsStore computes aggregated fleet and per-policy overview metrics.
type StatsStore interface {
	GetOverviewStats(ctx context.Context, now time.Time) (*OverviewStats, error)
	// SumCostSince returns the total USD spend across all runs started at or
	// after since (or all runs when since is zero).
	SumCostSince(ctx context.Context, since time.Time) (float64, error)
	// SumCostSinceByNamespace returns the total USD spend across runs in
	// namespace started at or after since (or all runs in namespace when since is zero).
	SumCostSinceByNamespace(ctx context.Context, namespace string, since time.Time) (float64, error)
	// GetShadowScorecard aggregates shadow-mode runs, proposed actions and USD cost
	// since the given timestamp, optionally restricted to namespaces.
	GetShadowScorecard(ctx context.Context, since time.Time, namespaces []string) (ShadowScorecard, error)
}

// TriggerCursorStore persists polling cursor and ETag state across restarts and HA replicas.
type TriggerCursorStore interface {
	// GetTriggerCursor returns the persisted cursor for key, or (nil, nil) when not found.
	GetTriggerCursor(ctx context.Context, key string) (*TriggerCursor, error)
	// UpsertTriggerCursor inserts or updates the cursor state for cur.Key.
	UpsertTriggerCursor(ctx context.Context, cur TriggerCursor) error
}

// SystemStateStore persists operator-wide control state such as the global kill switch
// and durable deduplication claims for pull request review answers.
type SystemStateStore interface {
	// GetSystemPauseState returns the persisted global pause state (default unpaused when absent).
	GetSystemPauseState(ctx context.Context) (SystemPauseState, error)
	// SetSystemPauseState persists the global pause state atomically.
	SetSystemPauseState(ctx context.Context, state SystemPauseState) error
	// ClaimReviewAnswer leases a key. An empty marker means another worker
	// owns the lease unless delivered is true. Recovered leases retain their marker.
	ClaimReviewAnswer(ctx context.Context, key, token string, now, until time.Time) (marker string, delivered bool, err error)
	// FinishReviewAnswer confirms delivery or releases the lease while keeping
	// its marker so a retry can check for an interrupted forge write.
	FinishReviewAnswer(ctx context.Context, key, token string, delivered bool) error
}

// MaintenanceStore provides background retention pruning and storage compaction.
type MaintenanceStore interface {
	// PruneExpiredData deletes terminal runs older than olderThan and cascades
	// their run_steps, artifacts, run_events and run_checkpoints rows.
	PruneExpiredData(ctx context.Context, olderThan time.Time) (PruneStats, error)
	// Compact reclaims write-ahead log space on drivers that need explicit
	// checkpointing (SQLite WAL truncate) and is a no-op on PostgreSQL.
	Compact(ctx context.Context) error
}

// ExpiredCheckpointCursor marks the last processed row in
// ListExpiredCheckpointsForFinalization pagination, ordered by (ExpiresAt, RunID).
type ExpiredCheckpointCursor struct {
	ExpiresAt time.Time
	RunID     string
}

// CheckpointStore persists and atomically decides HITL approval checkpoints.
type CheckpointStore interface {
	SaveCheckpoint(ctx context.Context, cp *Checkpoint) error
	GetCheckpoint(ctx context.Context, runID string) (*Checkpoint, error)
	// DecideCheckpoint atomically transitions a pending checkpoint to approved,
	// rejected or expired, returning ErrNotFound when missing or ErrConflict when
	// already decided.
	DecideCheckpoint(ctx context.Context, runID string, decision ApprovalDecision, actor, comment string, decidedAt time.Time) (*Checkpoint, error)
	// RecordApprovalVote atomically appends vote for a pending checkpoint, rejecting
	// duplicate votes from the same actor with ErrAlreadyVoted, and transitions
	// Decision to approved once len(Approvals) >= required.
	RecordApprovalVote(ctx context.Context, runID string, vote ApprovalVote, required int) (checkpoint *RunCheckpoint, completed bool, err error)
	ListPendingApprovals(ctx context.Context, policyName string) ([]Checkpoint, error)
	// ExpirePendingCheckpoints atomically marks overdue pending checkpoints as
	// expired and returns the newly expired checkpoints.
	ExpirePendingCheckpoints(ctx context.Context, now time.Time) ([]Checkpoint, error)
	// ListExpiredCheckpointsForFinalization returns up to limit expired checkpoints
	// with nonterminal runs strictly after cursor, ordered oldest expiry then run ID
	// first. Limit must be positive.
	ListExpiredCheckpointsForFinalization(ctx context.Context, after *ExpiredCheckpointCursor, limit int) ([]Checkpoint, error)
}

// LearningStore persists active learning feedback signals and synthesized rules proposals.
type LearningStore interface {
	// RecordLearningSignal inserts a signal idempotently by Fingerprint.
	// Duplicate fingerprints return (false, nil) without modifying the existing row.
	RecordLearningSignal(ctx context.Context, sig *LearningSignal) (created bool, err error)
	// ListLearningSignals returns persisted learning signals matching filter, ordered newest first.
	ListLearningSignals(ctx context.Context, filter LearningSignalFilter) ([]LearningSignal, error)
	// MarkSignalsConsumed marks the listed signal IDs as consumed by proposalID.
	MarkSignalsConsumed(ctx context.Context, signalIDs []string, proposalID string) error
	// CreateLearningProposal persists a new synthesized learning proposal.
	CreateLearningProposal(ctx context.Context, prop *LearningProposal) error
	// ListLearningProposals returns persisted learning proposals matching filter, ordered newest first.
	ListLearningProposals(ctx context.Context, filter LearningProposalFilter) ([]LearningProposal, error)
	// LastLearningProposalTime returns the creation timestamp of the most recent proposal
	// for the given repository, or (nil, nil) when no proposals exist.
	LastLearningProposalTime(ctx context.Context, repoNamespace, repoName string) (*time.Time, error)
}

// MemoryStore persists tenant-partitioned operational memory entries with
// SQLite FTS5 or PostgreSQL tsvector full-text search and cascading forget.
type MemoryStore interface {
	// PutMemoryEntry persists a memory entry partitioned by TenantNamespace.
	// When Fingerprint is non-empty and already exists in TenantNamespace, it
	// merges tier upgrades and reinforces once per distinct run ID.
	PutMemoryEntry(ctx context.Context, entry *MemoryEntry) error
	// SearchMemory runs full-text search strictly scoped to filter.TenantNamespace.
	// Quarantined Bronze entries (reinforcement_count < 2) are excluded unless
	// filter.IncludeQuarantinedBronze is true.
	SearchMemory(ctx context.Context, filter MemorySearchFilter) ([]MemoryEntry, error)
	// GetMemoryEntry fetches a single memory entry by ID, returning ErrNotFound when absent.
	GetMemoryEntry(ctx context.Context, id string) (*MemoryEntry, error)
	// ReinforceMemoryEntry increments reinforcement_count for id. Duplicate calls
	// with the same non-empty verifiedRunID are idempotent.
	ReinforceMemoryEntry(ctx context.Context, id, verifiedRunID string, now time.Time) (*MemoryEntry, error)
	// PromoteMemoryEntry updates the tier of an existing memory entry (for example
	// human Gold pinning), returning ErrNotFound when absent.
	PromoteMemoryEntry(ctx context.Context, id string, tier MemoryTier, now time.Time) (*MemoryEntry, error)
	// ForgetMemoryEntry performs a cascading delete of id, its reinforcement records,
	// any derived child entries, and its full-text index postings.
	ForgetMemoryEntry(ctx context.Context, id string) error
	// ListMemoryEntries lists memory entries matching filter, ordered newest first.
	ListMemoryEntries(ctx context.Context, filter MemoryListFilter) ([]MemoryEntry, error)
}

// Store is the unified persistence interface implemented by SQLite (v0.1)
// and designed for a drop-in PostgreSQL pgx driver (v0.3).
type Store interface {
	RunStore
	StepStore
	ArtifactStore
	CheckpointStore
	EventHub
	StatsStore
	TriggerCursorStore
	SystemStateStore
	LearningStore
	FleetStore
	MemoryStore
	UpgradeStore
	MaintenanceStore
	Ping(ctx context.Context) error
	Close() error
}
