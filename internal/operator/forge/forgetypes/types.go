// Package forgetypes defines shared request, response and helper types used by
// internal/operator/forge and its concrete forge provider drivers.
package forgetypes

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

const (
	// DefaultBranchPrefix is the default branch prefix for automated PR/MR branches.
	DefaultBranchPrefix = "faber/"
	// MaxPRTitleLength caps normalized pull and merge request titles at 100 ASCII characters.
	MaxPRTitleLength = 100
	// DefaultBaseBranch is the fallback base branch when none is configured.
	DefaultBaseBranch = "main"
	// MaxArchiveDownloadBytes caps repository archive downloads at 64 MiB.
	MaxArchiveDownloadBytes = 64 * 1024 * 1024
	// DefaultCommitLogLimit is the default number of commits fetched per path for Layer 2 history.
	DefaultCommitLogLimit = 10
	// DefaultHTTPTimeout bounds HTTP requests made by forge drivers when no timeout is configured.
	DefaultHTTPTimeout = 60 * time.Second
	// ReviewPageSize is the per-page size for review and discussion listing calls.
	ReviewPageSize = 100
	// MaxReviewPages caps pagination depth when listing reviews or discussions.
	MaxReviewPages = 5
	// DefaultAttributionName is the default Co-authored-by author name.
	DefaultAttributionName = "FaberOps"
	// DefaultAttributionEmail is the default Co-authored-by email address.
	DefaultAttributionEmail = "noreply@faberops.dev"
	// PRFooterAttribution is the markdown footer appended to PR or MR descriptions when attribution is enabled.
	PRFooterAttribution = "---\n*Automated by [FaberOps](https://faberops.dev)*"
)

// Attribution controls Co-authored-by commit trailers and PR/MR footer attribution.
type Attribution struct {
	Enabled bool
	Name    string
	Email   string
}

// ErrUnsupported marks a forge operation that the target provider cannot perform.
var ErrUnsupported = errors.New("forge: operation is not supported by this provider")

// ErrMergeNotReady marks a transient PR merge refusal (for example HTTP 405/409
// while checks are pending, branch protection is settling, or mergeability is computing).
var ErrMergeNotReady = errors.New("forge: pull request is not yet mergeable")

// UnsupportedError describes a forge operation that the target provider cannot perform.
type UnsupportedError struct {
	// Provider names the forge provider that rejected the operation.
	Provider string
	// Operation names the unsupported operation.
	Operation string
}

// Error implements the error interface.
func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("forge: %s does not support %s", e.Provider, e.Operation)
}

// Is reports whether the target is ErrUnsupported.
func (e *UnsupportedError) Is(target error) bool {
	return target == ErrUnsupported
}

// NewUnsupportedError builds an UnsupportedError for a provider and operation.
func NewUnsupportedError(provider, operation string) error {
	return &UnsupportedError{Provider: provider, Operation: operation}
}

// ReviewEvent enumerates the review events a review_pr action may request.
// Approval and change request events stay gated by TrustPolicy.
type ReviewEvent string

const (
	// ReviewEventComment posts the review without changing the merge decision.
	ReviewEventComment ReviewEvent = "COMMENT"
	// ReviewEventRequestChanges asks the author to update the pull request.
	ReviewEventRequestChanges ReviewEvent = "REQUEST_CHANGES"
	// ReviewEventApprove approves the pull request. TrustPolicy gates this event.
	ReviewEventApprove ReviewEvent = "APPROVE"
)

const (
	// ReviewSideLeft anchors an inline comment to the removed side of a diff.
	ReviewSideLeft = "LEFT"
	// ReviewSideRight anchors an inline comment to the added side of a diff.
	ReviewSideRight = "RIGHT"
)

// CommitStatusState enumerates the commit status states published by a review.
type CommitStatusState string

const (
	// CommitStatusStatePending marks a review that is still running.
	CommitStatusStatePending CommitStatusState = "pending"
	// CommitStatusStateSuccess marks a review that found no blocking issue.
	CommitStatusStateSuccess CommitStatusState = "success"
	// CommitStatusStateFailure marks a review that found a blocking issue.
	CommitStatusStateFailure CommitStatusState = "failure"
	// CommitStatusStateError marks a review that could not be completed.
	CommitStatusStateError CommitStatusState = "error"
)

// CollaboratorPermission enumerates the repository permission levels a user may hold.
type CollaboratorPermission string

const (
	// CollaboratorPermissionNone means the user has no repository access.
	CollaboratorPermissionNone CollaboratorPermission = "none"
	// CollaboratorPermissionRead means the user may read repository content.
	CollaboratorPermissionRead CollaboratorPermission = "read"
	// CollaboratorPermissionTriage means the user may triage issues and pull requests.
	CollaboratorPermissionTriage CollaboratorPermission = "triage"
	// CollaboratorPermissionWrite means the user may push to repository branches.
	CollaboratorPermissionWrite CollaboratorPermission = "write"
	// CollaboratorPermissionMaintain means the user may manage the repository.
	CollaboratorPermissionMaintain CollaboratorPermission = "maintain"
	// CollaboratorPermissionAdmin means the user has full repository control.
	CollaboratorPermissionAdmin CollaboratorPermission = "admin"
)

