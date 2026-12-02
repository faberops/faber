package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
)

func buildToolTurnMessages(numTurns int, payloadSize int) []llm.Message {
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: "Investigate OOMKilled pod in namespace media."},
	}
	payload := strings.Repeat("log-line-data ", payloadSize/14+1)[:payloadSize]
	for i := 1; i <= numTurns; i++ {
		callID := fmt.Sprintf("call-%d", i)
		msgs = append(msgs,
			llm.Message{
				Role:    llm.RoleAssistant,
				Content: fmt.Sprintf("Inspecting step %d", i),
				ToolCalls: []llm.ToolCall{
					{ID: callID, Name: "k8s_logs", Arguments: json.RawMessage(`{"pod":"jellyfin"}`)},
				},
			},
			llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: callID,
				ToolName:   "k8s_logs",
				Content:    fmt.Sprintf("turn=%d %s", i, payload),
			},
		)
	}
	return msgs
}

func TestCompactMessagesThresholdTokenReductionAndBounds(t *testing.T) {
	t.Parallel()

	msgs := buildToolTurnMessages(6, 1200)
	cfg := CompactionConfig{
		Enabled:            true,
		MaxMessages:        10,
		MaxEstimatedTokens: 100000,
		KeepRecentTurns:    2,
		MaxSummaryBytes:    600,
	}

	compacted, didCompact, stats := CompactMessages(msgs, cfg)
	if !didCompact {
		t.Fatal("expected compaction to trigger when len(messages) > MaxMessages")
	}
	if stats.AfterEstimatedTokens >= stats.BeforeEstimatedTokens {
		t.Fatalf("expected token reduction: before=%d after=%d", stats.BeforeEstimatedTokens, stats.AfterEstimatedTokens)
	}
	if stats.CompactedTurns != 4 || stats.CompactedToolResults != 4 {
		t.Fatalf("expected 4 compacted turns and 4 tool results, got turns=%d tools=%d", stats.CompactedTurns, stats.CompactedToolResults)
	}

	// Head user prompt must remain untouched at index 0.
	if !reflect.DeepEqual(compacted[0], msgs[0]) {
		t.Fatalf("initial user prompt mutated: got %+v, want %+v", compacted[0], msgs[0])
	}

	// Summary message must be strictly bounded under MaxSummaryBytes.
	if len(compacted[1].Content) > cfg.MaxSummaryBytes {
		t.Fatalf("summary length %d exceeded MaxSummaryBytes %d", len(compacted[1].Content), cfg.MaxSummaryBytes)
	}

	// Recent 2 turns (4 messages: assistant+tool, assistant+tool) must remain byte-for-byte untouched.
	wantTail := msgs[len(msgs)-4:]
	gotTail := compacted[len(compacted)-4:]
	if !reflect.DeepEqual(gotTail, wantTail) {
		t.Fatalf("recent turns modified during compaction:\ngot:  %+v\nwant: %+v", gotTail, wantTail)
	}

	// Determinism check: identical input must produce identical compacted slice.
	compacted2, didCompact2, _ := CompactMessages(msgs, cfg)
	if !didCompact2 || !reflect.DeepEqual(compacted, compacted2) {
		t.Fatal("CompactMessages is not deterministic")
	}
}

func TestCompactMessagesPrefixStabilityBetweenBatches(t *testing.T) {
	t.Parallel()

	cfg := CompactionConfig{
		Enabled:            true,
		MaxEstimatedTokens: 900,
		KeepRecentTurns:    2,
		MaxSummaryBytes:    1024,
	}

	// Start with 2 turns below threshold: must NOT compact.
	msgs := buildToolTurnMessages(2, 400)
	out1, did1, _ := CompactMessages(msgs, cfg)
	if did1 || !reflect.DeepEqual(out1, msgs) {
		t.Fatal("expected no compaction below threshold")
	}

	// Cross threshold on turn 5: compacts once in a single batch.
	msgs = buildToolTurnMessages(5, 800)
	batch1, didBatch1, stats1 := CompactMessages(msgs, cfg)
	if !didBatch1 {
		t.Fatal("expected batch 1 compaction when token threshold crossed")
	}
	if stats1.AfterEstimatedTokens >= cfg.MaxEstimatedTokens {
		t.Fatalf("expected compacted tokens (%d) below threshold (%d)", stats1.AfterEstimatedTokens, cfg.MaxEstimatedTokens)
	}

	// Append a small turn after batch 1: stays below threshold, so the entire
	// prefix from batch 1 remains byte-for-byte identical (prompt cache preserved).
	afterAppend := append(append([]llm.Message(nil), batch1...),
		llm.Message{
			Role:      llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{{ID: "call-6", Name: "k8s_get", Arguments: json.RawMessage(`{}`)}},
		},
		llm.Message{
			Role:       llm.RoleTool,
			ToolCallID: "call-6",
			ToolName:   "k8s_get",
			Content:    "ok",
		},
	)
	stable, didStable, _ := CompactMessages(afterAppend, cfg)
	if didStable {
		t.Fatal("expected no compaction between batches when below threshold")
	}
	if !reflect.DeepEqual(stable[:len(batch1)], batch1) {
		t.Fatal("prompt-cache prefix drifted between batches")
	}
}

