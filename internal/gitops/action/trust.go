package action

import (
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
)

const (
	// DefaultGraduationStreakTarget is the default number of consecutive approved
	// and regression-free executions before recommending graduation to AITL.
	DefaultGraduationStreakTarget int32 = 5
)

// TrustOutcome enumerates the execution path decided by EvaluateTrustDecision.
type TrustOutcome string

const (
	// TrustOutcomeExecute authorizes executing the action immediately.
	TrustOutcomeExecute TrustOutcome = "execute"
	// TrustOutcomeShadow skips all mutations and captures a ShadowPlanStatus.
	TrustOutcomeShadow TrustOutcome = "shadow"
	// TrustOutcomeWaitApproval pauses execution in WaitingApproval for human sign-off.
	TrustOutcomeWaitApproval TrustOutcome = "wait_approval"
	// TrustOutcomeBlocked denies execution due to policy, freeze, verifier, or blast-radius failure.
	TrustOutcomeBlocked TrustOutcome = "blocked"
)

// ChangeFreezeResult captures the evaluation of ChangeFreezeConfig at a point in time.
type ChangeFreezeResult struct {
	Active        bool
	WindowName    string
	Mode          faberv1alpha1.ChangeFreezeMode
	EffectiveMode faberv1alpha1.TrustMode
	Blocked       bool
	Reason        string
}

// TrustInput provides all policy, profile, route, freeze, approval, verifier and
// blast-radius inputs required to compute a progressive autonomy TrustDecision.
type TrustInput struct {
	Now             time.Time
	PolicyTrust     faberv1alpha1.TrustMode
	RouteTrust      faberv1alpha1.TrustMode
	ProfileTrust    faberv1alpha1.TrustMode
	ShadowMode      bool
	RequireApproval bool
	ProfileDemoted  bool
	ChangeFreeze    *faberv1alpha1.ChangeFreezeConfig
	Action          faberv1alpha1.RouteActionType
	K8sOperation    faberv1alpha1.K8sActionOperation
	Targets         []string
	ProposedSummary string

	// Human approval state when resuming from WaitingApproval.
	HumanApproved bool
	HumanRejected bool

	// Independent verifier and deterministic blast-radius gate inputs.
	VerifierRan       bool
	VerifierApproved  bool
	VerifierReason    string
	BlastRadiusPassed bool
	BlastRadiusReason string

	// Trust streak metadata for AITL graduation tracking.
	CurrentTrustStreak     int32
	GraduationStreakTarget int32
}

// TrustDecision is the deterministic outcome of EvaluateTrustDecision.
type TrustDecision struct {
	Outcome               TrustOutcome
	RequestedMode         faberv1alpha1.TrustMode
	EffectiveMode         faberv1alpha1.TrustMode
	Allowed               bool
	Reason                string
	FreezeWindow          string
	ShadowPlan            *faberv1alpha1.ShadowPlanStatus
	StreakEligible        bool
	GraduationRecommended bool
	Verdict               faberv1alpha1.TrustVerdictStatus
}

// ResolveEffectiveTrustMode resolves the base TrustMode before change freezes.
// Precedence: shadowMode (forces Observe) > routeTrust > policyTrust > profileTrust.
// Unspecified modes default to HITL (including all read-write K8sActions).
func ResolveEffectiveTrustMode(
	policyTrust, routeTrust, profileTrust faberv1alpha1.TrustMode,
	isK8sAction, shadowMode bool,
) faberv1alpha1.TrustMode {
	if shadowMode {
		return faberv1alpha1.TrustModeObserve
	}
	if routeTrust.IsValid() {
		return routeTrust
	}
	if policyTrust.IsValid() {
		return policyTrust
	}
	if profileTrust.IsValid() {
		return profileTrust
	}
	if isK8sAction {
		return faberv1alpha1.TrustModeHITL
	}
	return faberv1alpha1.TrustModeHITL
}

