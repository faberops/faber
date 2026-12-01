package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/store"
)

// EventNotifier dispatches lifecycle alerts and deterministic Notify route actions.
type EventNotifier interface {
	NotifyEvent(ctx context.Context, policy *faberv1alpha1.MaintenancePolicy, msg notify.Notification) error
	NotifyRoute(
		ctx context.Context,
		namespace string,
		targets []faberv1alpha1.NotificationTarget,
		targetName string,
		ruleName string,
		msg notify.Notification,
	) error
}

// NewNotifyAdapter adapts an EventNotifier (such as *notify.Router) to the
// RouteExecutor Notifier interface.
func NewNotifyAdapter(n EventNotifier) Notifier {
	if n == nil {
		return nil
	}
	return &notifyAdapter{notifier: n}
}

type notifyAdapter struct {
	notifier EventNotifier
}

func (a *notifyAdapter) Notify(ctx context.Context, req NotifyRequest) error {
	details := map[string]any{}
	if req.RuleName != "" {
		details["ruleName"] = req.RuleName
	}
	if req.Target != "" {
		details["target"] = req.Target
	}
	summary := summarizeOutputForNotification(req.Output, req.RuleName, req.RunName)
	return a.notifier.NotifyRoute(ctx, req.Namespace, req.Targets, req.Target, req.RuleName, notify.Notification{
		Event:   notify.EventNotify,
		Policy:  req.Policy,
		RunName: req.RunName,
		RunID:   req.RunID,
		Summary: summary,
		Details: details,
	})
}

func (r *RemediationRunReconciler) notifyWaitingApproval(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	tier1Res *Tier1ExecutionResult,
	matchedRoutes []string,
	storeRun *store.Run,
	expiresAt time.Time,
) {
	if r.Notifier == nil || policy == nil || run == nil {
		return
	}
	diffSummary, filesSummary := summarizeDiffForNotification(tier1Res)
	expiry := expiresAt.UTC().Format(time.RFC3339)
	summary := fmt.Sprintf("Run %s paused for human approval (%s), expires %s", run.Name, diffSummary, expiry)
	details := map[string]any{
		"diffSummary": diffSummary,
		"expiresAt":   expiry,
	}
	if filesSummary != "" {
		details["files"] = filesSummary
	}
	if len(matchedRoutes) > 0 {
		details["matchedRoutes"] = strings.Join(matchedRoutes, ", ")
	}
	if storeRun != nil && strings.TrimSpace(storeRun.RootCause) != "" {
		details["rootCause"] = strings.TrimSpace(storeRun.RootCause)
	}
	if err := r.Notifier.NotifyEvent(ctx, policy, notify.Notification{
		Event:   notify.EventWaitingApproval,
		Policy:  policy.Name,
		RunName: run.Name,
		RunID:   runID,
		Summary: summary,
		Details: details,
	}); err != nil {
		r.logger().Warn("waiting approval notification failed",
			slog.String("run_id", runID),
			slog.String("policy", policy.Name),
			slog.String("error", err.Error()),
		)
	}
}

func (r *RemediationRunReconciler) notifyCircuitOpen(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	scope string,
	reason string,
	summary string,
	details map[string]any,
	now time.Time,
	window time.Duration,
) {
	if r.Notifier == nil || policy == nil {
		return
	}
	key := circuitAlertKey(scope, policy)
	if !r.shouldSendCircuitAlert(key, now, window) {
		return
	}
	runName := ""
	if run != nil {
		runName = run.Name
	}
	if details == nil {
		details = map[string]any{}
	}
	details["scope"] = scope
	details["reason"] = reason
	if err := r.Notifier.NotifyEvent(ctx, policy, notify.Notification{
		Event:     notify.EventCircuitOpen,
		Policy:    policy.Name,
		RunName:   runName,
		RunID:     runID,
		Summary:   summary,
		Details:   details,
		Timestamp: now.UTC(),
	}); err != nil {
		r.logger().Warn("circuit open notification failed",
			slog.String("policy", policy.Name),
			slog.String("scope", scope),
			slog.String("reason", reason),
			slog.String("error", err.Error()),
		)
	}
}

