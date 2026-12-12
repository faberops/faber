package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/governor"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/store"
)

const (
	conditionTypeCircuitOpen        = faberv1beta1.ConditionTypeCircuitOpen
	conditionTypeCircuitReset       = faberv1beta1.ConditionTypeCircuitReset
	reasonCircuitOpen               = "CircuitOpen"
	reasonCircuitHalfOpen           = "CircuitHalfOpen"
	reasonCircuitRecovered          = "Recovered"
	circuitCooldownUntilPrefix      = " (cooldown until "
	reasonCircuitManualReset        = "ManualReset"
	reasonNamespaceCostCapExceeded  = "NamespaceCostCapExceeded"
	reasonGlobalCostCapExceeded     = "GlobalCostCapExceeded"
	reasonSpendCapRecovered         = "SpendCapRecovered"
	spendCapRecheckInterval         = 5 * time.Minute
	defaultCircuitBreakerWindow     = 24 * time.Hour
	defaultGlobalCircuitAlertCool   = 15 * time.Minute
	defaultMaxConsecutiveFailures   = 5
	defaultCircuitOpenCooldown      = 30 * time.Minute
	circuitBreakerHistoryQueryLimit = 50
)

func (r *AutomationRunReconciler) checkCircuitBreakers(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	limits effective.EffectiveLimits,
	run *faberv1beta1.AutomationRun,
	runID string,
	now time.Time,
) (bool, func(), error) {
	noopRelease := func() {}
	if r.Store == nil || auto == nil || run == nil {
		return false, noopRelease, nil
	}

	var releaseOnce sync.Once
	var reservedGlobal float64
	var reservedNS float64
	releaseSpend := func() {
		releaseOnce.Do(func() {
			if reservedGlobal == 0 && reservedNS == 0 {
				return
			}
			r.spendMu.Lock()
			if reservedGlobal > 0 {
				r.reservedGlobalCostUSD -= reservedGlobal
				if r.reservedGlobalCostUSD < 0 {
					r.reservedGlobalCostUSD = 0
				}
			}
			if reservedNS > 0 && r.reservedNamespaceCostUSD != nil {
				r.reservedNamespaceCostUSD[run.Namespace] -= reservedNS
				if r.reservedNamespaceCostUSD[run.Namespace] <= 0 {
					delete(r.reservedNamespaceCostUSD, run.Namespace)
				}
			}
			r.spendMu.Unlock()
		})
	}

	reserveUSD := effectiveRunReserveCostUSD(limits)
	if r.GlobalMaxCostUSD24h > 0 || r.NamespaceMaxCostUSD24h > 0 {
		since := now.Add(-defaultCircuitBreakerWindow)
		r.spendMu.Lock()

		if r.GlobalMaxCostUSD24h > 0 {
			spent, err := r.Store.SumCostSince(ctx, since)
			if err != nil {
				r.spendMu.Unlock()
				return false, noopRelease, fmt.Errorf("controller: query global 24h spend: %w", err)
			}
			if spendCapReached(spent, r.reservedGlobalCostUSD, reserveUSD, r.GlobalMaxCostUSD24h) {
				r.spendMu.Unlock()
				msg := fmt.Sprintf(
					"global 24h LLM spend circuit breaker open (spent $%.4f, reserved $%.4f, cap $%.4f)",
					spent, r.reservedGlobalCostUSD, r.GlobalMaxCostUSD24h,
				)
				r.logger().Warn("global 24h cost circuit breaker tripped, skipping run",
					slog.String("automation", auto.Name),
					slog.String("run", run.Name),
					slog.Float64("spent_usd_24h", spent),
					slog.Float64("cap_usd_24h", r.GlobalMaxCostUSD24h),
				)
				if r.Metrics != nil {
					r.Metrics.IncCircuitBreakerTrip(auto.Name, observability.CircuitBreakerScopeGlobal, observability.CircuitBreakerReasonSpendCap24h)
				}
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventCircuitBreakerTripped,
					Namespace: run.Namespace,
					Policy:    auto.Name,
					RunID:     runID,
					Outcome:   "tripped",
					Reason:    observability.CircuitBreakerReasonSpendCap24h,
					CostUSD:   spent,
					Details: map[string]any{
						"scope":       observability.CircuitBreakerScopeGlobal,
						"spentUsd24h": spent,
						"capUsd24h":   r.GlobalMaxCostUSD24h,
					},
				})
				r.openSpendCapCircuits(ctx, "", reasonGlobalCostCapExceeded, msg)
				if r.shouldSendCircuitAlert("global", now) {
					r.notifyCircuitOpen(ctx, auto, connectors, run, runID, observability.CircuitBreakerScopeGlobal, observability.CircuitBreakerReasonSpendCap24h, msg, map[string]any{
						"spentUsd24h": spent,
						"capUsd24h":   r.GlobalMaxCostUSD24h,
					})
				}
				if err := r.skipRun(ctx, run, auto, runID, now, reasonCircuitOpen, msg); err != nil {
					return false, noopRelease, err
				}
				return true, noopRelease, nil
			}
		}

		if r.NamespaceMaxCostUSD24h > 0 {
			nsSpent, err := r.Store.SumCostSinceByNamespace(ctx, run.Namespace, since)
			if err != nil {
				r.spendMu.Unlock()
				return false, noopRelease, fmt.Errorf("controller: query namespace 24h spend: %w", err)
			}
			nsReserved := r.reservedNamespaceCostUSD[run.Namespace]
			if spendCapReached(nsSpent, nsReserved, reserveUSD, r.NamespaceMaxCostUSD24h) {
				r.spendMu.Unlock()
				msg := fmt.Sprintf(
					"namespace %q 24h LLM spend cap exceeded (spent $%.4f, reserved $%.4f, cap $%.4f)",
					run.Namespace, nsSpent, nsReserved, r.NamespaceMaxCostUSD24h,
				)
				if r.Metrics != nil {
					r.Metrics.IncCircuitBreakerTrip(auto.Name, observability.CircuitBreakerScopeNamespace, observability.CircuitBreakerReasonSpendCap24h)
				}
				r.Audit.Record(observability.AuditEvent{
					EventType: observability.AuditEventCircuitBreakerTripped,
					Namespace: run.Namespace,
					Policy:    auto.Name,
					RunID:     runID,
					Outcome:   "tripped",
					Reason:    observability.CircuitBreakerReasonSpendCap24h,
					CostUSD:   nsSpent,
					Details: map[string]any{
						"scope":       observability.CircuitBreakerScopeNamespace,
						"namespace":   run.Namespace,
						"spentUsd24h": nsSpent,
						"capUsd24h":   r.NamespaceMaxCostUSD24h,
					},
				})
				r.openSpendCapCircuits(ctx, run.Namespace, reasonNamespaceCostCapExceeded, msg)
				if r.shouldSendCircuitAlert("namespace/"+run.Namespace, now) {
					r.notifyCircuitOpen(ctx, auto, connectors, run, runID, observability.CircuitBreakerScopeNamespace, observability.CircuitBreakerReasonSpendCap24h, msg, map[string]any{
						"namespace":   run.Namespace,
						"spentUsd24h": nsSpent,
						"capUsd24h":   r.NamespaceMaxCostUSD24h,
					})
				}
				if err := r.skipRun(ctx, run, auto, runID, now, reasonNamespaceCostCapExceeded, msg); err != nil {
					return false, noopRelease, err
				}
				return true, noopRelease, nil
			}
		}

		if r.GlobalMaxCostUSD24h > 0 && reserveUSD > 0 {
			r.reservedGlobalCostUSD += reserveUSD
			reservedGlobal = reserveUSD
		}
		if r.NamespaceMaxCostUSD24h > 0 && reserveUSD > 0 {
			if r.reservedNamespaceCostUSD == nil {
				r.reservedNamespaceCostUSD = make(map[string]float64)
			}
			r.reservedNamespaceCostUSD[run.Namespace] += reserveUSD
			reservedNS = reserveUSD
		}
		r.spendMu.Unlock()
	}

	// Per-automation consecutive-failure circuit breaker.
	if cond := openConsecutiveFailureCircuit(auto); cond != nil && now.Before(circuitCooldownUntil(auto, cond)) {
		releaseSpend()
		if err := r.skipRun(ctx, run, auto, runID, now, reasonCircuitOpen, cond.Message); err != nil {
			return false, noopRelease, err
		}
		return true, noopRelease, nil
	}
	maxFailures, cooldown := consecutiveFailureCircuitLimits(auto)

	queryLimit := max(circuitBreakerHistoryQueryLimit, maxFailures*2)
	recentRuns, err := r.Store.ListRuns(ctx, store.RunFilter{
		Namespaces: []string{run.Namespace},
		PolicyName: auto.Name,
		Limit:      queryLimit,
	})
	if err != nil {
		releaseSpend()
		return false, noopRelease, fmt.Errorf("controller: list recent runs for circuit breaker: %w", err)
	}

	resetCutoff := manualResetCutoff(auto)

	consecutiveFailures := 0
	var lastFailureAt time.Time
	for i := range recentRuns {
		rec := recentRuns[i]
		if rec.ID == runID || (rec.Namespace == run.Namespace && rec.Name == run.Name) {
			continue
		}
		phase := faberv1beta1.RunPhase(rec.Phase)
		switch phase {
		case faberv1beta1.RunPhaseFailed:
			ts := rec.StartedAt
			if rec.FinishedAt != nil && !rec.FinishedAt.IsZero() {
				ts = *rec.FinishedAt
			}
			if !resetCutoff.IsZero() && !ts.After(resetCutoff) {
				continue
			}
			consecutiveFailures++
			if lastFailureAt.IsZero() || ts.After(lastFailureAt) {
				lastFailureAt = ts
			}
		case faberv1beta1.RunPhaseSucceeded:
			goto doneCounting
		case faberv1beta1.RunPhaseSkipped, faberv1beta1.RunPhaseCancelled:
			continue
		default:
			continue
		}
		if consecutiveFailures >= maxFailures {
			break
		}
	}
