package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/notify"
	"github.com/faberops/faber/internal/operator/trigger"
	"github.com/faberops/faber/internal/store"
)

const (
	annotationPRApprovalWake = "faberops.dev/pr-approval-wake"
	prMergeRetryInterval     = 30 * time.Second
	prMergeMaxWait           = 20 * time.Minute
	upgradeMergeRetryWindow  = 24 * time.Hour
)

var (
	errPRMergeDeferred            = errors.New("pull request merge deferred until checks and mergeability are ready")
	prMergeBaseModifiedRetryDelay = 2 * time.Second
)

func isBaseBranchModifiedMergeErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "base branch was modified")
}

func isDependencyUpgradeRun(run *faberv1beta1.AutomationRun) bool {
	return run != nil && (run.Spec.TriggerSource == trigger.TriggerSourceDependencyScan ||
		strings.HasPrefix(run.Spec.DedupeKey, "upgrade/"))
}

func (r *AutomationRunReconciler) closeAbandonedUpgradePR(ctx context.Context, run *faberv1beta1.AutomationRun, repoName, reason string) {
	if !isDependencyUpgradeRun(run) || run.Status.PR == nil ||
		run.Status.PR.State != faberv1beta1.PullRequestStateOpen || run.Status.PR.Number <= 0 {
		return
	}
	err := r.closeUpgradePR(ctx, run, repoName, reason)
	if err != nil {
		r.logger().Warn("close abandoned upgrade PR failed", slog.String("run", run.Name),
			slog.Int("pr", int(run.Status.PR.Number)), slog.Any("error", err))
	}
}

func (r *AutomationRunReconciler) closeUpgradePR(ctx context.Context, run *faberv1beta1.AutomationRun, repoName, reason string) error {
	if repoName == "" {
		var auto faberv1beta1.Automation
		if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AutomationRef.Name}, &auto); err != nil {
			return err
		}
		if len(auto.Spec.RepositoryRefs) != 1 {
			return errors.New("cannot identify the repository for the abandoned upgrade PR")
		}
		repoName = auto.Spec.RepositoryRefs[0].Name
	}
	var repo faberv1beta1.Repository
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: repoName}, &repo); err != nil {
		return err
	}
	drv, err := r.buildForge(ctx, &repo)
	if err != nil {
		return err
	}
	return forge.CloseAbandonedUpgradePR(ctx, drv, run.Status.PR, reason)
}

// deferUpgradeMerge persists the retry schedule before attempting the first notices.
func (r *AutomationRunReconciler) deferUpgradeMerge(ctx context.Context, resolved *ResolvedAutomation, run *faberv1beta1.AutomationRun, cp *store.Checkpoint, now time.Time, cause error) error {
	retry := run.Status.PRMergeRetry
	firstRefusal := retry == nil
	if firstRefusal {
		retry = &faberv1beta1.PRMergeRetryStatus{StartedAt: metav1.NewTime(now)}
		run.Status.PRMergeRetry = retry
	}
	delay := min(max(now.Sub(retry.StartedAt.Time), prMergeRetryInterval), 15*time.Minute)
	next := now.Add(delay)
	deadline := retry.StartedAt.Add(upgradeMergeRetryWindow)
	if next.After(deadline) {
		next = deadline
	}
	retry.NextAttemptAt = metav1.NewTime(next)
	if errors.Is(cause, forge.ErrMergeNotReady) {
		run.Status.Error = truncateStatusText(cause.Error())
	}
	run.Status.Approval = buildApprovalStatus(cp)
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type: conditionTypeReady, Status: metav1.ConditionFalse,
		ObservedGeneration: run.Generation, Reason: "MergeBlocked", Message: run.Status.Error,
	})
	if err := r.updateRunStatus(ctx, run); err != nil {
		return err
	}
	if run.Status.PRMergeRetry == nil {
		r.logger().Warn("AutomationRun CRD pruned status.prMergeRetry, skipping merge retry loop, upgrade Faber CRDs to enable 24h merge retry",
			slog.String("run", run.Name),
			slog.Any("cause", cause),
		)
		return cause
	}
	if firstRefusal && !run.Status.Phase.IsTerminal() {
		r.notifyUpgradeMergeRefusal(ctx, resolved, run, cp.RunID)
	}
	return fmt.Errorf("%w: %w", errPRMergeDeferred, cause)
}

