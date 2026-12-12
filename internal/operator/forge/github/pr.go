package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

const (
	defaultBaseBranch = forgetypes.DefaultBaseBranch
	reviewPageSize    = 100
	maxReviewPages    = 5
	// DefaultAttributionName is the default Co-authored-by author name.
	DefaultAttributionName = forgetypes.DefaultAttributionName
	// DefaultAttributionEmail is the default Co-authored-by email address.
	DefaultAttributionEmail = forgetypes.DefaultAttributionEmail
	// PRFooterAttribution is the markdown footer appended to PR descriptions when attribution is enabled.
	PRFooterAttribution = forgetypes.PRFooterAttribution
)

// Attribution controls Co-authored-by commit trailers and PR footer attribution.
type Attribution = forgetypes.Attribution

// PRReviewFeedback represents a normalized GitHub pull request review or inline review comment.
type PRReviewFeedback = forgetypes.PRReviewFeedback

// SyncPRRequest carries validated diff, validation summary and run metadata to
// create or update a single GitHub-signed pull request for a target branch key.
type SyncPRRequest = forgetypes.SyncPRRequest

// SyncPRResult returns the updated PullRequestStatus and Prometheus action label.
type SyncPRResult = forgetypes.SyncPRResult

// PullRequestInfo holds the current GitHub PR state and head metadata returned
// by GetPullRequestInfo.
type PullRequestInfo = forgetypes.PRInfo

// DeterministicBranchName builds <branchPrefix><policy>/<sanitized-key> and
// unconditionally refuses targeting defaultBranch, main or master.
func DeterministicBranchName(branchPrefix, policyName, dedupeKey, defaultBranch string) (string, error) {
	return forgetypes.DeterministicBranchName(branchPrefix, policyName, dedupeKey, defaultBranch)
}

// ValidateTargetBranch unconditionally rejects empty, malformed or default branch targets.
func ValidateTargetBranch(branch, defaultBranch string) error {
	return forgetypes.ValidateTargetBranch(branch, defaultBranch)
}