doneCounting:

	if consecutiveFailures >= maxFailures && !lastFailureAt.IsZero() {
		cooldownUntil := lastFailureAt.Add(cooldown)
		if now.Before(cooldownUntil) {
			releaseSpend()
			deadline := cooldownUntil.UTC().Format(time.RFC3339Nano)
			msg := fmt.Sprintf("automation circuit breaker open after %d consecutive failures%s%s)", consecutiveFailures, circuitCooldownUntilPrefix, deadline)
			opened := r.setAutomationCircuitCondition(ctx, auto, true, reasonCircuitOpen, msg)
			r.recordConsecutiveFailureTrip(ctx, auto, connectors, run, runID, msg, opened, map[string]any{
				"consecutiveFailures": consecutiveFailures,
				"maxFailures":         maxFailures,
				"cooldownUntil":       deadline,
			})
			if err := r.skipRun(ctx, run, auto, runID, now, reasonCircuitOpen, msg); err != nil {
				return false, noopRelease, err
			}
			return true, noopRelease, nil
		}
	}

	return false, releaseSpend, nil
}

func consecutiveFailureCircuitLimits(auto *faberv1beta1.Automation) (int, time.Duration) {
	maxFailures, cooldown := defaultMaxConsecutiveFailures, defaultCircuitOpenCooldown
	if parsed, err := strconv.Atoi(strings.TrimSpace(auto.Spec.Parameters["maxConsecutiveFailures"])); err == nil && parsed > 0 {
		maxFailures = parsed
	}
	if parsed, err := time.ParseDuration(strings.TrimSpace(auto.Spec.Parameters["circuitOpenCooldown"])); err == nil && parsed > 0 {
		cooldown = parsed
	}
	return maxFailures, cooldown
}

