package action

import (
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/trust"
)

// TrustOutcome enumerates the execution path decided by EvaluateTrustDecision.
type TrustOutcome string

const (
	// TrustOutcomeExecute authorizes executing the action immediately.
	TrustOutcomeExecute TrustOutcome = "execute"
	// TrustOutcomeObserve skips all mutations and captures a planned Observe summary.
	TrustOutcomeObserve TrustOutcome = "observe"
	// TrustOutcomeWaitApproval pauses execution in WaitingApproval for human sign-off.
	TrustOutcomeWaitApproval TrustOutcome = "wait_approval"
	// TrustOutcomeBlocked denies execution due to policy, verifier, or blast-radius failure.
	TrustOutcomeBlocked TrustOutcome = "blocked"
)

// ObservePlan captures the planned non-mutating action summary under Observe mode.
type ObservePlan struct {
	ActionKind faberv1beta1.ActionKind
	Targets    []string
	Summary    string
}

// TrustInput provides all v1beta1 inputs required to evaluate the canonical
// trust formula and execution outcome for one action.
type TrustInput struct {
	Now               time.Time
	Requested         faberv1beta1.TrustLevel
	PlaybookCeiling   faberv1beta1.TrustLevel
	PlaybookVerified  bool
	TrustPolicy       *faberv1beta1.TrustPolicy
	EarnedLevel       faberv1beta1.TrustLevel
	GlobalKillSwitch  bool
	ActionsInLastHour int32
	ActionsInLastDay  int32
	CostUSDLastDay    float64
	DryRun            bool

	ActionKind        faberv1beta1.ActionKind
	K8sOperations     []faberv1beta1.K8sActionOperation
	TargetKinds       []string
	Workload          string
	WorkloadNamespace string
	Targets           []string
	ProposedSummary   string

	// Human approval state when resuming from WaitingApproval.
	HumanApproved bool
	HumanRejected bool

	// Independent verifier and deterministic blast-radius gate inputs.
	VerifierRan       bool
	VerifierApproved  bool
	VerifierReason    string
	BlastRadiusPassed bool
	BlastRadiusReason string
}

// TrustDecision is the deterministic outcome of EvaluateTrustDecision.
type TrustDecision struct {
	Outcome        TrustOutcome
	Formula        trust.Decision
	Allowed        bool
	Reason         string
	ObservePlan    *ObservePlan
	Status         faberv1beta1.TrustDecisionStatus
}

// IsDestructiveK8sOperation reports whether op is classified as a destructive
// Kubernetes write operation that is unconditionally forbidden under Auto.
func IsDestructiveK8sOperation(op faberv1beta1.K8sActionOperation) bool {
	switch op {
	case faberv1beta1.K8sActionOperationDeletePod, faberv1beta1.K8sActionOperationCordon:
		return true
	default:
		return false
	}
}

