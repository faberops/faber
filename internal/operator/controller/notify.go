package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/store"
)

// EventNotifier abstracts multi-sink notification delivery so tests and the
// controller binary can plug in internal/operator/notify.Router cleanly.
type EventNotifier interface {
	NotifyEvent(ctx context.Context, auto *faberv1beta1.Automation, connectors []faberv1beta1.Connector, msg notify.Notification) error
	NotifyRoute(ctx context.Context, connectors []faberv1beta1.Connector, targetName string, ruleName string, msg notify.Notification) error
}

// NotifyAdapter implements RouteExecutor's Notifier interface on top of
// internal/operator/notify.Router.
type NotifyAdapter struct {
	Router EventNotifier
}

// NewNotifyAdapter wraps router as a RouteExecutor Notifier.
func NewNotifyAdapter(router EventNotifier) Notifier {
	if router == nil {
		return nil
	}
	return &NotifyAdapter{Router: router}
}

// Notify dispatches a notify Playbook route through the 2-layer v1beta1 notification router.
func (a *NotifyAdapter) Notify(ctx context.Context, req NotifyRequest) error {
	if a == nil || a.Router == nil {
		return nil
	}
	details := map[string]any{}
	if len(req.Output) > 0 {
		var parsed map[string]any
		if err := json.Unmarshal(req.Output, &parsed); err == nil && parsed != nil {
			details = parsed
		} else {
			details["rawOutput"] = string(req.Output)
		}
	}
	summary := fmt.Sprintf("Notify route %q matched for automation %s", req.RuleName, req.Policy)
	if s, ok := details["summary"].(string); ok && strings.TrimSpace(s) != "" {
		summary = strings.TrimSpace(s)
	}
	msg := notify.Notification{
		Event:   notify.EventNotify,
		Policy:  req.Policy,
		RunID:   req.RunID,
		RunName: req.RunName,
		Summary: summary,
		Details: details,
	}
	return a.Router.NotifyRoute(ctx, req.Connectors, req.Target, req.RuleName, msg)
}

func (r *AutomationRunReconciler) dispatchLifecycleNotification(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	msg notify.Notification,
) {
	if r == nil || r.Notifier == nil {
		return
	}
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := r.Notifier.NotifyEvent(notifyCtx, auto, connectors, msg); err != nil {
		r.logger().Warn("lifecycle notification delivery failed",
			slog.String("event", msg.Event),
			slog.String("automation", msg.Policy),
			slog.String("run_id", msg.RunID),
			slog.Any("error", err),
		)
	}
}

func (r *AutomationRunReconciler) notifyWaitingApproval(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
	runID string,
	tier1Res *Tier1ExecutionResult,
	matchedRoutes []string,
	storeRun *store.Run,
	expiresAt time.Time,
) {
	if r.Notifier == nil || auto == nil || run == nil {
		return
	}
	filesChanged := 0
	linesChanged := 0
	if tier1Res != nil && tier1Res.Diff != nil {
		filesChanged = tier1Res.Diff.ChangedFiles
		linesChanged = tier1Res.Diff.ChangedLines
	}
	costUSD := 0.0
	if storeRun != nil {
		costUSD = storeRun.CostUSD
	}
	summary := fmt.Sprintf("Automation %s paused awaiting human approval until %s", auto.Name, expiresAt.UTC().Format(time.RFC3339))

	details := map[string]any{
		"expiresAt":     expiresAt.UTC().Format(time.RFC3339),
		"matchedRoutes": matchedRoutes,
		"filesChanged":  filesChanged,
		"linesChanged":  linesChanged,
		"costUsd":       costUSD,
	}
	if tier1Res != nil && tier1Res.Diff != nil {
		added, removed := countApprovalDiffLines(tier1Res.Diff.UnifiedDiff)
		unit := "files"
		if filesChanged == 1 {
			unit = "file"
		}
		details["diffSummary"] = fmt.Sprintf("%d %s, +%d/-%d lines", filesChanged, unit, added, removed)
	}
	if run.Status.Evidence != nil && run.Status.Evidence.VerdictDigest != "" {
		details["verdictDigest"] = run.Status.Evidence.VerdictDigest
	}
	r.dispatchLifecycleNotification(ctx, auto, connectors, notify.Notification{
		Event:     notify.EventWaitingApproval,
		Namespace: run.Namespace,
		Policy:    auto.Name,
		RunID:     runID,
		RunName:   run.Name,
		Summary:   summary,
		Details:   details,
	})
}

func countApprovalDiffLines(diff string) (added, removed int) {
	inHunk := false
	for line := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
		case inHunk && strings.HasPrefix(line, "+"):
			added++
		case inHunk && strings.HasPrefix(line, "-"):
			removed++
		}
	}
	return added, removed
}

func (r *AutomationRunReconciler) notifyPROpened(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
	runID string,
) {
	if r.Notifier == nil || auto == nil || run == nil || run.Status.PR == nil || run.Status.PR.URL == "" {
		return
	}
	r.dispatchLifecycleNotification(ctx, auto, connectors, notify.Notification{
		Event:   notify.EventPROpened,
		Policy:  auto.Name,
		RunID:   runID,
		RunName: run.Name,
		Summary: fmt.Sprintf("Faber opened or updated PR #%d on branch %s", run.Status.PR.Number, run.Status.PR.Branch),
		Details: map[string]any{
			"prUrl":     run.Status.PR.URL,
			"prNumber":  run.Status.PR.Number,
			"branch":    run.Status.PR.Branch,
			"commitSha": run.Status.PR.CommitSHA,
			"verified":  run.Status.PR.Verified,
		},
	})
}

func (r *AutomationRunReconciler) notifyRunFailed(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
	runID string,
	errMsg string,
) {
	if r.Notifier == nil || auto == nil || run == nil {
		return
	}
	r.dispatchLifecycleNotification(ctx, auto, connectors, notify.Notification{
		Event:   notify.EventFailed,
		Policy:  auto.Name,
		RunID:   runID,
		RunName: run.Name,
		Summary: truncateStatusText(strings.TrimSpace(errMsg)),
		Details: map[string]any{
			"phase": string(run.Status.Phase),
			"error": strings.TrimSpace(errMsg),
		},
	})
}

func (r *AutomationRunReconciler) notifyCircuitOpen(
	ctx context.Context,
	auto *faberv1beta1.Automation,
	connectors []faberv1beta1.Connector,
	run *faberv1beta1.AutomationRun,
	runID string,
	scope, reason, message string,
	details map[string]any,
) {
	if r.Notifier == nil {
		return
	}
	autoName := ""
	runName := ""
	if auto != nil {
		autoName = auto.Name
	}
	if run != nil {
		runName = run.Name
	}
	merged := map[string]any{
		"scope":  scope,
		"reason": reason,
	}
	for k, v := range details {
		merged[k] = v
	}
	r.dispatchLifecycleNotification(ctx, auto, connectors, notify.Notification{
		Event:   notify.EventCircuitOpen,
		Policy:  autoName,
		RunID:   runID,
		RunName: runName,
		Summary: message,
		Details: merged,
	})
}
