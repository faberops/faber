package trust

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

// DefaultTrustPolicyCeiling is the built-in autonomy ceiling enforced whenever
// no TrustPolicy applies to an Automation or TrustPolicy.spec.defaultCeiling is omitted.
const DefaultTrustPolicyCeiling = faberv1beta1.TrustLevelHITL

// BlockedBy constants identify the single limiting factor in a trust Decision.
const (
	BlockedByNone               = ""
	BlockedByRequested          = "requested"
	BlockedByPlaybookCeiling    = "playbook_ceiling"
	BlockedByUnverifiedPlaybook = "unverified_playbook"
	BlockedByTrustPolicyCeiling = "trust_policy_ceiling"
	BlockedByDefaultTrustPolicy = "default_trust_policy"
	BlockedByProtectedWorkload  = "protected_workload"
	BlockedByEarnedLevel        = "earned_level"
	BlockedByRefusalList        = "refusal_list"
	BlockedByChangeFreeze       = "change_freeze"
	BlockedByKillSwitch         = "kill_switch"
	BlockedByBudgetExceeded     = "budget_exceeded"
)

// Input carries all inputs required by the canonical trust formula:
//
//	effective = min(requested, playbookCeiling, trustPolicyCeiling, earnedLevel)
//	capped to Observe under active changeFreeze, killSwitch, or budget exhaustion.
type Input struct {
	// Now is the evaluation timestamp for recurring change freeze windows.
	// Defaults to time.Now().UTC() when zero.
	Now time.Time

	// Requested is the trust level requested on Automation.spec.trust.
	// Defaults to HITL when empty or invalid.
	Requested faberv1beta1.TrustLevel

	// PlaybookCeiling is the maximum trust level declared on Playbook.spec.actions[x].ceiling.
	// Defaults to HITL when empty or invalid.
	PlaybookCeiling faberv1beta1.TrustLevel

	// PlaybookVerified reports whether the Playbook passed signature or local fixture verification.
	// Unverified playbooks are unconditionally capped at HITL.
	PlaybookVerified bool

	// ActionKind is the Playbook action kind being evaluated.
	ActionKind faberv1beta1.ActionKind

	// K8sOperations lists Kubernetes write operations requested by the action, if any.
	K8sOperations []faberv1beta1.K8sActionOperation

	// TargetKinds lists Kubernetes resource kinds targeted by the action for refusal-list checks.
	TargetKinds []string

	// Workload identifies the target workload name for TrustPolicy actionCeilings
	// and protectedWorkloads matching.
	Workload string

	// WorkloadNamespace identifies the target workload namespace for protectedWorkloads matching.
	WorkloadNamespace string

	// TrustPolicy is the optional security-owned TrustPolicy governing this Automation.
	// When nil, the built-in default ceiling is HITL.
	TrustPolicy *faberv1beta1.TrustPolicy

	// EarnedLevel is the action's current earned trust level from Automation.status.trust[].
	// Defaults to HITL when empty or invalid so Observe and HITL work on day 1 while
	// AITL and Auto must be earned via verified outcomes.
	EarnedLevel faberv1beta1.TrustLevel

	// GlobalKillSwitch immediately caps effective trust to Observe when true.
	GlobalKillSwitch bool

	// ActionsInLastHour is the rolling 1-hour mutating action count for budget evaluation.
	ActionsInLastHour int32

	// ActionsInLastDay is the rolling 24-hour mutating action count for budget evaluation.
	ActionsInLastDay int32

	// CostUSDLastDay is the rolling 24-hour USD spend for budget evaluation.
	CostUSDLastDay float64
}

// Decision is the deterministic structured output of Evaluate.
type Decision struct {
	Effective        faberv1beta1.TrustLevel
	Requested        faberv1beta1.TrustLevel
	Reason           string
	BlockedBy        string
	FreezeActive     bool
	FreezeWindow     string
	KillSwitchActive bool
	BudgetExceeded   bool
}

