package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

func (r *AutomationRunReconciler) cleanupStalePRIfNeeded(
	ctx context.Context,
	repo *faberv1beta1.Repository,
	auto *faberv1beta1.Automation,
	closeStalePRs bool,
	run *faberv1beta1.AutomationRun,
	runID string,
	output []byte,
	tier1Res *Tier1ExecutionResult,
	nextSeq func() int,
	logger *slog.Logger,
) {
	if !closeStalePRs || repo == nil || auto == nil || run == nil || r.Store == nil {
		return
	}
	if run.Spec.DryRun || tier1Res.HasChanges() || run.Status.PR != nil {
		return
	}
	if !strings.EqualFold(outputAction(output), "noop") {
		return
	}
	dedupeKey := strings.TrimSpace(run.Spec.DedupeKey)
	if dedupeKey == "" {
		return
	}

	openRuns, err := r.Store.ListRuns(ctx, store.RunFilter{
		PolicyName: auto.Name,
		DedupeKey:  dedupeKey,
		PRState:    string(faberv1beta1.PullRequestStateOpen),
		Limit:      20,
	})
	if err != nil {
		logger.Warn("stale PR lookup failed",
			slog.String("automation", auto.Name),
			slog.String("dedupe_key", dedupeKey),
			slog.Any("error", err),
		)
		return
	}
	if len(openRuns) == 0 {
		return
	}

	drv, err := r.buildForge(ctx, repo)
	if err != nil {
		logger.Warn("stale PR forge init failed",
			slog.String("automation", auto.Name),
			slog.Any("error", err),
		)
		return
	}

	closed := make(map[int]struct{})
	for i := range openRuns {
		prev := openRuns[i]
		if prev.PRNumber <= 0 || prev.ID == runID {
			continue
		}
		if prev.RepoName != "" && prev.RepoName != repo.Name {
			continue
		}
		if _, already := closed[prev.PRNumber]; already {
			continue
		}
		closed[prev.PRNumber] = struct{}{}

		comment := fmt.Sprintf("Closing stale Faber PR automatically: follow-up run `%s` for `%s` reported no remaining drift or remediation needed.", runID, dedupeKey)
		stepStart := time.Now()
		closeErr := drv.ClosePullRequestWithComment(ctx, prev.PRNumber, comment)
		stepDur := time.Since(stepStart)
		if closeErr != nil {
			logger.Warn("close stale PR failed",
				slog.String("automation", auto.Name),
				slog.Int("pr_number", prev.PRNumber),
				slog.Any("error", closeErr),
			)
			continue
		}

		prev.PRState = string(faberv1beta1.PullRequestStateClosed)
		if err := r.Store.UpdateRun(ctx, &prev); err != nil {
			logger.Warn("update store stale PR state failed",
				slog.String("prev_run_id", prev.ID),
				slog.Any("error", err),
			)
		}
		r.patchRunCRPRStateBestEffort(ctx, prev.Namespace, prev.Name, faberv1beta1.PullRequestStateClosed, logger)

		seq := 0
		if nextSeq != nil {
			seq = nextSeq()
		}
		appendStepAndPublish(ctx, r.Store, logger, auto.Name, &store.RunStep{
			RunID: runID,
			Seq:   seq,
			Kind:  store.StepKindPRSync,
			Name:  "close_stale_pr",
			PayloadJSON: marshalJSONOrEmpty(map[string]any{
				"prNumber": prev.PRNumber,
				"prUrl":    prev.PRURL,
				"action":   "closed_stale",
			}),
			DurationMs: stepDur.Milliseconds(),
		})
		if r.Metrics != nil {
			r.Metrics.IncPR(auto.Name, observability.PRActionClosedStale)
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventPRClosedStale,
			Namespace: run.Namespace,
			Policy:    auto.Name,
			RunID:     runID,
			Outcome:   "closed_stale",
			Details: map[string]any{
				"prNumber": prev.PRNumber,
				"prUrl":    prev.PRURL,
			},
		})
	}
}

func (r *AutomationRunReconciler) patchRunCRPRStateBestEffort(
	ctx context.Context,
	namespace, name string,
	state faberv1beta1.PullRequestState,
	logger *slog.Logger,
) {
	if r.Client == nil || namespace == "" || name == "" {
		return
	}
	var cr faberv1beta1.AutomationRun
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &cr); err != nil {
		if !apierrors.IsNotFound(err) && logger != nil {
			logger.Warn("get AutomationRun for stale PR status update failed", slog.Any("error", err))
		}
		return
	}
	if cr.Status.PR == nil || cr.Status.PR.State == state {
		return
	}
	cr.Status.PR.State = state
	if err := r.Status().Update(ctx, &cr); err != nil && !apierrors.IsNotFound(err) && logger != nil {
		logger.Warn("update AutomationRun stale PR state failed", slog.Any("error", err))
	}
}

func outputAction(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		return ""
	}
	if s, ok := parsed["action"].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

var _ = forge.ProviderFromRepository
