package eval

import (
	"encoding/json"
	"time"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/gitops/policy"
)

// Suite represents a YAML or JSON fixture file containing one or more eval cases.
type Suite struct {
	Name           string `json:"name,omitempty"`
	PolicyPath     string `json:"policyPath,omitempty"`
	RepositoryPath string `json:"repositoryPath,omitempty"`
	Cases          []Case `json:"cases,omitempty"`
}

// Case defines one self-contained incident evaluation case with mock cluster
// state, mock MCP responses, optional mock repository snapshot, scripted LLM
// turns and expected assertions.
type Case struct {
	Name           string                       `json:"name"`
	Description    string                       `json:"description,omitempty"`
	SourceFile     string                       `json:"-"`
	PolicyPath     string                       `json:"policyPath,omitempty"`
	RepositoryPath string                       `json:"repositoryPath,omitempty"`
	TriggerSource  string                       `json:"triggerSource,omitempty"`
	DedupeKey      string                       `json:"dedupeKey,omitempty"`
	DryRun         bool                         `json:"dryRun,omitempty"`
	Input          json.RawMessage              `json:"input,omitempty"`
	MockK8s        *MockK8sSpec                 `json:"mockK8s,omitempty"`
	MockMCP        map[string]MockMCPServerSpec `json:"mockMcp,omitempty"`
	MockRepo       *MockRepoSpec                `json:"mockRepo,omitempty"`
	ScriptedTurns  []ScriptedLLMTurn            `json:"scriptedTurns,omitempty"`
	Assertions     CaseAssertions               `json:"assertions"`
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
	ExpectedPhase          string            `json:"expectedPhase,omitempty"`
	ExpectedAction         string            `json:"expectedAction,omitempty"`
	ExpectedOutputFields   map[string]any    `json:"expectedOutputFields,omitempty"`
	ExpectedOutputContains map[string]string `json:"expectedOutputContains,omitempty"`
	ExpectDiffAllowed      *bool             `json:"expectDiffAllowed,omitempty"`
	ExpectDenialReason     string            `json:"expectDenialReason,omitempty"`
	ExpectZeroDiff         *bool             `json:"expectZeroDiff,omitempty"`
	ExpectedRoutes         []string          `json:"expectedRoutes,omitempty"`
	MaxSteps               int               `json:"maxSteps,omitempty"`
	MaxCostUSD             float64           `json:"maxCostUsd,omitempty"`
}

// RunOptions controls policy/repository overrides and optional live LLM benchmarking.
type RunOptions struct {
	Policy        *faberv1alpha1.MaintenancePolicy
	Repository    *faberv1alpha1.GitOpsRepository
	ModelProfiles []*faberv1alpha1.ModelProfile
	ToolProfiles  []*faberv1alpha1.ToolProfile
	Model         string
	LiveEndpoint  string
	Protocol      llm.Protocol
	APIKey        string
	LLMClient     llm.Client
	Pricing       *llm.PriceTable
	Now           func() time.Time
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
	Name           string                 `json:"name"`
	Description    string                 `json:"description,omitempty"`
	PolicyName     string                 `json:"policyName"`
	Model          string                 `json:"model"`
	LiveMode       bool                   `json:"liveMode"`
	Passed         bool                   `json:"passed"`
	Phase          faberv1alpha1.RunPhase `json:"phase"`
	Action         string                 `json:"action,omitempty"`
	Steps          int                    `json:"steps"`
	Usage          llm.Usage              `json:"usage"`
	CacheHitPct    float64                `json:"cacheHitPct"`
	CostUSD        float64                `json:"costUsd"`
	DurationMs     int64                  `json:"durationMs"`
	MatchedRoutes  []string               `json:"matchedRoutes,omitempty"`
	DiffChanged    int                    `json:"diffChangedFiles,omitempty"`
	DiffLines      int                    `json:"diffChangedLines,omitempty"`
	DiffAllowed    *bool                  `json:"diffAllowed,omitempty"`
	Violations     []policy.Violation     `json:"violations,omitempty"`
	Output         json.RawMessage        `json:"output,omitempty"`
	Error          string                 `json:"error,omitempty"`
	Assertions     []AssertionResult      `json:"assertions"`
	AssertionsPass int                    `json:"assertionsPassed"`
	AssertionsFail int                    `json:"assertionsFailed"`
}

// SuiteReport aggregates results across all evaluated fixture cases.
type SuiteReport struct {
	TotalCases   int          `json:"totalCases"`
	PassedCases  int          `json:"passedCases"`
	FailedCases  int          `json:"failedCases"`
	TotalSteps   int          `json:"totalSteps"`
	TotalCostUSD float64      `json:"totalCostUsd"`
	AvgCacheHit  float64      `json:"avgCacheHitPct"`
	DurationMs   int64        `json:"durationMs"`
	LiveMode     bool         `json:"liveMode"`
	Model        string       `json:"model,omitempty"`
	Cases        []CaseReport `json:"cases"`
}
