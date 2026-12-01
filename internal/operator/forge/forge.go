// Package forge provides the forge-agnostic Git hosting abstraction for faber
// across GitHub, GitLab, Forgejo and Gitea repositories.
package forge

import (
	"context"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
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

// Forge defines the unified Git hosting operations used by the controller,
// Tier 1 sandbox bundle loader, PR sink, feedback syncer and stale PR cleanup.
type Forge interface {
	Provider() faberv1alpha1.ForgeProvider
	FetchRepoBundle(ctx context.Context, ref string, commitPaths []string) (*sandbox.RepoBundle, error)
	SyncPullRequest(ctx context.Context, req SyncPRRequest) (*SyncPRResult, error)
	GetPullRequestInfo(ctx context.Context, prNumber int) (*PRInfo, error)
	ListPullRequestReviews(ctx context.Context, prNumber int) ([]PRReviewFeedback, error)
	ListPullRequestReviewComments(ctx context.Context, prNumber int) ([]PRReviewFeedback, error)
	ClosePullRequestWithComment(ctx context.Context, prNumber int, comment string) error
}

// Client extends Forge with v1.4.0 write action operations (issue creation,
// PR commenting, author-guarded push-to-PR, auto-merge and direct merge) implemented
// across GitHub, GitLab, Gitea and Forgejo.
type Client interface {
	Forge
	CreateIssue(ctx context.Context, req CreateIssueRequest) (*IssueResult, error)
	CommentOnPR(ctx context.Context, req CommentOnPRRequest) (*CommentResult, error)
	PushToPR(ctx context.Context, req PushToPRRequest) (*PRResult, error)
	EnableAutoMerge(ctx context.Context, req AutoMergeRequest) (*AutoMergeResult, error)
	MergePR(ctx context.Context, req AutoMergeRequest) (*AutoMergeResult, error)
}

// FileReader is an optional capability implemented by forge drivers that can fetch
// a single repository file at a ref without downloading a full repository archive.
type FileReader interface {
	FetchFile(ctx context.Context, ref, path string) ([]byte, bool, error)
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

// ValidateTargetBranch rejects empty, malformed or default branch targets.
func ValidateTargetBranch(branch, defaultBranch string) error {
	return forgetypes.ValidateTargetBranch(branch, defaultBranch)
}

// NormalizeBranchPrefix returns a trimmed branch prefix guaranteed to end with "/".
func NormalizeBranchPrefix(raw string) string {
	return forgetypes.NormalizeBranchPrefix(raw)
}

// BuildPRBody renders structured evidence, changed files, validation summary
// and optional suggestedRule proposal for a pull or merge request.
func BuildPRBody(req SyncPRRequest) string {
	return forgetypes.BuildPRBody(req)
}

// SanitizeError strips URL query parameters, userinfo and any provided secrets
// from an error string before logging or status reporting.
func SanitizeError(err error, secrets ...string) error {
	return forgetypes.SanitizeError(err, secrets...)
}
