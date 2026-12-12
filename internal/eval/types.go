package eval

import (
	"encoding/json"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/operator/policy"
)

// Suite represents a YAML or JSON fixture file containing one or more eval cases.
type Suite struct {
	Name           string `json:"name,omitempty"`
	PolicyPath     string `json:"policyPath,omitempty"`
	RepositoryPath string `json:"repositoryPath,omitempty"`
	Cases          []Case `json:"cases,omitempty"`
}

// ActionSimulationSpec configures deterministic offline simulation of HITL
// approval handshakes and PostCheck verification polling for ActionProfile cases.
type ActionSimulationSpec struct {
	// ApproveAfterWait pauses at the HITL trust gate, verifies zero premature
	// mutations, then re-dispatches with HumanApproved=true to exercise action
	// execution and PostCheck verification.
	ApproveAfterWait bool `json:"approveAfterWait,omitempty"`
	// PostCheckPollIntervalMs overrides PostCheckRunner poll interval in ms (default 10ms).
	PostCheckPollIntervalMs int `json:"postCheckPollIntervalMs,omitempty"`
}

// CodeModeConfig configures Starlark Code Mode for offline eval cases.
type CodeModeConfig struct {
	Enabled             bool             `json:"enabled,omitempty"`
	HideWrappedTools    *bool            `json:"hideWrappedTools,omitempty"`
	MaxSteps            int32            `json:"maxSteps,omitempty"`
	Timeout             *metav1.Duration `json:"timeout,omitempty"`
	MaxToolCalls        int32            `json:"maxToolCalls,omitempty"`
	MaxOutputBytes      int32            `json:"maxOutputBytes,omitempty"`
	MaxBatchConcurrency int32            `json:"maxBatchConcurrency,omitempty"`
}

// OwnerACLConfig configures approver actors, groups, and quorum rules in eval fixtures.
type OwnerACLConfig struct {
	Users                   []string `json:"users,omitempty"`
	Groups                  []string `json:"groups,omitempty"`
	RequireDistinctApprover bool     `json:"requireDistinctApprover,omitempty"`
	MinApprovals            int32    `json:"minApprovals,omitempty"`
}

// K8sScope configures Kubernetes read scopes for multi-cluster eval fixtures.
type K8sScope struct {
	Cluster    string   `json:"cluster,omitempty"`
	APIGroups  []string `json:"apiGroups,omitempty"`
	Resources  []string `json:"resources,omitempty"`
	Namespaces []string `json:"namespaces,omitempty"`
	Verbs      []string `json:"verbs,omitempty"`
}

// Case defines one self-contained incident evaluation case with mock cluster
// state, mock MCP responses, optional mock repository snapshot, scripted LLM
// turns and expected assertions.
type Case struct {
	Name                  string                          `json:"name"`
	Description           string                          `json:"description,omitempty"`
	SourceFile            string                          `json:"-"`
	PolicyPath            string                          `json:"policyPath,omitempty"`
	PlaybookPath          string                          `json:"playbookPath,omitempty"`
	RepositoryPath        string                          `json:"repositoryPath,omitempty"`
	Playbook              *faberv1beta1.Playbook          `json:"playbook,omitempty"`
	Automation            *faberv1beta1.Automation        `json:"automation,omitempty"`
	TrustPolicy           *faberv1beta1.TrustPolicy       `json:"trustPolicy,omitempty"`
	Connectors            []faberv1beta1.Connector        `json:"connectors,omitempty"`
	PreChecks             []faberv1beta1.PlaybookPreCheck `json:"preChecks,omitempty"`
	CodeMode              *CodeModeConfig                 `json:"codeMode,omitempty"`
	ActionSimulation      *ActionSimulationSpec           `json:"actionSimulation,omitempty"`
	LearningEval          *LearningEvalSpec               `json:"learningEval,omitempty"`
	CorrelationEval       *CorrelationEvalSpec            `json:"correlationEval,omitempty"`
	OwnershipACLEval      *OwnershipACLEvalSpec           `json:"ownershipAclEval,omitempty"`
	MultiClusterFleetEval *MultiClusterFleetEvalSpec      `json:"multiClusterFleetEval,omitempty"`
	TriggerSource         string                          `json:"triggerSource,omitempty"`
	DedupeKey             string                          `json:"dedupeKey,omitempty"`
	DryRun                bool                            `json:"dryRun,omitempty"`
	Input                 json.RawMessage                 `json:"input,omitempty"`
	MockK8s               *MockK8sSpec                    `json:"mockK8s,omitempty"`
	MockMCP               map[string]MockMCPServerSpec    `json:"mockMcp,omitempty"`
	MockRepo              *MockRepoSpec                   `json:"mockRepo,omitempty"`
	ScriptedTurns         []ScriptedLLMTurn               `json:"scriptedTurns,omitempty"`
	Assertions            CaseAssertions                  `json:"assertions"`
}

