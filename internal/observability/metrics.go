// Package observability provides Prometheus metrics, structured slog JSON
// logging helpers and OpenTelemetry tracing initialization for faber.
package observability

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// TokenKind labels faber_tokens_total.
type TokenKind string

const (
	// TokenKindInput labels non-cached prompt input tokens.
	TokenKindInput TokenKind = "input"
	// TokenKindCached labels prompt-cached input tokens.
	TokenKindCached TokenKind = "cached"
	// TokenKindOutput labels generated output tokens.
	TokenKindOutput TokenKind = "output"
	// TokenKindReasoning labels reasoning tokens reported by reasoning models.
	TokenKindReasoning TokenKind = "reasoning"
)

// DenialReason labels faber_policy_denials_total.
type DenialReason string

const (
	// DenialReasonDeniedPath indicates a diff touched a forbidden path.
	DenialReasonDeniedPath DenialReason = "denied_path"
	// DenialReasonDisallowedField indicates a diff modified an object or field outside blastRadius.fields.
	DenialReasonDisallowedField DenialReason = "disallowed_field"
	// DenialReasonDiffTooLarge indicates a diff exceeded file or line limits.
	DenialReasonDiffTooLarge DenialReason = "diff_too_large"
	// DenialReasonSecretDetected indicates the secret scanner flagged a diff.
	DenialReasonSecretDetected DenialReason = "secret_detected"
	// DenialReasonGPUPodProtected indicates a diff attempted to shrink a protected GPU pod.
	DenialReasonGPUPodProtected DenialReason = "gpu_pod_protected"
	// DenialReasonValidationFailed indicates offline sandbox validation failed.
	DenialReasonValidationFailed DenialReason = "validation_failed"
	// DenialReasonVerifierRejected indicates the independent second-model verifier rejected the diff.
	DenialReasonVerifierRejected DenialReason = "verifier_rejected"
)

// PRAction labels faber_prs_total.
type PRAction string

const (
	// PRActionOpened indicates a new pull request was created.
	PRActionOpened PRAction = "opened"
	// PRActionUpdated indicates an existing pull request branch was updated.
	PRActionUpdated PRAction = "updated"
	// PRActionSkipped indicates PR creation was skipped (for example dry-run).
	PRActionSkipped PRAction = "skipped"
	// PRActionFailed indicates PR creation or update failed.
	PRActionFailed PRAction = "failed"
	// PRActionClosed indicates an existing stale pull request was closed.
	PRActionClosed PRAction = "closed"
)

// PR feedback run outcome label values for faber_pr_feedback_runs_total.
const (
	PRFeedbackOutcomeTriggered        = "triggered"
	PRFeedbackOutcomeSkippedBudget    = "skipped_budget"
	PRFeedbackOutcomeSkippedDuplicate = "skipped_duplicate"
)

// Circuit breaker metric label values for faber_circuit_breaker_trips_total.
const (
	CircuitBreakerScopeGlobal               = "global"
	CircuitBreakerScopeNamespace            = "namespace"
	CircuitBreakerScopePolicy               = "policy"
	CircuitBreakerReasonSpendCap24h         = "spend_cap_24h"
	CircuitBreakerReasonConsecutiveFailures = "consecutive_failures"
)

// Notification delivery status label values for faber_notifications_total.
const (
	NotificationStatusSent   = "sent"
	NotificationStatusFailed = "failed"
)

// Trigger drop reason label values for faber_triggers_dropped_total.
const (
	TriggerDropReasonConditionCleared = "condition_cleared"
	TriggerDropReasonQueueFull        = "queue_full"
	TriggerDropReasonOpenPRExists     = "open_pr_exists"
	// TriggerDropReasonOutOfScopePath marks a dependency change dropped because
	// its file is outside the owning Automation policy allowPaths.
	TriggerDropReasonOutOfScopePath = "out_of_scope_path"
	// TriggerDropReasonCircuitOpen marks a trigger dropped because the owning
	// Automation circuit breaker is open.
	TriggerDropReasonCircuitOpen = "circuit_open"
	// TriggerDropReasonCooldown marks a trigger dropped because the same object
	// triggered the Automation again inside the cooldown window.
	TriggerDropReasonCooldown = "cooldown"
)