// Evaluate computes the single canonical trust formula:
//
//	effective = min(requested, playbookCeiling, trustPolicyCeiling, earnedLevel)
//
// and applies controller refusal-list caps plus runtime overrides (killSwitch,
// changeFreeze, and action/cost budgets) that cap execution to Observe.
func Evaluate(in Input) Decision {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	requested := normalizeLevelOrHITL(in.Requested)

	pbCeiling := normalizeLevelOrHITL(in.PlaybookCeiling)
	pbBlockedBy := BlockedByPlaybookCeiling
	pbReason := "playbook action ceiling"
	if !in.PlaybookVerified && pbCeiling.Rank() > faberv1beta1.TrustLevelHITL.Rank() {
		pbCeiling = faberv1beta1.TrustLevelHITL
		pbBlockedBy = BlockedByUnverifiedPlaybook
		pbReason = "unverified playbook capped at HITL"
	}

	tpCeiling, tpBlockedBy, tpReason := resolveTrustPolicyCeiling(in)

	earned := normalizeLevelOrHITL(in.EarnedLevel)

	effective := requested
	blockedBy := BlockedByNone
	reason := fmt.Sprintf("%s: granted as requested", effective)

	applyCap := func(capLevel faberv1beta1.TrustLevel, factor, detail string) {
		if capLevel.Rank() < effective.Rank() {
			effective = capLevel
			blockedBy = factor
			reason = fmt.Sprintf("%s: capped by %s", effective, detail)
		}
	}

	applyCap(pbCeiling, pbBlockedBy, pbReason)
	applyCap(tpCeiling, tpBlockedBy, tpReason)
	applyCap(earned, BlockedByEarnedLevel, fmt.Sprintf("earned trust level (%s)", earned))

	if refusalCap, refusalDetail, limited := evaluateRefusalList(in.ActionKind, in.TargetKinds, in.K8sOperations); limited {
		applyCap(refusalCap, BlockedByRefusalList, refusalDetail)
	}

	// Evaluate all runtime overrides so every status flag is reported accurately.
	killSwitchActive := in.GlobalKillSwitch || (in.TrustPolicy != nil && in.TrustPolicy.Spec.KillSwitch)

	freezeActive := false
	freezeWindow := ""
	freezeReason := ""
	if in.TrustPolicy != nil && len(in.TrustPolicy.Spec.ChangeFreeze) > 0 {
		freezeActive, freezeWindow, freezeReason = evaluateChangeFreeze(now, in.TrustPolicy.Spec.ChangeFreeze)
	}

	budgetExceeded := false
	budgetReason := ""
	if in.TrustPolicy != nil && in.TrustPolicy.Spec.Budgets != nil {
		budgetExceeded, budgetReason = evaluateBudget(in.TrustPolicy.Spec.Budgets, in.ActionsInLastHour, in.ActionsInLastDay, in.CostUSDLastDay)
	}

	// Runtime overrides cap effective trust strictly to Observe.
	// Precedence for primary BlockedBy/Reason: killSwitch > changeFreeze > budgetExceeded.
	switch {
	case killSwitchActive:
		effective = faberv1beta1.TrustLevelObserve
		blockedBy = BlockedByKillSwitch
		if in.GlobalKillSwitch {
			reason = "Observe: global kill switch active"
		} else {
			reason = fmt.Sprintf("Observe: TrustPolicy %q kill switch active", in.TrustPolicy.Name)
		}
	case freezeActive:
		effective = faberv1beta1.TrustLevelObserve
		blockedBy = BlockedByChangeFreeze
		reason = fmt.Sprintf("Observe: %s", freezeReason)
	case budgetExceeded:
		effective = faberv1beta1.TrustLevelObserve
		blockedBy = BlockedByBudgetExceeded
		reason = fmt.Sprintf("Observe: %s", budgetReason)
	}

	return Decision{
		Effective:        effective,
		Requested:        requested,
		Reason:           reason,
		BlockedBy:        blockedBy,
		FreezeActive:     freezeActive,
		FreezeWindow:     freezeWindow,
		KillSwitchActive: killSwitchActive,
		BudgetExceeded:   budgetExceeded,
	}
}

func normalizeLevelOrHITL(lvl faberv1beta1.TrustLevel) faberv1beta1.TrustLevel {
	if lvl.IsValid() {
		return lvl
	}
	return faberv1beta1.TrustLevelHITL
}