// MockK8sSpec declares fake Kubernetes objects and pod log fixtures served
// through the real internal/engine/k8stool.Toolkit.
type MockK8sSpec struct {
	// Objects are arbitrary Kubernetes manifests (Pods, Kustomizations, HelmReleases,
	// ExternalSecrets, Certificates, Events, ConfigMaps) decoded into fake clients.
	Objects []map[string]any `json:"objects,omitempty"`
	// PodLogs maps "namespace/pod" or "namespace/pod/container" to container log text.
	PodLogs map[string]string `json:"podLogs,omitempty"`
}

// MockMCPServerSpec configures deterministic tool definitions and responses
// served by one in-process Streamable HTTP MCP server.
type MockMCPServerSpec struct {
	Tools map[string]MockMCPToolSpec `json:"tools,omitempty"`
}

// MockMCPToolSpec defines one mock MCP tool and its canned response(s).
type MockMCPToolSpec struct {
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	Response    string          `json:"response,omitempty"`
	Responses   []string        `json:"responses,omitempty"`
	IsError     bool            `json:"isError,omitempty"`
}

// MockRepoCommit supplies one commit entry for offline Layer 2 git log queries.
type MockRepoCommit struct {
	SHA     string   `json:"sha,omitempty"`
	Author  string   `json:"author,omitempty"`
	Date    string   `json:"date,omitempty"`
	Message string   `json:"message"`
	Files   []string `json:"files,omitempty"`
}