// EvaluateTrustDecision delegates ceiling, refusal-list, freeze, kill-switch,
// and budget evaluation to internal/operator/trust.Evaluate and translates the
// resulting Effective TrustLevel into an execution outcome.
func EvaluateTrustDecision(in TrustInput) TrustDecision {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	decidedAt := metav1.NewTime(now.UTC())

	requested := in.Requested
	if in.DryRun {
		requested = faberv1beta1.TrustLevelObserve
	}

	formula := trust.Evaluate(trust.Input{
		Now:               now,
		Requested:         requested,
		PlaybookCeiling:   in.PlaybookCeiling,
		PlaybookVerified:  in.PlaybookVerified,
		ActionKind:        in.ActionKind,
		K8sOperations:     in.K8sOperations,
		TargetKinds:       in.TargetKinds,
		Workload:          in.Workload,
		WorkloadNamespace: in.WorkloadNamespace,
		TrustPolicy:       in.TrustPolicy,
		EarnedLevel:       in.EarnedLevel,
		GlobalKillSwitch:  in.GlobalKillSwitch,
		ActionsInLastHour: in.ActionsInLastHour,
		ActionsInLastDay:  in.ActionsInLastDay,
		CostUSDLastDay:    in.CostUSDLastDay,
	})

	switch formula.Effective {
	case faberv1beta1.TrustLevelObserve:
		plan := buildObservePlan(in.ActionKind, in.Targets, in.ProposedSummary)
		reason := formula.Reason
		if in.DryRun {
			reason = "Observe: run dryRun active"
		}
		return buildTrustDecision(TrustOutcomeObserve, formula, false, reason, plan, decidedAt)

	case faberv1beta1.TrustLevelHITL:
		if in.HumanRejected {
			return buildTrustDecision(TrustOutcomeBlocked, formula, false, "human reviewer rejected proposed action", nil, decidedAt)
		}
		if in.HumanApproved {
			return buildTrustDecision(TrustOutcomeExecute, formula, true, "human approval verified under HITL", nil, decidedAt)
		}
		return buildTrustDecision(TrustOutcomeWaitApproval, formula, false, "awaiting human approval under HITL ("+formula.Reason+")", nil, decidedAt)

	case faberv1beta1.TrustLevelAITL:
		if !in.VerifierRan {
			return buildTrustDecision(TrustOutcomeBlocked, formula, false, "AITL requires an independent second-model verifier approval", nil, decidedAt)
		}
		if !in.VerifierApproved {
			msg := "independent verifier rejected proposed action"
			if detail := strings.TrimSpace(in.VerifierReason); detail != "" {
				msg = msg + ": " + detail
			}
			return buildTrustDecision(TrustOutcomeBlocked, formula, false, msg, nil, decidedAt)
		}
		if !in.BlastRadiusPassed {
			msg := "blast-radius gate failed"
			if detail := strings.TrimSpace(in.BlastRadiusReason); detail != "" {
				msg = msg + ": " + detail
			}
			return buildTrustDecision(TrustOutcomeBlocked, formula, false, msg, nil, decidedAt)
		}
		return buildTrustDecision(TrustOutcomeExecute, formula, true, "independent verifier and blast-radius gates passed under AITL", nil, decidedAt)

	case faberv1beta1.TrustLevelAuto:
		if !in.BlastRadiusPassed {
			msg := "deterministic blast-radius gate failed under Auto"
			if detail := strings.TrimSpace(in.BlastRadiusReason); detail != "" {
				msg = msg + ": " + detail
			}
			return buildTrustDecision(TrustOutcomeBlocked, formula, false, msg, nil, decidedAt)
		}
		return buildTrustDecision(TrustOutcomeExecute, formula, true, "deterministic policy gates passed under Auto", nil, decidedAt)

	default:
		reason := fmt.Sprintf("unsupported effective trust level %q", formula.Effective)
		return buildTrustDecision(TrustOutcomeBlocked, formula, false, reason, nil, decidedAt)
	}
}

// EarnedTrustForAction returns the earned TrustLevel recorded on Automation.status.trust[]
// for actionName, defaulting to HITL when absent.
func EarnedTrustForAction(auto *faberv1beta1.Automation, actionName string) faberv1beta1.TrustLevel {
	if auto == nil {
		return faberv1beta1.TrustLevelHITL
	}
	target := strings.TrimSpace(actionName)
	for _, entry := range auto.Status.Trust {
		if strings.TrimSpace(entry.Action) == target && entry.Earned.IsValid() {
			return entry.Earned
		}
	}
	return faberv1beta1.TrustLevelHITL
}

// ApplyPromotionToAutomation evaluates verified outcomes via trust.EvaluatePromotion
// and updates the matching Automation.status.trust[] entry. It returns the PromotionResult
// and whether Automation.status.trust[] changed.
func ApplyPromotionToAutomation(
	auto *faberv1beta1.Automation,
	actionName string,
	ceiling faberv1beta1.TrustLevel,
	criteria *faberv1beta1.PromotionCriteria,
	outcomes []trust.VerificationOutcome,
	effective faberv1beta1.TrustLevel,
	now time.Time,
) (trust.PromotionResult, bool) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	current := EarnedTrustForAction(auto, actionName)
	res := trust.EvaluatePromotion(trust.PromotionInput{
		Now:           now,
		CurrentEarned: current,
		Ceiling:       ceiling,
		Criteria:      criteria,
		Outcomes:      outcomes,
	})
	if auto == nil || strings.TrimSpace(actionName) == "" {
		return res, false
	}

	ts := metav1.NewTime(now.UTC())
	name := strings.TrimSpace(actionName)
	idx := findActionTrustIndex(auto.Status.Trust, name)
	entry := faberv1beta1.ActionTrustStatus{
		Action:            name,
		Earned:            res.PromotedLevel,
		Effective:         effective,
		VerifiedCount:     res.VerifiedCount,
		RevertedCount:     res.RevertedCount + res.FailedCount,
		Precision:         res.PrecisionString,
		PromotionEligible: res.Eligible,
		Reason:            truncateTrustReason(res.Reason),
	}
	if idx >= 0 {
		entry.LastTransitionAt = auto.Status.Trust[idx].LastTransitionAt
	}
	if res.PromotedLevel != current {
		entry.LastTransitionAt = &ts
	}
	changed := upsertActionTrustStatus(auto, idx, entry)
	return res, changed
}