func resolveTrustPolicyCeiling(in Input) (faberv1beta1.TrustLevel, string, string) {
	if in.TrustPolicy == nil {
		return DefaultTrustPolicyCeiling, BlockedByDefaultTrustPolicy, "default TrustPolicy ceiling (HITL)"
	}

	ceiling := normalizeLevelOrHITL(in.TrustPolicy.Spec.DefaultCeiling)
	blockedBy := BlockedByTrustPolicyCeiling
	detail := fmt.Sprintf("TrustPolicy %q default ceiling", in.TrustPolicy.Name)

	// Narrow ceiling with any matching actionCeilings rule (most restrictive wins).
	for _, rule := range in.TrustPolicy.Spec.ActionCeilings {
		if in.ActionKind != "" && rule.ActionKind != in.ActionKind {
			continue
		}
		if len(rule.Workloads) > 0 && !matchesStringList(in.Workload, rule.Workloads) {
			continue
		}
		if rule.Ceiling.IsValid() && rule.Ceiling.Rank() < ceiling.Rank() {
			ceiling = rule.Ceiling
			blockedBy = BlockedByTrustPolicyCeiling
			detail = fmt.Sprintf("TrustPolicy %q action ceiling for %s", in.TrustPolicy.Name, rule.ActionKind)
		}
	}

	// Protected workloads cap autonomy to rule ceiling (defaults to HITL).
	for _, pw := range in.TrustPolicy.Spec.ProtectedWorkloads {
		if !matchesProtectedWorkload(pw, in.Workload, in.WorkloadNamespace) {
			continue
		}
		pwCap := normalizeLevelOrHITL(pw.Ceiling)
		if pwCap.Rank() > faberv1beta1.TrustLevelHITL.Rank() {
			pwCap = faberv1beta1.TrustLevelHITL
		}
		if pwCap.Rank() < ceiling.Rank() {
			ceiling = pwCap
			blockedBy = BlockedByProtectedWorkload
			detail = fmt.Sprintf("protected workload rule %q", pw.Name)
		}
	}

	return ceiling, blockedBy, detail
}

func matchesProtectedWorkload(rule faberv1beta1.ProtectedWorkloadSelector, workload, namespace string) bool {
	if strings.TrimSpace(workload) == "" && strings.TrimSpace(namespace) == "" {
		return false
	}
	if len(rule.Namespaces) > 0 && !matchesStringList(namespace, rule.Namespaces) {
		return false
	}
	if len(rule.WorkloadNames) > 0 {
		return matchesStringList(workload, rule.WorkloadNames)
	}
	return len(rule.Namespaces) > 0
}

func matchesStringList(needle string, list []string) bool {
	n := strings.TrimSpace(needle)
	if n == "" {
		return false
	}
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), n) {
			return true
		}
	}
	return false
}

// evaluateRefusalList enforces the controller-level refusal list that no Playbook
// or TrustPolicy can raise: sensitive kinds stay capped at HITL (or Observe for NodePool),
// and destructive k8s_action operations (delete-pod, cordon) can never run under Auto.
func evaluateRefusalList(
	kind faberv1beta1.ActionKind,
	targetKinds []string,
	k8sOps []faberv1beta1.K8sActionOperation,
) (faberv1beta1.TrustLevel, string, bool) {
	capLevel := faberv1beta1.TrustLevelAuto
	detail := ""
	limited := false

	for _, raw := range targetKinds {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "nodepool", "nodepools":
			if faberv1beta1.TrustLevelObserve.Rank() < capLevel.Rank() {
				capLevel = faberv1beta1.TrustLevelObserve
				detail = "controller refusal list (NodePool capped at Observe)"
				limited = true
			}
		case "secret", "secrets",
			"role", "roles",
			"clusterrole", "clusterroles",
			"rolebinding", "rolebindings",
			"clusterrolebinding", "clusterrolebindings",
			"persistentvolumeclaim", "persistentvolumeclaims",
			"networkpolicy", "networkpolicies",
			"validatingwebhookconfiguration", "mutatingwebhookconfiguration",
			"customresourcedefinition", "customresourcedefinitions":
			if faberv1beta1.TrustLevelHITL.Rank() < capLevel.Rank() {
				capLevel = faberv1beta1.TrustLevelHITL
				detail = fmt.Sprintf("controller refusal list (%s capped at HITL)", strings.TrimSpace(raw))
				limited = true
			}
		}
	}

	if kind == faberv1beta1.ActionKindK8sAction {
		for _, op := range k8sOps {
			if op == faberv1beta1.K8sActionOperationDeletePod || op == faberv1beta1.K8sActionOperationCordon {
				if faberv1beta1.TrustLevelAITL.Rank() < capLevel.Rank() {
					capLevel = faberv1beta1.TrustLevelAITL
					detail = fmt.Sprintf("controller refusal list (destructive k8s operation %q forbidden under Auto)", op)
					limited = true
				}
			}
		}
	}

	return capLevel, detail, limited
}