func (r *AutomationRunReconciler) notifyUpgradeMergeRefusal(ctx context.Context, resolved *ResolvedAutomation, run *faberv1beta1.AutomationRun, runID string) {
	pr := run.Status.PR
	repo := resolved.PrimaryRepo
	lowerErr := strings.ToLower(run.Status.Error)
	var fix string
	switch {
	case strings.Contains(lowerErr, "merge conflict"):
		fix = "Resolve the merge conflict or close the PR so the next scan can open a clean one."
	case strings.Contains(lowerErr, "base branch was modified"):
		fix = "The base branch changed while merging. Faber will retry automatically, or you can merge the PR by hand."
	case repo.Spec.EffectiveForge().Provider == faberv1beta1.ForgeProviderGitHub:
		fix = "Add the Faber GitHub App as a bypass actor on the branch ruleset, or merge the PR by hand."
	default:
		fix = "Allow the Faber forge identity to merge into the protected branch, or merge the PR by hand."
	}
	message := fmt.Sprintf("Faber could not merge this approved PR: %s. %s Faber will retry for up to 24 hours.", truncateTo(run.Status.Error, 1000), fix)
	drv, err := r.buildForge(ctx, repo)
	if err == nil {
		if fc, ok := forge.AsClient(drv); ok {
			_, err = fc.CommentOnPR(ctx, forge.CommentOnPRRequest{PRNumber: int(pr.Number), Body: message})
		} else {
			err = forge.ErrUnsupported
		}
	}
	if err != nil {
		r.logger().Warn("post approved upgrade merge refusal comment", slog.String("run", run.Name), slog.Any("error", err))
	}
	r.dispatchLifecycleNotification(ctx, resolved.Automation, resolved.Connectors, notify.Notification{
		Event: notify.EventPRMergeBlocked, Policy: run.Spec.AutomationRef.Name, RunID: runID, RunName: run.Name,
		Summary: message, Details: map[string]any{"prUrl": pr.URL, "prNumber": pr.Number},
	})
}