// SyncPullRequest writes a single GitHub-signed commit via GraphQL createCommitOnBranch
// on the deterministic branch and opens or updates the single open PR for that branch.
func (c *Client) SyncPullRequest(ctx context.Context, req SyncPRRequest) (*SyncPRResult, error) {
	defaultBranch := strings.TrimSpace(req.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = defaultBaseBranch
	}
	branch, err := DeterministicBranchName(req.BranchPrefix, req.PolicyName, req.DedupeKey, defaultBranch)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}

	if req.DryRun {
		c.recordPRMetric(req.PolicyName, observability.PRActionSkipped, false)
		return &SyncPRResult{
			Status: &faberv1beta1.PullRequestStatus{
				Branch: branch,
				State:  faberv1beta1.PullRequestStateSkipped,
			},
			Action: observability.PRActionSkipped,
		}, nil
	}

	if req.Diff == nil || (len(req.Diff.Additions) == 0 && len(req.Diff.Deletions) == 0) {
		c.recordPRMetric(req.PolicyName, observability.PRActionSkipped, false)
		return &SyncPRResult{
			Status: &faberv1beta1.PullRequestStatus{
				Branch: branch,
				State:  faberv1beta1.PullRequestStateSkipped,
			},
			Action: observability.PRActionSkipped,
		}, nil
	}

	token, _, err := c.MintInstallationToken(ctx, req.Repo)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}

	baseOID, exists, err := c.GetBranchHeadOID(ctx, token, req.Owner, req.Repo, defaultBranch)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}
	if !exists {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, fmt.Errorf("github: default branch %q does not exist", defaultBranch)
	}

	headOID, branchExists, err := c.GetBranchHeadOID(ctx, token, req.Owner, req.Repo, branch)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}
	if !branchExists {
		if err := c.CreateBranch(ctx, token, req.Owner, req.Repo, branch, defaultBranch, baseOID); err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
			return nil, err
		}
		headOID = baseOID
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("chore(%s): %s", req.PolicyName, fallbackText(req.Summary, "automated GitOps remediation"))
	}
	if len(title) > 120 {
		title = title[:120]
	}

	var commitRes *CommitResult
	if branchExists && c.branchMatchesDiff(ctx, token, req.Owner, req.Repo, headOID, req.Diff) {
		commitRes = &CommitResult{
			OID:      headOID,
			Verified: c.isCommitVerified(ctx, token, req.Owner, req.Repo, headOID),
		}
	} else {
		commitRes, err = c.CreateCommitOnBranch(ctx, token, CreateCommitRequest{
			Owner:           req.Owner,
			Repo:            req.Repo,
			Branch:          branch,
			DefaultBranch:   defaultBranch,
			ExpectedHeadOID: headOID,
			Headline:        title,
			Body:            buildCommitBody(req),
			Additions:       req.Diff.Additions,
			Deletions:       req.Diff.Deletions,
		})
		if err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
			return nil, err
		}
	}

	prBody := BuildPRBody(req)
	existing, err := c.findOpenPR(ctx, token, req.Owner, req.Repo, branch, defaultBranch)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, commitRes.Verified)
		return nil, err
	}

	var (
		prNum  int32
		prURL  string
		action observability.PRAction
	)
	if existing != nil {
		prNum, prURL, err = c.updatePullRequest(ctx, token, req.Owner, req.Repo, existing.Number, title, prBody)
		if err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, commitRes.Verified)
			return nil, err
		}
		action = observability.PRActionUpdated
	} else {
		prNum, prURL, err = c.createPullRequest(ctx, token, req.Owner, req.Repo, title, prBody, branch, defaultBranch, req.Draft)
		if err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, commitRes.Verified)
			return nil, err
		}
		action = observability.PRActionOpened
	}

	if labels := normalizeLabels(req.Labels); len(labels) > 0 {
		if err := c.addPullRequestLabels(ctx, token, req.Owner, req.Repo, prNum, labels); err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, commitRes.Verified)
			return nil, err
		}
	}

	c.recordPRMetric(req.PolicyName, action, commitRes.Verified)
	return &SyncPRResult{
		Status: &faberv1beta1.PullRequestStatus{
			URL:       prURL,
			Number:    prNum,
			Branch:    branch,
			CommitSHA: commitRes.OID,
			Verified:  commitRes.Verified,
			State:     faberv1beta1.PullRequestStateOpen,
		},
		Action: action,
	}, nil
}

type githubPR struct {
	Number  int32  `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
}

// branchMatchesDiff reports true when every addition in diff already exists at
// ref with identical byte content and every deletion is already absent at ref.
// Any lookup failure returns false so SyncPullRequest falls back to committing.
func (c *Client) branchMatchesDiff(ctx context.Context, token, owner, repo, ref string, diff *sandbox.DiffResult) bool {
	if diff == nil || strings.TrimSpace(ref) == "" {
		return false
	}
	if len(diff.Additions) == 0 && len(diff.Deletions) == 0 {
		return true
	}
	for _, add := range diff.Additions {
		content, exists, ok := c.fetchFileContentAtRef(ctx, token, owner, repo, ref, add.Path)
		if !ok || !exists || !bytes.Equal(content, add.Content) {
			return false
		}
	}
	for _, del := range diff.Deletions {
		_, exists, ok := c.fetchFileContentAtRef(ctx, token, owner, repo, ref, del.Path)
		if !ok || exists {
			return false
		}
	}
	return true
}

func (c *Client) fetchFileContentAtRef(ctx context.Context, token, owner, repo, ref, filePath string) (content []byte, exists bool, ok bool) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(filePath), "/")
	if cleaned == "" {
		return nil, false, false
	}
	q := url.Values{}
	q.Set("ref", ref)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s?%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), escapeBranchPath(cleaned), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, false
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, false
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			ok = false
		}
	}()

	if resp.StatusCode == http.StatusNotFound {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return nil, false, false
		}
		return nil, false, true
	}
	if resp.StatusCode != http.StatusOK {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return nil, false, false
		}
		return nil, false, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, false, false
	}
	var parsed struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, false, false
	}
	if parsed.Type != "" && parsed.Type != "file" {
		return nil, false, false
	}
	if !strings.EqualFold(strings.TrimSpace(parsed.Encoding), "base64") {
		return nil, false, false
	}
	decoded, err := base64.StdEncoding.DecodeString(parsed.Content)
	if err != nil {
		return nil, false, false
	}
	return decoded, true, true
}

func (c *Client) isCommitVerified(ctx context.Context, token, owner, repo, commitSHA string) (verified bool) {
	if strings.TrimSpace(commitSHA) == "" {
		return false
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(commitSHA))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	c.setTokenHeaders(req, token)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			verified = false
		}
	}()
	if resp.StatusCode != http.StatusOK {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return false
		}
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return false
	}
	var parsed struct {
		Commit struct {
			Verification struct {
				Verified bool `json:"verified"`
			} `json:"verification"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false
	}
	return parsed.Commit.Verification.Verified
}