func evaluateChangeFreeze(now time.Time, windows []faberv1beta1.ChangeFreezeWindow) (bool, string, string) {
	for _, win := range windows {
		tzName := strings.TrimSpace(win.Timezone)
		if tzName == "" {
			tzName = "UTC"
		}
		loc, err := time.LoadLocation(tzName)
		if err != nil {
			// Fail closed on invalid timezone.
			return true, win.Name, fmt.Sprintf("change freeze window %q has invalid timezone %q, failing closed", win.Name, tzName)
		}
		local := now.In(loc)
		if windowMatchesTime(local, win) {
			return true, win.Name, fmt.Sprintf("change freeze window %q active (%s)", win.Name, tzName)
		}
	}
	return false, "", ""
}

func windowMatchesTime(local time.Time, win faberv1beta1.ChangeFreezeWindow) bool {
	start := int(win.StartHour)
	end := int(win.EndHour)
	hour := local.Hour()

	if start == end {
		return weekdayAllowed(local.Weekday(), win.DaysOfWeek)
	}
	if start < end {
		return hour >= start && hour < end && weekdayAllowed(local.Weekday(), win.DaysOfWeek)
	}
	// Overnight wraparound window: [start, 24) on matching weekday OR [0, end) when yesterday matched.
	if hour >= start {
		return weekdayAllowed(local.Weekday(), win.DaysOfWeek)
	}
	if hour < end {
		yesterday := local.AddDate(0, 0, -1).Weekday()
		return weekdayAllowed(yesterday, win.DaysOfWeek)
	}
	return false
}

func weekdayAllowed(day time.Weekday, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, raw := range allowed {
		if wd, ok := parseWeekday(raw); ok && wd == day {
			return true
		}
	}
	return false
}

func parseWeekday(raw string) (time.Weekday, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sun", "sunday":
		return time.Sunday, true
	case "mon", "monday":
		return time.Monday, true
	case "tue", "tues", "tuesday":
		return time.Tuesday, true
	case "wed", "wednesday":
		return time.Wednesday, true
	case "thu", "thur", "thurs", "thursday":
		return time.Thursday, true
	case "fri", "friday":
		return time.Friday, true
	case "sat", "saturday":
		return time.Saturday, true
	default:
		return time.Sunday, false
	}
}

func evaluateBudget(b *faberv1beta1.ActionBudgetConfig, actionsHour, actionsDay int32, costDay float64) (bool, string) {
	if b == nil {
		return false, ""
	}
	if b.MaxActionsPerHour > 0 && actionsHour >= b.MaxActionsPerHour {
		return true, fmt.Sprintf("hourly action budget exhausted (%d/%d)", actionsHour, b.MaxActionsPerHour)
	}
	if b.MaxActionsPerDay > 0 && actionsDay >= b.MaxActionsPerDay {
		return true, fmt.Sprintf("daily action budget exhausted (%d/%d)", actionsDay, b.MaxActionsPerDay)
	}
	if raw := strings.TrimSpace(b.MaxCostUSDPerDay); raw != "" {
		limit, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			// Fail closed on unparseable cost limit.
			return true, fmt.Sprintf("invalid daily cost budget %q, failing closed", raw)
		}
		if costDay >= limit {
			return true, fmt.Sprintf("daily USD cost budget exhausted (%.2f/%.2f)", costDay, limit)
		}
	}
	return false, ""
}
