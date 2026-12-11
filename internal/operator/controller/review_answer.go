package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/action"
	"github.com/faberops/faber/internal/operator/effective"
	"github.com/faberops/faber/internal/operator/forge"
	"github.com/faberops/faber/internal/operator/trust"
)

func namedReviewAction(pb *faberv1beta1.Playbook, name string) *faberv1beta1.PlaybookAction {
	for i := range pb.Spec.Actions {
		act := &pb.Spec.Actions[i]
		if act.Kind == faberv1beta1.ActionKindReviewPR && act.Name == name {
			return act
		}
	}
	return nil
}

func selectReviewAnswerAction(pb *faberv1beta1.Playbook, auto *faberv1beta1.Automation, run *faberv1beta1.AutomationRun) *faberv1beta1.PlaybookAction {
	// The model output and webhook payload cannot select a review action.
	if name := strings.TrimSpace(auto.Spec.Parameters["reviewAction"]); name != "" {
		return namedReviewAction(pb, name)
	}

	var name string
	for _, result := range run.Status.ActionResults {
		if result.Kind != faberv1beta1.ActionKindReviewPR {
			continue
		}
		if name != "" && name != result.ActionName {
			return nil
		}
		name = result.ActionName
	}
	if name != "" {
		return namedReviewAction(pb, name)
	}

	for _, route := range pb.Spec.Routes {
		candidate := strings.TrimSpace(route.Action)
		if namedReviewAction(pb, candidate) == nil {
			continue
		}
		if name != "" && name != candidate {
			return nil
		}
		name = candidate
	}
	if name != "" {
		return namedReviewAction(pb, name)
	}

	var only *faberv1beta1.PlaybookAction
	for i := range pb.Spec.Actions {
		act := &pb.Spec.Actions[i]
		if act.Kind != faberv1beta1.ActionKindReviewPR {
			continue
		}
		if only != nil {
			return nil
		}
		only = act
	}
	return only
}

// bindNoFindingsAnswer records the verdict and action in the same status write
// as the terminal phase. Subsequent attempts do not trust metadata to set either.
func bindNoFindingsAnswer(opts routeDispatchOptions) {
	run := opts.Run
	pr, sha := reviewAnswerTarget(run)
	if run.Spec.DryRun || (pr <= 0 && sha == "") || !isTerminalNoopReviewOutcome(opts.Output, opts.MatchedRoutes) {
		return
	}
	if act := selectReviewAnswerAction(opts.Resolved.Playbook, opts.Resolved.Automation, run); act != nil {
		req := buildReviewPRActionRequest(*act, parseJSONMap(opts.Output), reviewAnswerInput(run), opts, "", nil)
		destructive, _ := action.DetectDestructiveOrSensitiveDiff(*req)
		run.Status.ReviewAnswer = &faberv1beta1.ReviewAnswerStatus{
			PlaybookName:     opts.Resolved.Playbook.Name,
			ActionName:       act.Name,
			NoFindings:       true,
			BlockApproval:    destructive || (opts.VerifierRan && !opts.VerifierApproved),
			VerifierApproved: opts.VerifierRan && opts.VerifierApproved,
		}
	}
}

// bindFailedReviewAnswer preserves intent even if loading the action or its
// policy must be retried after the phase is persisted.
func bindFailedReviewAnswer(run *faberv1beta1.AutomationRun, pb *faberv1beta1.Playbook, auto *faberv1beta1.Automation) {
	pr, sha := reviewAnswerTarget(run)
	if run.Spec.DryRun || (pr <= 0 && sha == "") {
		return
	}
	state := &faberv1beta1.ReviewAnswerStatus{}
	if pb != nil && auto != nil {
		act := selectReviewAnswerAction(pb, auto, run)
		if act == nil {
			return
		}
		state.PlaybookName = pb.Name
		state.ActionName = act.Name
	}
	run.Status.ReviewAnswer = state
}

func reviewAnswerInput(run *faberv1beta1.AutomationRun) map[string]any {
	if run.Spec.Input == nil {
		return nil
	}
	return parseJSONMap(run.Spec.Input.Raw)
}

func reviewAnswerTarget(run *faberv1beta1.AutomationRun) (int, string) {
	input := reviewAnswerInput(run)
	return extractPRNumber(nil, input, run), extractPRHeadSHA(nil, input, run)
}

