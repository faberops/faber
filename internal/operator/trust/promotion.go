package trust

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

const (
	// DefaultPromotionMinVerified is the default minimum Verified outcomes required
	// within the evaluation window when TrustPolicy.spec.promotion is omitted.
	DefaultPromotionMinVerified int32 = 10
	// DefaultPromotionMaxReverted is the default maximum Reverted/Failed outcomes allowed.
	DefaultPromotionMaxReverted int32 = 0
	// DefaultPromotionMinPrecision is the default minimum verified precision ratio.
	DefaultPromotionMinPrecision = 0.95
	// DefaultPromotionWindowDays is the default rolling evaluation window in days.
	DefaultPromotionWindowDays int32 = 30
)

// VerificationOutcome represents one post-merge or post-action verification outcome
// recorded in AutomationRun.status.verification. Promotion evaluates exclusively
// against these verified outcomes and never reads from operational memory.
type VerificationOutcome struct {
	State     faberv1beta1.VerificationState
	CheckedAt time.Time
}

// PromotionInput supplies the current earned trust level, optional ceiling,
// TrustPolicy promotion criteria, and recorded verification outcomes.
type PromotionInput struct {
	Now           time.Time
	CurrentEarned faberv1beta1.TrustLevel
	Ceiling       faberv1beta1.TrustLevel
	Criteria      *faberv1beta1.PromotionCriteria
	Outcomes      []VerificationOutcome
}

// PromotionResult reports evidence-gated promotion eligibility and computed metrics.
type PromotionResult struct {
	CurrentLevel    faberv1beta1.TrustLevel
	NextLevel       faberv1beta1.TrustLevel
	Eligible        bool
	AutoPromote     bool
	PromotedLevel   faberv1beta1.TrustLevel
	VerifiedCount   int32
	RevertedCount   int32
	FailedCount     int32
	Precision       float64
	PrecisionString string
	Reason          string
}

// EvaluatePromotion evaluates evidence-gated promotion strictly from verified
// AutomationRun outcomes within Criteria.WindowDays. It never uses a hardcoded
// recommendation streak and never reads from operational memory.
func EvaluatePromotion(in PromotionInput) PromotionResult {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	current := normalizeLevelOrHITL(in.CurrentEarned)
	next := nextTrustLevel(current)
	if in.Ceiling.IsValid() && next.Rank() > in.Ceiling.Rank() {
		next = current
	}

	minVerified, maxReverted, minPrecision, windowDays, autoPromote, parseErr := resolvePromotionCriteria(in.Criteria)
	cutoff := now.AddDate(0, 0, -int(windowDays))

	var verified, reverted, failed int32
	for _, out := range in.Outcomes {
		if !out.CheckedAt.IsZero() && (out.CheckedAt.Before(cutoff) || out.CheckedAt.After(now)) {
			continue
		}
		switch out.State {
		case faberv1beta1.VerificationStateVerified:
			verified++
		case faberv1beta1.VerificationStateReverted:
			reverted++
		case faberv1beta1.VerificationStateFailed:
			failed++
		case faberv1beta1.VerificationStatePending, faberv1beta1.VerificationStateSkipped:
			// Pending and skipped outcomes do not affect precision denominator.
		}
	}

	total := verified + reverted + failed
	precision := 0.0
	if total > 0 {
		precision = float64(verified) / float64(total)
	}
	precisionStr := fmt.Sprintf("%.4f", precision)

	res := PromotionResult{
		CurrentLevel:    current,
		NextLevel:       next,
		PromotedLevel:   current,
		VerifiedCount:   verified,
		RevertedCount:   reverted,
		FailedCount:     failed,
		Precision:       precision,
		PrecisionString: precisionStr,
	}

	if parseErr != nil {
		res.Reason = fmt.Sprintf("promotion blocked: invalid minPrecision criteria (%v)", parseErr)
		return res
	}
	if next == current {
		res.Reason = fmt.Sprintf("already at maximum permitted level (%s)", current)
		return res
	}
	if verified < minVerified {
		res.Reason = fmt.Sprintf("verified outcomes %d below required %d within %dd window", verified, minVerified, windowDays)
		return res
	}
	badCount := reverted + failed
	if badCount > maxReverted {
		res.Reason = fmt.Sprintf("reverted or failed outcomes %d exceed maximum %d within %dd window", badCount, maxReverted, windowDays)
		return res
	}
	if precision < minPrecision {
		res.Reason = fmt.Sprintf("verified precision %.4f below required %.4f", precision, minPrecision)
		return res
	}

	res.Eligible = true
	if autoPromote {
		res.AutoPromote = true
		res.PromotedLevel = next
		res.Reason = fmt.Sprintf("auto-promoted from %s to %s (%d verified, %d reverted/failed, precision %s)", current, next, verified, badCount, precisionStr)
	} else {
		res.Reason = fmt.Sprintf("eligible for promotion from %s to %s pending human approval (%d verified, %d reverted/failed, precision %s)", current, next, verified, badCount, precisionStr)
	}
	return res
}