// ApplyDemotionToAutomation evaluates an objective failure trigger (post-check failure
// or PR revert) via trust.EvaluateDemotion and immediately updates Automation.status.trust[].
// It returns the DemotionResult and whether Automation.status.trust[] changed.
func ApplyDemotionToAutomation(
	auto *faberv1beta1.Automation,
	actionName string,
	trigger trust.DemotionTrigger,
	policy *faberv1beta1.DemotionPolicy,
	detail string,
	now time.Time,
) (trust.DemotionResult, bool) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	current := EarnedTrustForAction(auto, actionName)
	res := trust.EvaluateDemotion(trust.DemotionInput{
		CurrentEarned: current,
		Trigger:       trigger,
		Policy:        policy,
		Now:           now,
		Detail:        detail,
	})
	if auto == nil || strings.TrimSpace(actionName) == "" {
		return res, false
	}

	name := strings.TrimSpace(actionName)
	idx := findActionTrustIndex(auto.Status.Trust, name)
	var existing faberv1beta1.ActionTrustStatus
	if idx >= 0 {
		existing = auto.Status.Trust[idx]
	} else {
		existing = faberv1beta1.ActionTrustStatus{
			Action: name,
			Earned: current,
		}
	}

	existing.RevertedCount++
	existing.PromotionEligible = false
	existing.Reason = truncateTrustReason(res.Reason)
	if res.Demoted {
		ts := metav1.NewTime(res.TransitionAt.UTC())
		existing.Earned = res.NewLevel
		if existing.Effective.IsValid() && existing.Effective.Rank() > res.NewLevel.Rank() {
			existing.Effective = res.NewLevel
		}
		existing.LastTransitionAt = &ts
	}
	changed := upsertActionTrustStatus(auto, idx, existing)
	return res, changed
}

func findActionTrustIndex(entries []faberv1beta1.ActionTrustStatus, actionName string) int {
	for i := range entries {
		if strings.TrimSpace(entries[i].Action) == actionName {
			return i
		}
	}
	return -1
}

func upsertActionTrustStatus(auto *faberv1beta1.Automation, idx int, entry faberv1beta1.ActionTrustStatus) bool {
	if idx < 0 {
		auto.Status.Trust = append(auto.Status.Trust, entry)
		return true
	}
	prev := auto.Status.Trust[idx]
	same := prev.Earned == entry.Earned &&
		prev.Effective == entry.Effective &&
		prev.VerifiedCount == entry.VerifiedCount &&
		prev.RevertedCount == entry.RevertedCount &&
		prev.Precision == entry.Precision &&
		prev.PromotionEligible == entry.PromotionEligible &&
		prev.Reason == entry.Reason
	auto.Status.Trust[idx] = entry
	return !same
}

func buildObservePlan(kind faberv1beta1.ActionKind, targets []string, summary string) *ObservePlan {
	cleanTargets := make([]string, 0, len(targets))
	for _, t := range targets {
		if trimmed := strings.TrimSpace(t); trimmed != "" {
			if len(trimmed) > 256 {
				trimmed = trimmed[:256]
			}
			cleanTargets = append(cleanTargets, trimmed)
			if len(cleanTargets) >= 32 {
				break
			}
		}
	}
	trimmedSummary := strings.TrimSpace(summary)
	if len(trimmedSummary) > 2048 {
		trimmedSummary = trimmedSummary[:2048]
	}
	return &ObservePlan{
		ActionKind: kind,
		Targets:    cleanTargets,
		Summary:    trimmedSummary,
	}
}

func buildTrustDecision(
	outcome TrustOutcome,
	formula trust.Decision,
	allowed bool,
	reason string,
	observePlan *ObservePlan,
	decidedAt metav1.Time,
) TrustDecision {
	verdictReason := truncateTrustReason(reason)
	return TrustDecision{
		Outcome:     outcome,
		Formula:     formula,
		Allowed:     allowed,
		Reason:      reason,
		ObservePlan: observePlan,
		Status: faberv1beta1.TrustDecisionStatus{
			Effective:        formula.Effective,
			Requested:        formula.Requested,
			Reason:           verdictReason,
			BlockedBy:        formula.BlockedBy,
			FreezeActive:     formula.FreezeActive,
			KillSwitchActive: formula.KillSwitchActive,
			BudgetExceeded:   formula.BudgetExceeded,
			DecidedAt:        &decidedAt,
		},
	}
}

func truncateTrustReason(msg string) string {
	trimmed := strings.TrimSpace(msg)
	if len(trimmed) > 512 {
		return trimmed[:512]
	}
	return trimmed
}
