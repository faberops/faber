package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/engine/llm"
	"github.com/faberops/faber/internal/engine/schema"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/store"
)

const (
	// DefaultVerifierMaxDiffBytes caps the unified diff sent to the independent verifier.
	DefaultVerifierMaxDiffBytes = 32 * 1024
	// DefaultVerifierMaxValidationBytes caps sandbox validation logs sent to the verifier.
	DefaultVerifierMaxValidationBytes = 16 * 1024
)

var verifierOutputSchema = []byte(`{
	"type": "object",
	"required": ["approved", "summary", "issues"],
	"additionalProperties": false,
	"properties": {
		"approved": {"type": "boolean"},
		"summary": {"type": "string"},
		"issues": {
			"type": "array",
			"items": {"type": "string"}
		}
	}
}`)

const verifierSystemPrompt = `You are an independent GitOps change verifier reviewing a proposed diff produced by a separate primary agent.
Verify that:
1. The diff directly and minimally solves the task described in the policy instructions and original input.
2. The diff complies strictly with all repository standards and invariants.
3. Sandbox validation succeeded and there are no unintended regressions, unsafe deletions, or policy violations.
Return ONLY strict JSON matching the required schema with:
- approved: true only if the diff is safe, accurate, and ready for a pull request; false otherwise.
- summary: concise review verdict suitable for inclusion in a pull request description or failure log.
- issues: list of concrete blocking issues (empty array when approved is true).`

// VerifyRequest carries all evidence required for an independent second-model
// verification turn after the hard diff policy gate passes.
type VerifyRequest struct {
	RunID              string
	PolicyName         string
	DedupeKey          string
	Model              string
	MaxOutputTokens    int
	ReasoningEffort    string
	RepoStandards      string
	PolicyPrompt       string
	InputJSON          []byte
	PrimaryOutput      []byte
	UnifiedDiff        string
	ValidationPassed   bool
	ValidationLog      string
	MaxDiffBytes       int
	MaxValidationBytes int
	Governor           *governor.Governor
	NextSeq            func() int
}

// VerifyResult contains the strict-schema verdict and token/cost accounting of
// the independent verifier turn.
type VerifyResult struct {
	Approved bool          `json:"approved"`
	Summary  string        `json:"summary"`
	Issues   []string      `json:"issues"`
	Model    string        `json:"model"`
	Usage    llm.Usage     `json:"usage"`
	Duration time.Duration `json:"duration"`
	Repaired bool          `json:"repaired,omitempty"`
}

