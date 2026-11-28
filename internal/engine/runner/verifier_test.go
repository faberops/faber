package runner

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"

	"github.com/janpuc/faber/internal/engine/llm"
	"github.com/janpuc/faber/internal/observability"
	"github.com/janpuc/faber/internal/store"
)

type captureVerifierLLM struct {
	requests  []llm.Request
	responses []*llm.Response
}

func (c *captureVerifierLLM) Generate(_ context.Context, req llm.Request) (*llm.Response, error) {
	c.requests = append(c.requests, req)
	idx := len(c.requests) - 1
	if idx >= len(c.responses) {
		idx = len(c.responses) - 1
	}
	return c.responses[idx], nil
}

func TestRunnerVerifyApprovedAndRejectedPaths(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, store.SQLiteOptions{Path: filepath.Join(t.TempDir(), "verifier.db")})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("close store: %v", closeErr)
		}
	})

	if err := st.CreateRun(ctx, &store.Run{
		ID:         "run-ver-1",
		Namespace:  "faber",
		Name:       "run-ver-1",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Verifying",
	}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	metrics := observability.NewMetrics()
	stub := &captureVerifierLLM{
		responses: []*llm.Response{
			{
				Model:   "opencode-go/deepseek-v4-pro",
				Content: `{"approved":true,"summary":"Minimal diff removing expired silence.","issues":[]}`,
				Usage:   llm.Usage{InputTokens: 600, CachedTokens: 200, OutputTokens: 40, ReasoningTokens: 15, CostUSD: 0.0012},
			},
		},
	}

	r := &Runner{LLM: stub, Store: st, Metrics: metrics}
	largeDiff := strings.Repeat("+line\n", 100)
	res, err := r.Verify(ctx, VerifyRequest{
		RunID:            "run-ver-1",
		PolicyName:       "ops-hygiene",
		DedupeKey:        "observability/silences",
		Model:            "opencode-go/deepseek-v4-pro",
		RepoStandards:    "Never touch talos/.",
		PolicyPrompt:     "Remove expired silences.",
		InputJSON:        []byte(`{"path":"silences.yaml"}`),
		PrimaryOutput:    []byte(`{"action":"open_pr","summary":"Removed expired silence"}`),
		UnifiedDiff:      largeDiff,
		ValidationPassed: true,
		ValidationLog:    "kubeconform: OK",
		MaxDiffBytes:     128,
		NextSeq:          func() int { return 5 },
	})
	if err != nil {
		t.Fatalf("Verify approved: %v", err)
	}
	if !res.Approved || res.Summary != "Minimal diff removing expired silence." || len(res.Issues) != 0 {
		t.Fatalf("unexpected approved VerifyResult: %+v", res)
	}
	if len(stub.requests) != 1 {
		t.Fatalf("expected 1 verifier LLM request, got %d", len(stub.requests))
	}
	if len(stub.requests[0].Tools) != 0 {
		t.Fatalf("verifier must run toolless, got %d tools", len(stub.requests[0].Tools))
	}
	if stub.requests[0].ResponseFormat == nil || !stub.requests[0].ResponseFormat.Strict {
		t.Fatalf("verifier must request strict json_schema ResponseFormat")
	}
	if !strings.Contains(stub.requests[0].Messages[0].Content, "[truncated") {
		t.Fatalf("expected oversized diff to be truncated in verifier user prompt")
	}

	// Verify run_steps contains StepKindVerifier and events contain run.verifying + verifier.completed.
	steps, err := st.ListSteps(ctx, "run-ver-1")
	if err != nil {
		t.Fatalf("ListSteps: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != store.StepKindVerifier || steps[0].Model != "opencode-go/deepseek-v4-pro" {
		t.Fatalf("unexpected verifier steps: %+v", steps)
	}
	events, err := st.ListEvents(ctx, store.EventFilter{RunID: "run-ver-1"})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	seenTypes := map[string]bool{}
	for _, ev := range events {
		seenTypes[ev.Type] = true
	}
	for _, want := range []string{"run.verifying", "run.step", "verifier.completed"} {
		if !seenTypes[want] {
			t.Fatalf("missing expected SSE event %q in %+v", want, events)
		}
	}

	// Verify Prometheus metrics recorded under the verifier model.
	mfs, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	if v := readVerifierCounter(mfs, "faber_tokens_total", map[string]string{
		"policy": "ops-hygiene", "model": "opencode-go/deepseek-v4-pro", "kind": "input",
	}); v != 600 {
		t.Fatalf("verifier input tokens metric = %v, want 600", v)
	}
	if v := readVerifierCounter(mfs, "faber_cost_usd_total", map[string]string{
		"policy": "ops-hygiene", "model": "opencode-go/deepseek-v4-pro",
	}); v < 0.0011 || v > 0.0013 {
		t.Fatalf("verifier cost metric = %v, want ~0.0012", v)
	}

	// Rejected path with 1 automatic schema repair turn.
	if err := st.CreateRun(ctx, &store.Run{
		ID:         "run-ver-2",
		Namespace:  "faber",
		Name:       "run-ver-2",
		PolicyName: "ops-hygiene",
		RepoName:   "home-ops",
		Phase:      "Verifying",
	}); err != nil {
		t.Fatalf("CreateRun 2: %v", err)
	}
	rejectStub := &captureVerifierLLM{
		responses: []*llm.Response{
			{
				Model:   "opencode-go/deepseek-v4-pro",
				Content: `not-valid-json`,
				Usage:   llm.Usage{InputTokens: 100, OutputTokens: 10, CostUSD: 0.0002},
			},
			{
				Model:   "opencode-go/deepseek-v4-pro",
				Content: `{"approved":false,"summary":"Removes permanent Watchdog silence.","issues":["permanent-watchdog must not be deleted"]}`,
				Usage:   llm.Usage{InputTokens: 120, OutputTokens: 30, CostUSD: 0.0003},
			},
		},
	}
	r2 := &Runner{LLM: rejectStub, Store: st, Metrics: metrics}
	rejRes, err := r2.Verify(ctx, VerifyRequest{
		RunID:       "run-ver-2",
		PolicyName:  "ops-hygiene",
		Model:       "opencode-go/deepseek-v4-pro",
		UnifiedDiff: "- watchdog",
		NextSeq:     func() int { return 1 },
	})
	if err != nil {
		t.Fatalf("Verify rejected: %v", err)
	}
	if rejRes.Approved || !rejRes.Repaired || len(rejRes.Issues) != 1 || rejRes.Usage.InputTokens != 220 {
		t.Fatalf("unexpected rejected VerifyResult: %+v", rejRes)
	}
	var payload map[string]any
	steps2, err := st.ListSteps(ctx, "run-ver-2")
	if err != nil || len(steps2) != 1 {
		t.Fatalf("ListSteps 2: %v %+v", err, steps2)
	}
	if err := json.Unmarshal([]byte(steps2[0].PayloadJSON), &payload); err != nil {
		t.Fatalf("unmarshal verifier step payload: %v", err)
	}
	if payload["approved"] != false {
		t.Fatalf("expected approved=false in verifier step payload, got %+v", payload)
	}
}

func readVerifierCounter(mfs []*dto.MetricFamily, name string, labels map[string]string) float64 {
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			matched := true
			for k, want := range labels {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == want {
						found = true
						break
					}
				}
				if !found {
					matched = false
					break
				}
			}
			if matched {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}