func openConsecutiveFailureCircuit(auto *faberv1beta1.Automation) *metav1.Condition {
	cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen)
	if cond != nil && cond.Status == metav1.ConditionTrue && cond.Reason == reasonCircuitOpen {
		return cond
	}
	return nil
}

func circuitCooldownUntil(auto *faberv1beta1.Automation, cond *metav1.Condition) time.Time {
	// The saved deadline is based on the last failure, which can predate the open transition.
	if _, raw, ok := strings.Cut(cond.Message, circuitCooldownUntilPrefix); ok {
		if until, err := time.Parse(time.RFC3339Nano, strings.TrimSuffix(raw, ")")); err == nil {
			return until
		}
	}
	_, cooldown := consecutiveFailureCircuitLimits(auto)
	return cond.LastTransitionTime.Add(cooldown)
}

func recheckConsecutiveFailureCircuit(auto *faberv1beta1.Automation, now time.Time) time.Duration {
	cond := openConsecutiveFailureCircuit(auto)
	if cond == nil {
		return 0
	}
	if remaining := circuitCooldownUntil(auto, cond).Sub(now); remaining > 0 {
		return remaining
	}
	meta.SetStatusCondition(&auto.Status.Conditions, metav1.Condition{
		Type:               conditionTypeCircuitOpen,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: auto.Generation,
		Reason:             reasonCircuitHalfOpen,
		Message:            "automation circuit breaker cooldown elapsed and the next run is a trial",
		LastTransitionTime: metav1.NewTime(now),
	})
	return 0
}