func (r *AutomationRunReconciler) reconcileReviewAnswer(ctx context.Context, run *faberv1beta1.AutomationRun) error {
	state := run.Status.ReviewAnswer
	if state == nil || state.Complete || run.Spec.DryRun {
		return nil
	}
	failed := run.Status.Phase == faberv1beta1.RunPhaseFailed
	noop := run.Status.Phase == faberv1beta1.RunPhaseSucceeded && state.NoFindings
	if (!failed && !noop) || state.NoFindings != noop {
		return nil
	}
	pr, sha := reviewAnswerTarget(run)
	if pr <= 0 && sha == "" {
		return nil
	}

	paused, _, err := r.checkSystemPaused(ctx)
	if err != nil {
		return err
	}
	if paused {
		state.Complete = true
		return r.Status().Update(ctx, run)
	}
	var auto faberv1beta1.Automation
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.AutomationRef.Name}, &auto); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	pb, err := loadAutomationPlaybook(ctx, r.Client, &auto)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	var reviewAct *faberv1beta1.PlaybookAction
	if state.ActionName != "" {
		if state.PlaybookName != pb.Name {
			return nil
		}
		reviewAct = namedReviewAction(pb, state.ActionName)
	} else if failed {
		reviewAct = selectReviewAnswerAction(pb, &auto, run)
	}
	if reviewAct == nil || len(auto.Spec.RepositoryRefs) == 0 {
		return nil
	}
	tp, err := trust.SelectMatchingPolicyForAutomation(ctx, r.Client, &auto)
	if err != nil {
		return err
	}
	if tp != nil && tp.Spec.KillSwitch {
		state.Complete = true
		return r.Status().Update(ctx, run)
	}

	var repo faberv1beta1.Repository
	if err := r.Get(ctx, types.NamespacedName{Namespace: auto.Namespace, Name: auto.Spec.RepositoryRefs[0].Name}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	var opts routeDispatchOptions
	if noop {
		if run.Status.Output == nil {
			return nil
		}
		opts = routeDispatchOptions{
			Run:              run,
			Resolved:         &ResolvedAutomation{Automation: &auto, Playbook: pb, PrimaryRepo: &repo, TrustPolicy: tp},
			Output:           run.Status.Output.Raw,
			VerifierRan:      state.VerifierApproved,
			VerifierApproved: state.VerifierApproved,
		}
		matchedRoutes, err := EvaluateMatchingRoutes(r.CEL, pb, opts.Output)
		if err != nil {
			return err
		}
		if !isTerminalNoopReviewOutcome(opts.Output, matchedRoutes) {
			return nil
		}
	}

	if state.ActionName == "" {
		// Bind a failure whose Playbook could not be resolved before the
		// terminal transition. Persist the selection before any forge write.
		state.PlaybookName = pb.Name
		state.ActionName = reviewAct.Name
		if err := r.Status().Update(ctx, run); err != nil {
			return err
		}
		state = run.Status.ReviewAnswer
	}

	drv, err := r.buildForge(ctx, &repo)
	if err != nil {
		return err
	}
	fc, ok := forge.AsClient(drv)
	if !ok {
		return errors.New("forge cannot deliver pull request review answers")
	}
	if sha == "" && pr > 0 {
		info, err := fc.GetPullRequestInfo(ctx, pr)
		if err != nil {
			return err
		}
		if info == nil || strings.TrimSpace(info.HeadSHA) == "" {
			return fmt.Errorf("missing head commit for pull request %d", pr)
		}
		sha = strings.TrimSpace(info.HeadSHA)
	}

	router := action.NewRouter(action.RouterConfig{Forge: fc, ReviewAnswers: r.reviewAnswerStore(), Now: r.Now})
	before := *state
	if noop {
		err = r.publishReviewPRNoFindings(ctx, router, opts, reviewAct, pr, sha, state)
	} else {
		var result *action.ReviewPRFailureResult
		result, err = router.PublishReviewPRFailure(ctx, action.ReviewPRFailureRequest{
			RepoKey:             reviewPRRepoKey(&repo),
			PRNumber:            pr,
			CommitSHA:           sha,
			CommitStatusContext: reviewAct.ReviewPR.EffectiveCommitStatusContext(),
			Reason:              run.Status.Error,
			FromCommentCommand:  hasPRCommandAnnotation(run),
			SkipCommitStatus:    state.StatusPosted,
			SkipComment:         state.ReviewPosted,
			Attribution:         ResolveAttribution(r.Attribution, &repo),
		})
		if result != nil {
			state.StatusPosted = state.StatusPosted || result.CommitStatus != nil
			state.ReviewPosted = state.ReviewPosted || result.Comment != nil || result.CommentSkippedDuplicate
		}
	}
	state.Complete = err == nil
	if before != *state {
		return errors.Join(err, r.Status().Update(ctx, run))
	}
	return err
}

func (r *AutomationRunReconciler) publishReviewPRNoFindings(
	ctx context.Context,
	router *action.Router,
	opts routeDispatchOptions,
	act *faberv1beta1.PlaybookAction,
	pr int,
	sha string,
	state *faberv1beta1.ReviewAnswerStatus,
) error {
	req, err := r.buildActionDispatchRequest(ctx, MatchedPlaybookRoute{Action: *act}, opts, false)
	if err != nil {
		return err
	}
	req.ReviewPR.NoFindings = true
	req.ReviewPR.FromCommentCommand = hasPRCommandAnnotation(opts.Run)
	req.ReviewPR.PRNumber = pr
	req.ReviewPR.CommitSHA = sha
	req.ReviewPR.SkipCommitStatus = state.StatusPosted
	req.ReviewPR.SkipReview = state.ReviewPosted
	req.ReviewPR.DestructiveDiff = req.ReviewPR.DestructiveDiff || state.BlockApproval
	output := parseJSONMap(opts.Output)
	if reason := firstNonEmptyString(stringFromMap(output, "summary"), stringFromMap(output, "reason"), stringFromMap(output, "message")); reason != "" {
		req.ReviewPR.Summary = reason
	}

	result, err := router.Dispatch(ctx, req)
	if result != nil && result.ReviewResult != nil {
		state.StatusPosted = state.StatusPosted || result.ReviewResult.CommitStatus != nil
		state.ReviewPosted = state.ReviewPosted || result.ReviewResult.Review != nil || result.ReviewResult.CommentSkippedDuplicate
	}
	if errors.Is(err, effective.ErrSecretScanFailed) {
		appendActionResultStatus(opts.Run, result.Status)
		return nil
	}
	if err == nil && result != nil {
		appendActionResultStatus(opts.Run, result.Status)
	}
	return err
}