func (r *RemediationRunReconciler) notifyPROpened(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
) {
	if r.Notifier == nil || policy == nil || run == nil || run.Status.PR == nil {
		return
	}
	pr := run.Status.PR
	if pr.State != faberv1alpha1.PullRequestStateOpen {
		return
	}
	summary := fmt.Sprintf("Pull request #%d opened for run %s", pr.Number, run.Name)
	details := map[string]any{
		"prState": string(pr.State),
	}
	if pr.URL != "" {
		details["prUrl"] = pr.URL
	}
	if pr.Branch != "" {
		details["branch"] = pr.Branch
	}
	if err := r.Notifier.NotifyEvent(ctx, policy, notify.Notification{
		Event:   notify.EventPROpened,
		Policy:  policy.Name,
		RunName: run.Name,
		RunID:   runID,
		Summary: summary,
		Details: details,
	}); err != nil {
		r.logger().Warn("pr opened notification failed",
			slog.String("run_id", runID),
			slog.String("policy", policy.Name),
			slog.String("error", err.Error()),
		)
	}
}

func (r *RemediationRunReconciler) notifyRunFailed(
	ctx context.Context,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	errMsg string,
) {
	if r.Notifier == nil || policy == nil || run == nil {
		return
	}
	summary := fmt.Sprintf("Remediation run %s failed", run.Name)
	trimmedErr := strings.TrimSpace(errMsg)
	if trimmedErr != "" {
		if len(trimmedErr) > 300 {
			trimmedErr = trimmedErr[:300]
		}
		summary = fmt.Sprintf("Remediation run %s failed: %s", run.Name, trimmedErr)
	}
	if err := r.Notifier.NotifyEvent(ctx, policy, notify.Notification{
		Event:   notify.EventFailed,
		Policy:  policy.Name,
		RunName: run.Name,
		RunID:   runID,
		Summary: summary,
	}); err != nil {
		r.logger().Warn("run failed notification failed",
			slog.String("run_id", runID),
			slog.String("policy", policy.Name),
			slog.String("error", err.Error()),
		)
	}
}

func (r *RemediationRunReconciler) globalCircuitAlertWindow() time.Duration {
	if r.GlobalCircuitAlertCooldown > 0 {
		return r.GlobalCircuitAlertCooldown
	}
	return faberv1alpha1.DefaultCircuitOpenCooldown
}

func circuitAlertKey(scope string, policy *faberv1alpha1.MaintenancePolicy) string {
	if scope == observability.CircuitBreakerScopeGlobal {
		return "global"
	}
	if policy == nil {
		return "policy:unknown"
	}
	return "policy:" + policy.Namespace + "/" + policy.Name
}

func (r *RemediationRunReconciler) shouldSendCircuitAlert(key string, now time.Time, window time.Duration) bool {
	if window <= 0 {
		window = faberv1alpha1.DefaultCircuitOpenCooldown
	}
	r.alertMu.Lock()
	defer r.alertMu.Unlock()
	if r.circuitAlertSent == nil {
		r.circuitAlertSent = make(map[string]time.Time)
	}
	if lastSent, ok := r.circuitAlertSent[key]; ok && now.Before(lastSent.Add(window)) {
		return false
	}
	r.circuitAlertSent[key] = now
	return true
}

func (r *RemediationRunReconciler) clearCircuitAlert(key string) {
	r.alertMu.Lock()
	defer r.alertMu.Unlock()
	delete(r.circuitAlertSent, key)
}

func summarizeDiffForNotification(tier1Res *Tier1ExecutionResult) (string, string) {
	if tier1Res == nil || tier1Res.Diff == nil {
		return "no repository diff", ""
	}
	d := tier1Res.Diff
	summary := fmt.Sprintf("%d file(s), %d line(s) changed", d.ChangedFiles, d.ChangedLines)
	var paths []string
	for _, f := range d.Additions {
		if f.Path != "" {
			paths = append(paths, f.Path)
		}
	}
	for _, f := range d.Deletions {
		if f.Path != "" {
			paths = append(paths, f.Path)
		}
	}
	if len(paths) > 5 {
		more := len(paths) - 5
		paths = append(paths[:5], fmt.Sprintf("and %d more", more))
	}
	return summary, strings.Join(paths, ", ")
}

func summarizeOutputForNotification(output json.RawMessage, ruleName, runName string) string {
	if len(output) > 0 {
		var parsed map[string]any
		if err := json.Unmarshal(output, &parsed); err == nil {
			for _, field := range []string{"summary", "message", "rootCause", "reason"} {
				if v, ok := parsed[field].(string); ok && strings.TrimSpace(v) != "" {
					s := strings.TrimSpace(v)
					if len(s) > 400 {
						s = s[:400]
					}
					return s
				}
			}
		}
	}
	if ruleName != "" && runName != "" {
		return fmt.Sprintf("Route %s triggered for run %s", ruleName, runName)
	}
	if runName != "" {
		return fmt.Sprintf("Notification triggered for run %s", runName)
	}
	return "Policy notification triggered"
}