// Verify runs a toolless strict-schema LLM verification turn using req.Model,
// records Prometheus token/cost metrics under the verifier model, persists a
// store.StepKindVerifier step and emits run.verifying / verifier.completed SSE events.
func (r *Runner) Verify(ctx context.Context, req VerifyRequest) (res *VerifyResult, err error) {
	if r.LLM == nil {
		return nil, errors.New("runner: LLM client is required for verifier")
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return nil, errors.New("runner: verifier model is required")
	}

	ctx, span := observability.Tracer().Start(ctx, "faber.verifier",
		trace.WithAttributes(
			attribute.String("faber.run_id", req.RunID),
			attribute.String("faber.policy", req.PolicyName),
			attribute.String("faber.dedupe_key", req.DedupeKey),
			attribute.String("faber.model", model),
		),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			span.SetStatus(codes.Ok, "verified")
		}
		span.End()
	}()

	start := time.Now()
	out := &VerifyResult{
		Model:  model,
		Issues: []string{},
	}

	recordVerifierError := func(verErr error) {
		out.Duration = time.Since(start)
		if r.Metrics != nil {
			r.Metrics.IncVerifierVerdict(req.PolicyName, observability.VerifierVerdictError)
		}
		seq := 0
		if req.NextSeq != nil {
			seq = req.NextSeq()
		}
		r.recordStep(ctx, RunRequest{RunID: req.RunID, PolicyName: req.PolicyName}, &store.RunStep{
			RunID: req.RunID,
			Seq:   seq,
			Kind:  store.StepKindVerifier,
			Model: out.Model,
			Name:  "independent_verifier",
			PayloadJSON: mustJSON(map[string]any{
				"approved": false,
				"verdict":  observability.VerifierVerdictError,
				"model":    out.Model,
				"summary":  verErr.Error(),
				"reason":   verErr.Error(),
				"issues":   []string{},
				"costUsd":  out.Usage.CostUSD,
			}),
			DurationMs:   out.Duration.Milliseconds(),
			InputTokens:  out.Usage.InputTokens,
			CachedTokens: out.Usage.CachedTokens,
			OutputTokens: out.Usage.OutputTokens,
			CostUSD:      out.Usage.CostUSD,
		})
	}

	rf, err := schema.BuildResponseFormat("verifier_verdict", verifierOutputSchema)
	if err != nil {
		verErr := fmt.Errorf("runner: build verifier response format: %w", err)
		recordVerifierError(verErr)
		return nil, verErr
	}

	r.publishVerifyEvent(ctx, req, "run.verifying", map[string]any{
		"model": model,
	})

	maxDiff := req.MaxDiffBytes
	if maxDiff <= 0 {
		maxDiff = DefaultVerifierMaxDiffBytes
	}
	if len(req.UnifiedDiff) > maxDiff {
		issue := fmt.Sprintf("unified diff size (%d bytes) exceeds verifier inspection budget (%d bytes)", len(req.UnifiedDiff), maxDiff)
		out.Approved = false
		out.Summary = "Rejected because unified diff exceeds verifier inspection budget."
		out.Issues = []string{issue}
		out.Duration = time.Since(start)

		span.SetAttributes(
			attribute.String("faber.effective_model", out.Model),
			attribute.Bool("faber.verifier.approved", false),
			attribute.Int("faber.verifier.issues", len(out.Issues)),
		)
		if r.Metrics != nil {
			r.Metrics.IncVerifierVerdict(req.PolicyName, observability.VerifierVerdictRejected)
		}
		seq := 0
		if req.NextSeq != nil {
			seq = req.NextSeq()
		}
		r.recordStep(ctx, RunRequest{RunID: req.RunID, PolicyName: req.PolicyName}, &store.RunStep{
			RunID: req.RunID,
			Seq:   seq,
			Kind:  store.StepKindVerifier,
			Model: out.Model,
			Name:  "independent_verifier",
			PayloadJSON: mustJSON(map[string]any{
				"approved": out.Approved,
				"verdict":  observability.VerifierVerdictRejected,
				"model":    out.Model,
				"summary":  out.Summary,
				"reason":   out.Summary,
				"issues":   out.Issues,
				"costUsd":  0.0,
			}),
			DurationMs: out.Duration.Milliseconds(),
		})
		r.publishVerifyEvent(ctx, req, "verifier.completed", map[string]any{
			"model":    out.Model,
			"approved": out.Approved,
			"verdict":  observability.VerifierVerdictRejected,
			"summary":  out.Summary,
			"issues":   out.Issues,
			"costUsd":  0.0,
		})
		return out, nil
	}

	messages := []llm.Message{
		{Role: llm.RoleUser, Content: buildVerifierUserMessage(req)},
	}

	callVerifier := func(callCtx context.Context, msgs []llm.Message) (*llm.Response, error) {
		if req.Governor != nil {
			if govErr := req.Governor.CheckBeforeTurn(callCtx); govErr != nil {
				return nil, govErr
			}
		}
		resp, callErr := r.LLM.Generate(callCtx, llm.Request{
			Model:           model,
			RepoStandards:   req.RepoStandards,
			SystemPrompt:    verifierSystemPrompt,
			Messages:        msgs,
			ResponseFormat:  rf,
			MaxOutputTokens: req.MaxOutputTokens,
			ReasoningEffort: req.ReasoningEffort,
		})
		if callErr != nil {
			return nil, callErr
		}
		if req.Governor != nil {
			req.Governor.RecordTurn(resp.Usage)
		}
		effectiveModel := strings.TrimSpace(resp.Model)
		if effectiveModel == "" {
			effectiveModel = model
		}
		out.Model = effectiveModel
		out.Usage.InputTokens += resp.Usage.InputTokens
		out.Usage.CachedTokens += resp.Usage.CachedTokens
		out.Usage.OutputTokens += resp.Usage.OutputTokens
		out.Usage.ReasoningTokens += resp.Usage.ReasoningTokens
		out.Usage.CostUSD += resp.Usage.CostUSD

		if r.Metrics != nil {
			r.Metrics.AddTokens(req.PolicyName, effectiveModel, observability.TokenKindInput, resp.Usage.InputTokens)
			r.Metrics.AddTokens(req.PolicyName, effectiveModel, observability.TokenKindCached, resp.Usage.CachedTokens)
			r.Metrics.AddTokens(req.PolicyName, effectiveModel, observability.TokenKindOutput, resp.Usage.OutputTokens)
			r.Metrics.AddTokens(req.PolicyName, effectiveModel, observability.TokenKindReasoning, resp.Usage.ReasoningTokens)
			r.Metrics.AddCostUSD(req.PolicyName, effectiveModel, resp.Usage.CostUSD)
		}
		return resp, nil
	}

	resp, callErr := callVerifier(ctx, messages)
	if callErr != nil {
		verErr := fmt.Errorf("runner: verifier llm call: %w", callErr)
		recordVerifierError(verErr)
		return out, verErr
	}
	messages = append(messages, llm.Message{
		Role:             llm.RoleAssistant,
		Content:          resp.Content,
		ReasoningContent: resp.ReasoningContent,
	})

	validated, repaired, valErr := schema.ValidateOrRepair(ctx, verifierOutputSchema, []byte(strings.TrimSpace(resp.Content)), func(repairCtx context.Context, repairPrompt string) ([]byte, error) {
		repairMsgs := append(append([]llm.Message(nil), messages...), llm.Message{
			Role:    llm.RoleUser,
			Content: repairPrompt,
		})
		repairResp, repErr := callVerifier(repairCtx, repairMsgs)
		if repErr != nil {
			return nil, repErr
		}
		return []byte(strings.TrimSpace(repairResp.Content)), nil
	})
	if valErr != nil {
		verErr := fmt.Errorf("runner: verifier output invalid: %w", valErr)
		recordVerifierError(verErr)
		return out, verErr
	}
	out.Repaired = repaired

	var verdict struct {
		Approved bool     `json:"approved"`
		Summary  string   `json:"summary"`
		Issues   []string `json:"issues"`
	}
	if err := json.Unmarshal(validated, &verdict); err != nil {
		verErr := fmt.Errorf("runner: decode verifier verdict: %w", err)
		recordVerifierError(verErr)
		return out, verErr
	}

	out.Approved = verdict.Approved
	out.Summary = strings.TrimSpace(verdict.Summary)
	if verdict.Issues != nil {
		out.Issues = verdict.Issues
	}
	out.Duration = time.Since(start)

	verdictLabel := observability.VerifierVerdictRejected
	if out.Approved {
		verdictLabel = observability.VerifierVerdictApproved
	}
	if r.Metrics != nil {
		r.Metrics.IncVerifierVerdict(req.PolicyName, verdictLabel)
	}

	span.SetAttributes(
		attribute.String("faber.effective_model", out.Model),
		attribute.Bool("faber.verifier.approved", out.Approved),
		attribute.Int("faber.verifier.issues", len(out.Issues)),
		attribute.Int64("faber.input_tokens", out.Usage.InputTokens),
		attribute.Int64("faber.output_tokens", out.Usage.OutputTokens),
		attribute.Float64("faber.cost_usd", out.Usage.CostUSD),
	)

	seq := 0
	if req.NextSeq != nil {
		seq = req.NextSeq()
	}
	r.recordStep(ctx, RunRequest{RunID: req.RunID, PolicyName: req.PolicyName}, &store.RunStep{
		RunID: req.RunID,
		Seq:   seq,
		Kind:  store.StepKindVerifier,
		Model: out.Model,
		Name:  "independent_verifier",
		PayloadJSON: mustJSON(map[string]any{
			"approved": out.Approved,
			"verdict":  verdictLabel,
			"model":    out.Model,
			"summary":  out.Summary,
			"reason":   out.Summary,
			"issues":   out.Issues,
			"costUsd":  out.Usage.CostUSD,
		}),
		DurationMs:   out.Duration.Milliseconds(),
		InputTokens:  out.Usage.InputTokens,
		CachedTokens: out.Usage.CachedTokens,
		OutputTokens: out.Usage.OutputTokens,
		CostUSD:      out.Usage.CostUSD,
	})

	r.publishVerifyEvent(ctx, req, "verifier.completed", map[string]any{
		"model":    out.Model,
		"approved": out.Approved,
		"verdict":  verdictLabel,
		"summary":  out.Summary,
		"issues":   out.Issues,
		"costUsd":  out.Usage.CostUSD,
	})

	return out, nil
}