// PRReviewComment describes one inline comment anchored to a diff line.
type PRReviewComment struct {
	// Path is the repository relative file path the comment anchors to.
	Path string
	// StartLine is an optional 1-based starting line for multi-line inline comments
	// and multi-line code suggestions (must be strictly less than Line).
	StartLine int
	// StartSide is the optional diff side for StartLine (LEFT or RIGHT). Defaults to Side.
	StartSide string
	// Line is the 1-based diff line the comment anchors to (or end line for multi-line comments).
	Line int
	// Side is the diff side the comment anchors to (LEFT or RIGHT). Defaults to RIGHT.
	Side string
	// Body is the markdown body of the comment.
	Body string
	// Suggestion holds an optional replacement snippet rendered as a suggestion block.
	Suggestion string
}

// PRReviewRequest describes a structured pull request review to publish.
type PRReviewRequest struct {
	// PRNumber is the pull or merge request number.
	PRNumber int
	// CommitSHA is the reviewed head commit SHA.
	CommitSHA string
	// Body is the markdown summary of the review.
	Body string
	// Event selects the review event. Defaults to COMMENT.
	Event ReviewEvent
	// Comments holds the inline comments of the review.
	Comments []PRReviewComment
}

// PRReviewResult describes a published pull request review.
type PRReviewResult struct {
	// ID is the forge review identifier.
	ID int64
	// URL is the HTML URL of the published review.
	URL string
	// Event is the review event that was published.
	Event ReviewEvent
}

// CommitStatusRequest describes a commit status to publish for a reviewed commit.
type CommitStatusRequest struct {
	// SHA is the commit SHA the status belongs to.
	SHA string
	// Context is the status context name, for example faber/review.
	Context string
	// State is the published status state.
	State CommitStatusState
	// Description is the short status description. It is truncated to 140 characters.
	Description string
	// TargetURL optionally links the status to a detail page.
	TargetURL string
}

// CommitStatusResult describes a published commit status.
type CommitStatusResult struct {
	// ID is the forge status identifier.
	ID int64
	// URL is the HTML URL of the published status.
	URL string
	// State is the published status state.
	State CommitStatusState
}

// PRCheckState represents the normalized aggregate CI check status for a PR head commit.
type PRCheckState string

const (
	// PRCheckStatePassing indicates all reported checks and commit statuses passed.
	PRCheckStatePassing PRCheckState = "passing"
	// PRCheckStatePending indicates one or more checks are queued or in progress and none failed.
	PRCheckStatePending PRCheckState = "pending"
	// PRCheckStateFailing indicates at least one check or commit status failed, errored, or was cancelled.
	PRCheckStateFailing PRCheckState = "failing"
)

// PRCheckSummary describes one individual CI check run, pipeline job, or commit status.
type PRCheckSummary struct {
	Name        string       `json:"name"`
	State       PRCheckState `json:"state"`
	Conclusion  string       `json:"conclusion,omitempty"`
	DetailsURL  string       `json:"detailsUrl,omitempty"`
	Description string       `json:"description,omitempty"`
}

// PRChecksResult summarizes the aggregate CI status and individual check summaries
// for a pull or merge request head commit SHA.
type PRChecksResult struct {
	PRNumber int32            `json:"prNumber,omitempty"`
	HeadSHA  string           `json:"headSha"`
	State    PRCheckState     `json:"state"`
	Checks   []PRCheckSummary `json:"checks,omitempty"`
	Summary  string           `json:"summary,omitempty"`
}

// RevertPRRequest specifies an idempotent revert pull or merge request reversing a
// merged pull request after post-merge verification detects a regression.
type RevertPRRequest struct {
	PRNumber            int
	MergeCommitSHA      string
	DefaultBranch       string
	Branch              string
	Title               string
	Reason              string
	FailureLogs         string
	QuarantinedVersions []string
	RunID               string
	PolicyName          string
	Labels              []string
	Attribution         *Attribution
	RevertDiff          *sandbox.DiffResult
}

// RevertPRResult describes the created or deduplicated revert pull or merge request.
type RevertPRResult struct {
	Number       int32
	URL          string
	Branch       string
	CommitSHA    string
	Verified     bool
	Deduplicated bool
}

// DeterministicRevertBranchName builds the deterministic revert branch name
// faber/revert/pr-<num> and validates it against defaultBranch, main, and master.
func DeterministicRevertBranchName(prNumber int, defaultBranch string) (string, error) {
	if prNumber <= 0 {
		return "", errors.New("forge: pull request number must be positive for revert branch")
	}
	branch := fmt.Sprintf("faber/revert/pr-%d", prNumber)
	if err := ValidateTargetBranch(branch, defaultBranch); err != nil {
		return "", err
	}
	return branch, nil
}

// AggregatePRCheckState computes the aggregate CI state across checks:
// any failing check -> failing; else any pending check -> pending; else passing.
func AggregatePRCheckState(checks []PRCheckSummary) PRCheckState {
	hasPending := false
	for _, chk := range checks {
		switch chk.State {
		case PRCheckStateFailing:
			return PRCheckStateFailing
		case PRCheckStatePending:
			hasPending = true
		}
	}
	if hasPending {
		return PRCheckStatePending
	}
	return PRCheckStatePassing
}

// FormatPRChecksSummary builds a compact human-readable summary of aggregate check counts.
func FormatPRChecksSummary(state PRCheckState, checks []PRCheckSummary) string {
	if len(checks) == 0 {
		return fmt.Sprintf("%s (0 checks reported)", state)
	}
	var pass, pend, fail int
	for _, chk := range checks {
		switch chk.State {
		case PRCheckStateFailing:
			fail++
		case PRCheckStatePending:
			pend++
		default:
			pass++
		}
	}
	return fmt.Sprintf("%s (%d passing, %d pending, %d failing)", state, pass, pend, fail)
}