func isHalfOpenCircuit(cond *metav1.Condition) bool {
	return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == reasonCircuitHalfOpen
}

func (r *AutomationRunReconciler) reopenHalfOpenCircuit(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
	runID string,
	finishedAt time.Time,
) {
	if auto == nil || r.Store == nil {
		return
	}
	trial := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen)
	if !isHalfOpenCircuit(trial) || (run != nil && run.Status.StartedAt != nil && run.Status.StartedAt.Before(&trial.LastTransitionTime)) {
		return
	}
	_, cooldown := consecutiveFailureCircuitLimits(auto)
	deadline := finishedAt.Add(cooldown).UTC().Format(time.RFC3339Nano)
	message := "automation circuit breaker reopened after a failed trial run" + circuitCooldownUntilPrefix + deadline + ")"
	opened := r.updateAutomationCircuitCondition(ctx, auto, func(latest *faberv1beta1.Automation) (bool, bool) {
		cond := meta.FindStatusCondition(latest.Status.Conditions, conditionTypeCircuitOpen)
		if !isHalfOpenCircuit(cond) || !cond.LastTransitionTime.Equal(&trial.LastTransitionTime) {
			return false, false
		}
		meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{
			Type:               conditionTypeCircuitOpen,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: latest.Generation,
			Reason:             reasonCircuitOpen,
			Message:            message,
			LastTransitionTime: metav1.NewTime(finishedAt),
		})
		return true, true
	})
	if opened {
		r.recordConsecutiveFailureTrip(ctx, auto, connectors, run, runID, message, true, map[string]any{
			"cooldownUntil": deadline,
		})
	}
}

func (r *AutomationRunReconciler) recordConsecutiveFailureTrip(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
	runID, message string,
	opened bool,
	details map[string]any,
) {
	const scope = observability.CircuitBreakerScopePolicy
	const reason = observability.CircuitBreakerReasonConsecutiveFailures
	if r.Metrics != nil {
		r.Metrics.IncCircuitBreakerTrip(auto.Name, scope, reason)
	}
	details["scope"] = scope
	r.Audit.Record(observability.AuditEvent{
		EventType: observability.AuditEventCircuitBreakerTripped,
		Namespace: auto.Namespace,
		Policy:    auto.Name,
		RunID:     runID,
		Outcome:   "tripped",
		Reason:    reason,
		Details:   details,
	})
	if opened {
		r.notifyCircuitOpen(ctx, auto, connectors, run, runID, scope, reason, message, details)
	}
}

// openSpendCapCircuits publishes CircuitOpen on every Automation a spend cap
// blocks: all Automations for the global cap, or those in namespace for the
// namespace cap. An Automation whose breaker is already open keeps its reason.
func (r *AutomationRunReconciler) openSpendCapCircuits(ctx context.Context, namespace, reason, message string) {
	if r.Client == nil {
		return
	}
	var list faberv1beta1.AutomationList
	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := r.List(ctx, &list, opts...); err != nil {
		r.logger().Warn("list Automations for spend cap circuit breaker failed", slog.Any("error", err))
		return
	}
	for i := range list.Items {
		if isAutomationCircuitConditionOpen(&list.Items[i]) {
			continue
		}
		r.setAutomationCircuitCondition(ctx, &list.Items[i], true, reason, message)
	}
}

func isManualCircuitReset(cond *metav1.Condition) bool {
	return cond != nil && cond.Status == metav1.ConditionFalse &&
		cond.Reason == reasonCircuitManualReset && !cond.LastTransitionTime.IsZero()
}

func preserveManualResetCondition(conditions *[]metav1.Condition) {
	cond := meta.FindStatusCondition(*conditions, conditionTypeCircuitOpen)
	if !isManualCircuitReset(cond) {
		return
	}
	reset := *cond
	reset.Type = conditionTypeCircuitReset
	reset.Status = metav1.ConditionTrue
	// Replace the saved condition so its timestamp tracks the latest reset.
	meta.RemoveStatusCondition(conditions, conditionTypeCircuitReset)
	meta.SetStatusCondition(conditions, reset)
}