// IsDestructiveK8sOperation reports whether op is classified as a destructive
// Kubernetes write operation that is unconditionally forbidden under TrustModeAuto.
func IsDestructiveK8sOperation(op faberv1alpha1.K8sActionOperation) bool {
	switch op {
	case faberv1alpha1.K8sActionOperationDeletePod, faberv1alpha1.K8sActionOperationCordon:
		return true
	default:
		return false
	}
}

// EvaluateChangeFreeze evaluates configured recurring change freeze windows at now
// using each window's IANA timezone, weekday set and 24-hour start/end bounds
// (including overnight wraparound windows where startHour > endHour).
func EvaluateChangeFreeze(
	now time.Time,
	freeze *faberv1alpha1.ChangeFreezeConfig,
	requested faberv1alpha1.TrustMode,
) ChangeFreezeResult {
	if !requested.IsValid() {
		requested = faberv1alpha1.TrustModeHITL
	}
	res := ChangeFreezeResult{
		EffectiveMode: requested,
	}
	if freeze == nil || len(freeze.Windows) == 0 {
		return res
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	for _, win := range freeze.Windows {
		mode := win.Mode
		if mode == "" {
			mode = faberv1alpha1.ChangeFreezeModeDowngradeToHITL
		}

		tzName := strings.TrimSpace(win.Timezone)
		if tzName == "" {
			tzName = "UTC"
		}
		loc, err := time.LoadLocation(tzName)
		if err != nil {
			// Fail closed when a change freeze timezone cannot be loaded.
			return applyFreezeMode(win.Name, mode, requested, fmt.Sprintf("change freeze window %q has invalid timezone %q, failing closed", win.Name, tzName))
		}

		local := now.In(loc)
		if !windowMatchesTime(local, win) {
			continue
		}

		reason := fmt.Sprintf("change freeze window %q active (%s, mode %s)", win.Name, tzName, mode)
		return applyFreezeMode(win.Name, mode, requested, reason)
	}

	return res
}

func applyFreezeMode(
	windowName string,
	mode faberv1alpha1.ChangeFreezeMode,
	requested faberv1alpha1.TrustMode,
	reason string,
) ChangeFreezeResult {
	out := ChangeFreezeResult{
		Active:        true,
		WindowName:    windowName,
		Mode:          mode,
		EffectiveMode: requested,
		Reason:        reason,
	}

	switch mode {
	case faberv1alpha1.ChangeFreezeModeBlock:
		out.Blocked = true
	case faberv1alpha1.ChangeFreezeModeObserveOnly:
		out.EffectiveMode = faberv1alpha1.TrustModeObserve
	case faberv1alpha1.ChangeFreezeModeDowngradeToHITL:
		if requested == faberv1alpha1.TrustModeAuto || requested == faberv1alpha1.TrustModeAITL {
			out.EffectiveMode = faberv1alpha1.TrustModeHITL
		}
	default:
		// Unknown mode fails closed to HITL for autonomous modes.
		if requested == faberv1alpha1.TrustModeAuto || requested == faberv1alpha1.TrustModeAITL {
			out.EffectiveMode = faberv1alpha1.TrustModeHITL
		}
	}
	return out
}

func windowMatchesTime(local time.Time, win faberv1alpha1.ChangeFreezeWindow) bool {
	start := int(win.StartHour)
	end := int(win.EndHour)
	hour := local.Hour()

	// Full-day window when startHour == endHour.
	if start == end {
		return weekdayAllowed(local.Weekday(), win.DaysOfWeek)
	}

	// Same-day window [start, end).
	if start < end {
		return hour >= start && hour < end && weekdayAllowed(local.Weekday(), win.DaysOfWeek)
	}

	// Overnight wraparound window: [start, 24) on matching day OR [0, end) when yesterday matched.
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

// EvaluateTrustDecision evaluates the full Progressive Autonomy Trust Gradient
// (Observe, HITL, AITL, Auto), including shadow mode, profile demotion, change
// freeze windows, destructive K8sAuto prohibition, independent verifier verdict
// and blast-radius gates.
func EvaluateTrustDecision(in TrustInput) TrustDecision {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	decidedAt := metav1.NewTime(now.UTC())
	isK8sAction := in.Action == faberv1alpha1.RouteActionK8sAction

	requested := ResolveEffectiveTrustMode(in.PolicyTrust, in.RouteTrust, in.ProfileTrust, isK8sAction, in.ShadowMode)
	if in.RequireApproval && requested != faberv1alpha1.TrustModeObserve {
		requested = faberv1alpha1.TrustModeHITL
	}

	effective := requested
	var reasons []string

	// Hard invariant: Auto is unconditionally forbidden for destructive K8s operations.
	if isK8sAction && effective == faberv1alpha1.TrustModeAuto && IsDestructiveK8sOperation(in.K8sOperation) {
		reason := fmt.Sprintf("trustMode Auto is forbidden for destructive k8s_action operation %q", in.K8sOperation)
		return buildDecision(TrustOutcomeBlocked, requested, effective, false, reason, "", nil, false, false, decidedAt)
	}

	// Profile demotion after a post-check failure forces AITL/Auto back to HITL.
	if in.ProfileDemoted && (effective == faberv1alpha1.TrustModeAITL || effective == faberv1alpha1.TrustModeAuto) {
		effective = faberv1alpha1.TrustModeHITL
		reasons = append(reasons, "profile demoted to HITL after previous post-check failure")
	}

	// Evaluate recurring change freeze windows unless already in Observe shadow mode.
	freezeWindow := ""
	if !in.ShadowMode {
		freezeRes := EvaluateChangeFreeze(now, in.ChangeFreeze, effective)
		if freezeRes.Active {
			freezeWindow = freezeRes.WindowName
			if freezeRes.Reason != "" {
				reasons = append(reasons, freezeRes.Reason)
			}
			if freezeRes.Blocked {
				return buildDecision(TrustOutcomeBlocked, requested, freezeRes.EffectiveMode, false, joinReasons(reasons), freezeWindow, nil, false, false, decidedAt)
			}
			effective = freezeRes.EffectiveMode
		}
	} else {
		reasons = append(reasons, "shadowMode active")
	}

	gradTarget := in.GraduationStreakTarget
	if gradTarget <= 0 {
		gradTarget = DefaultGraduationStreakTarget
	}

	switch effective {
	case faberv1alpha1.TrustModeObserve:
		plan := buildShadowPlan(in.Action, in.Targets, in.ProposedSummary)
		if len(reasons) == 0 {
			reasons = append(reasons, "Observe mode recorded shadow plan with zero mutations")
		}
		return buildDecision(TrustOutcomeShadow, requested, effective, false, joinReasons(reasons), freezeWindow, plan, false, false, decidedAt)

	case faberv1alpha1.TrustModeHITL:
		if in.HumanRejected {
			reasons = append(reasons, "human reviewer rejected proposed action")
			return buildDecision(TrustOutcomeBlocked, requested, effective, false, joinReasons(reasons), freezeWindow, nil, false, false, decidedAt)
		}
		if in.HumanApproved {
			reasons = append(reasons, "human approval verified")
			gradRec := (in.CurrentTrustStreak + 1) >= gradTarget
			return buildDecision(TrustOutcomeExecute, requested, effective, true, joinReasons(reasons), freezeWindow, nil, true, gradRec, decidedAt)
		}
		reasons = append(reasons, "awaiting human approval under HITL trust mode")
		return buildDecision(TrustOutcomeWaitApproval, requested, effective, false, joinReasons(reasons), freezeWindow, nil, false, false, decidedAt)

	case faberv1alpha1.TrustModeAITL:
		if !in.VerifierRan {
			reasons = append(reasons, "AITL requires an independent second-model verifier approval")
			return buildDecision(TrustOutcomeBlocked, requested, effective, false, joinReasons(reasons), freezeWindow, nil, false, false, decidedAt)
		}
		if !in.VerifierApproved {
			msg := "independent verifier rejected proposed action"
			if detail := strings.TrimSpace(in.VerifierReason); detail != "" {
				msg = msg + ": " + detail
			}
			reasons = append(reasons, msg)
			return buildDecision(TrustOutcomeBlocked, requested, effective, false, joinReasons(reasons), freezeWindow, nil, false, false, decidedAt)
		}
		if !in.BlastRadiusPassed {
			msg := "blast-radius gate failed"
			if detail := strings.TrimSpace(in.BlastRadiusReason); detail != "" {
				msg = msg + ": " + detail
			}
			reasons = append(reasons, msg)
			return buildDecision(TrustOutcomeBlocked, requested, effective, false, joinReasons(reasons), freezeWindow, nil, false, false, decidedAt)
		}
		reasons = append(reasons, "independent verifier and blast-radius gates passed under AITL")
		return buildDecision(TrustOutcomeExecute, requested, effective, true, joinReasons(reasons), freezeWindow, nil, true, false, decidedAt)

	case faberv1alpha1.TrustModeAuto:
		if isK8sAction && IsDestructiveK8sOperation(in.K8sOperation) {
			reason := fmt.Sprintf("trustMode Auto is forbidden for destructive k8s_action operation %q", in.K8sOperation)
			return buildDecision(TrustOutcomeBlocked, requested, effective, false, reason, freezeWindow, nil, false, false, decidedAt)
		}
		if !in.BlastRadiusPassed {
			msg := "deterministic policy gate failed under Auto mode"
			if detail := strings.TrimSpace(in.BlastRadiusReason); detail != "" {
				msg = msg + ": " + detail
			}
			reasons = append(reasons, msg)
			return buildDecision(TrustOutcomeBlocked, requested, effective, false, joinReasons(reasons), freezeWindow, nil, false, false, decidedAt)
		}
		reasons = append(reasons, "deterministic policy gates passed under Auto mode")
		return buildDecision(TrustOutcomeExecute, requested, effective, true, joinReasons(reasons), freezeWindow, nil, true, false, decidedAt)

	default:
		reason := fmt.Sprintf("unsupported effective trust mode %q", effective)
		return buildDecision(TrustOutcomeBlocked, requested, effective, false, reason, freezeWindow, nil, false, false, decidedAt)
	}
}

func buildShadowPlan(action faberv1alpha1.RouteActionType, targets []string, summary string) *faberv1alpha1.ShadowPlanStatus {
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
	var wouldExecute []faberv1alpha1.RouteActionType
	if action != "" {
		wouldExecute = []faberv1alpha1.RouteActionType{action}
	}
	return &faberv1alpha1.ShadowPlanStatus{
		WouldExecute: wouldExecute,
		Targets:      cleanTargets,
		Summary:      trimmedSummary,
	}
}

func buildDecision(
	outcome TrustOutcome,
	requested, effective faberv1alpha1.TrustMode,
	allowed bool,
	reason, freezeWindow string,
	shadowPlan *faberv1alpha1.ShadowPlanStatus,
	streakEligible, gradRecommended bool,
	decidedAt metav1.Time,
) TrustDecision {
	verdictReason := reason
	if len(verdictReason) > 512 {
		verdictReason = verdictReason[:512]
	}
	return TrustDecision{
		Outcome:               outcome,
		RequestedMode:         requested,
		EffectiveMode:         effective,
		Allowed:               allowed,
		Reason:                reason,
		FreezeWindow:          freezeWindow,
		ShadowPlan:            shadowPlan,
		StreakEligible:        streakEligible,
		GraduationRecommended: gradRecommended,
		Verdict: faberv1alpha1.TrustVerdictStatus{
			RequestedMode: requested,
			EffectiveMode: effective,
			Allowed:       allowed,
			Reason:        verdictReason,
			FreezeWindow:  freezeWindow,
			DecidedAt:     &decidedAt,
		},
	}
}

func joinReasons(parts []string) string {
	filtered := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			filtered = append(filtered, s)
		}
	}
	return strings.Join(filtered, ", ")
}
