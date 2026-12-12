package eval

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/operator/policy"
)

// TrajectoryRecord captures one complete eval trial execution in JSONL format
// suitable for pass^k analysis, verifier training (passed + failed labels),
// and Work LoRA distillation (verified Gate + Verify passing trajectories).
type TrajectoryRecord struct {
	SchemaVersion    string                `json:"schemaVersion"`
	Timestamp        string                `json:"timestamp"`
	CaseName         string                `json:"caseName"`
	SourceFile       string                `json:"sourceFile,omitempty"`
	PolicyName       string                `json:"policyName"`
	Model            string                `json:"model"`
	Protocol         string                `json:"protocol,omitempty"`
	LiveMode         bool                  `json:"liveMode"`
	Trial            int                   `json:"trial"`
	TotalTrials      int                   `json:"totalTrials"`
	Passed           bool                  `json:"passed"`
	GateAllowed      *bool                 `json:"gateAllowed,omitempty"`
	Verified         bool                  `json:"verified"`
	Phase            faberv1beta1.RunPhase `json:"phase"`
	Action           string                `json:"action,omitempty"`
	Steps            int                   `json:"steps"`
	DurationMs       int64                 `json:"durationMs"`
	CostUSD          float64               `json:"costUsd"`
	Usage            llm.Usage             `json:"usage"`
	Error            string                `json:"error,omitempty"`
	SystemPrompt     string                `json:"systemPrompt,omitempty"`
	RepoStandards    string                `json:"repoStandards,omitempty"`
	Tools            []llm.ToolDefinition  `json:"tools,omitempty"`
	Messages         []llm.Message         `json:"messages,omitempty"`
	Output           json.RawMessage       `json:"output,omitempty"`
	UnifiedDiff      string                `json:"unifiedDiff,omitempty"`
	DiffChangedFiles int                   `json:"diffChangedFiles,omitempty"`
	DiffChangedLines int                   `json:"diffChangedLines,omitempty"`
	Violations       []policy.Violation    `json:"violations,omitempty"`
	MatchedRoutes    []string              `json:"matchedRoutes,omitempty"`
	Assertions       []AssertionResult     `json:"assertions,omitempty"`
}

// TrajectorySink receives completed trial trajectories safely across concurrent eval workers.
type TrajectorySink interface {
	WriteTrajectory(rec TrajectoryRecord) error
}

// JSONLTrajectorySink writes newline-delimited TrajectoryRecord objects safely from concurrent goroutines.
type JSONLTrajectorySink struct {
	mu sync.Mutex
	w  io.Writer
}

// NewJSONLTrajectorySink wraps w in a goroutine-safe JSONL trajectory sink.
func NewJSONLTrajectorySink(w io.Writer) *JSONLTrajectorySink {
	return &JSONLTrajectorySink{w: w}
}

// WriteTrajectory marshals rec as one JSON line and writes it atomically under a mutex.
func (s *JSONLTrajectorySink) WriteTrajectory(rec TrajectoryRecord) error {
	if s == nil || s.w == nil {
		return nil
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.w.Write(b)
	return err
}

// recordingLLMClient wraps an llm.Client to capture the system prompt, tools,
// and full multi-turn conversation messages for trajectory export.
type recordingLLMClient struct {
	inner llm.Client

	mu            sync.Mutex
	systemPrompt  string
	repoStandards string
	tools         []llm.ToolDefinition
	messages      []llm.Message
}

func newRecordingLLMClient(inner llm.Client) *recordingLLMClient {
	return &recordingLLMClient{inner: inner}
}

func (r *recordingLLMClient) Generate(ctx context.Context, req llm.Request) (*llm.Response, error) {
	resp, err := r.inner.Generate(ctx, req)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.systemPrompt == "" && req.SystemPrompt != "" {
		r.systemPrompt = req.SystemPrompt
	}
	if r.repoStandards == "" && req.RepoStandards != "" {
		r.repoStandards = req.RepoStandards
	}
	if len(r.tools) == 0 && len(req.Tools) > 0 {
		r.tools = append([]llm.ToolDefinition(nil), req.Tools...)
	}

	// Copy the request messages and append the assistant response from this turn.
	msgs := make([]llm.Message, 0, len(req.Messages)+1)
	msgs = append(msgs, req.Messages...)
	if resp != nil {
		msgs = append(msgs, llm.Message{
			Role:             llm.RoleAssistant,
			Content:          resp.Content,
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        append([]llm.ToolCall(nil), resp.ToolCalls...),
		})
	}
	r.messages = msgs

	return resp, err
}

func (r *recordingLLMClient) snapshot() (systemPrompt, repoStandards string, tools []llm.ToolDefinition, messages []llm.Message) {
	if r == nil {
		return "", "", nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.systemPrompt, r.repoStandards,
		append([]llm.ToolDefinition(nil), r.tools...),
		append([]llm.Message(nil), r.messages...)
}

func buildTrajectoryRecord(
	now time.Time,
	c Case,
	rep *CaseReport,
	protocol string,
	trial, totalTrials int,
	rec *recordingLLMClient,
	unifiedDiff string,
) TrajectoryRecord {
	sysPrompt, repoStd, tools, msgs := rec.snapshot()
	gateOK := rep.DiffAllowed == nil || *rep.DiffAllowed
	return TrajectoryRecord{
		SchemaVersion:    "v1",
		Timestamp:        now.UTC().Format(time.RFC3339),
		CaseName:         rep.Name,
		SourceFile:       c.SourceFile,
		PolicyName:       rep.PolicyName,
		Model:            rep.Model,
		Protocol:         protocol,
		LiveMode:         rep.LiveMode,
		Trial:            trial,
		TotalTrials:      totalTrials,
		Passed:           rep.Passed,
		GateAllowed:      rep.DiffAllowed,
		Verified:         rep.Passed && gateOK,
		Phase:            rep.Phase,
		Action:           rep.Action,
		Steps:            rep.Steps,
		DurationMs:       rep.DurationMs,
		CostUSD:          rep.CostUSD,
		Usage:            rep.Usage,
		Error:            rep.Error,
		SystemPrompt:     sysPrompt,
		RepoStandards:    repoStd,
		Tools:            tools,
		Messages:         msgs,
		Output:           rep.Output,
		UnifiedDiff:      unifiedDiff,
		DiffChangedFiles: rep.DiffChanged,
		DiffChangedLines: rep.DiffLines,
		Violations:       rep.Violations,
		MatchedRoutes:    rep.MatchedRoutes,
		Assertions:       rep.Assertions,
	}
}