func manualResetCutoff(auto *faberv1beta1.Automation) time.Time {
	// A manual reset still on CircuitOpen takes precedence over a saved reset.
	if cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen); isManualCircuitReset(cond) {
		return cond.LastTransitionTime.UTC()
	}
	if cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitReset); cond != nil {
		return cond.LastTransitionTime.UTC()
	}
	return time.Time{}
}

// recheckSpendCapCircuit keeps an Automation's CircuitOpen condition aligned
// with the configured spend caps: it opens the condition when a cap currently
// blocks the Automation, updates the reason if another cap still holds, and
// closes a spend-cap condition once both caps leave room for another run.
// While a cap still holds it returns the delay until the next check, otherwise zero.
func (r *AutomationReconciler) recheckSpendCapCircuit(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	reserveUSD float64,
	now time.Time,
) time.Duration {
	if r.SpendCaps == nil {
		return 0
	}
	cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen)
	wasOpen := cond != nil && cond.Status == metav1.ConditionTrue
	if wasOpen && !isSpendCapReason(cond.Reason) {
		return 0
	}
	reason, message, err := r.SpendCaps.BlockingSpendCap(ctx, auto.Namespace, reserveUSD, now)
	if err != nil {
		if r.Logger != nil {
			r.Logger.Warn("recheck spend cap circuit breaker failed",
				slog.String("automation", auto.Name), slog.Any("error", err))
		}
		return spendCapRecheckInterval
	}
	if reason != "" {
		if !wasOpen || cond.Reason != reason {
			preserveManualResetCondition(&auto.Status.Conditions)
			meta.SetStatusCondition(&auto.Status.Conditions, metav1.Condition{
				Type:               conditionTypeCircuitOpen,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: auto.Generation,
				Reason:             reason,
				Message:            truncateStatusText(message),
			})
		}
		return spendCapRecheckInterval
	}
	if wasOpen {
		meta.SetStatusCondition(&auto.Status.Conditions, metav1.Condition{
			Type:               conditionTypeCircuitOpen,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: auto.Generation,
			Reason:             reasonSpendCapRecovered,
			Message:            "24h LLM spend is below the cap",
		})
	}
	return 0
}

// BlockingSpendCap returns the reason and message of the first configured
// spend cap that would skip a run in namespace. It reads recorded spend and
// in-flight reservations under the same lock used by admission.
func (r *AutomationRunReconciler) BlockingSpendCap(
	ctx context.Context,
	namespace string,
	reserveUSD float64,
	now time.Time,
) (string, string, error) {
	if r.Store == nil || (r.GlobalMaxCostUSD24h <= 0 && r.NamespaceMaxCostUSD24h <= 0) {
		return "", "", nil
	}
	r.spendMu.Lock()
	defer r.spendMu.Unlock()

	since := now.Add(-defaultCircuitBreakerWindow)
	reservedGlobal := r.reservedGlobalCostUSD
	reservedNS := r.reservedNamespaceCostUSD[namespace]
	if r.GlobalMaxCostUSD24h > 0 {
		spent, err := r.Store.SumCostSince(ctx, since)
		if err != nil {
			return "", "", err
		}
		if spendCapReached(spent, reservedGlobal, reserveUSD, r.GlobalMaxCostUSD24h) {
			return reasonGlobalCostCapExceeded, fmt.Sprintf(
				"global 24h LLM spend circuit breaker open (spent $%.4f, reserved $%.4f, cap $%.4f)",
				spent, reservedGlobal, r.GlobalMaxCostUSD24h,
			), nil
		}
	}
	if r.NamespaceMaxCostUSD24h > 0 {
		spent, err := r.Store.SumCostSinceByNamespace(ctx, namespace, since)
		if err != nil {
			return "", "", err
		}
		if spendCapReached(spent, reservedNS, reserveUSD, r.NamespaceMaxCostUSD24h) {
			return reasonNamespaceCostCapExceeded, fmt.Sprintf(
				"namespace %q 24h LLM spend cap exceeded (spent $%.4f, reserved $%.4f, cap $%.4f)",
				namespace, spent, reservedNS, r.NamespaceMaxCostUSD24h,
			), nil
		}
	}
	return "", "", nil
}