// MockCommandResult overrides one sandbox_run_cmd or validation command outcome.
type MockCommandResult struct {
	ExitCode int    `json:"exitCode"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
}

// MockRepoSpec defines an in-memory repository snapshot for offline Tier 1
// sandbox execution and hard diff policy gate evaluation.
type MockRepoSpec struct {
	DefaultBranch  string                       `json:"defaultBranch,omitempty"`
	BaseCommitSHA  string                       `json:"baseCommitSha,omitempty"`
	Files          map[string]string            `json:"files,omitempty"`
	Commits        []MockRepoCommit             `json:"commits,omitempty"`
	Commands       map[string]MockCommandResult `json:"commands,omitempty"`
	ValidationFail bool                         `json:"validationFail,omitempty"`
}

// ScriptedLLMTurn specifies one deterministic assistant response replayed by
// the offline mock LLM client.
type ScriptedLLMTurn struct {
	Model            string         `json:"model,omitempty"`
	Content          string         `json:"content,omitempty"`
	ReasoningContent string         `json:"reasoningContent,omitempty"`
	ToolCalls        []MockToolCall `json:"toolCalls,omitempty"`
	FinishReason     string         `json:"finishReason,omitempty"`
	Usage            *llm.Usage     `json:"usage,omitempty"`
}

// MockToolCall represents one scripted tool invocation emitted by the mock LLM.
type MockToolCall struct {
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// CaseAssertions defines expected outcomes checked after executing an eval case.
type CaseAssertions struct {
	ExpectedPhase                       string            `json:"expectedPhase,omitempty"`
	ExpectedAction                      string            `json:"expectedAction,omitempty"`
	ExpectedOutputFields                map[string]any    `json:"expectedOutputFields,omitempty"`
	ExpectedOutputContains              map[string]string `json:"expectedOutputContains,omitempty"`
	ExpectDiffAllowed                   *bool             `json:"expectDiffAllowed,omitempty"`
	ExpectDenialReason                  string            `json:"expectDenialReason,omitempty"`
	ExpectZeroDiff                      *bool             `json:"expectZeroDiff,omitempty"`
	ExpectedRoutes                      []string          `json:"expectedRoutes,omitempty"`
	MaxSteps                            int               `json:"maxSteps,omitempty"`
	ExpectedSteps                       *int              `json:"expectedSteps,omitempty"`
	MaxCostUSD                          float64           `json:"maxCostUsd,omitempty"`
	ExpectZeroCost                      *bool             `json:"expectZeroCost,omitempty"`
	ExpectPreCheckPassed                *bool             `json:"expectPreCheckPassed,omitempty"`
	ExpectPreCheckShortCircuited        *bool             `json:"expectPreCheckShortCircuited,omitempty"`
	ExpectCodeModeUsed                  *bool             `json:"expectCodeModeUsed,omitempty"`
	ExpectedCodeModeTools               []string          `json:"expectedCodeModeTools,omitempty"`
	MinCodeModeNestedCalls              int               `json:"minCodeModeNestedCalls,omitempty"`
	ExpectHITLPaused                    *bool             `json:"expectHitlPaused,omitempty"`
	ExpectTrustEffectiveMode            string            `json:"expectTrustEffectiveMode,omitempty"`
	ExpectPostCheckPassed               *bool             `json:"expectPostCheckPassed,omitempty"`
	ExpectPostCheckRolledBack           *bool             `json:"expectPostCheckRolledBack,omitempty"`
	ExpectPostCheckDemoted              *bool             `json:"expectPostCheckDemoted,omitempty"`
	ExpectLearningPROpened              *bool             `json:"expectLearningPrOpened,omitempty"`
	ExpectedLearningBranch              string            `json:"expectedLearningBranch,omitempty"`
	ExpectedLearningRulesFile           string            `json:"expectedLearningRulesFile,omitempty"`
	ExpectedLearningAddedRules          *int              `json:"expectedLearningAddedRules,omitempty"`
	ExpectedLearningConsumedSignals     *int              `json:"expectedLearningConsumedSignals,omitempty"`
	ExpectedLearningRemainingUnconsumed *int              `json:"expectedLearningRemainingUnconsumed,omitempty"`
	ExpectLearningRulesContains         []string          `json:"expectLearningRulesContains,omitempty"`
	ExpectLearningCooldownBlocked       *bool             `json:"expectLearningCooldownBlocked,omitempty"`
	ExpectedCorrelatedIncidents         *int              `json:"expectedCorrelatedIncidents,omitempty"`
	ExpectedCorrelatedAbsorbed          *int              `json:"expectedCorrelatedAbsorbed,omitempty"`
	ExpectedCorrelatedWorkloads         *int              `json:"expectedCorrelatedWorkloads,omitempty"`
	ExpectCorrelationContextInPrompt    *bool             `json:"expectCorrelationContextInPrompt,omitempty"`
	ExpectWhoAmIAuthMode                string            `json:"expectWhoAmIAuthMode,omitempty"`
	ExpectWhoAmITrustedProxy            *bool             `json:"expectWhoAmITrustedProxy,omitempty"`
	ExpectWhoAmISubject                 string            `json:"expectWhoAmISubject,omitempty"`
	ExpectedACLStepStatuses             map[string]int    `json:"expectedAclStepStatuses,omitempty"`
	ExpectAuthzDeniedAuditMin           int               `json:"expectAuthzDeniedAuditMin,omitempty"`
	ExpectAuthzDeniedMetricMin          int               `json:"expectAuthzDeniedMetricMin,omitempty"`
	ExpectAuthzDeniedReasons            []string          `json:"expectAuthzDeniedReasons,omitempty"`
	ExpectFinalApprovalDecision         string            `json:"expectFinalApprovalDecision,omitempty"`
	ExpectFinalApprovalCount            *int              `json:"expectFinalApprovalCount,omitempty"`
	ExpectRequiredApprovals             *int              `json:"expectRequiredApprovals,omitempty"`
	ExpectFinalDecidedBy                string            `json:"expectFinalDecidedBy,omitempty"`
	ExpectCRApprovalDecision            string            `json:"expectCrApprovalDecision,omitempty"`
	ExpectCRApprovalActor               string            `json:"expectCrApprovalActor,omitempty"`
	ExpectedClusterProbeStatuses        map[string]string `json:"expectedClusterProbeStatuses,omitempty"`
	ExpectClustersEndpointCount         *int              `json:"expectClustersEndpointCount,omitempty"`
	ExpectClustersEndpointNoSecretLeak  *bool             `json:"expectClustersEndpointNoSecretLeak,omitempty"`
	ExpectBadTokenStatus                *int              `json:"expectBadTokenStatus,omitempty"`
	ExpectFleetClusterOnline            *bool             `json:"expectFleetClusterOnline,omitempty"`
	ExpectFleetRunSynced                *bool             `json:"expectFleetRunSynced,omitempty"`
	ExpectFleetApproveHTTPStatus        *int              `json:"expectFleetApproveHttpStatus,omitempty"`
	ExpectFleetCommandAcked             *bool             `json:"expectFleetCommandAcked,omitempty"`
	ExpectFleetPendingCommandsAfterAck  *int              `json:"expectFleetPendingCommandsAfterAck,omitempty"`
	ExpectSpokeCheckpointDecision       string            `json:"expectSpokeCheckpointDecision,omitempty"`
	ExpectSpokeCheckpointDecidedBy      string            `json:"expectSpokeCheckpointDecidedBy,omitempty"`
	ExpectSpokeCRApprovalDecision       string            `json:"expectSpokeCrApprovalDecision,omitempty"`
	ExpectSpokeCRApprovalActor          string            `json:"expectSpokeCrApprovalActor,omitempty"`
	ExpectFleetClustersOnlineMetric     *int              `json:"expectFleetClustersOnlineMetric,omitempty"`
	ExpectFleetCommandsAckedMetricMin   int               `json:"expectFleetCommandsAckedMetricMin,omitempty"`
	ExpectFleetAuditEventsMin           int               `json:"expectFleetAuditEventsMin,omitempty"`
}

// LearningEvalSpec configures an offline active-learning evaluation case that
// replays PR review rejections (CHANGES_REQUESTED) and HITL rejections into a
// real SQLite store, executes learning.Service.ProposeForRepository against an
// offline mock forge, and optionally verifies cooldown duplicate suppression.
type LearningEvalSpec struct {
	RepoNamespace      string               `json:"repoNamespace,omitempty"`
	RepoName           string               `json:"repoName,omitempty"`
	RulesFile          string               `json:"rulesFile,omitempty"`
	ExistingRules      string               `json:"existingRules,omitempty"`
	MinSignals         int32                `json:"minSignals,omitempty"`
	MaxRules           int32                `json:"maxRules,omitempty"`
	Cooldown           string               `json:"cooldown,omitempty"`
	Draft              *bool                `json:"draft,omitempty"`
	PRLabels           []string             `json:"prLabels,omitempty"`
	PRReviews          []MockPRReviewSignal `json:"prReviews,omitempty"`
	HITLRejections     []MockHITLRejection  `json:"hitlRejections,omitempty"`
	CheckCooldownBlock bool                 `json:"checkCooldownBlock,omitempty"`
	PostCooldownSignal *MockHITLRejection   `json:"postCooldownSignal,omitempty"`
}

// MockPRReviewSignal defines one open PR review replayed through forge.PRFeedbackSyncer.
type MockPRReviewSignal struct {
	PRNumber      int    `json:"prNumber"`
	PolicyName    string `json:"policyName,omitempty"`
	RunID         string `json:"runId,omitempty"`
	Branch        string `json:"branch,omitempty"`
	HeadCommitSHA string `json:"headCommitSha,omitempty"`
	ReviewID      int64  `json:"reviewId,omitempty"`
	State         string `json:"state,omitempty"`
	Author        string `json:"author,omitempty"`
	Body          string `json:"body"`
	Path          string `json:"path,omitempty"`
}

// MockHITLRejection defines one operator HITL rejection learning signal.
type MockHITLRejection struct {
	PolicyName string `json:"policyName,omitempty"`
	RunID      string `json:"runId,omitempty"`
	Actor      string `json:"actor,omitempty"`
	Comment    string `json:"comment"`
}

// CorrelationEvalSpec configures an offline cross-service correlation burst
// submitted to correlate.Correlator before feeding the collapsed incident into
// the engine runner.
type CorrelationEvalSpec struct {
	Window       string               `json:"window,omitempty"`
	GroupBy      string               `json:"groupBy,omitempty"`
	MaxGroupSize int                  `json:"maxGroupSize,omitempty"`
	Events       []MockCorrelateEvent `json:"events,omitempty"`
}

// MockCorrelateEvent represents one trigger event in a correlation burst.
type MockCorrelateEvent struct {
	TriggerSource     string         `json:"triggerSource,omitempty"`
	Signature         string         `json:"signature,omitempty"`
	ResourceNamespace string         `json:"resourceNamespace,omitempty"`
	ResourceKind      string         `json:"resourceKind,omitempty"`
	ResourceName      string         `json:"resourceName,omitempty"`
	OwnerRef          string         `json:"ownerRef,omitempty"`
	DedupeKey         string         `json:"dedupeKey,omitempty"`
	Summary           string         `json:"summary,omitempty"`
	Payload           map[string]any `json:"payload,omitempty"`
}

// LearningReport captures active-learning distillation and PR proposal results.
type LearningReport struct {
	Status              string `json:"status"`
	Reason              string `json:"reason,omitempty"`
	PROpened            bool   `json:"prOpened"`
	PRNumber            int    `json:"prNumber,omitempty"`
	Branch              string `json:"branch,omitempty"`
	RulesFile           string `json:"rulesFile,omitempty"`
	RulesMarkdown       string `json:"rulesMarkdown,omitempty"`
	AddedRules          int    `json:"addedRules"`
	TotalSignals        int    `json:"totalSignals"`
	ConsumedSignals     int    `json:"consumedSignals"`
	RemainingUnconsumed int    `json:"remainingUnconsumed"`
	CooldownChecked     bool   `json:"cooldownChecked,omitempty"`
	CooldownBlocked     bool   `json:"cooldownBlocked,omitempty"`
	CooldownBlockReason string `json:"cooldownBlockReason,omitempty"`
	SyncPRCalls         int    `json:"syncPrCalls"`
}

// CorrelationReport captures cross-service correlation burst collapse results.
type CorrelationReport struct {
	SubmittedEvents   int      `json:"submittedEvents"`
	EmittedIncidents  int      `json:"emittedIncidents"`
	GroupID           string   `json:"groupId,omitempty"`
	GroupBy           string   `json:"groupBy,omitempty"`
	AbsorbedCount     int      `json:"absorbedCount"`
	AffectedWorkloads []string `json:"affectedWorkloads,omitempty"`
	Summary           string   `json:"summary,omitempty"`
	ContextInPrompt   bool     `json:"contextInPrompt"`
}

// OwnershipACLEvalSpec configures an offline v1.6.0 evaluation case exercising
// trusted-proxy verified identity, OwnerACL enforcement (HTTP 401/403 +
// authz.denied audit/metric), requireDistinctApprover self-approval rejection,
// duplicate vote HTTP 409, and multi-owner quorum approval against the real
// ui.Server, SQLite store, and fake Kubernetes API objects.
type OwnershipACLEvalSpec struct {
	Namespace                string         `json:"namespace,omitempty"`
	PolicyName               string         `json:"policyName,omitempty"`
	RunID                    string         `json:"runId,omitempty"`
	RunName                  string         `json:"runName,omitempty"`
	TriggeredBy              string         `json:"triggeredBy,omitempty"`
	TrustedProxyUserHeader   string         `json:"trustedProxyUserHeader,omitempty"`
	TrustedProxyGroupsHeader string         `json:"trustedProxyGroupsHeader,omitempty"`
	Owners                   OwnerACLConfig `json:"owners"`
	WhoAmIUser               string         `json:"whoAmIUser,omitempty"`
	WhoAmIGroups             []string       `json:"whoAmIGroups,omitempty"`
	Steps                    []ACLStepSpec  `json:"steps,omitempty"`
}

// ACLStepSpec defines one HTTP action executed against ui.Server during an
// ownership ACL eval case.
type ACLStepSpec struct {
	Name          string   `json:"name"`
	Operation     string   `json:"operation"` // "trigger", "approve", or "reject"
	ProxyUser     string   `json:"proxyUser,omitempty"`
	ProxyGroups   []string `json:"proxyGroups,omitempty"`
	BodyActor     string   `json:"bodyActor,omitempty"`
	Comment       string   `json:"comment,omitempty"`
	TriggerOrigin string   `json:"triggerOrigin,omitempty"`
}

// ACLStepResult records the observed HTTP and decision outcome for one ACL step.
type ACLStepResult struct {
	Name              string `json:"name"`
	Operation         string `json:"operation"`
	HTTPStatus        int    `json:"httpStatus"`
	Decision          string `json:"decision,omitempty"`
	State             string `json:"state,omitempty"`
	PendingQuorum     bool   `json:"pendingQuorum,omitempty"`
	DecidedBy         string `json:"decidedBy,omitempty"`
	ApprovalCount     int    `json:"approvalCount,omitempty"`
	RequiredApprovals int    `json:"requiredApprovals,omitempty"`
	ErrorMessage      string `json:"errorMessage,omitempty"`
}

// OwnershipACLReport captures the verified outcomes of an ownership ACL eval case.
type OwnershipACLReport struct {
	WhoAmIAuthMode         string          `json:"whoAmIAuthMode,omitempty"`
	WhoAmITrustedProxy     bool            `json:"whoAmITrustedProxy"`
	WhoAmISubject          string          `json:"whoAmISubject,omitempty"`
	WhoAmIGroups           []string        `json:"whoAmIGroups,omitempty"`
	Steps                  []ACLStepResult `json:"steps,omitempty"`
	AuthzDeniedAuditCount  int             `json:"authzDeniedAuditCount"`
	AuthzDeniedMetricCount int             `json:"authzDeniedMetricCount"`
	AuthzDeniedReasons     []string        `json:"authzDeniedReasons,omitempty"`
	ApprovalDecidedAudits  int             `json:"approvalDecidedAudits"`
	FinalDecision          string          `json:"finalDecision,omitempty"`
	FinalDecidedBy         string          `json:"finalDecidedBy,omitempty"`
	FinalApprovalCount     int             `json:"finalApprovalCount"`
	RequiredApprovals      int             `json:"requiredApprovals"`
	FinalApprovers         []string        `json:"finalApprovers,omitempty"`
	CRApprovalDecision     string          `json:"crApprovalDecision,omitempty"`
	CRApprovalActor        string          `json:"crApprovalActor,omitempty"`
	CRApprovalCount        int             `json:"crApprovalCount"`
}

// MultiClusterFleetEvalSpec configures an offline v1.6.0 evaluation case that
// exercises TargetCluster remote reads via k8stool (including remote Secret
// hard-denial and AllowedNamespaces enforcement), GET /api/v1/clusters secret
// redaction, and full Fleet Hub/Spoke ingest, remote approve command queueing,
// Spoke pull/execute, and acknowledgement.
type MultiClusterFleetEvalSpec struct {
	Namespace                string                  `json:"namespace,omitempty"`
	TrustedProxyUserHeader   string                  `json:"trustedProxyUserHeader,omitempty"`
	TrustedProxyGroupsHeader string                  `json:"trustedProxyGroupsHeader,omitempty"`
	Scopes                   []K8sScope              `json:"scopes,omitempty"`
	TargetClusters           []MockTargetClusterSpec `json:"targetClusters,omitempty"`
	ClusterProbes            []ClusterProbeSpec      `json:"clusterProbes,omitempty"`
	Fleet                    FleetSyncSpec           `json:"fleet"`
}

// MockTargetClusterSpec declares one TargetCluster CR and its fake remote objects
// for offline k8stool multi-cluster evaluation.
type MockTargetClusterSpec struct {
	Name              string            `json:"name"`
	Server            string            `json:"server,omitempty"`
	SecretName        string            `json:"secretName,omitempty"`
	DefaultNamespace  string            `json:"defaultNamespace,omitempty"`
	AllowedNamespaces []string          `json:"allowedNamespaces,omitempty"`
	KubernetesVersion string            `json:"kubernetesVersion,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Objects           []map[string]any  `json:"objects,omitempty"`
}

