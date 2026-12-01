// Package forgetypes defines shared request, response and helper types used by
// internal/operator/forge and its concrete forge provider drivers.
package forgetypes

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

const (
	// DefaultBranchPrefix is the default branch prefix for automated PR/MR branches.
	DefaultBranchPrefix = "agent/"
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

// PRInfo holds the current state, author and head/base metadata of a pull or merge request.
type PRInfo struct {
	State   faberv1alpha1.PullRequestState
	HeadSHA string
	HeadRef string
	BaseRef string
	Author  string
	NodeID  string
	HTMLURL string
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
	Owner           string
	Repo            string
	DefaultBranch   string
	BranchPrefix    string
	PolicyName      string
	DedupeKey       string
	RunID           string
	DryRun          bool
	Draft           bool
	Labels          []string
	Title           string
	Summary         string
	RootCause       string
	Lesson          string
	SuggestedRule   string
	VerifierSummary string
	VerifierModel   string
	Diff            *sandbox.DiffResult
	Validation      *sandbox.ValidationResult
	Attribution     *Attribution
}

// SyncPRResult returns the updated PullRequestStatus and Prometheus action label.
type SyncPRResult struct {
	Status *faberv1alpha1.PullRequestStatus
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

// DeterministicBranchName builds <branchPrefix><policy>/<sanitized-key> and
// unconditionally refuses targeting defaultBranch, main or master.
func DeterministicBranchName(branchPrefix, policyName, dedupeKey, defaultBranch string) (string, error) {
	prefix := NormalizeBranchPrefix(branchPrefix)
	pol := sanitizeBranchSegment(policyName)
	if pol == "" {
		pol = "policy"
	}
	key := sanitizeBranchSegment(dedupeKey)
	if key == "" {
		key = "default"
	}
	branch := prefix + pol + "/" + key
	if err := ValidateTargetBranch(branch, defaultBranch); err != nil {
		return "", err
	}
	return branch, nil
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

// BuildPRTitle returns a bounded pull or merge request title derived from req.
func BuildPRTitle(req SyncPRRequest) string {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("chore(%s): %s", req.PolicyName, FallbackText(req.Summary, "automated GitOps remediation"))
	}
	if len(title) > 120 {
		title = title[:120]
	}
	return title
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

// BuildPRBody renders structured evidence, changed files, offline validation
// summary and optional suggestedRule proposal for human review.
func BuildPRBody(req SyncPRRequest) string {
	var b strings.Builder
	b.WriteString("## Summary\n\n")
	b.WriteString(FallbackText(req.Summary, "Automated GitOps maintenance update generated by faber."))
	b.WriteString("\n\n## Evidence\n\n")
	fmt.Fprintf(&b, "- Policy: `%s`\n", req.PolicyName)
	if req.DedupeKey != "" {
		fmt.Fprintf(&b, "- Dedupe key: `%s`\n", req.DedupeKey)
	}
	if req.RunID != "" {
		fmt.Fprintf(&b, "- Run ID: `%s`\n", req.RunID)
	}
	if strings.TrimSpace(req.RootCause) != "" {
		fmt.Fprintf(&b, "- Root cause: %s\n", strings.TrimSpace(req.RootCause))
	}

	if req.Diff != nil {
		b.WriteString("\n## Changed Files\n\n")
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
	}

	if req.Validation != nil {
		b.WriteString("\n## Offline Sandbox Validation\n\n")
		if req.Validation.Passed {
			b.WriteString("Status: passed\n\n")
		} else {
			b.WriteString("Status: failed\n\n")
		}
		for _, cmd := range req.Validation.Commands {
			fmt.Fprintf(&b, "- `%s`: exit %d (%s)\n", cmd.Command, cmd.ExitCode, FallbackText(cmd.Duration, "0s"))
		}
	}

	if strings.TrimSpace(req.VerifierSummary) != "" {
		b.WriteString("\n## Independent Verifier\n\n")
		if strings.TrimSpace(req.VerifierModel) != "" {
			fmt.Fprintf(&b, "- Model: `%s`\n", strings.TrimSpace(req.VerifierModel))
		}
		b.WriteString(strings.TrimSpace(req.VerifierSummary))
		b.WriteString("\n")
	}

	if strings.TrimSpace(req.SuggestedRule) != "" {
		b.WriteString("\n## Suggested Rule (Requires Human Approval)\n\n")
		b.WriteString(strings.TrimSpace(req.SuggestedRule))
		b.WriteString("\n")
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