// spendCapReached reports whether a run that reserves reserveUSD would exceed
// capUSD, given the recorded spend and the cost runs in flight reserve. Run
// admission and the CircuitOpen recheck both decide with it.
func spendCapReached(spent, reserved, reserveUSD, capUSD float64) bool {
	return spent >= capUSD || spent+reserved+reserveUSD > capUSD
}

func effectiveRunReserveCostUSD(limits effective.EffectiveLimits) float64 {
	cfg, err := governor.ConfigFromLimits(limitsSpecFromEffective(limits))
	if err != nil {
		return 0
	}
	if cfg.MaxCostUSD < 0 {
		return 0
	}
	return cfg.MaxCostUSD
}

func (r *AutomationRunReconciler) closeAutomationCircuitIfOpen(ctx context.Context, auto *faberv1beta1.Automation, runID string) {
	if r.setAutomationCircuitCondition(ctx, auto, false, reasonCircuitRecovered, "automation circuit breaker closed after successful run") {
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventCircuitBreakerTripped,
			Namespace: auto.Namespace,
			Policy:    auto.Name,
			RunID:     runID,
			Outcome:   "closed",
		})
	}
}

func isSpendCapReason(reason string) bool {
	return reason == reasonGlobalCostCapExceeded || reason == reasonNamespaceCostCapExceeded
}

func isAutomationCircuitConditionOpen(auto *faberv1beta1.Automation) bool {
	if auto == nil {
		return false
	}
	cond := meta.FindStatusCondition(auto.Status.Conditions, conditionTypeCircuitOpen)
	return cond != nil && cond.Status == metav1.ConditionTrue
}

// setAutomationCircuitCondition reports whether the circuit opened or recovered.
func (r *AutomationRunReconciler) setAutomationCircuitCondition(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	open bool,
	reason, message string,
) bool {
	statusVal := metav1.ConditionFalse
	if open {
		statusVal = metav1.ConditionTrue
	}
	return r.updateAutomationCircuitCondition(ctx, auto, func(target *faberv1beta1.Automation) (bool, bool) {
		cond := meta.FindStatusCondition(target.Status.Conditions, conditionTypeCircuitOpen)
		wasOpen := cond != nil && cond.Status == metav1.ConditionTrue
		if open {
			preserveManualResetCondition(&target.Status.Conditions)
		} else {
			removed := meta.RemoveStatusCondition(&target.Status.Conditions, conditionTypeCircuitReset)
			// A successful run clears the reset marker but leaves spend-cap recovery to the recheck.
			if !isHalfOpenCircuit(cond) && (!wasOpen || isSpendCapReason(cond.Reason)) {
				return removed, false
			}
		}
		changed := meta.SetStatusCondition(&target.Status.Conditions, metav1.Condition{
			Type:               conditionTypeCircuitOpen,
			Status:             statusVal,
			ObservedGeneration: target.Generation,
			Reason:             reason,
			Message:            truncateStatusText(message),
		})
		return changed, !open || !wasOpen
	})
}

func (r *AutomationRunReconciler) updateAutomationCircuitCondition(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	apply func(*faberv1beta1.Automation) (changed, transitioned bool),
) bool {
	if r.Client == nil || auto == nil {
		return false
	}
	key := types.NamespacedName{Namespace: auto.Namespace, Name: auto.Name}
	for attempt := 0; attempt < 2; attempt++ {
		var latest faberv1beta1.Automation
		if err := r.Get(ctx, key, &latest); err != nil {
			return false
		}
		changed, circuitChanged := apply(&latest)
		if !changed {
			return false
		}
		if err := r.Status().Update(ctx, &latest); err != nil {
			if attempt == 0 && apierrors.IsConflict(err) {
				continue
			}
			r.logger().Debug("update Automation circuit condition failed", slog.Any("error", err))
			return false
		}
		auto.Status = latest.Status
		return circuitChanged
	}
	return false
}

func (r *AutomationRunReconciler) shouldSendCircuitAlert(key string, now time.Time) bool {
	cooldown := r.GlobalCircuitAlertCooldown
	if cooldown <= 0 {
		cooldown = defaultGlobalCircuitAlertCool
	}
	r.alertMu.Lock()
	defer r.alertMu.Unlock()
	if r.circuitAlertSent == nil {
		r.circuitAlertSent = make(map[string]time.Time)
	}
	if last, ok := r.circuitAlertSent[key]; ok && now.Sub(last) < cooldown {
		return false
	}
	r.circuitAlertSent[key] = now
	return true
}