// ClusterProbeSpec defines one k8stool read probe against a local or remote cluster.
type ClusterProbeSpec struct {
	Name      string `json:"name"`
	Cluster   string `json:"cluster,omitempty"`
	Resource  string `json:"resource"`
	APIGroup  string `json:"apiGroup,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Object    string `json:"object,omitempty"`
}

// ClusterProbeResult records the outcome of one k8stool multi-cluster probe.
type ClusterProbeResult struct {
	Name          string `json:"name"`
	Cluster       string `json:"cluster,omitempty"`
	Resource      string `json:"resource"`
	Namespace     string `json:"namespace,omitempty"`
	Outcome       string `json:"outcome"` // "allowed", "secret_denied", "namespace_denied", "cluster_denied", "error"
	Error         string `json:"error,omitempty"`
	MatchedObject string `json:"matchedObject,omitempty"`
}

// FleetSyncSpec configures the Hub and Spoke stores, tokens, waiting run, and
// remote approval action for offline Fleet synchronization evaluation.
type FleetSyncSpec struct {
	ClusterID      string          `json:"clusterId"`
	DisplayName    string          `json:"displayName,omitempty"`
	Region         string          `json:"region,omitempty"`
	Version        string          `json:"version,omitempty"`
	Token          string          `json:"token"`
	BadToken       string          `json:"badToken,omitempty"`
	RunID          string          `json:"runId"`
	RunName        string          `json:"runName,omitempty"`
	RunNamespace   string          `json:"runNamespace,omitempty"`
	PolicyName     string          `json:"policyName,omitempty"`
	TriggeredBy    string          `json:"triggeredBy,omitempty"`
	Owners         *OwnerACLConfig `json:"owners,omitempty"`
	ApproveUser    string          `json:"approveUser"`
	ApproveGroups  []string        `json:"approveGroups,omitempty"`
	ApproveComment string          `json:"approveComment,omitempty"`
}

// MultiClusterFleetReport captures multi-cluster k8stool and Fleet Hub/Spoke outcomes.
type MultiClusterFleetReport struct {
	ClusterProbes                []ClusterProbeResult `json:"clusterProbes,omitempty"`
	ClustersEndpointCount        int                  `json:"clustersEndpointCount"`
	ClustersEndpointNoSecretLeak bool                 `json:"clustersEndpointNoSecretLeak"`
	BadTokenHTTPStatus           int                  `json:"badTokenHttpStatus"`
	FleetClusterOnline           bool                 `json:"fleetClusterOnline"`
	FleetRunSynced               bool                 `json:"fleetRunSynced"`
	FleetApproveHTTPStatus       int                  `json:"fleetApproveHttpStatus"`
	FleetCommandID               string               `json:"fleetCommandId,omitempty"`
	FleetCommandAcked            bool                 `json:"fleetCommandAcked"`
	FleetPendingCommandsAfterAck int                  `json:"fleetPendingCommandsAfterAck"`
	SpokeCheckpointDecision      string               `json:"spokeCheckpointDecision,omitempty"`
	SpokeCheckpointDecidedBy     string               `json:"spokeCheckpointDecidedBy,omitempty"`
	SpokeCRApprovalDecision      string               `json:"spokeCrApprovalDecision,omitempty"`
	SpokeCRApprovalActor         string               `json:"spokeCrApprovalActor,omitempty"`
	FleetClustersOnlineMetric    int                  `json:"fleetClustersOnlineMetric"`
	FleetCommandsQueuedMetric    int                  `json:"fleetCommandsQueuedMetric"`
	FleetCommandsAckedMetric     int                  `json:"fleetCommandsAckedMetric"`
	HubFleetAuditEventCount      int                  `json:"hubFleetAuditEventCount"`
	SpokeFleetAuditEventCount    int                  `json:"spokeFleetAuditEventCount"`
}

// RunOptions controls playbook/automation/repository overrides and optional live LLM benchmarking.
type RunOptions struct {
	Playbook              *faberv1beta1.Playbook
	Automation            *faberv1beta1.Automation
	Repository            *faberv1beta1.Repository
	TrustPolicy           *faberv1beta1.TrustPolicy
	Connectors            []*faberv1beta1.Connector
	Model                 string
	LiveEndpoint          string
	Protocol              llm.Protocol
	AWSRegion             string
	APIKey                string
	Concurrency           int
	Trials                int
	CaseTimeout           time.Duration
	TrajectorySink        TrajectorySink
	IgnoreFixtureMaxSteps bool
	LLMClient             llm.Client
	Pricing               *llm.PriceTable
	Now                   func() time.Time
}

// TrialSummary records the outcome of one individual trial when RunOptions.Trials > 1.
type TrialSummary struct {
	Trial            int                   `json:"trial"`
	Passed           bool                  `json:"passed"`
	Phase            faberv1beta1.RunPhase `json:"phase"`
	Action           string                `json:"action,omitempty"`
	Steps            int                   `json:"steps"`
	CostUSD          float64               `json:"costUsd"`
	DurationMs       int64                 `json:"durationMs"`
	DiffChangedFiles int                   `json:"diffChangedFiles,omitempty"`
	DiffAllowed      *bool                 `json:"diffAllowed,omitempty"`
	Error            string                `json:"error,omitempty"`
	AssertionsPass   int                   `json:"assertionsPassed"`
	AssertionsFail   int                   `json:"assertionsFailed"`
}

// AssertionResult records one evaluated assertion check.
type AssertionResult struct {
	Name    string `json:"name"`
	Passed  bool   `json:"passed"`
	Message string `json:"message,omitempty"`
}

// CaseReport captures metrics, outputs, diff gate outcomes and assertion
// results for one evaluated fixture case.
type CaseReport struct {
	Name                   string                            `json:"name"`
	Description            string                            `json:"description,omitempty"`
	PolicyName             string                            `json:"policyName"`
	Model                  string                            `json:"model"`
	LiveMode               bool                              `json:"liveMode"`
	Passed                 bool                              `json:"passed"`
	Phase                  faberv1beta1.RunPhase             `json:"phase"`
	Action                 string                            `json:"action,omitempty"`
	Steps                  int                               `json:"steps"`
	Usage                  llm.Usage                         `json:"usage"`
	CacheHitPct            float64                           `json:"cacheHitPct"`
	CostUSD                float64                           `json:"costUsd"`
	DurationMs             int64                             `json:"durationMs"`
	MatchedRoutes          []string                          `json:"matchedRoutes,omitempty"`
	DiffChanged            int                               `json:"diffChangedFiles,omitempty"`
	DiffLines              int                               `json:"diffChangedLines,omitempty"`
	DiffAllowed            *bool                             `json:"diffAllowed,omitempty"`
	Violations             []policy.Violation                `json:"violations,omitempty"`
	PreCheckPassed         *bool                             `json:"preCheckPassed,omitempty"`
	PreCheckShortCircuited bool                              `json:"preCheckShortCircuited,omitempty"`
	CodeModeUsed           bool                              `json:"codeModeUsed,omitempty"`
	CodeModeNestedCalls    int                               `json:"codeModeNestedCalls,omitempty"`
	CodeModeNestedTools    []string                          `json:"codeModeNestedTools,omitempty"`
	HITLPaused             bool                              `json:"hitlPaused,omitempty"`
	TrustVerdict           *faberv1beta1.TrustDecisionStatus `json:"trustVerdict,omitempty"`
	ActionResults          []faberv1beta1.ActionResultStatus `json:"actionResults,omitempty"`
	Verification           *faberv1beta1.VerificationStatus  `json:"verification,omitempty"`
	PostCheckRolledBack    bool                              `json:"postCheckRolledBack,omitempty"`
	PostCheckDemoted       bool                              `json:"postCheckDemoted,omitempty"`
	PostDemotionTrustMode  faberv1beta1.TrustLevel           `json:"postDemotionTrustMode,omitempty"`
	Learning               *LearningReport                   `json:"learning,omitempty"`
	Correlation            *CorrelationReport                `json:"correlation,omitempty"`
	OwnershipACL           *OwnershipACLReport               `json:"ownershipAcl,omitempty"`
	MultiClusterFleet      *MultiClusterFleetReport          `json:"multiClusterFleet,omitempty"`
	Output                 json.RawMessage                   `json:"output,omitempty"`
	Error                  string                            `json:"error,omitempty"`
	Assertions             []AssertionResult                 `json:"assertions"`
	AssertionsPass         int                               `json:"assertionsPassed"`
	AssertionsFail         int                               `json:"assertionsFailed"`
	Trials                 int                               `json:"trials,omitempty"`
	TrialsPassed           int                               `json:"trialsPassed,omitempty"`
	PassAll                bool                              `json:"passAll,omitempty"`
	PassAny                bool                              `json:"passAny,omitempty"`
	TrialResults           []TrialSummary                    `json:"trialResults,omitempty"`
}

// SuiteReport aggregates results across all evaluated fixture cases.
type SuiteReport struct {
	TotalCases     int          `json:"totalCases"`
	PassedCases    int          `json:"passedCases"`
	FailedCases    int          `json:"failedCases"`
	Trials         int          `json:"trials,omitempty"`
	PassAllCases   int          `json:"passAllCases,omitempty"`
	PassAnyCases   int          `json:"passAnyCases,omitempty"`
	PassAllRatePct float64      `json:"passAllRatePct,omitempty"`
	PassAnyRatePct float64      `json:"passAnyRatePct,omitempty"`
	TotalSteps     int          `json:"totalSteps"`
	TotalCostUSD   float64      `json:"totalCostUsd"`
	AvgCacheHit    float64      `json:"avgCacheHitPct"`
	DurationMs     int64        `json:"durationMs"`
	LiveMode       bool         `json:"liveMode"`
	Model          string       `json:"model,omitempty"`
	Cases          []CaseReport `json:"cases"`
}