func (c *Client) findOpenPR(ctx context.Context, token, owner, repo, branch, base string) (pr *githubPR, err error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("head", owner+":"+branch)
	q.Set("base", base)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build list pulls request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: list open pulls: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read list pulls response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: list open pulls returned HTTP %d", resp.StatusCode)
	}

	var prs []githubPR
	if err := json.Unmarshal(body, &prs); err != nil {
		return nil, fmt.Errorf("github: decode open pulls: %w", err)
	}
	if len(prs) == 0 {
		return nil, nil
	}
	return &prs[0], nil
}

func (c *Client) createPullRequest(ctx context.Context, token, owner, repo, title, prBody, head, base string, draft bool) (number int32, htmlURL string, err error) {
	bodyMap := map[string]any{
		"title": title,
		"body":  prBody,
		"head":  head,
		"base":  base,
	}
	if draft {
		bodyMap["draft"] = true
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return 0, "", fmt.Errorf("github: marshal create pull request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("github: build create pull request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("github: create pull request: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, "", fmt.Errorf("github: read create pull response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("github: create pull request returned HTTP %d", resp.StatusCode)
	}

	var pr githubPR
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, "", fmt.Errorf("github: decode create pull response: %w", err)
	}
	return pr.Number, pr.HTMLURL, nil
}

func (c *Client) addPullRequestLabels(ctx context.Context, token, owner, repo string, number int32, labels []string) (err error) {
	payload, err := json.Marshal(map[string][]string{
		"labels": labels,
	})
	if err != nil {
		return fmt.Errorf("github: marshal add labels request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("github: build add labels request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github: add labels to PR #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("github: read add labels response for PR #%d: %w", number, copyErr)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("github: add labels to PR #%d returned HTTP %d", number, resp.StatusCode)
	}
	return nil
}

func normalizeLabels(labels []string) []string {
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

func (c *Client) updatePullRequest(ctx context.Context, token, owner, repo string, number int32, title, prBody string) (prNumber int32, htmlURL string, err error) {
	payload, err := json.Marshal(map[string]string{
		"title": title,
		"body":  prBody,
	})
	if err != nil {
		return 0, "", fmt.Errorf("github: marshal update pull request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("github: build update pull request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("github: update pull request #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, "", fmt.Errorf("github: read update pull response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("github: update pull request #%d returned HTTP %d", number, resp.StatusCode)
	}

	var pr githubPR
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, "", fmt.Errorf("github: decode update pull response: %w", err)
	}
	return pr.Number, pr.HTMLURL, nil
}

// ListPullRequestReviews fetches pull request reviews from GitHub and maps them
// into structured PRReviewFeedback items.
func (c *Client) ListPullRequestReviews(ctx context.Context, token, owner, repo string, number int) ([]PRReviewFeedback, error) {
	if number <= 0 {
		return nil, errors.New("github: pull request number must be positive")
	}
	if strings.TrimSpace(token) == "" {
		minted, _, err := c.MintInstallationToken(ctx, repo)
		if err != nil {
			return nil, err
		}
		token = minted
	}

	var all []PRReviewFeedback
	for page := 1; page <= maxReviewPages; page++ {
		batch, count, err := c.fetchPullRequestReviewsPage(ctx, token, owner, repo, number, page)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if count < reviewPageSize {
			break
		}
	}
	return all, nil
}

func (c *Client) fetchPullRequestReviewsPage(ctx context.Context, token, owner, repo string, number, page int) (items []PRReviewFeedback, rawCount int, err error) {
	q := url.Values{}
	q.Set("per_page", strconv.Itoa(reviewPageSize))
	q.Set("page", strconv.Itoa(page))
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews?%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number, q.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("github: build list reviews request for PR #%d: %w", number, err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("github: list reviews for PR #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, 0, fmt.Errorf("github: read reviews response for PR #%d: %w", number, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("github: list reviews for PR #%d returned HTTP %d", number, resp.StatusCode)
	}

	var raw []struct {
		ID   int64 `json:"id"`
		User *struct {
			Login string `json:"login"`
		} `json:"user"`
		State       string `json:"state"`
		Body        string `json:"body"`
		SubmittedAt string `json:"submitted_at"`
		CommitID    string `json:"commit_id"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, 0, fmt.Errorf("github: decode reviews response for PR #%d: %w", number, err)
	}

	out := make([]PRReviewFeedback, 0, len(raw))
	for _, r := range raw {
		author := ""
		if r.User != nil {
			author = strings.TrimSpace(r.User.Login)
		}
		out = append(out, PRReviewFeedback{
			ReviewID:      r.ID,
			Author:        author,
			State:         strings.ToUpper(strings.TrimSpace(r.State)),
			Body:          strings.TrimSpace(r.Body),
			SubmittedAt:   parseGitHubTimestamp(r.SubmittedAt),
			HeadCommitSHA: strings.TrimSpace(r.CommitID),
		})
	}
	return out, len(raw), nil
}

// ListPullRequestReviewComments fetches inline pull request review comments from
// GitHub and maps them into structured PRReviewFeedback items.
func (c *Client) ListPullRequestReviewComments(ctx context.Context, token, owner, repo string, number int) ([]PRReviewFeedback, error) {
	if number <= 0 {
		return nil, errors.New("github: pull request number must be positive")
	}
	if strings.TrimSpace(token) == "" {
		minted, _, err := c.MintInstallationToken(ctx, repo)
		if err != nil {
			return nil, err
		}
		token = minted
	}

	var all []PRReviewFeedback
	for page := 1; page <= maxReviewPages; page++ {
		batch, count, err := c.fetchPullRequestReviewCommentsPage(ctx, token, owner, repo, number, page)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if count < reviewPageSize {
			break
		}
	}
	return all, nil
}

func (c *Client) fetchPullRequestReviewCommentsPage(ctx context.Context, token, owner, repo string, number, page int) (items []PRReviewFeedback, rawCount int, err error) {
	q := url.Values{}
	q.Set("per_page", strconv.Itoa(reviewPageSize))
	q.Set("page", strconv.Itoa(page))
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/comments?%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number, q.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("github: build list review comments request for PR #%d: %w", number, err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("github: list review comments for PR #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, 0, fmt.Errorf("github: read review comments response for PR #%d: %w", number, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("github: list review comments for PR #%d returned HTTP %d", number, resp.StatusCode)
	}

	var raw []struct {
		ID                  int64 `json:"id"`
		PullRequestReviewID int64 `json:"pull_request_review_id"`
		User                *struct {
			Login string `json:"login"`
		} `json:"user"`
		State            string `json:"state"`
		Path             string `json:"path"`
		Line             *int   `json:"line"`
		OriginalLine     *int   `json:"original_line"`
		Body             string `json:"body"`
		CommitID         string `json:"commit_id"`
		OriginalCommitID string `json:"original_commit_id"`
		SubmittedAt      string `json:"submitted_at"`
		CreatedAt        string `json:"created_at"`
		UpdatedAt        string `json:"updated_at"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, 0, fmt.Errorf("github: decode review comments response for PR #%d: %w", number, err)
	}

	out := make([]PRReviewFeedback, 0, len(raw))
	for _, r := range raw {
		author := ""
		if r.User != nil {
			author = strings.TrimSpace(r.User.Login)
		}
		reviewID := r.PullRequestReviewID
		if reviewID == 0 {
			reviewID = r.ID
		}
		state := strings.ToUpper(strings.TrimSpace(r.State))
		if state == "" {
			state = "COMMENTED"
		}
		line := 0
		if r.Line != nil && *r.Line > 0 {
			line = *r.Line
		} else if r.OriginalLine != nil && *r.OriginalLine > 0 {
			line = *r.OriginalLine
		}
		sha := strings.TrimSpace(r.CommitID)
		if sha == "" {
			sha = strings.TrimSpace(r.OriginalCommitID)
		}
		submitted := parseGitHubTimestamp(r.SubmittedAt)
		if submitted.IsZero() {
			submitted = parseGitHubTimestamp(r.CreatedAt)
		}
		if submitted.IsZero() {
			submitted = parseGitHubTimestamp(r.UpdatedAt)
		}
		out = append(out, PRReviewFeedback{
			ReviewID:      reviewID,
			CommentID:     r.ID,
			Author:        author,
			State:         state,
			Path:          strings.TrimSpace(r.Path),
			Line:          line,
			Body:          strings.TrimSpace(r.Body),
			SubmittedAt:   submitted,
			HeadCommitSHA: sha,
		})
	}
	return out, len(raw), nil
}

// ClosePullRequestWithComment posts an optional explanatory comment on the PR
// and closes the pull request via GitHub's REST API.
func (c *Client) ClosePullRequestWithComment(ctx context.Context, token, owner, repo string, number int, comment string) error {
	if number <= 0 {
		return errors.New("github: pull request number must be positive")
	}
	if strings.TrimSpace(token) == "" {
		minted, _, err := c.MintInstallationToken(ctx, repo)
		if err != nil {
			return err
		}
		token = minted
	}

	if trimmed := strings.TrimSpace(comment); trimmed != "" {
		if err := c.createIssueComment(ctx, token, owner, repo, number, trimmed); err != nil {
			return err
		}
	}
	return c.closePullRequest(ctx, token, owner, repo, number)
}

func (c *Client) createIssueComment(ctx context.Context, token, owner, repo string, number int, bodyText string) (err error) {
	payload, err := json.Marshal(map[string]string{"body": bodyText})
	if err != nil {
		return fmt.Errorf("github: marshal PR #%d comment: %w", number, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("github: build comment request for PR #%d: %w", number, err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github: post comment on PR #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("github: read comment response for PR #%d: %w", number, copyErr)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github: post comment on PR #%d returned HTTP %d", number, resp.StatusCode)
	}
	return nil
}

func (c *Client) closePullRequest(ctx context.Context, token, owner, repo string, number int) (err error) {
	payload, err := json.Marshal(map[string]string{"state": "closed"})
	if err != nil {
		return fmt.Errorf("github: marshal close PR #%d request: %w", number, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("github: build close PR #%d request: %w", number, err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github: close PR #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("github: read close PR #%d response: %w", number, copyErr)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github: close PR #%d returned HTTP %d", number, resp.StatusCode)
	}
	return nil
}

func parseGitHubTimestamp(raw string) time.Time {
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

// BuildPRBody renders a scannable upgrade/remediation brief, rendered diff
// summary, collapsible offline validation output, and verifiable audit trail.
func BuildPRBody(req SyncPRRequest) string {
	return forgetypes.BuildPRBody(req)
}

func buildCommitBody(req SyncPRRequest) string {
	return forgetypes.BuildCommitBody(req)
}

func (c *Client) recordPRMetric(policyName string, action observability.PRAction, verified bool) {
	if c.metrics != nil && policyName != "" {
		c.metrics.IncPR(policyName, action, verified)
	}
}

// GetPullRequestInfo fetches the current GitHub pull request state along with
// its head commit SHA, head branch name and HTML URL.
func (c *Client) GetPullRequestInfo(ctx context.Context, token, owner, repo string, number int) (info PullRequestInfo, err error) {
	if number <= 0 {
		return PullRequestInfo{}, errors.New("github: pull request number must be positive")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return PullRequestInfo{}, fmt.Errorf("github: build get pull request #%d: %w", number, err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return PullRequestInfo{}, fmt.Errorf("github: get pull request #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return PullRequestInfo{}, fmt.Errorf("github: read pull request #%d response: %w", number, err)
	}
	if resp.StatusCode != http.StatusOK {
		return PullRequestInfo{}, fmt.Errorf("github: get pull request #%d returned HTTP %d", number, resp.StatusCode)
	}

	var parsed struct {
		State          string  `json:"state"`
		Merged         bool    `json:"merged"`
		MergedAt       *string `json:"merged_at"`
		MergeCommitSHA string  `json:"merge_commit_sha"`
		HTMLURL        string  `json:"html_url"`
		NodeID         string  `json:"node_id"`
		Body           string  `json:"body"`
		User           *struct {
			Login string `json:"login"`
		} `json:"user"`
		Head *struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base *struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return PullRequestInfo{}, fmt.Errorf("github: decode pull request #%d response: %w", number, err)
	}

	out := PullRequestInfo{
		HTMLURL: strings.TrimSpace(parsed.HTMLURL),
		NodeID:  strings.TrimSpace(parsed.NodeID),
		Body:    parsed.Body,
	}
	if parsed.User != nil {
		out.Author = strings.TrimSpace(parsed.User.Login)
	}
	if parsed.Head != nil {
		out.HeadSHA = strings.TrimSpace(parsed.Head.SHA)
		out.HeadRef = strings.TrimSpace(parsed.Head.Ref)
	}
	if parsed.Base != nil {
		out.BaseRef = strings.TrimSpace(parsed.Base.Ref)
	}

	if parsed.Merged || (parsed.MergedAt != nil && strings.TrimSpace(*parsed.MergedAt) != "") {
		out.State = faberv1beta1.PullRequestStateMerged
		out.MergeCommitSHA = strings.TrimSpace(parsed.MergeCommitSHA)
		return out, nil
	}
	switch strings.ToLower(strings.TrimSpace(parsed.State)) {
	case "open":
		out.State = faberv1beta1.PullRequestStateOpen
		return out, nil
	case "closed":
		out.State = faberv1beta1.PullRequestStateClosed
		return out, nil
	default:
		return PullRequestInfo{}, fmt.Errorf("github: pull request #%d returned unrecognized state %q", number, parsed.State)
	}
}

const maxPRDiffBytes = 192 * 1024

// GetPullRequestDiff fetches the unified diff for a GitHub pull request using
// the v3.diff media type, bounded to maxPRDiffBytes.
func (c *Client) GetPullRequestDiff(ctx context.Context, token, owner, repo string, number int) (diff string, err error) {
	if number <= 0 {
		return "", errors.New("github: pull request number must be positive")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("github: build get pull request #%d diff: %w", number, err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Accept", "application/vnd.github.v3.diff")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("github: get pull request #%d diff: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPRDiffBytes+1))
	if err != nil {
		return "", fmt.Errorf("github: read pull request #%d diff: %w", number, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github: get pull request #%d diff returned HTTP %d", number, resp.StatusCode)
	}
	if len(body) > maxPRDiffBytes {
		return string(body[:maxPRDiffBytes]) + "\n... [diff truncated at 192 KiB]\n", nil
	}
	return string(body), nil
}

func fallbackText(s, fallback string) string {
	return forgetypes.FallbackText(s, fallback)
}