func resolvePromotionCriteria(c *faberv1beta1.PromotionCriteria) (minVerified, maxReverted int32, minPrecision float64, windowDays int32, autoPromote bool, err error) {
	minVerified = DefaultPromotionMinVerified
	maxReverted = DefaultPromotionMaxReverted
	minPrecision = DefaultPromotionMinPrecision
	windowDays = DefaultPromotionWindowDays
	autoPromote = false

	if c == nil {
		return minVerified, maxReverted, minPrecision, windowDays, autoPromote, nil
	}
	if c.MinVerified > 0 {
		minVerified = c.MinVerified
	}
	if c.MaxReverted >= 0 {
		maxReverted = c.MaxReverted
	}
	if raw := strings.TrimSpace(c.MinPrecision); raw != "" {
		parsed, pErr := strconv.ParseFloat(raw, 64)
		if pErr != nil || parsed < 0 || parsed > 1 {
			return minVerified, maxReverted, minPrecision, windowDays, autoPromote, fmt.Errorf("invalid value %q", raw)
		}
		minPrecision = parsed
	}
	if c.WindowDays > 0 {
		windowDays = c.WindowDays
	}
	autoPromote = c.AutoPromote
	return minVerified, maxReverted, minPrecision, windowDays, autoPromote, nil
}

func nextTrustLevel(current faberv1beta1.TrustLevel) faberv1beta1.TrustLevel {
	switch current {
	case faberv1beta1.TrustLevelObserve:
		return faberv1beta1.TrustLevelHITL
	case faberv1beta1.TrustLevelHITL:
		return faberv1beta1.TrustLevelAITL
	case faberv1beta1.TrustLevelAITL:
		return faberv1beta1.TrustLevelAuto
	default:
		return faberv1beta1.TrustLevelAuto
	}
}

// DemotionTrigger enumerates objective failure signals that trigger automatic trust demotion.
type DemotionTrigger string

const (
	// DemotionTriggerPostCheckFailure fires when post-action or post-merge verification fails.
	DemotionTriggerPostCheckFailure DemotionTrigger = "post_check_failure"
	// DemotionTriggerRevert fires when a merged pull request or cluster mutation is reverted.
	DemotionTriggerRevert DemotionTrigger = "pr_revert"
)

// DemotionInput carries the current earned trust level, failure trigger, and DemotionPolicy.
type DemotionInput struct {
	CurrentEarned faberv1beta1.TrustLevel
	Trigger       DemotionTrigger
	Policy        *faberv1beta1.DemotionPolicy
	Now           time.Time
	Detail        string
}

// DemotionResult captures the outcome of evaluating an automatic demotion trigger.
type DemotionResult struct {
	Demoted       bool
	PreviousLevel faberv1beta1.TrustLevel
	NewLevel      faberv1beta1.TrustLevel
	Reason        string
	TransitionAt  time.Time
}

// EvaluateDemotion enforces automatic earned trust demotion on post-check failure
// or PR revert according to Policy. Demotion never raises trust above CurrentEarned.
func EvaluateDemotion(in DemotionInput) DemotionResult {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	current := normalizeLevelOrHITL(in.CurrentEarned)
	target := in.Policy.EffectiveTargetLevel()

	res := DemotionResult{
		PreviousLevel: current,
		NewLevel:      current,
		TransitionAt:  now.UTC(),
	}

	var enabled bool
	switch in.Trigger {
	case DemotionTriggerPostCheckFailure:
		enabled = in.Policy.EffectiveOnPostCheckFailure()
	case DemotionTriggerRevert:
		enabled = in.Policy.EffectiveOnRevert()
	default:
		res.Reason = fmt.Sprintf("unknown demotion trigger %q ignored", in.Trigger)
		return res
	}

	if !enabled {
		res.Reason = fmt.Sprintf("automatic demotion disabled for trigger %s", in.Trigger)
		return res
	}

	if current.Rank() <= target.Rank() {
		res.Reason = fmt.Sprintf("earned level %s is already at or below demotion target %s", current, target)
		return res
	}

	res.Demoted = true
	res.NewLevel = target
	msg := fmt.Sprintf("automatically demoted from %s to %s due to %s", current, target, in.Trigger)
	if d := strings.TrimSpace(in.Detail); d != "" {
		msg = msg + ": " + d
	}
	res.Reason = msg
	return res
}