// FormatRevertPRTitle builds a clean conventional revert PR title:
// "revert(<short-scope>): undo PR #<num> (<short reason>)" capped at 100 ASCII characters.
func FormatRevertPRTitle(scope string, prNumber int, reason string) string {
	cleanScope := sanitizeTitleScope(scope)
	if cleanScope == "" {
		cleanScope = "faber"
	}
	base := fmt.Sprintf("revert(%s): undo PR #%d", cleanScope, prNumber)
	shortReason := extractShortRevertReason(reason)
	if shortReason == "" {
		return capTitleLength(base, MaxPRTitleLength)
	}
	// Reserve space for " (" and ")".
	budget := MaxPRTitleLength - len(base) - 3
	if budget < 8 {
		return capTitleLength(base, MaxPRTitleLength)
	}
	shortReason = capTitleLength(shortReason, budget)
	if shortReason == "" {
		return capTitleLength(base, MaxPRTitleLength)
	}
	return fmt.Sprintf("%s (%s)", base, shortReason)
}

// BuildRevertPRTitle returns a clean conventional revert PR title capped at 100 ASCII characters.
func BuildRevertPRTitle(req RevertPRRequest) string {
	if raw := sanitizeASCIITitleLine(req.Title); raw != "" {
		return capTitleLength(raw, MaxPRTitleLength)
	}
	return FormatRevertPRTitle(req.PolicyName, req.PRNumber, req.Reason)
}

// BuildRevertPRBody renders a clear markdown description for an automated revert PR
// including the failure summary, bounded failure logs, and version quarantine notice.
func BuildRevertPRBody(req RevertPRRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Automated Revert of PR #%d\n\n", req.PRNumber)
	b.WriteString("Faber post-merge verification detected a rollout regression and opened this automated revert pull request.\n\n")

	if reason := strings.TrimSpace(req.Reason); reason != "" {
		fmt.Fprintf(&b, "**Failure summary:** %s\n\n", reason)
	}
	if sha := strings.TrimSpace(req.MergeCommitSHA); sha != "" {
		fmt.Fprintf(&b, "**Reverted commit:** `%s`\n", sha)
	}
	if policy := strings.TrimSpace(req.PolicyName); policy != "" {
		fmt.Fprintf(&b, "**Automation:** `%s`\n", policy)
	}
	if runID := strings.TrimSpace(req.RunID); runID != "" {
		fmt.Fprintf(&b, "**Run ID:** `%s`\n", runID)
	}

	if len(req.QuarantinedVersions) > 0 {
		b.WriteString("\n### Version Quarantine Notice\n\n")
		b.WriteString("The following package version(s) were automatically quarantined so future dependency scans will not re-propose them:\n")
		for _, v := range req.QuarantinedVersions {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				fmt.Fprintf(&b, "- `%s`\n", trimmed)
			}
		}
	}

	if logs := strings.TrimSpace(req.FailureLogs); logs != "" {
		if len(logs) > 4096 {
			logs = logs[:4096] + "\n...[truncated]"
		}
		b.WriteString("\n### Failure Logs\n\n```\n")
		b.WriteString(logs)
		b.WriteString("\n```\n")
	}

	return AppendFooterAttribution(b.String(), req.Attribution)
}

// MaxCommitStatusDescriptionLength caps a commit status description at 140 characters.
const MaxCommitStatusDescriptionLength = 140

// TruncateCommitStatusDescription trims a commit status description to the
// maximum length accepted by the forge providers.
func TruncateCommitStatusDescription(description string) string {
	trimmed := strings.TrimSpace(description)
	if len(trimmed) <= MaxCommitStatusDescriptionLength {
		return trimmed
	}
	return strings.TrimSpace(trimmed[:MaxCommitStatusDescriptionLength])
}

// ValidateReviewEvent rejects unknown review events.
func ValidateReviewEvent(event ReviewEvent) error {
	switch event {
	case ReviewEventComment, ReviewEventRequestChanges, ReviewEventApprove:
		return nil
	default:
		return fmt.Errorf("forge: unknown review event %q", string(event))
	}
}

// NormalizeReviewEvent validates a review event and defaults an empty event to COMMENT.
func NormalizeReviewEvent(event ReviewEvent) (ReviewEvent, error) {
	if strings.TrimSpace(string(event)) == "" {
		return ReviewEventComment, nil
	}
	normalized := ReviewEvent(strings.ToUpper(strings.TrimSpace(string(event))))
	if err := ValidateReviewEvent(normalized); err != nil {
		return "", err
	}
	return normalized, nil
}

// NormalizeReviewSide validates a diff side and defaults an empty side to RIGHT.
func NormalizeReviewSide(side string) (string, error) {
	normalized := strings.ToUpper(strings.TrimSpace(side))
	if normalized == "" {
		return ReviewSideRight, nil
	}
	switch normalized {
	case ReviewSideLeft, ReviewSideRight:
		return normalized, nil
	default:
		return "", fmt.Errorf("forge: unknown review side %q", side)
	}
}

// RenderReviewCommentBody renders a comment body and appends a fenced suggestion
// block when the comment carries a suggestion.
func RenderReviewCommentBody(comment PRReviewComment) string {
	body := strings.TrimRight(strings.TrimSpace(comment.Body), "\n")
	suggestion := strings.TrimSpace(comment.Suggestion)
	if suggestion == "" {
		return body
	}
	if body == "" {
		return "```suggestion\n" + suggestion + "\n```"
	}
	return body + "\n\n```suggestion\n" + suggestion + "\n```"
}