func (r *Runner) publishVerifyEvent(ctx context.Context, req VerifyRequest, eventType string, payload map[string]any) {
	r.publishEvent(ctx, RunRequest{
		RunID:      req.RunID,
		PolicyName: req.PolicyName,
	}, eventType, payload)
}

func buildVerifierUserMessage(req VerifyRequest) string {
	maxDiff := req.MaxDiffBytes
	if maxDiff <= 0 {
		maxDiff = DefaultVerifierMaxDiffBytes
	}
	maxVal := req.MaxValidationBytes
	if maxVal <= 0 {
		maxVal = DefaultVerifierMaxValidationBytes
	}

	var b strings.Builder
	b.WriteString("## Policy Instructions\n")
	if trimmed := strings.TrimSpace(req.PolicyPrompt); trimmed != "" {
		b.WriteString(trimmed)
	} else {
		b.WriteString("(none)")
	}
	b.WriteString("\n\n## Original Input\n")
	if trimmed := strings.TrimSpace(string(req.InputJSON)); trimmed != "" {
		b.WriteString(trimmed)
	} else {
		b.WriteString("{}")
	}
	b.WriteString("\n\n## Primary Agent Output\n")
	if trimmed := strings.TrimSpace(string(req.PrimaryOutput)); trimmed != "" {
		b.WriteString(trimmed)
	} else {
		b.WriteString("{}")
	}
	b.WriteString("\n\n## Proposed Unified Diff\n```diff\n")
	b.WriteString(capVerifierText(req.UnifiedDiff, maxDiff))
	b.WriteString("\n```\n\n## Sandbox Validation Results\n")
	fmt.Fprintf(&b, "Passed: %t\n", req.ValidationPassed)
	if trimmed := strings.TrimSpace(req.ValidationLog); trimmed != "" {
		b.WriteString("```\n")
		b.WriteString(capVerifierText(trimmed, maxVal))
		b.WriteString("\n```\n")
	}
	return b.String()
}

func capVerifierText(text string, maxBytes int) string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	prefix := sliceUTF8Prefix(text, maxBytes)
	omitted := len(text) - len(prefix)
	return fmt.Sprintf("%s\n[truncated %d bytes for verifier budget]", prefix, omitted)
}