// Verifier verdict label values for faber_verifier_verdicts_total.
const (
	VerifierVerdictApproved = "approved"
	VerifierVerdictRejected = "rejected"
	VerifierVerdictError    = "error"
)

// Metrics holds the dedicated Prometheus registry and all faber metrics.
type Metrics struct {
	registry *prometheus.Registry

	RunsTotal                  *prometheus.CounterVec
	RunDurationSeconds         *prometheus.HistogramVec
	RunSteps                   *prometheus.HistogramVec
	TokensTotal                *prometheus.CounterVec
	CostUSDTotal               *prometheus.CounterVec
	ToolCallsTotal             *prometheus.CounterVec
	PolicyDenialsTotal         *prometheus.CounterVec
	SandboxDurationSeconds     *prometheus.HistogramVec
	PRsTotal                   *prometheus.CounterVec
	ActiveRuns                 *prometheus.GaugeVec
	ApprovalsTotal             *prometheus.CounterVec
	WaitingApprovals           *prometheus.GaugeVec
	CircuitBreakerTripsTotal   *prometheus.CounterVec
	StorePrunedRunsTotal       prometheus.Counter
	NotificationsTotal         *prometheus.CounterVec
	PRFeedbackRunsTotal        *prometheus.CounterVec
	TriggersDroppedTotal       *prometheus.CounterVec
	ExtractDiffDurationSeconds *prometheus.HistogramVec
	VerifierVerdictsTotal      *prometheus.CounterVec
	CorrelatedEventsTotal      *prometheus.CounterVec
	LearningSignalsTotal       *prometheus.CounterVec
	LearningProposalsTotal     *prometheus.CounterVec
	AuthzDeniedTotal           *prometheus.CounterVec
	FleetClustersOnline        prometheus.Gauge
	FleetCommandsTotal         *prometheus.CounterVec
	CatalogSyncTotal           *prometheus.CounterVec
	CatalogPacksLoaded         *prometheus.GaugeVec

	waitingMu     sync.Mutex
	waitingCounts map[string]int64
}

// NewMetrics constructs an isolated Prometheus registry with all faber metrics
// and standard Go runtime and process collectors registered.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	m := newMetricVectors(reg)
	m.mustRegister(reg)
	return m
}