// ValidatePRReviewRequest rejects malformed pull request review requests.
func ValidatePRReviewRequest(req PRReviewRequest) error {
	if req.PRNumber <= 0 {
		return errors.New("forge: pull request number must be positive")
	}
	if strings.TrimSpace(req.CommitSHA) == "" {
		return errors.New("forge: review commit sha is required")
	}
	if _, err := NormalizeReviewEvent(req.Event); err != nil {
		return err
	}
	for i := range req.Comments {
		comment := req.Comments[i]
		if strings.TrimSpace(comment.Path) == "" {
			return fmt.Errorf("forge: review comment %d is missing a path", i)
		}
		if comment.Line < 1 {
			return fmt.Errorf("forge: review comment %d has invalid line %d", i, comment.Line)
		}
		if _, err := NormalizeReviewSide(comment.Side); err != nil {
			return err
		}
	}
	return nil
}

// ValidateCommitStatusRequest rejects malformed commit status requests.
func ValidateCommitStatusRequest(req CommitStatusRequest) error {
	if strings.TrimSpace(req.SHA) == "" {
		return errors.New("forge: commit status sha is required")
	}
	if strings.TrimSpace(req.Context) == "" {
		return errors.New("forge: commit status context is required")
	}
	switch req.State {
	case CommitStatusStatePending, CommitStatusStateSuccess, CommitStatusStateFailure, CommitStatusStateError:
		return nil
	default:
		return fmt.Errorf("forge: unknown commit status state %q", string(req.State))
	}
}

// ParseCollaboratorPermission maps a provider permission string onto a
// CollaboratorPermission. Unknown values fail closed to none.
func ParseCollaboratorPermission(raw string) CollaboratorPermission {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "admin":
		return CollaboratorPermissionAdmin
	case "maintain":
		return CollaboratorPermissionMaintain
	case "write":
		return CollaboratorPermissionWrite
	case "triage":
		return CollaboratorPermissionTriage
	case "read":
		return CollaboratorPermissionRead
	default:
		return CollaboratorPermissionNone
	}
}

// CanTriggerCommand reports whether a permission level may trigger a command
// driven run. Only write, maintain and admin qualify. Unknown levels fail closed.
func CanTriggerCommand(p CollaboratorPermission) bool {
	switch p {
	case CollaboratorPermissionWrite, CollaboratorPermissionMaintain, CollaboratorPermissionAdmin:
		return true
	default:
		return false
	}
}

// PRInfo holds the current state, author and head/base metadata of a pull or merge request.
type PRInfo struct {
	MergeCommitSHA string
	State          faberv1beta1.PullRequestState
	HeadSHA        string
	HeadRef        string
	BaseRef        string
	Author         string
	NodeID         string
	HTMLURL        string
	Body           string
}

// MergeMethod selects the merge strategy used by EnableAutoMerge and MergePR.
type MergeMethod string

const (
	// MergeMethodSquash squashes PR/MR commits into a single commit on merge.
	MergeMethodSquash MergeMethod = "squash"
	// MergeMethodMerge creates a standard merge commit.
	MergeMethodMerge MergeMethod = "merge"
	// MergeMethodRebase rebases PR/MR commits onto the base branch.
	MergeMethodRebase MergeMethod = "rebase"
)

// CreateIssueRequest specifies a forge issue to create or deduplicate by title.
type CreateIssueRequest struct {
	Title         string
	Body          string
	Labels        []string
	Assignees     []string
	DedupeByTitle bool
	Attribution   *Attribution
}

// IssueResult describes the created or deduplicated forge issue.
type IssueResult struct {
	Number       int32
	URL          string
	Deduplicated bool
}

// CommentOnPRRequest specifies a markdown comment to post on an existing PR/MR.
type CommentOnPRRequest struct {
	PRNumber    int
	Body        string
	Attribution *Attribution
}

// CommentResult describes a comment posted on an existing PR/MR.
type CommentResult struct {
	ID  int64
	URL string
}

// PushToPRRequest specifies validated file changes to push onto an existing PR/MR
// head branch after verifying the PR author against AllowedAuthors.
type PushToPRRequest struct {
	PRNumber       int
	AllowedAuthors []string
	Headline       string
	Body           string
	Diff           *sandbox.DiffResult
	Attribution    *Attribution
}

// PRResult describes a commit pushed onto an existing PR/MR head branch.
type PRResult struct {
	Number    int32
	URL       string
	Branch    string
	CommitSHA string
	Verified  bool
	Author    string
}

// AutoMergeRequest configures enabling auto-merge or directly merging an existing PR/MR.
type AutoMergeRequest struct {
	PRNumber      int
	MergeMethod   MergeMethod
	CommitTitle   string
	CommitMessage string
	ExpectedHead  string
}

// AutoMergeResult summarizes the result of EnableAutoMerge or MergePR.
type AutoMergeResult struct {
	PRNumber    int32
	Enabled     bool
	Merged      bool
	MergeMethod MergeMethod
	CommitSHA   string
}

// PRReviewFeedback represents a normalized pull or merge request review or inline comment.
type PRReviewFeedback struct {
	ReviewID      int64     `json:"reviewId"`
	CommentID     int64     `json:"commentId,omitempty"`
	Author        string    `json:"author,omitempty"`
	State         string    `json:"state,omitempty"`
	Path          string    `json:"path,omitempty"`
	Line          int       `json:"line,omitempty"`
	Body          string    `json:"body"`
	SubmittedAt   time.Time `json:"submittedAt,omitempty"`
	HeadCommitSHA string    `json:"headCommitSha,omitempty"`
}

