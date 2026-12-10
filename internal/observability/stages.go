package observability

import (
	"errors"

	"github.com/faberops/faber/internal/engine/governor"
)

// GraphStage names the eight canonical deterministic stages of the Faber
// Maintenance Graph. Controller telemetry, traces, docs, and the Proba
// Execution Story share these exact identifiers.
type GraphStage string

const (
	// StageSense ingests triggers (Kubernetes watch, webhook, cron, dependency scan),
	// applies deduplication, and manages pull request settle windows.
	StageSense GraphStage = "sense"
	// StageFilter evaluates deterministic CEL PreChecks, soak windows, storm guards,
	// and circuit breakers before invoking any model.
	StageFilter GraphStage = "filter"
	// StageGather collects deterministic pre-run evidence (repository bundle,
	// pull request unified diff, release notes, upstream code diff) before Turn 1.
	StageGather GraphStage = "gather"
	// StageWork executes the bounded inner worker loop (LLM reasoning, Starlark
	// Code Mode, and isolated sandbox produce-check-correct iterations).
	StageWork GraphStage = "work"
	// StageGate enforces fail-closed diff, field, secret, GPU, and independent
	// verifier checks.
	StageGate GraphStage = "gate"
	// StageDecide enforces durable trust checkpoints (Observe, HITL, AITL, Auto).
	StageDecide GraphStage = "decide"
	// StageAct executes approved side effects (open/merge PR, review, push fix, notify).
	StageAct GraphStage = "act"
	// StageVerify runs post-merge verification, earned trust promotion, or revert
	// and trust demotion.
	StageVerify GraphStage = "verify"
)

// CanonicalGraphStages lists the eight Maintenance Graph stages in execution order.
var CanonicalGraphStages = []GraphStage{
	StageSense,
	StageFilter,
	StageGather,
	StageWork,
	StageGate,
	StageDecide,
	StageAct,
	StageVerify,
}

// LoopExit classifies how the bounded inner worker loop terminated.
type LoopExit string

const (
	// LoopExitGreen means the inner loop passed its checks and submitted output.
	LoopExitGreen LoopExit = "green"
	// LoopExitBudget means the inner loop hit a step, token, cost, or wall-clock cap.
	LoopExitBudget LoopExit = "budget"
	// LoopExitStall means the inner loop aborted on repeated identical tool calls or errors.
	LoopExitStall LoopExit = "stall"
	// LoopExitError means the inner loop terminated on a non-governor runtime error.
	LoopExitError LoopExit = "error"
)

// ClassifyLoopExit maps a runner error to its canonical inner-loop exit class.
func ClassifyLoopExit(err error) LoopExit {
	if err == nil {
		return LoopExitGreen
	}
	if errors.Is(err, governor.ErrStalled) || errors.Is(err, governor.ErrLoopDetected) {
		return LoopExitStall
	}
	if governor.IsGovernorError(err) {
		return LoopExitBudget
	}
	return LoopExitError
}