// maybeMergeAlreadyOpenPR handles the PR-review HITL resume path where an
// open_pr route with AutoMerge already opened the PR prior to WaitingApproval
// (either directly under HITL or after AITL failed closed to HITL). On human
// approval, Faber checks CI status and merges (or enables forge auto-merge
// when CI is still pending) instead of re-opening the pull request.
func (r *AutomationRunReconciler) maybeMergeAlreadyOpenPR(
	ctx context.Context,
	resolved *ResolvedAutomation,
	run *faberv1beta1.AutomationRun,
	pendingRoutes []MatchedPlaybookRoute,
	cp *store.Checkpoint,
	now time.Time,
	logger *slog.Logger,
) ([]MatchedPlaybookRoute, bool, error) {
	if run == nil || run.Status.PR == nil || run.Status.PR.Number <= 0 {
		return pendingRoutes, false, nil
	}

	var (
		openPRRoute *MatchedPlaybookRoute
		remaining   []MatchedPlaybookRoute
	)
	for i := range pendingRoutes {
		m := pendingRoutes[i]
		if openPRRoute == nil && m.Action.Kind == faberv1beta1.ActionKindOpenPR && m.Action.AutoMerge {
			copyRoute := m
			openPRRoute = &copyRoute
			continue
		}
		remaining = append(remaining, m)
	}
	if openPRRoute == nil {
		return pendingRoutes, false, nil
	}

	nowTS := metav1.NewTime(now)
	pr := run.Status.PR
	commitSHA := strings.TrimSpace(pr.CommitSHA)

	repo := resolved.PrimaryRepo
	retrying := run.Status.PRMergeRetry != nil
	var (
		drv              forge.Forge
		forgeErr         error
		externalMergeSHA string
		externalHeadSHA  string
	)
	if repo != nil && pr.State != faberv1beta1.PullRequestStateClosed &&
		(retrying || pr.State != faberv1beta1.PullRequestStateMerged) {
		drv, forgeErr = r.buildForge(ctx, repo)
	}
	if retrying && forgeErr == nil && drv != nil {
		if info, getErr := drv.GetPullRequestInfo(ctx, int(pr.Number)); getErr == nil && info != nil {
			switch info.State {
			case faberv1beta1.PullRequestStateClosed:
				pr.State = info.State
			case faberv1beta1.PullRequestStateMerged:
				pr.State = info.State
				externalMergeSHA = strings.TrimSpace(info.MergeCommitSHA)
				externalHeadSHA = strings.TrimSpace(info.HeadSHA)
				if externalMergeSHA != "" {
					pr.CommitSHA = externalMergeSHA
				}
			}
		}
	}

	// Reuse the post-merge handoff when the PR was merged externally.
	if pr.State == faberv1beta1.PullRequestStateMerged {
		appendActionResultStatus(run, faberv1beta1.ActionResultStatus{
			ActionName: openPRRoute.Action.Name,
			Kind:       openPRRoute.Action.Kind,
			Status:     "succeeded",
			Target:     pr.URL,
			Message:    fmt.Sprintf("pull request #%d already merged externally", pr.Number),
			ExecutedAt: &nowTS,
		})
		// Verification can open a rollback PR, so verify only the approved head.
		if retrying && openPRRoute.Action.Rollback != nil {
			var skipReason string
			switch {
			case externalMergeSHA == "":
				skipReason = "the forge did not return the merge commit SHA"
			case commitSHA == "" || !strings.EqualFold(commitSHA, externalHeadSHA):
				skipReason = "the merged head could not be matched to the approved head"
			}
			if skipReason != "" {
				markPostMergeVerificationPending(run, openPRRoute, externalMergeSHA, &nowTS, "Post-merge verification skipped because "+skipReason)
				run.Status.Verification.State = faberv1beta1.VerificationStateSkipped
				return remaining, true, nil
			}
			commitSHA = externalMergeSHA
		}
		markPostMergeVerificationPending(run, openPRRoute, commitSHA, &nowTS, fmt.Sprintf("PR #%d merged externally, awaiting post-merge verification", pr.Number))
		return remaining, true, nil
	}
	if pr.State == faberv1beta1.PullRequestStateClosed {
		return remaining, true, fmt.Errorf("pull request #%d was closed without merge", pr.Number)
	}

	if retrying && !now.Before(run.Status.PRMergeRetry.StartedAt.Add(upgradeMergeRetryWindow)) {
		return remaining, true, fmt.Errorf("merge of approved PR #%d still blocked after 24 hours. The PR remains open for manual merge. Last refusal: %s", pr.Number, run.Status.Error)
	}

	if repo == nil {
		return remaining, true, errors.New("repository is required to merge approved pull request")
	}
	if forgeErr != nil {
		return remaining, true, fmt.Errorf("build forge for PR #%d merge: %w", pr.Number, forgeErr)
	}
	fc, ok := forge.AsClient(drv)
	if !ok {
		return remaining, true, fmt.Errorf("forge provider %q does not support PR merge operations", drv.Provider())
	}

	useAutoMerge := false
	if commitSHA != "" {
		checks, chkErr := fc.GetPRChecks(ctx, int(pr.Number), commitSHA)
		if chkErr != nil && !errors.Is(chkErr, forge.ErrUnsupported) {
			return remaining, true, fmt.Errorf("check CI status for PR #%d: %w", pr.Number, chkErr)
		}
		if checks != nil {
			switch checks.State {
			case forge.PRCheckStateFailing:
				return remaining, true, fmt.Errorf("refusing to merge PR #%d because CI checks are failing (%s)", pr.Number, checks.Summary)
			case forge.PRCheckStatePending:
				useAutoMerge = true
			}
		}
	}

	mergeReq := forge.AutoMergeRequest{
		PRNumber:     int(pr.Number),
		MergeMethod:  forge.MergeMethodSquash,
		ExpectedHead: commitSHA,
	}
	var (
		mergeRes *forge.AutoMergeResult
		mergeErr error
	)
	waitStillAllowed := cp == nil || cp.DecidedAt == nil || now.Sub(*cp.DecidedAt) < prMergeMaxWait
	if useAutoMerge {
		if retrying {
			return pendingRoutes, true, errPRMergeDeferred
		}
		mergeRes, mergeErr = fc.EnableAutoMerge(ctx, mergeReq)
		if mergeErr != nil && waitStillAllowed {
			// Repository may have allow_auto_merge disabled while CI checks are still running.
			// Defer and requeue instead of permanently failing an approved pull request.
			return pendingRoutes, true, fmt.Errorf("%w: PR #%d checks pending and auto-merge unavailable: %w", errPRMergeDeferred, pr.Number, mergeErr)
		}
	} else {
		mergeRes, mergeErr = fc.MergePR(ctx, mergeReq)
		if isBaseBranchModifiedMergeErr(mergeErr) {
			timer := time.NewTimer(prMergeBaseModifiedRetryDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
				mergeRes, mergeErr = fc.MergePR(ctx, mergeReq)
			}
		}
		if mergeErr != nil && strings.Contains(strings.ToLower(mergeErr.Error()), "squash") {
			fallbackReq := mergeReq
			fallbackReq.MergeMethod = forge.MergeMethodMerge
			if mRes, mErr := fc.MergePR(ctx, fallbackReq); mErr == nil {
				mergeRes = mRes
				mergeErr = nil
			}
		}
		if mergeErr != nil && (retrying || (errors.Is(mergeErr, forge.ErrMergeNotReady) && isDependencyUpgradeRun(run))) {
			return pendingRoutes, true, fmt.Errorf("merge approved PR #%d: %w", pr.Number, mergeErr)
		}
		if mergeErr != nil {
			// Fall back to forge auto-merge when direct merge is gated by
			// repository branch protection or merge queue rules.
			if amRes, amErr := fc.EnableAutoMerge(ctx, mergeReq); amErr == nil {
				mergeRes = amRes
				mergeErr = nil
				useAutoMerge = true
			} else if errors.Is(mergeErr, forge.ErrMergeNotReady) && waitStillAllowed {
				return pendingRoutes, true, fmt.Errorf("%w: PR #%d not yet mergeable (%w)", errPRMergeDeferred, pr.Number, mergeErr)
			}
		}
	}
	if mergeErr != nil {
		return remaining, true, fmt.Errorf("merge approved PR #%d: %w", pr.Number, mergeErr)
	}

	mergeOutcome := "merged"
	msg := fmt.Sprintf("pull request #%d merged after human approval by %s", pr.Number, cp.DecidedBy)
	if mergeRes != nil && mergeRes.Merged {
		pr.State = faberv1beta1.PullRequestStateMerged
		if sha := strings.TrimSpace(mergeRes.CommitSHA); sha != "" {
			pr.CommitSHA = sha
			commitSHA = sha
		}
	} else if useAutoMerge || (mergeRes != nil && mergeRes.Enabled) {
		mergeOutcome = "auto_merge_enabled"
		msg = fmt.Sprintf("pull request #%d auto-merge enabled after human approval by %s", pr.Number, cp.DecidedBy)
	}

	appendActionResultStatus(run, faberv1beta1.ActionResultStatus{
		ActionName: openPRRoute.Action.Name,
		Kind:       openPRRoute.Action.Kind,
		Status:     "succeeded",
		Target:     pr.URL,
		Message:    truncateTo(msg, 1024),
		ExecutedAt: &nowTS,
	})
	markPostMergeVerificationPending(run, openPRRoute, commitSHA, &nowTS, fmt.Sprintf("human-approved PR #%d (%s), awaiting post-merge verification", pr.Number, mergeOutcome))

	if logger != nil {
		logger.Info("approved open pull request merged",
			slog.Int("pr", int(pr.Number)),
			slog.String("decided_by", cp.DecidedBy),
			slog.String("status", mergeOutcome),
		)
	}
	return remaining, true, nil
}