// SyncPRRequest carries a validated diff, validation summary and run metadata to
// create or update a single open pull or merge request on a deterministic branch.
type SyncPRRequest struct {
	Owner               string
	Repo                string
	DefaultBranch       string
	BranchPrefix        string
	PolicyName          string
	DedupeKey           string
	RunID               string
	DryRun              bool
	Draft               bool
	Labels              []string
	Title               string
	Summary             string
	RootCause           string
	Lesson              string
	SuggestedRule       string
	VerifierSummary     string
	VerifierModel       string
	VerifiedRunName     string
	VerdictDigest       string
	RenderedDiffSummary string
	UpstreamSummary     string
	FanOutImpactMatrix  string
	Diff                *sandbox.DiffResult
	Validation          *sandbox.ValidationResult
	Attribution         *Attribution
}

// SyncPRResult returns the updated PullRequestStatus and Prometheus action label.
type SyncPRResult struct {
	Status *faberv1beta1.PullRequestStatus
	Action observability.PRAction
}

// NormalizeBranchPrefix returns a trimmed branch prefix guaranteed to end with "/".
func NormalizeBranchPrefix(raw string) string {
	prefix := strings.TrimSpace(raw)
	if prefix == "" {
		return DefaultBranchPrefix
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return prefix
}

// DeterministicBranchName builds <branchPrefix><policy>/<sanitized-key> (or
// <branchPrefix>deps/<short-slug> for upgrade dedupe keys) and unconditionally
// refuses targeting defaultBranch, main or master.
func DeterministicBranchName(branchPrefix, policyName, dedupeKey, defaultBranch string) (string, error) {
	prefix := NormalizeBranchPrefix(branchPrefix)
	trimmedKey := strings.TrimSpace(dedupeKey)
	lowerKey := strings.ToLower(trimmedKey)

	var branch string
	switch {
	case strings.HasPrefix(lowerKey, "deps/"):
		slug := sanitizeBranchSegment(trimmedKey[len("deps/"):])
		if slug == "" {
			slug = "update"
		}
		branch = prefix + "deps/" + slug
	case strings.HasPrefix(lowerKey, "upgrade/"):
		slug := extractUpgradeBranchSlugFromKey(trimmedKey[len("upgrade/"):])
		if slug == "" {
			slug = "update"
		}
		branch = prefix + "deps/" + slug
	default:
		pol := sanitizeBranchSegment(policyName)
		if pol == "" {
			pol = "policy"
		}
		key := sanitizeBranchSegment(trimmedKey)
		if key == "" {
			key = "default"
		}
		branch = prefix + pol + "/" + key
	}
	if err := ValidateTargetBranch(branch, defaultBranch); err != nil {
		return "", err
	}
	return branch, nil
}

func extractUpgradeBranchSlugFromKey(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '#'); idx >= 0 {
		s = s[:idx]
	}
	var ver string
	if at := strings.LastIndexByte(s, '@'); at > 0 && s[at-1] != ':' && s[at-1] != '/' {
		ver = strings.TrimSpace(s[at+1:])
		s = s[:at]
	}
	if colon := strings.LastIndexByte(s, ':'); colon > 0 {
		s = s[colon+1:]
	}
	s = strings.TrimPrefix(strings.TrimSpace(s), "group:")
	pkg := path.Base(strings.Trim(s, "/"))
	if pkg == "." || pkg == "/" {
		pkg = s
	}
	pkgSlug := sanitizeBranchSegment(pkg)
	if pkgSlug == "" {
		return ""
	}
	if ver == "" {
		return pkgSlug
	}
	if strings.HasPrefix(strings.ToLower(ver), "sha256:") {
		hexPart := strings.TrimPrefix(strings.ToLower(ver), "sha256:")
		if len(hexPart) > 12 {
			hexPart = hexPart[:12]
		}
		ver = hexPart
	}
	verSlug := sanitizeBranchSegment(ver)
	if verSlug == "" {
		return pkgSlug
	}
	combined := pkgSlug + "-" + verSlug
	if len(combined) > 48 {
		combined = strings.TrimRight(combined[:48], "-.")
	}
	return combined
}

// ValidateTargetBranch unconditionally rejects empty, malformed or default branch targets.
func ValidateTargetBranch(branch, defaultBranch string) error {
	b := strings.TrimSpace(branch)
	if b == "" {
		return errors.New("forge: target branch is empty")
	}
	base := strings.TrimSpace(defaultBranch)
	if base == "" {
		base = DefaultBaseBranch
	}
	if strings.EqualFold(b, base) || strings.EqualFold(b, "main") || strings.EqualFold(b, "master") {
		return fmt.Errorf("forge: refusing to target default branch %q", b)
	}
	if strings.Contains(b, "..") || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.HasPrefix(b, "refs/") {
		return fmt.Errorf("forge: invalid target branch name %q", b)
	}
	return nil
}