// NewMetricsFor registers all 10 faber metrics onto an existing Prometheus
// registerer (such as controller-runtime's metrics.Registry).
func NewMetricsFor(reg prometheus.Registerer) (*Metrics, error) {
	m := newMetricVectors(nil)
	for _, c := range m.collectors() {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func newMetricVectors(reg *prometheus.Registry) *Metrics {
	return &Metrics{
		registry: reg,
		RunsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_runs_total",
			Help: "Total number of remediation runs completed by policy, phase, tier and trigger.",
		}, []string{"policy", "phase", "tier", "trigger"}),
		RunDurationSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "faber_run_duration_seconds",
			Help:    "End-to-end remediation run duration in seconds.",
			Buckets: []float64{0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300, 600},
		}, []string{"policy", "tier"}),
		RunSteps: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "faber_run_steps",
			Help:    "Number of ReAct loop steps taken per remediation run.",
			Buckets: []float64{1, 2, 3, 5, 8, 12, 16, 20, 30, 50},
		}, []string{"policy"}),
		TokensTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_tokens_total",
			Help: "Total LLM tokens consumed by policy, model and token kind.",
		}, []string{"policy", "model", "kind"}),
		CostUSDTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_cost_usd_total",
			Help: "Cumulative estimated LLM cost in USD by policy and model.",
		}, []string{"policy", "model"}),
		ToolCallsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_tool_calls_total",
			Help: "Total tool calls invoked by policy, tool name and status.",
		}, []string{"policy", "tool", "status"}),
		PolicyDenialsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_policy_denials_total",
			Help: "Total diff policy gate denials by policy and reason.",
		}, []string{"policy", "reason"}),
		SandboxDurationSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "faber_sandbox_duration_seconds",
			Help:    "Ephemeral gvisor sandbox execution duration in seconds.",
			Buckets: []float64{1, 2, 5, 10, 20, 30, 60, 120, 300},
		}, []string{"policy", "outcome"}),
		PRsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_prs_total",
			Help: "Total pull request actions by policy, action and verified signature flag.",
		}, []string{"policy", "action", "verified"}),
		ActiveRuns: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "faber_active_runs",
			Help: "Current number of active remediation runs by policy and tier.",
		}, []string{"policy", "tier"}),
		ApprovalsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_approvals_total",
			Help: "Total human-in-the-loop approval outcomes by policy and decision.",
		}, []string{"policy", "decision"}),
		WaitingApprovals: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "faber_waiting_approvals",
			Help: "Current number of remediation runs waiting for human approval by policy.",
		}, []string{"policy"}),
		CircuitBreakerTripsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_circuit_breaker_trips_total",
			Help: "Total circuit breaker trips by policy, scope and reason.",
		}, []string{"policy", "scope", "reason"}),
		StorePrunedRunsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "faber_store_pruned_runs_total",
			Help: "Total number of expired terminal runs pruned from the store.",
		}),
		NotificationsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_notifications_total",
			Help: "Total outbound notifications attempted by policy, sink, event and status.",
		}, []string{"policy", "sink", "event", "status"}),
		PRFeedbackRunsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_pr_feedback_runs_total",
			Help: "Total PR review feedback evaluations by policy and outcome.",
		}, []string{"policy", "outcome"}),
		TriggersDroppedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_triggers_dropped_total",
			Help: "Total triggers dropped by watch and webhook storm guards by policy and reason.",
		}, []string{"policy", "reason"}),
		ExtractDiffDurationSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "faber_extract_diff_duration_seconds",
			Help:    "Sandbox diff extraction duration in seconds by policy.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60},
		}, []string{"policy"}),
		VerifierVerdictsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_verifier_verdicts_total",
			Help: "Total independent verifier verdicts by policy and verdict.",
		}, []string{"policy", "verdict"}),
		CorrelatedEventsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_correlated_events_total",
			Help: "Total trigger events absorbed by cross-service incident correlation by policy and group_by.",
		}, []string{"policy", "group_by"}),
		LearningSignalsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_learning_signals_total",
			Help: "Total active learning feedback signals recorded by source.",
		}, []string{"source"}),
		LearningProposalsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_learning_proposals_total",
			Help: "Total active learning rules proposals tracked by status.",
		}, []string{"status"}),
		AuthzDeniedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_authz_denied_total",
			Help: "Total authorization denials by action and reason.",
		}, []string{"action", "reason"}),
		FleetClustersOnline: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "faber_fleet_clusters_online",
			Help: "Current number of federated spoke clusters reporting online.",
		}),
		FleetCommandsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_fleet_commands_total",
			Help: "Total federated fleet commands by action and status.",
		}, []string{"action", "status"}),
		CatalogSyncTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "faber_catalog_sync_total",
			Help: "Total catalog source synchronization attempts by source and result.",
		}, []string{"source", "result"}),
		CatalogPacksLoaded: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "faber_catalog_packs_loaded",
			Help: "Current number of catalog packs loaded by category.",
		}, []string{"category"}),
		waitingCounts: make(map[string]int64),
	}
}

func (m *Metrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		m.RunsTotal,
		m.RunDurationSeconds,
		m.RunSteps,
		m.TokensTotal,
		m.CostUSDTotal,
		m.ToolCallsTotal,
		m.PolicyDenialsTotal,
		m.SandboxDurationSeconds,
		m.PRsTotal,
		m.ActiveRuns,
		m.ApprovalsTotal,
		m.WaitingApprovals,
		m.CircuitBreakerTripsTotal,
		m.StorePrunedRunsTotal,
		m.NotificationsTotal,
		m.PRFeedbackRunsTotal,
		m.TriggersDroppedTotal,
		m.ExtractDiffDurationSeconds,
		m.VerifierVerdictsTotal,
		m.CorrelatedEventsTotal,
		m.LearningSignalsTotal,
		m.LearningProposalsTotal,
		m.AuthzDeniedTotal,
		m.FleetClustersOnline,
		m.FleetCommandsTotal,
		m.CatalogSyncTotal,
		m.CatalogPacksLoaded,
	}
}

func (m *Metrics) mustRegister(reg prometheus.Registerer) {
	reg.MustRegister(m.collectors()...)
}

// Registry returns the underlying isolated Prometheus registry.
func (m *Metrics) Registry() *prometheus.Registry {
	return m.registry
}

