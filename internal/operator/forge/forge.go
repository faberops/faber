// Package forge provides the forge-agnostic Git hosting abstraction for faber
// across GitHub, GitLab, Forgejo and Gitea repositories.
package forge

import (
	"context"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// Attribution controls Co-authored-by commit trailers and PR/MR footer attribution.
type Attribution = forgetypes.Attribution

const (
	// DefaultAttributionName is the default Co-authored-by author name.
	DefaultAttributionName = forgetypes.DefaultAttributionName
	// DefaultAttributionEmail is the default Co-authored-by email address.
	DefaultAttributionEmail = forgetypes.DefaultAttributionEmail
)

// SyncPRRequest carries a validated diff, validation summary and run metadata
// to create or update a single open pull or merge request.
type SyncPRRequest = forgetypes.SyncPRRequest

// SyncPRResult returns the updated PullRequestStatus and Prometheus action label.
type SyncPRResult = forgetypes.SyncPRResult

// PRInfo holds the current state and head metadata of a pull or merge request.
type PRInfo = forgetypes.PRInfo

// PRReviewFeedback represents a normalized pull or merge request review or inline comment.
type PRReviewFeedback = forgetypes.PRReviewFeedback

// MergeMethod selects the merge strategy used by EnableAutoMerge and MergePR.
type MergeMethod = forgetypes.MergeMethod

const (
	// MergeMethodSquash squashes PR/MR commits into a single commit on merge.
	MergeMethodSquash = forgetypes.MergeMethodSquash
	// MergeMethodMerge creates a standard merge commit.
	MergeMethodMerge = forgetypes.MergeMethodMerge
	// MergeMethodRebase rebases PR/MR commits onto the base branch.
	MergeMethodRebase = forgetypes.MergeMethodRebase
)

// CreateIssueRequest specifies a forge issue to create or deduplicate by title.
type CreateIssueRequest = forgetypes.CreateIssueRequest

// IssueResult describes the created or deduplicated forge issue.
type IssueResult = forgetypes.IssueResult

// CommentOnPRRequest specifies a markdown comment to post on an existing PR/MR.
type CommentOnPRRequest = forgetypes.CommentOnPRRequest

// CommentResult describes a comment posted on an existing PR/MR.
type CommentResult = forgetypes.CommentResult

// PushToPRRequest specifies validated file changes to push onto an existing PR/MR head branch.
type PushToPRRequest = forgetypes.PushToPRRequest

// PRResult describes a commit pushed onto an existing PR/MR head branch.
type PRResult = forgetypes.PRResult

// AutoMergeRequest configures enabling auto-merge or directly merging an existing PR/MR.
type AutoMergeRequest = forgetypes.AutoMergeRequest

// AutoMergeResult summarizes the result of EnableAutoMerge or MergePR.
type AutoMergeResult = forgetypes.AutoMergeResult

// PRReviewRequest describes a structured pull request review to publish.
type PRReviewRequest = forgetypes.PRReviewRequest

// PRReviewComment describes one inline comment anchored to a diff line.
type PRReviewComment = forgetypes.PRReviewComment

// PRReviewResult describes a published pull request review.
type PRReviewResult = forgetypes.PRReviewResult

// ReviewEvent enumerates the review events a review_pr action may request.
type ReviewEvent = forgetypes.ReviewEvent

const (
	// ReviewEventComment posts the review without changing the merge decision.
	ReviewEventComment = forgetypes.ReviewEventComment
	// ReviewEventRequestChanges asks the author to update the pull request.
	ReviewEventRequestChanges = forgetypes.ReviewEventRequestChanges
	// ReviewEventApprove approves the pull request. TrustPolicy gates this event.
	ReviewEventApprove = forgetypes.ReviewEventApprove
)

// CommitStatusRequest describes a commit status to publish for a reviewed commit.
type CommitStatusRequest = forgetypes.CommitStatusRequest

// CommitStatusResult describes a published commit status.
type CommitStatusResult = forgetypes.CommitStatusResult

// PRCheckState represents the normalized aggregate CI check status for a PR head commit.
type PRCheckState = forgetypes.PRCheckState

const (
	// PRCheckStatePassing indicates all reported checks and commit statuses passed.
	PRCheckStatePassing = forgetypes.PRCheckStatePassing
	// PRCheckStatePending indicates one or more checks are queued or in progress and none failed.
	PRCheckStatePending = forgetypes.PRCheckStatePending
	// PRCheckStateFailing indicates at least one check or commit status failed, errored, or was cancelled.
	PRCheckStateFailing = forgetypes.PRCheckStateFailing
)

// PRCheckSummary describes one individual CI check run, pipeline job, or commit status.
type PRCheckSummary = forgetypes.PRCheckSummary

// PRChecksResult summarizes the aggregate CI status and individual check summaries
// for a pull or merge request head commit SHA.
type PRChecksResult = forgetypes.PRChecksResult

// RevertPRRequest specifies an idempotent revert pull or merge request reversing a merged PR.
type RevertPRRequest = forgetypes.RevertPRRequest

// RevertPRResult describes the created or deduplicated revert pull or merge request.
type RevertPRResult = forgetypes.RevertPRResult

// CommitStatusState enumerates the commit status states published by a review.
type CommitStatusState = forgetypes.CommitStatusState

const (
	// CommitStatusStatePending marks a review that is still running.
	CommitStatusStatePending = forgetypes.CommitStatusStatePending
	// CommitStatusStateSuccess marks a review that found no blocking issue.
	CommitStatusStateSuccess = forgetypes.CommitStatusStateSuccess
	// CommitStatusStateFailure marks a review that found a blocking issue.
	CommitStatusStateFailure = forgetypes.CommitStatusStateFailure
	// CommitStatusStateError marks a review that could not be completed.
	CommitStatusStateError = forgetypes.CommitStatusStateError
)

// CollaboratorPermission enumerates the repository permission levels a user may hold.
type CollaboratorPermission = forgetypes.CollaboratorPermission

const (
	// CollaboratorPermissionNone means the user has no repository access.
	CollaboratorPermissionNone = forgetypes.CollaboratorPermissionNone
	// CollaboratorPermissionRead means the user may read repository content.
	CollaboratorPermissionRead = forgetypes.CollaboratorPermissionRead
	// CollaboratorPermissionTriage means the user may triage issues and pull requests.
	CollaboratorPermissionTriage = forgetypes.CollaboratorPermissionTriage
	// CollaboratorPermissionWrite means the user may push to repository branches.
	CollaboratorPermissionWrite = forgetypes.CollaboratorPermissionWrite
	// CollaboratorPermissionMaintain means the user may manage the repository.
	CollaboratorPermissionMaintain = forgetypes.CollaboratorPermissionMaintain
	// CollaboratorPermissionAdmin means the user has full repository control.
	CollaboratorPermissionAdmin = forgetypes.CollaboratorPermissionAdmin
)

// ErrUnsupported marks a forge operation that the target provider cannot perform.
var ErrUnsupported = forgetypes.ErrUnsupported

// ErrMergeNotReady marks a transient PR merge refusal (for example HTTP 405/409
// while checks are pending or GitHub is computing mergeability).
var ErrMergeNotReady = forgetypes.ErrMergeNotReady

// CanTriggerCommand reports whether a permission level may trigger a command
// driven run. Only write, maintain and admin qualify. Unknown levels fail closed.
func CanTriggerCommand(p CollaboratorPermission) bool {
	return forgetypes.CanTriggerCommand(p)
}

// Forge defines the unified Git hosting operations used by the controller,
// Tier 1 sandbox bundle loader, PR sink, feedback syncer and stale PR cleanup.
type Forge interface {
	Provider() faberv1beta1.ForgeProvider
	FetchRepoBundle(ctx context.Context, ref string, commitPaths []string) (*sandbox.RepoBundle, error)
	SyncPullRequest(ctx context.Context, req SyncPRRequest) (*SyncPRResult, error)
	GetPullRequestInfo(ctx context.Context, prNumber int) (*PRInfo, error)
	ListPullRequestReviews(ctx context.Context, prNumber int) ([]PRReviewFeedback, error)
	ListPullRequestReviewComments(ctx context.Context, prNumber int) ([]PRReviewFeedback, error)
	ClosePullRequestWithComment(ctx context.Context, prNumber int, comment string) error
}

// CloseAbandonedUpgradePR closes an open upgrade PR without deleting its branch.
func CloseAbandonedUpgradePR(ctx context.Context, drv Forge, pr *faberv1beta1.PullRequestStatus, reason string) error {
	info, err := drv.GetPullRequestInfo(ctx, int(pr.Number))
	if err != nil {
		return err
	}
	if info != nil && (info.State == faberv1beta1.PullRequestStateClosed || info.State == faberv1beta1.PullRequestStateMerged) {
		pr.State = info.State
		return nil
	}
	if err := drv.ClosePullRequestWithComment(ctx, int(pr.Number), "Faber is closing this upgrade PR because the run ended: "+reason+"."); err != nil {
		return err
	}
	pr.State = faberv1beta1.PullRequestStateClosed
	return nil
}

// Client extends Forge with v1.4.0 write action operations (issue creation,
// PR commenting, author-guarded push-to-PR, auto-merge and direct merge) implemented
// across GitHub, GitLab, Gitea and Forgejo, plus the v2.1 review primitives
// (structured pull request reviews, commit statuses and collaborator permissions).
type Client interface {
	Forge
	CreateIssue(ctx context.Context, req CreateIssueRequest) (*IssueResult, error)
	CommentOnPR(ctx context.Context, req CommentOnPRRequest) (*CommentResult, error)
	PushToPR(ctx context.Context, req PushToPRRequest) (*PRResult, error)
	EnableAutoMerge(ctx context.Context, req AutoMergeRequest) (*AutoMergeResult, error)
	MergePR(ctx context.Context, req AutoMergeRequest) (*AutoMergeResult, error)
	CreatePRReview(ctx context.Context, req PRReviewRequest) (*PRReviewResult, error)
	SetCommitStatus(ctx context.Context, req CommitStatusRequest) (*CommitStatusResult, error)
	CheckCollaboratorPermission(ctx context.Context, username string) (CollaboratorPermission, error)
	GetPRChecks(ctx context.Context, prNumber int, headSHA string) (*PRChecksResult, error)
	CreateRevertPR(ctx context.Context, req RevertPRRequest) (*RevertPRResult, error)
}

// PRAnswerFinder checks for a marker from an interrupted pull request answer.
// A false result means the relevant review or comment pages were exhausted.
type PRAnswerFinder interface {
	FindPRAnswer(ctx context.Context, prNumber int, marker string, review bool) (bool, error)
}

// PRCommentReviewDelivery supports recovery when a forge publishes a single
// COMMENT review as several separate writes.
type PRCommentReviewDelivery interface {
	DeliverPRCommentReview(ctx context.Context, req PRReviewRequest, marker string, recovering bool) (result *PRReviewResult, alreadyDelivered bool, err error)
}

// FileReader is an optional capability implemented by forge drivers that can fetch
// a single repository file at a ref without downloading a full repository archive.
type FileReader interface {
	FetchFile(ctx context.Context, ref, path string) ([]byte, bool, error)
}

// PRDiffProvider is an optional capability implemented by forge drivers that can
// fetch the unified diff for a pull request so PR review sandboxes receive the
// exact base..head changes without guessing from snapshot git history.
type PRDiffProvider interface {
	GetPullRequestDiff(ctx context.Context, prNumber int) (string, error)
}

// ReactionTargetKind identifies the forge object that receives an acknowledgement reaction.
type ReactionTargetKind = forgetypes.ReactionTargetKind

const (
	// ReactionTargetIssue targets an issue or pull request by number.
	ReactionTargetIssue = forgetypes.ReactionTargetIssue
	// ReactionTargetIssueComment targets an issue or pull request conversation comment by ID.
	ReactionTargetIssueComment = forgetypes.ReactionTargetIssueComment
	// ReactionTargetPRReviewComment targets a pull request inline review comment by ID.
	ReactionTargetPRReviewComment = forgetypes.ReactionTargetPRReviewComment
)

// Reaction identifies a supported forge reaction content value.
type Reaction = forgetypes.Reaction

const (
	// ReactionEyes acknowledges that Faber started processing the trigger.
	ReactionEyes = forgetypes.ReactionEyes
	// ReactionRocket indicates Faber opened or updated a pull request.
	ReactionRocket = forgetypes.ReactionRocket
	// ReactionThumbsUp indicates Faber finished with nothing to change.
	ReactionThumbsUp = forgetypes.ReactionThumbsUp
	// ReactionConfused indicates Faber failed to complete the run.
	ReactionConfused = forgetypes.ReactionConfused
)

// AddReactionRequest specifies a reaction to add on a forge issue or comment.
type AddReactionRequest = forgetypes.AddReactionRequest

// ReactionClient is an optional capability implemented by forge drivers that support
// adding reactions to issues, pull requests, and comments.
type ReactionClient interface {
	AddReaction(ctx context.Context, req AddReactionRequest) error
}

// AsReactionClient narrows a Forge to ReactionClient when supported by the underlying driver.
func AsReactionClient(f Forge) (ReactionClient, bool) {
	if f == nil {
		return nil, false
	}
	rc, ok := f.(ReactionClient)
	return rc, ok
}

// AsClient narrows a Forge to Client when supported by the underlying driver.
func AsClient(f Forge) (Client, bool) {
	if f == nil {
		return nil, false
	}
	fc, ok := f.(Client)
	return fc, ok
}

// DeterministicBranchName builds <branchPrefix><policy>/<sanitized-key> and
// refuses targeting defaultBranch, main or master.
func DeterministicBranchName(branchPrefix, policyName, dedupeKey, defaultBranch string) (string, error) {
	return forgetypes.DeterministicBranchName(branchPrefix, policyName, dedupeKey, defaultBranch)
}

// NormalizeBranchPrefix returns a trimmed branch prefix guaranteed to end with "/".
func NormalizeBranchPrefix(raw string) string {
	return forgetypes.NormalizeBranchPrefix(raw)
}