type recordingLLMClient struct {
	requests  []llm.Request
	responses []*llm.Response
	idx       int
}

func (c *recordingLLMClient) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	// Deep-copy message slice so later mutations cannot obscure recorded requests.
	reqCopy := req
	reqCopy.Messages = append([]llm.Message(nil), req.Messages...)
	reqCopy.Tools = append([]llm.ToolDefinition(nil), req.Tools...)
	c.requests = append(c.requests, reqCopy)
	if c.idx >= len(c.responses) {
		return nil, fmt.Errorf("unexpected extra LLM call %d", c.idx)
	}
	resp := c.responses[c.idx]
	c.idx++
	return resp, nil
}

type staticTool struct {
	name   string
	output string
}

func (s staticTool) Definition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        s.name,
		Description: "deterministic test tool",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"step":{"type":"integer"}}}`),
	}
}

func (s staticTool) Execute(_ context.Context, args json.RawMessage) (ToolOutput, error) {
	return ToolOutput{Content: fmt.Sprintf("args=%s %s", string(args), s.output)}, nil
}

func TestRunnerBatchCompactionPreservesSystemToolsAndPrefixStability(t *testing.T) {
	t.Parallel()

	bigPayload := strings.Repeat("container=jellyfin status=OOMKilled ", 40) // ~1440 bytes per tool result
	tool := staticTool{name: "inspect_pod", output: bigPayload}

	mock := &recordingLLMClient{
		responses: []*llm.Response{
			{Model: "test-model", ToolCalls: []llm.ToolCall{{ID: "c1", Name: "inspect_pod", Arguments: json.RawMessage(`{"step":1}`)}}},
			{Model: "test-model", ToolCalls: []llm.ToolCall{{ID: "c2", Name: "inspect_pod", Arguments: json.RawMessage(`{"step":2}`)}}},
			{Model: "test-model", ToolCalls: []llm.ToolCall{{ID: "c3", Name: "inspect_pod", Arguments: json.RawMessage(`{"step":3}`)}}},
			{Model: "test-model", ToolCalls: []llm.ToolCall{{ID: "c4", Name: "inspect_pod", Arguments: json.RawMessage(`{"step":4}`)}}},
			{Model: "test-model", ToolCalls: []llm.ToolCall{{ID: "c5", Name: "inspect_pod", Arguments: json.RawMessage(`{"step":5}`)}}},
			{Model: "test-model", ToolCalls: []llm.ToolCall{{ID: "c6", Name: "submit_result", Arguments: json.RawMessage(`{"status":"ok"}`)}}},
		},
	}

	var events []Event
	r := &Runner{
		LLM: mock,
		EventSink: EventSinkFunc(func(_ context.Context, ev Event) {
			events = append(events, ev)
		}),
	}

	res, err := r.Run(context.Background(), RunRequest{
		RunID:         "run-compact-1",
		PolicyName:    "oomkill",
		Model:         "test-model",
		RepoStandards: "Always preserve namespace labels.",
		SystemPrompt:  "You are Faber.",
		UserMessage:   "Investigate OOMKill.",
		OutputSchema:  []byte(`{"type":"object","properties":{"status":{"type":"string"}},"required":["status"],"additionalProperties":false}`),
		Limits:        governor.LimitsSpec{MaxSteps: 10},
		Tools:         []Tool{tool},
		Compaction: &CompactionConfig{
			Enabled:            true,
			MaxMessages:        8,
			MaxEstimatedTokens: 0,
			KeepRecentTurns:    2,
			MaxSummaryBytes:    800,
		},
	})
	if err != nil {
		t.Fatalf("Runner.Run failed: %v", err)
	}
	if res.CompactionCount != 1 {
		t.Fatalf("CompactionCount = %d, want 1 batch compaction", res.CompactionCount)
	}
	if len(mock.requests) != 6 {
		t.Fatalf("recorded %d LLM requests, want 6", len(mock.requests))
	}

	// Verify system prompt, repo standards, and tool definitions stayed identical across all 6 turns.
	for i, req := range mock.requests {
		if req.SystemPrompt != mock.requests[0].SystemPrompt ||
			req.RepoStandards != mock.requests[0].RepoStandards ||
			!reflect.DeepEqual(req.Tools, mock.requests[0].Tools) {
			t.Fatalf("turn %d mutated system prompt, repo standards, or tools prefix", i)
		}
	}

	// Turns 0..3 (1, 3, 5, 7 messages) are below MaxMessages=8: prefix must be strictly monotonic.
	for i := 1; i <= 3; i++ {
		prev := mock.requests[i-1].Messages
		cur := mock.requests[i].Messages
		if !reflect.DeepEqual(cur[:len(prev)], prev) {
			t.Fatalf("pre-compaction turn %d broke prompt-cache prefix stability", i)
		}
	}

	// Turn 4 had 9 messages (>8), triggering 1 compaction batch down to 6 messages
	// (1 head + 1 summary + 2 recent turns = 6 messages) with lower estimated tokens.
	turn3Tokens := EstimateMessageTokens(mock.requests[3].Messages)
	turn4Tokens := EstimateMessageTokens(mock.requests[4].Messages)
	if len(mock.requests[4].Messages) != 6 {
		t.Fatalf("turn 4 messages = %d, want 6 after batch compaction", len(mock.requests[4].Messages))
	}
	if turn4Tokens >= turn3Tokens {
		t.Fatalf("expected token reduction after batch compaction: turn3=%d turn4=%d", turn3Tokens, turn4Tokens)
	}

	// Turn 5 (8 messages, not > 8) must keep turn 4's entire message slice as an exact prefix!
	turn4Msgs := mock.requests[4].Messages
	turn5Msgs := mock.requests[5].Messages
	if len(turn5Msgs) != 8 || !reflect.DeepEqual(turn5Msgs[:len(turn4Msgs)], turn4Msgs) {
		t.Fatal("post-compaction turn 5 did not preserve prompt-cache prefix stability")
	}

	// Confirm run.compacted event was emitted once.
	compactedEvents := 0
	for _, ev := range events {
		if ev.Type == "run.compacted" {
			compactedEvents++
		}
	}
	if compactedEvents != 1 {
		t.Fatalf("run.compacted events = %d, want 1", compactedEvents)
	}
}

func TestCompactSummaryIncludesToolCallArgsAndRunnerFailsFastOnDeadSandbox(t *testing.T) {
	t.Parallel()

	msgs := buildToolTurnMessages(5, 600)
	compacted, didCompact, _ := CompactMessages(msgs, CompactionConfig{
		Enabled:            true,
		MaxMessages:        6,
		MaxEstimatedTokens: 100000,
		KeepRecentTurns:    2,
		MaxSummaryBytes:    2048,
	})
	if !didCompact {
		t.Fatal("expected compaction to trigger")
	}
	if !strings.Contains(compacted[1].Content, `- call k8s_logs: {"pod":"jellyfin"}`) {
		t.Fatalf("expected compacted summary to preserve tool call arguments, got:\n%s", compacted[1].Content)
	}

	// Verify runner aborts cleanly after 3 consecutive sandbox transport failures
	// instead of burning the entire step budget.
	mock := &recordingLLMClient{
		responses: make([]*llm.Response, 0, 10),
	}
	for i := 1; i <= 10; i++ {
		mock.responses = append(mock.responses, &llm.Response{
			Model: "test-model",
			ToolCalls: []llm.ToolCall{{
				ID:        fmt.Sprintf("sb-%d", i),
				Name:      "sandbox_run_cmd",
				Arguments: json.RawMessage(fmt.Sprintf(`{"command":"echo alive %d"}`, i)),
			}},
		})
	}
	deadTool := FuncTool{
		Def: llm.ToolDefinition{Name: "sandbox_run_cmd", Parameters: json.RawMessage(`{"type":"object"}`)},
		Fn: func(_ context.Context, _ json.RawMessage) (ToolOutput, error) {
			return ToolOutput{
				IsError: true,
				Content: `sandbox: start process "sh": rpc error: code = Unavailable desc = name resolver error: produced zero addresses`,
			}, nil
		},
	}

	r := &Runner{LLM: mock}
	res, err := r.Run(context.Background(), RunRequest{
		RunID:        "run-dead-sandbox",
		PolicyName:   "gitops-dependency-upgrader",
		Model:        "test-model",
		SystemPrompt: "test",
		UserMessage:  "upgrade",
		OutputSchema: []byte(`{"type":"object","required":["action"],"properties":{"action":{"type":"string"}}}`),
		Tools:        []Tool{deadTool},
		Limits:       governor.LimitsSpec{MaxSteps: 10},
	})
	if err == nil || !strings.Contains(err.Error(), "sandbox unavailable after 3 consecutive transport errors") {
		t.Fatalf("expected fast-fail sandbox unavailable error, got err=%v", err)
	}
	if res == nil || res.Steps != 3 {
		t.Fatalf("expected runner to stop at step 3, got res=%+v", res)
	}
}