// Handler returns an HTTP handler serving Prometheus metrics from this registry.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// RecordRunCompleted increments faber_runs_total and observes duration and step count.
func (m *Metrics) RecordRunCompleted(policy, phase string, tier int, trigger string, duration time.Duration, steps int) {
	tierStr := strconv.Itoa(tier)
	m.RunsTotal.WithLabelValues(policy, phase, tierStr, trigger).Inc()
	m.RunDurationSeconds.WithLabelValues(policy, tierStr).Observe(duration.Seconds())
	m.RunSteps.WithLabelValues(policy).Observe(float64(steps))
}

// AddTokens adds token counts for the given kind when count is positive.
func (m *Metrics) AddTokens(policy, model string, kind TokenKind, count int64) {
	if count <= 0 {
		return
	}
	m.TokensTotal.WithLabelValues(policy, model, string(kind)).Add(float64(count))
}

// AddCostUSD adds estimated spend in USD when positive.
func (m *Metrics) AddCostUSD(policy, model string, costUSD float64) {
	if costUSD <= 0 {
		return
	}
	m.CostUSDTotal.WithLabelValues(policy, model).Add(costUSD)
}

// IncToolCall increments faber_tool_calls_total.
func (m *Metrics) IncToolCall(policy, tool, status string) {
	m.ToolCallsTotal.WithLabelValues(policy, tool, status).Inc()
}

// IncPolicyDenial increments faber_policy_denials_total.
func (m *Metrics) IncPolicyDenial(policy string, reason DenialReason) {
	m.PolicyDenialsTotal.WithLabelValues(policy, string(reason)).Inc()
}

// ObserveSandboxDuration records sandbox execution time and outcome.
func (m *Metrics) ObserveSandboxDuration(policy, outcome string, duration time.Duration) {
	m.SandboxDurationSeconds.WithLabelValues(policy, outcome).Observe(duration.Seconds())
}

// IncPR increments faber_prs_total.
func (m *Metrics) IncPR(policy string, action PRAction, verified bool) {
	m.PRsTotal.WithLabelValues(policy, string(action), strconv.FormatBool(verified)).Inc()
}

// IncActiveRuns increments faber_active_runs for the policy and tier.
func (m *Metrics) IncActiveRuns(policy string, tier int) {
	m.ActiveRuns.WithLabelValues(policy, strconv.Itoa(tier)).Inc()
}

// DecActiveRuns decrements faber_active_runs for the policy and tier.
func (m *Metrics) DecActiveRuns(policy string, tier int) {
	m.ActiveRuns.WithLabelValues(policy, strconv.Itoa(tier)).Dec()
}

// IncApproval increments faber_approvals_total for the policy and decision.
func (m *Metrics) IncApproval(policy, decision string) {
	m.ApprovalsTotal.WithLabelValues(policy, decision).Inc()
}

// IncWaitingApprovals increments faber_waiting_approvals for the policy.
func (m *Metrics) IncWaitingApprovals(policy string) {
	m.waitingMu.Lock()
	if m.waitingCounts == nil {
		m.waitingCounts = make(map[string]int64)
	}
	m.waitingCounts[policy]++
	val := float64(m.waitingCounts[policy])
	m.waitingMu.Unlock()
	m.WaitingApprovals.WithLabelValues(policy).Set(val)
}

// DecWaitingApprovals decrements faber_waiting_approvals for the policy,
// clamping at zero so pod restarts or retries never drive the gauge negative.
func (m *Metrics) DecWaitingApprovals(policy string) {
	m.waitingMu.Lock()
	if m.waitingCounts == nil {
		m.waitingCounts = make(map[string]int64)
	}
	if m.waitingCounts[policy] > 0 {
		m.waitingCounts[policy]--
	} else {
		m.waitingCounts[policy] = 0
	}
	val := float64(m.waitingCounts[policy])
	m.waitingMu.Unlock()
	m.WaitingApprovals.WithLabelValues(policy).Set(val)
}