var conventionalTitleRe = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9-]*)(?:\(([^)]+)\))?(!)?:\s*(.+)$`)

var recognizedConventionalTypes = map[string]struct{}{
	"feat": {}, "fix": {}, "chore": {}, "refactor": {}, "docs": {},
	"test": {}, "ci": {}, "build": {}, "perf": {}, "style": {},
	"revert": {}, "ops": {}, "sec": {},
}

// NormalizePRTitle normalizes a pull or merge request title into clean ASCII
// conventional format "<type>(<scope>): <imperative summary>", replacing Unicode
// arrows and dashes, capping at 100 characters, and falling back to
// "fix(<automation>): <summary>".
func NormalizePRTitle(rawTitle, policyName, fallbackSummary string) string {
	scope := sanitizeTitleScope(policyName)
	if scope == "" {
		scope = "faber"
	}

	cleaned := sanitizeASCIITitleLine(rawTitle)
	if cleaned == "" {
		fallback := sanitizeASCIITitleLine(fallbackSummary)
		if fallback == "" {
			fallback = "automated GitOps remediation"
		}
		return capTitleLength(fmt.Sprintf("fix(%s): %s", scope, fallback), MaxPRTitleLength)
	}

	if m := conventionalTitleRe.FindStringSubmatch(cleaned); len(m) == 5 {
		commitType := strings.ToLower(strings.TrimSpace(m[1]))
		if _, ok := recognizedConventionalTypes[commitType]; ok {
			parsedScope := sanitizeTitleScope(m[2])
			if parsedScope == "" {
				parsedScope = scope
			}
			bang := m[3]
			desc := strings.TrimSpace(m[4])
			if desc == "" {
				desc = "automated GitOps remediation"
			}
			return capTitleLength(fmt.Sprintf("%s(%s)%s: %s", commitType, parsedScope, bang, desc), MaxPRTitleLength)
		}
	}

	return capTitleLength(fmt.Sprintf("fix(%s): %s", scope, cleaned), MaxPRTitleLength)
}

// BuildPRTitle returns a normalized, bounded pull or merge request title derived from req.
func BuildPRTitle(req SyncPRRequest) string {
	return NormalizePRTitle(req.Title, req.PolicyName, req.Summary)
}

func sanitizeTitleScope(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '/' || r == '.':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-./")
	if len(out) > 28 {
		out = strings.TrimRight(out[:28], "-./")
	}
	return out
}

func sanitizeASCIITitleLine(raw string) string {
	// Take first non-empty line so multi-line summaries stay single-line titles.
	var firstLine string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			firstLine = trimmed
			break
		}
	}
	if firstLine == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(firstLine))
	prevSpace := false
	writeASCII := func(s string) {
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c == ' ' {
				if !prevSpace {
					b.WriteByte(' ')
					prevSpace = true
				}
				continue
			}
			b.WriteByte(c)
			prevSpace = false
		}
	}
	for _, r := range firstLine {
		switch r {
		case '\u2192', '\u279c', '\u2794', '\u27f6', '\u21d2':
			writeASCII(" -> ")
		case '\u2190':
			writeASCII(" <- ")
		case '\u2194':
			writeASCII(" <-> ")
		case '\u2014', '\u2013', '\u2212':
			writeASCII("-")
		case '\u2018', '\u2019':
			writeASCII("'")
		case '\u201c', '\u201d':
			writeASCII("\"")
		case '\u2026':
			continue
		case '\u00a0', '\t':
			writeASCII(" ")
		case ';':
			writeASCII(",")
		default:
			if r >= 0x20 && r <= 0x7e {
				if r == ' ' {
					writeASCII(" ")
				} else {
					b.WriteByte(byte(r))
					prevSpace = false
				}
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func extractShortRevertReason(raw string) string {
	clean := sanitizeASCIITitleLine(raw)
	if clean == "" {
		return ""
	}
	// Strip verbose prefixes to keep revert PR titles scannable.
	for _, prefix := range []string{
		"post-merge Warning event ",
		"post-merge preCheck regression: ",
		"post-merge ",
	} {
		if strings.HasPrefix(clean, prefix) {
			clean = strings.TrimSpace(strings.TrimPrefix(clean, prefix))
		}
	}
	return strings.TrimRight(clean, " .,:")
}

func capTitleLength(title string, maxLen int) string {
	if maxLen <= 0 || len(title) <= maxLen {
		return title
	}
	cut := title[:maxLen]
	if idx := strings.LastIndexByte(cut, ' '); idx >= maxLen/2 {
		cut = cut[:idx]
	}
	return strings.TrimRight(cut, " -:,(")
}

// FormatCoAuthoredBy formats a sanitized single-line Co-authored-by trailer.
func FormatCoAuthoredBy(name, email string) string {
	cleanName := sanitizeTrailerField(name, DefaultAttributionName)
	cleanEmail := sanitizeTrailerField(email, DefaultAttributionEmail)
	return fmt.Sprintf("Co-authored-by: %s <%s>", cleanName, cleanEmail)
}

// AppendCoAuthoredBy appends a blank line and Co-authored-by trailer to body
// when attribution is enabled, without duplicating an existing matching trailer.
func AppendCoAuthoredBy(body string, attr *Attribution) string {
	if attr == nil || !attr.Enabled {
		return body
	}
	trailer := FormatCoAuthoredBy(attr.Name, attr.Email)
	for _, line := range strings.Split(body, "\n") {
		if strings.EqualFold(strings.TrimSpace(line), trailer) {
			return body
		}
	}
	trimmed := strings.TrimRight(body, "\n")
	if strings.TrimSpace(trimmed) == "" {
		return trailer
	}
	return trimmed + "\n\n" + trailer
}

func sanitizeTrailerField(raw, fallback string) string {
	cleaned := strings.NewReplacer("\r", " ", "\n", " ").Replace(raw)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return fallback
	}
	return cleaned
}

// BuildCommitBody builds a concise multi-paragraph commit message body from req.
func BuildCommitBody(req SyncPRRequest) string {
	var parts []string
	if strings.TrimSpace(req.Summary) != "" {
		parts = append(parts, strings.TrimSpace(req.Summary))
	}
	if strings.TrimSpace(req.RootCause) != "" {
		parts = append(parts, "Root cause: "+strings.TrimSpace(req.RootCause))
	}
	if req.PolicyName != "" {
		parts = append(parts, "Policy: "+req.PolicyName)
	}
	if req.RunID != "" {
		parts = append(parts, "Run: "+req.RunID)
	}
	return AppendCoAuthoredBy(strings.Join(parts, "\n\n"), req.Attribution)
}

// BuildPRBody renders a scannable upgrade/remediation brief, rendered diff
// summary, collapsible offline validation output, and verifiable audit trail.
func BuildPRBody(req SyncPRRequest) string {
	var b strings.Builder
	summary := FallbackText(req.Summary, "Automated GitOps update generated by Faber.")
	b.WriteString(summary)
	b.WriteString("\n")

	if upstream := strings.TrimSpace(req.UpstreamSummary); upstream != "" {
		b.WriteString("\n### What Changed Upstream\n\n")
		b.WriteString(upstream)
		b.WriteString("\n")
	}

	renderedDiff := strings.TrimSpace(req.RenderedDiffSummary)
	if renderedDiff != "" && !strings.Contains(summary, renderedDiff) {
		b.WriteString("\n### Rendered Diff Impact\n\n")
		b.WriteString(renderedDiff)
		b.WriteString("\n")
	}

	if strings.TrimSpace(req.FanOutImpactMatrix) != "" {
		b.WriteString("\n### Per-App Impact Matrix\n\n")
		b.WriteString(strings.TrimSpace(req.FanOutImpactMatrix))
		b.WriteString("\n")
	}

	if strings.TrimSpace(req.VerifierSummary) != "" {
		b.WriteString("\n### Independent Verifier\n\n")
		if strings.TrimSpace(req.VerifierModel) != "" {
			fmt.Fprintf(&b, "- Model: `%s`\n", strings.TrimSpace(req.VerifierModel))
		}
		b.WriteString(strings.TrimSpace(req.VerifierSummary))
		b.WriteString("\n")
	}

	if req.Validation != nil {
		statusWord := "passed"
		if !req.Validation.Passed {
			statusWord = "failed"
		}
		fmt.Fprintf(&b, "\n<details>\n<summary>Offline sandbox validation: %s (%d check(s))</summary>\n\n", statusWord, len(req.Validation.Commands))
		for _, cmd := range req.Validation.Commands {
			fmt.Fprintf(&b, "- `%s`: exit %d (%s)\n", cmd.Command, cmd.ExitCode, FallbackText(cmd.Duration, "0s"))
		}
		b.WriteString("\n</details>\n")
	}

	if req.Diff != nil && (len(req.Diff.Additions) > 0 || len(req.Diff.Deletions) > 0) {
		totalFiles := len(req.Diff.Additions) + len(req.Diff.Deletions)
		fmt.Fprintf(&b, "\n<details>\n<summary>Changed files (%d)</summary>\n\n", totalFiles)
		for _, a := range req.Diff.Additions {
			status := "modified"
			if a.IsNew {
				status = "added"
			}
			fmt.Fprintf(&b, "- `%s` (%s)\n", a.Path, status)
		}
		for _, d := range req.Diff.Deletions {
			fmt.Fprintf(&b, "- `%s` (deleted)\n", d.Path)
		}
		b.WriteString("\n</details>\n")
	}

	b.WriteString("\n<details>\n<summary>Verification & audit trail</summary>\n\n")
	fmt.Fprintf(&b, "- Policy: `%s`\n", req.PolicyName)
	if req.DedupeKey != "" {
		fmt.Fprintf(&b, "- Dedupe key: `%s`\n", req.DedupeKey)
	}
	if req.RunID != "" {
		fmt.Fprintf(&b, "- Run ID: `%s`\n", req.RunID)
	}
	if strings.TrimSpace(req.VerdictDigest) != "" {
		fmt.Fprintf(&b, "- Verdict digest: `%s`\n", strings.TrimSpace(req.VerdictDigest))
	}
	if strings.TrimSpace(req.RootCause) != "" {
		fmt.Fprintf(&b, "- Root cause: %s\n", strings.TrimSpace(req.RootCause))
	}
	b.WriteString("\n</details>\n")

	if strings.TrimSpace(req.SuggestedRule) != "" {
		b.WriteString("\n### Suggested Rule (Requires Human Approval)\n\n")
		b.WriteString(strings.TrimSpace(req.SuggestedRule))
		b.WriteString("\n")
	}

	b.WriteString("\n> Approve this PR to merge automatically once CI passes. Comment `@faberops-bot review` to re-run review or `@faberops-bot fix <instruction>` to push a follow-up fix commit.\n")

	if rn := strings.TrimSpace(req.VerifiedRunName); rn != "" {
		if dg := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(req.VerdictDigest)), "sha256:"); dg != "" {
			fmt.Fprintf(&b, "\n<!-- faber-verified-run: %s digest=%s -->\n", rn, dg)
		}
	}

	if req.Attribution != nil && req.Attribution.Enabled {
		b.WriteString("\n")
		b.WriteString(PRFooterAttribution)
		b.WriteString("\n")
	}

	return b.String()
}

// NormalizeLabels trims, drops empty strings and deduplicates labels while preserving order.
func NormalizeLabels(labels []string) []string {
	if len(labels) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(labels))
	out := make([]string, 0, len(labels))
	for _, raw := range labels {
		label := strings.TrimSpace(raw)
		if label == "" {
			continue
		}
		if _, ok := seen[label]; ok {
			continue
		}
		seen[label] = struct{}{}
		out = append(out, label)
	}
	return out
}

// NormalizeAssignees trims, drops empty strings and deduplicates forge usernames while preserving order.
func NormalizeAssignees(assignees []string) []string {
	return NormalizeLabels(assignees)
}

// AppendFooterAttribution appends the FaberOps markdown footer when attribution
// is enabled, avoiding duplication if the footer is already present.
func AppendFooterAttribution(body string, attr *Attribution) string {
	trimmed := strings.TrimSpace(body)
	if attr == nil || !attr.Enabled {
		return trimmed
	}
	if strings.Contains(trimmed, PRFooterAttribution) {
		return trimmed
	}
	if trimmed == "" {
		return PRFooterAttribution
	}
	return trimmed + "\n\n" + PRFooterAttribution
}

// ValidatePushToPRAuthor verifies that author matches an explicit entry in
// allowedAuthors (case-insensitive exact login match, wildcards forbidden).
// Fails closed if allowedAuthors is empty, contains a wildcard, or author is empty.
func ValidatePushToPRAuthor(author string, allowedAuthors []string) error {
	var validAllowed []string
	for _, raw := range allowedAuthors {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "*") {
			return fmt.Errorf("forge: push_to_pr denied: wildcard author pattern %q is forbidden", raw)
		}
		validAllowed = append(validAllowed, entry)
	}
	if len(validAllowed) == 0 {
		return errors.New("forge: push_to_pr denied: allowedAuthors allowlist is empty")
	}
	actual := strings.TrimSpace(author)
	if actual == "" {
		return errors.New("forge: push_to_pr denied: pull request author is unknown")
	}
	for _, allowed := range validAllowed {
		if strings.EqualFold(actual, allowed) {
			return nil
		}
	}
	return fmt.Errorf("forge: push_to_pr denied: pull request author %q is not in allowedAuthors", actual)
}

// NormalizeMergeMethod validates and defaults a MergeMethod (empty defaults to squash).
func NormalizeMergeMethod(method MergeMethod) (MergeMethod, error) {
	norm := MergeMethod(strings.ToLower(strings.TrimSpace(string(method))))
	if norm == "" {
		return MergeMethodSquash, nil
	}
	switch norm {
	case MergeMethodSquash, MergeMethodMerge, MergeMethodRebase:
		return norm, nil
	default:
		return "", fmt.Errorf("forge: unsupported merge method %q", method)
	}
}

// BuildPushToPRCommitBody formats the commit body for PushToPR with optional
// Co-authored-by attribution.
func BuildPushToPRCommitBody(req PushToPRRequest) string {
	return AppendCoAuthoredBy(strings.TrimSpace(req.Body), req.Attribution)
}

// ParseTimestamp parses RFC3339Nano or RFC3339 timestamps into UTC, returning zero on failure.
func ParseTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

// EscapeBranchPath percent-encodes each slash-delimited segment of a branch or file path.
func EscapeBranchPath(p string) string {
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

// EnsureHTTPClient returns an http.Client with a bounded timeout.
func EnsureHTTPClient(hc *http.Client) *http.Client {
	if hc == nil {
		return &http.Client{Timeout: DefaultHTTPTimeout}
	}
	if hc.Timeout <= 0 {
		cp := *hc
		cp.Timeout = DefaultHTTPTimeout
		return &cp
	}
	return hc
}

// SanitizeError strips URL query parameters, userinfo and any provided secret values
// from an error before it can reach logs, metrics or Kubernetes status conditions.
func SanitizeError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		redactedURL := redactURL(urlErr.URL)
		inner := redactSecrets(urlErr.Err.Error(), secrets...)
		return fmt.Errorf("%s %s: %s", urlErr.Op, redactedURL, inner)
	}
	msg := redactSecrets(err.Error(), secrets...)
	return errors.New(msg)
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[redacted-url]"
	}
	return u.Scheme + "://" + u.Host
}

func redactSecrets(s string, secrets ...string) string {
	out := s
	for _, secret := range secrets {
		trimmed := strings.TrimSpace(secret)
		if trimmed == "" {
			continue
		}
		out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
	}
	return out
}

// FallbackText returns trimmed s, or fallback when s is empty or whitespace.
func FallbackText(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return strings.TrimSpace(s)
}

// ReactionTargetKind identifies the forge object that receives an acknowledgement reaction.
type ReactionTargetKind string

const (
	// ReactionTargetIssue targets an issue or pull request by number.
	ReactionTargetIssue ReactionTargetKind = "issue"
	// ReactionTargetIssueComment targets an issue or pull request conversation comment by ID.
	ReactionTargetIssueComment ReactionTargetKind = "issue_comment"
	// ReactionTargetPRReviewComment targets a pull request inline review comment by ID.
	ReactionTargetPRReviewComment ReactionTargetKind = "pull_request_review_comment"
)

// Reaction identifies a supported forge reaction content value.
type Reaction string

const (
	// ReactionEyes acknowledges that Faber started processing the trigger.
	ReactionEyes Reaction = "eyes"
	// ReactionRocket indicates Faber opened or updated a pull request.
	ReactionRocket Reaction = "rocket"
	// ReactionThumbsUp indicates Faber finished with nothing to change.
	ReactionThumbsUp Reaction = "+1"
	// ReactionConfused indicates Faber failed to complete the run.
	ReactionConfused Reaction = "confused"
)

// AddReactionRequest specifies a reaction to add on a forge issue or comment.
type AddReactionRequest struct {
	TargetKind ReactionTargetKind
	TargetID   int64
	Reaction   Reaction
}

func sanitizeBranchSegment(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-.")
	if len(out) > 64 {
		out = strings.TrimRight(out[:64], "-.")
	}
	return out
}