func markPostMergeVerificationPending(
	run *faberv1beta1.AutomationRun,
	openPRRoute *MatchedPlaybookRoute,
	commitSHA string,
	nowTS *metav1.Time,
	message string,
) {
	if run == nil || openPRRoute == nil || openPRRoute.Action.Rollback == nil {
		return
	}
	var existingGatekeeper *faberv1beta1.AITLGatekeeperStatus
	if run.Status.Verification != nil {
		existingGatekeeper = run.Status.Verification.AITLGatekeeper
	}
	run.Status.Verification = &faberv1beta1.VerificationStatus{
		State:          faberv1beta1.VerificationStatePending,
		CheckedAt:      nowTS,
		CommitSHA:      commitSHA,
		Message:        truncateTo(message, 1024),
		AITLGatekeeper: existingGatekeeper,
	}
}

// HandlePRReviewApproval processes a forge PR review approval (from either a
// GitHub pull_request_review webhook or PRFeedbackSyncer polling). Only
// repository collaborators with write, maintain, or admin permissions who also
// satisfy any TrustPolicy.spec.approvers ACL may approve a WaitingApproval run.
func (r *AutomationRunReconciler) HandlePRReviewApproval(ctx context.Context, ev forge.PRApprovalEvent) (bool, error) {
	if r.Store == nil || r.Client == nil || ev.PRNumber <= 0 {
		return false, nil
	}
	reviewer := strings.TrimSpace(ev.Reviewer)
	if reviewer == "" {
		return false, nil
	}
	if state := strings.ToUpper(strings.TrimSpace(ev.State)); state != "" && state != "APPROVED" {
		return false, nil
	}

	filter := store.RunFilter{
		Phase:   string(faberv1beta1.RunPhaseWaitingApproval),
		PRState: string(faberv1beta1.PullRequestStateOpen),
		Limit:   100,
	}
	if ns := strings.TrimSpace(ev.Namespace); ns != "" {
		filter.Namespaces = []string{ns}
	}
	runs, err := r.Store.ListRuns(ctx, filter)
	if err != nil {
		return false, fmt.Errorf("list waiting approval runs: %w", err)
	}

	var matchedRun *store.Run
	for i := range runs {
		candidate := runs[i]
		if candidate.PRNumber != ev.PRNumber {
			continue
		}
		if headSHA := strings.TrimSpace(ev.HeadSHA); headSHA != "" && strings.TrimSpace(candidate.PRCommitSHA) != "" {
			if !strings.EqualFold(headSHA, strings.TrimSpace(candidate.PRCommitSHA)) {
				continue
			}
		}
		matchedRun = &candidate
		break
	}
	if matchedRun == nil {
		return false, nil
	}

	cp, err := r.Store.GetCheckpoint(ctx, matchedRun.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("get checkpoint for run %s: %w", matchedRun.ID, err)
	}
	if cp == nil || cp.Decision != store.ApprovalDecisionPending {
		return false, nil
	}

	var repo faberv1beta1.Repository
	if strings.TrimSpace(matchedRun.RepoName) == "" {
		return false, nil
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: matchedRun.Namespace, Name: matchedRun.RepoName}, &repo); err != nil {
		return false, fmt.Errorf("load repository %s/%s: %w", matchedRun.Namespace, matchedRun.RepoName, err)
	}
	ef := repo.Spec.EffectiveForge()
	if strings.TrimSpace(ev.RepoOwner) != "" && !strings.EqualFold(strings.TrimSpace(ev.RepoOwner), strings.TrimSpace(ef.Owner)) {
		return false, nil
	}
	if strings.TrimSpace(ev.RepoName) != "" && !strings.EqualFold(strings.TrimSpace(ev.RepoName), strings.TrimSpace(ef.Repo)) {
		return false, nil
	}

	// Enforce repository write/maintain/admin collaborator rights fail-closed.
	drv, err := r.buildForge(ctx, &repo)
	if err != nil {
		return false, fmt.Errorf("build forge for collaborator check: %w", err)
	}
	fc, ok := forge.AsClient(drv)
	if !ok {
		return false, fmt.Errorf("forge provider %q does not support collaborator permission checks", drv.Provider())
	}
	perm, err := fc.CheckCollaboratorPermission(ctx, reviewer)
	if err != nil {
		return false, fmt.Errorf("check collaborator permission for %q: %w", reviewer, err)
	}
	if !forge.CanTriggerCommand(perm) {
		r.logger().Warn("ignoring PR approval from unauthorized reviewer",
			slog.Int("pr", ev.PRNumber),
			slog.String("reviewer", reviewer),
			slog.String("permission", string(perm)),
		)
		return false, nil
	}

	actor := "github:" + reviewer
	acl := r.resolveAutomationApproverACL(ctx, matchedRun.Namespace, matchedRun.PolicyName)
	if acl.hasSubjects() && !acl.allows(reviewer, nil) && !acl.allows(actor, nil) {
		r.logger().Warn("ignoring PR approval blocked by TrustPolicy approver ACL",
			slog.Int("pr", ev.PRNumber),
			slog.String("reviewer", reviewer),
			slog.String("automation", matchedRun.PolicyName),
		)
		return false, nil
	}

	nowFn := r.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	comment := fmt.Sprintf("approved on PR #%d by %s (%s)", ev.PRNumber, reviewer, perm)
	if body := strings.TrimSpace(ev.Body); body != "" {
		comment = truncateTo(comment+": "+body, 512)
	}

	required := cp.RequiredApprovals
	if int(acl.MinApprovals) > required {
		required = int(acl.MinApprovals)
	}
	if required <= 1 {
		if _, err := r.Store.DecideCheckpoint(ctx, matchedRun.ID, store.ApprovalDecisionApproved, actor, comment, now); err != nil {
			if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, fmt.Errorf("decide checkpoint for PR #%d approval: %w", ev.PRNumber, err)
		}
	} else {
		_, _, err := r.Store.RecordApprovalVote(ctx, matchedRun.ID, store.ApprovalVote{
			Actor:     actor,
			Comment:   comment,
			DecidedAt: now,
		}, required)
		if err != nil {
			if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrAlreadyVoted) || errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return false, fmt.Errorf("record approval vote for PR #%d: %w", ev.PRNumber, err)
		}
	}

	if r.Audit != nil {
		r.Audit.Record(observability.AuditEvent{
			EventType: observability.AuditEventApprovalDecided,
			Namespace: matchedRun.Namespace,
			Policy:    matchedRun.PolicyName,
			RunID:     matchedRun.ID,
			Actor:     actor,
			Outcome:   string(store.ApprovalDecisionApproved),
			Reason:    comment,
			Details: map[string]any{
				"source":     "forge_pr_review",
				"prNumber":   ev.PRNumber,
				"permission": string(perm),
			},
		})
	}

	// Bump a lightweight annotation on the AutomationRun CR so controller-runtime
	// immediately reconciles WaitingApproval and executes the merge.
	if strings.TrimSpace(matchedRun.Name) != "" {
		var runCR faberv1beta1.AutomationRun
		if err := r.Get(ctx, types.NamespacedName{Namespace: matchedRun.Namespace, Name: matchedRun.Name}, &runCR); err == nil {
			patch := client.MergeFrom(runCR.DeepCopy())
			if runCR.Annotations == nil {
				runCR.Annotations = make(map[string]string)
			}
			runCR.Annotations[annotationPRApprovalWake] = now.Format(time.RFC3339Nano)
			if patchErr := r.Patch(ctx, &runCR, patch); patchErr != nil {
				r.logger().Warn("wake patch after PR approval failed",
					slog.String("run", runCR.Name),
					slog.Any("error", patchErr),
				)
			}
		}
	}
	return true, nil
}