// SetWaitingApprovals sets faber_waiting_approvals for the policy, clamped at zero.
func (m *Metrics) SetWaitingApprovals(policy string, count float64) {
	if count < 0 {
		count = 0
	}
	m.waitingMu.Lock()
	if m.waitingCounts == nil {
		m.waitingCounts = make(map[string]int64)
	}
	m.waitingCounts[policy] = int64(count)
	m.waitingMu.Unlock()
	m.WaitingApprovals.WithLabelValues(policy).Set(count)
}

// IncCircuitBreakerTrip increments faber_circuit_breaker_trips_total.
func (m *Metrics) IncCircuitBreakerTrip(policy, scope, reason string) {
	m.CircuitBreakerTripsTotal.WithLabelValues(policy, scope, reason).Inc()
}

// AddStorePrunedRuns adds the pruned run count to faber_store_pruned_runs_total when positive.
func (m *Metrics) AddStorePrunedRuns(count int64) {
	if count <= 0 {
		return
	}
	m.StorePrunedRunsTotal.Add(float64(count))
}

// IncNotification increments faber_notifications_total.
func (m *Metrics) IncNotification(policy, sink, event, status string) {
	m.NotificationsTotal.WithLabelValues(policy, sink, event, status).Inc()
}

// IncPRFeedbackRun increments faber_pr_feedback_runs_total.
func (m *Metrics) IncPRFeedbackRun(policy, outcome string) {
	m.PRFeedbackRunsTotal.WithLabelValues(policy, outcome).Inc()
}

// IncTriggerDropped increments faber_triggers_dropped_total.
func (m *Metrics) IncTriggerDropped(policy, reason string) {
	m.TriggersDroppedTotal.WithLabelValues(policy, reason).Inc()
}

// ObserveExtractDiffDuration records sandbox diff extraction latency in seconds.
func (m *Metrics) ObserveExtractDiffDuration(policy string, d time.Duration) {
	m.ExtractDiffDurationSeconds.WithLabelValues(policy).Observe(d.Seconds())
}

// IncVerifierVerdict increments faber_verifier_verdicts_total for the policy and verdict.
func (m *Metrics) IncVerifierVerdict(policy, verdict string) {
	m.VerifierVerdictsTotal.WithLabelValues(policy, verdict).Inc()
}

// IncCorrelatedEvents adds n absorbed events to faber_correlated_events_total when n is positive.
func (m *Metrics) IncCorrelatedEvents(policy, groupBy string, n int) {
	if n <= 0 {
		return
	}
	m.CorrelatedEventsTotal.WithLabelValues(policy, groupBy).Add(float64(n))
}

// IncLearningSignal increments faber_learning_signals_total for the given signal source.
func (m *Metrics) IncLearningSignal(source string) {
	m.LearningSignalsTotal.WithLabelValues(source).Inc()
}

// IncLearningProposal increments faber_learning_proposals_total for the given proposal status.
func (m *Metrics) IncLearningProposal(status string) {
	m.LearningProposalsTotal.WithLabelValues(status).Inc()
}

// IncAuthzDenied increments faber_authz_denied_total for the denied action and reason.
func (m *Metrics) IncAuthzDenied(action, reason string) {
	if m == nil {
		return
	}
	m.AuthzDeniedTotal.WithLabelValues(action, reason).Inc()
}

// SetFleetClustersOnline sets faber_fleet_clusters_online, clamped at zero.
func (m *Metrics) SetFleetClustersOnline(n int) {
	if m == nil {
		return
	}
	if n < 0 {
		n = 0
	}
	m.FleetClustersOnline.Set(float64(n))
}

// IncFleetCommand increments faber_fleet_commands_total for the fleet command action and status.
func (m *Metrics) IncFleetCommand(action, status string) {
	if m == nil {
		return
	}
	m.FleetCommandsTotal.WithLabelValues(action, status).Inc()
}

// IncCatalogSync increments faber_catalog_sync_total for the catalog source and sync result.
func (m *Metrics) IncCatalogSync(source, result string) {
	if m == nil {
		return
	}
	m.CatalogSyncTotal.WithLabelValues(source, result).Inc()
}

// SetCatalogPacksLoaded sets faber_catalog_packs_loaded for the category, clamped at zero.
func (m *Metrics) SetCatalogPacksLoaded(category string, count int) {
	if m == nil {
		return
	}
	if count < 0 {
		count = 0
	}
	m.CatalogPacksLoaded.WithLabelValues(category).Set(float64(count))
}
