package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/llm"
)

type flakySubmitLLM struct {
	calls        atomic.Int32
	failEveryNth int32
}

func (f *flakySubmitLLM) Generate(_ context.Context, _ llm.Request) (*llm.Response, error) {
	n := f.calls.Add(1)
	action := "noop"
	if f.failEveryNth > 0 && n%f.failEveryNth == 0 {
		action = "notify"
	}
	args, err := json.Marshal(map[string]any{
		"action":  action,
		"summary": "evaluated cluster state",
	})
	if err != nil {
		return nil, err
	}
	return &llm.Response{
		Model:            "test/open-model",
		Content:          string(args),
		ReasoningContent: "checking pod health before deciding",
		FinishReason:     "stop",
		Usage: llm.Usage{
			InputTokens:  120,
			CachedTokens: 60,
			OutputTokens: 35,
			CostUSD:      0.001,
		},
	}, nil
}

func TestRunSuitePassKAndTrajectoryExport(t *testing.T) {
	schema := []byte(`{"type":"object","required":["action","summary"],"properties":{"action":{"type":"string","enum":["noop","notify"]},"summary":{"type":"string"}}}`)
	pb := &faberv1beta1.Playbook{
		ObjectMeta: metav1.ObjectMeta{Name: "health-check", Namespace: "faber"},
		Spec: faberv1beta1.PlaybookSpec{
			Version:      "1.0.0",
			Description:  "test",
			Prompt:       "Inspect health and return noop when healthy.",
			OutputSchema: &apiextensionsv1.JSON{Raw: schema},
		},
	}
	auto := &faberv1beta1.Automation{
		ObjectMeta: metav1.ObjectMeta{Name: "health-check", Namespace: "faber"},
		Spec: faberv1beta1.AutomationSpec{
			PlaybookRef: &faberv1beta1.LocalObjectRef{Name: "health-check"},
		},
	}
	baseCase := Case{
		Name:       "healthy-noop",
		Playbook:   pb,
		Automation: auto,
		Input:      json.RawMessage(`{"workload":"api"}`),
		Assertions: CaseAssertions{
			ExpectedPhase:  string(faberv1beta1.RunPhaseSucceeded),
			ExpectedAction: "noop",
		},
	}

	// Case 1: flaky model fails trial 2 -> 2/3 pass (pass@3=true, pass^3=false).
	var flakyBuf bytes.Buffer
	flakyClient := &flakySubmitLLM{failEveryNth: 2}
	rep, err := RunSuite(context.Background(), []Case{baseCase}, RunOptions{
		Model:          "test/open-model",
		LLMClient:      flakyClient,
		Trials:         3,
		TrajectorySink: NewJSONLTrajectorySink(&flakyBuf),
	})
	if err != nil {
		t.Fatalf("RunSuite flaky: %v", err)
	}
	if rep.Trials != 3 {
		t.Fatalf("Trials = %d, want 3", rep.Trials)
	}
	if rep.PassAllCases != 0 || rep.PassAnyCases != 1 {
		t.Fatalf("PassAllCases=%d PassAnyCases=%d, want 0 and 1; case0 err=%q phase=%s action=%q asserts=%+v trials=%+v",
			rep.PassAllCases, rep.PassAnyCases, rep.Cases[0].Error, rep.Cases[0].Phase, rep.Cases[0].Action, rep.Cases[0].Assertions, rep.Cases[0].TrialResults)
	}
	if rep.PassedCases != 0 || rep.FailedCases != 1 {
		t.Fatalf("PassedCases=%d FailedCases=%d, want 0 and 1 (strict pass^3)", rep.PassedCases, rep.FailedCases)
	}
	cr := rep.Cases[0]
	if cr.TrialsPassed != 2 || cr.PassAll || !cr.PassAny || len(cr.TrialResults) != 3 {
		t.Fatalf("CaseReport trials mismatch: %+v", cr)
	}

	// Verify 3 JSONL trajectory records with full conversation and verified flags.
	lines := strings.Split(strings.TrimSpace(flakyBuf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 trajectory JSONL lines, got %d", len(lines))
	}
	var verifiedCount int
	for i, line := range lines {
		var rec TrajectoryRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal trajectory line %d: %v", i, err)
		}
		if rec.Trial != i+1 || rec.TotalTrials != 3 {
			t.Fatalf("line %d trial=%d/%d, want %d/3", i, rec.Trial, rec.TotalTrials, i+1)
		}
		if rec.SystemPrompt == "" || len(rec.Messages) == 0 {
			t.Fatalf("line %d missing prompt or messages: sys=%d msgs=%d", i, len(rec.SystemPrompt), len(rec.Messages))
		}
		if rec.Verified {
			verifiedCount++
		}
	}
	if verifiedCount != 2 {
		t.Fatalf("verified trajectories = %d, want 2", verifiedCount)
	}

	var table bytes.Buffer
	if err := WriteTable(&table, rep); err != nil {
		t.Fatalf("WriteTable: %v", err)
	}
	if !strings.Contains(table.String(), "FAIL (2/3)") || !strings.Contains(table.String(), "pass^3 0/1") || !strings.Contains(table.String(), "pass@3 1/1") {
		t.Fatalf("unexpected pass^k table output:\n%s", table.String())
	}

	// Case 2: consistent model passes 3/3 trials -> pass^3=true.
	var goodBuf bytes.Buffer
	goodClient := &flakySubmitLLM{failEveryNth: 0}
	goodRep, err := RunSuite(context.Background(), []Case{baseCase}, RunOptions{
		Model:          "test/open-model",
		LLMClient:      goodClient,
		Trials:         3,
		TrajectorySink: NewJSONLTrajectorySink(&goodBuf),
	})
	if err != nil {
		t.Fatalf("RunSuite consistent: %v", err)
	}
	if goodRep.PassAllCases != 1 || goodRep.PassAllRatePct != 100.0 || goodRep.PassedCases != 1 {
		t.Fatalf("expected 100%% pass^3, got %+v", goodRep)
	}
}
