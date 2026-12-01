package controller

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/store"
)

const stalePRCloseComment = "Closing stale PR: follow-up run confirmed no changes are needed."

func (r *RemediationRunReconciler) cleanupStalePRIfNeeded(
	ctx context.Context,
	repo *faberv1alpha1.GitOpsRepository,
	policy *faberv1alpha1.MaintenancePolicy,
	run *faberv1alpha1.RemediationRun,
	runID string,
	outputJSON []byte,
	tier1Res *Tier1ExecutionResult,
	nextSeq func() int,
	logger *slog.Logger,
) {
	if repo == nil || policy == nil || run == nil || r.Store == nil {
		return
	}
	if run.Spec.DryRun || !policy.Spec.Policy.CloseStalePRs {
		return
	}
	if tier1Res.HasChanges() {
		return
	}
	if outputAction(outputJSON) != "noop" {
		return
	}
	dedupeKey := strings.TrimSpace(run.Spec.DedupeKey)
	if dedupeKey == "" {
		return
	}

	openRuns, err := r.Store.ListRuns(ctx, store.RunFilter{
		PolicyName: policy.Name,
		DedupeKey:  dedupeKey,
		PRState:    string(faberv1alpha1.PullRequestStateOpen),
		Limit:      50,
	})
	if err != nil {
		logger.Warn("list open runs for stale PR cleanup failed",
			slog.String("run_id", runID),
			slog.String("policy", policy.Name),
			slog.String("dedupe_key", dedupeKey),
			slog.Any("error", err),
		)
		return
	}

	ef := repo.Spec.EffectiveForge()
	branchPrefix := forge.NormalizeBranchPrefix(ef.BranchPrefix)

	byPR := make(map[int][]store.Run)
	var prNumbers []int
	for i := range openRuns {
		candidate := openRuns[i]
		if candidate.PRNumber <= 0 {
			continue
		}
		if candidate.RepoName != "" && candidate.RepoName != repo.Name {
			continue
		}
		if candidate.PRBranch != "" && !strings.HasPrefix(candidate.PRBranch, branchPrefix) {
			continue
		}
		if _, exists := byPR[candidate.PRNumber]; !exists {
			prNumbers = append(prNumbers, candidate.PRNumber)
		}
		byPR[candidate.PRNumber] = append(byPR[candidate.PRNumber], candidate)
	}
	if len(prNumbers) == 0 {
		return
	}
	sort.Ints(prNumbers)

	drv, err := r.buildForge(ctx, repo)
	if err != nil {
		logger.Warn("init forge driver for stale PR cleanup failed",
			slog.String("run_id", runID),
			slog.String("policy", policy.Name),
			slog.Any("error", err),
		)
		return
	}

	for _, prNum := range prNumbers {
		start := time.Now()
		if closeErr := drv.ClosePullRequestWithComment(ctx, prNum, stalePRCloseComment); closeErr != nil {
			logger.Warn("close stale pull request failed",
				slog.String("run_id", runID),
				slog.String("provider", string(drv.Provider())),
				slog.String("policy", policy.Name),
				slog.String("dedupe_key", dedupeKey),
				slog.Int("pr_number", prNum),
				slog.Any("error", closeErr),
			)
			continue
		}

		matching := byPR[prNum]
		sampleBranch := ""
		sampleURL := ""
		for i := range matching {
			openRun := matching[i]
			if sampleBranch == "" {
				sampleBranch = openRun.PRBranch
			}
			if sampleURL == "" {
				sampleURL = openRun.PRURL
			}
			prevState := openRun.PRState
			openRun.PRState = string(faberv1alpha1.PullRequestStateClosed)
			if updateErr := r.Store.UpdateRun(ctx, &openRun); updateErr != nil {
				logger.Warn("update closed stale PR state in store failed",
					slog.String("stale_run_id", openRun.ID),
					slog.Int("pr_number", prNum),
					slog.Any("error", updateErr),
				)
				continue
			}

			r.patchRunCRPRStateBestEffort(ctx, openRun.Namespace, openRun.Name, faberv1alpha1.PullRequestStateClosed, logger)
			r.publishLifecycleEvent(ctx, openRun.ID, policy.Name, "pr.state_changed", map[string]any{
				"prNumber":      openRun.PRNumber,
				"prUrl":         openRun.PRURL,
				"prBranch":      openRun.PRBranch,
				"previousState": prevState,
				"state":         string(faberv1alpha1.PullRequestStateClosed),
				"reason":        "stale_noop",
				"closedByRunId": runID,
			})
		}

		if runID != "" {
			seq := 0
			if nextSeq != nil {
				seq = nextSeq()
			}
			appendStepAndPublish(ctx, r.Store, logger, policy.Name, &store.RunStep{
				RunID: runID,
				Seq:   seq,
				Kind:  store.StepKindPRSync,
				Name:  "close_stale_pr",
				PayloadJSON: marshalJSONOrEmpty(map[string]any{
					"number": prNum,
					"url":    sampleURL,
					"branch": sampleBranch,
					"state":  string(faberv1alpha1.PullRequestStateClosed),
					"reason": "stale_noop",
				}),
				DurationMs: time.Since(start).Milliseconds(),
			})
		}

		if r.Metrics != nil {
			r.Metrics.IncPR(policy.Name, observability.PRActionClosed, false)
		}
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventPRClosed,
			Namespace: run.Namespace,
			Policy:    policy.Name,
			RunID:     runID,
			Outcome:   "closed",
			Reason:    "stale_noop",
			PRURL:     sampleURL,
			Details: map[string]any{
				"prNumber":  prNum,
				"branch":    sampleBranch,
				"dedupeKey": dedupeKey,
			},
		})
		logger.Info("closed stale pull request after noop run",
			slog.String("run_id", runID),
			slog.String("policy", policy.Name),
			slog.String("dedupe_key", dedupeKey),
			slog.Int("pr_number", prNum),
			slog.String("branch", sampleBranch),
		)
	}
}

func (r *RemediationRunReconciler) patchRunCRPRStateBestEffort(
	ctx context.Context,
	namespace, name string,
	newState faberv1alpha1.PullRequestState,
	logger *slog.Logger,
) {
	if r.Client == nil || namespace == "" || name == "" {
		return
	}
	var cr faberv1alpha1.RemediationRun
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &cr); err != nil {
		if !apierrors.IsNotFound(err) && logger != nil {
			logger.Warn("load RemediationRun for stale PR state patch failed",
				slog.String("namespace", namespace),
				slog.String("name", name),
				slog.Any("error", err),
			)
		}
		return
	}
	if cr.Status.PR == nil || cr.Status.PR.State == newState {
		return
	}
	patch := client.MergeFrom(cr.DeepCopy())
	cr.Status.PR.State = newState
	if err := r.Status().Patch(ctx, &cr, patch); err != nil && logger != nil {
		logger.Warn("patch RemediationRun stale PR state failed",
			slog.String("namespace", namespace),
			slog.String("name", name),
			slog.String("pr_state", string(newState)),
			slog.Any("error", err),
		)
	}
}

func outputAction(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ""
	}
	s, ok := parsed["action"].(string)
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(s))
}
