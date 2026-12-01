package gitea

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// CreateIssue creates a new Gitea/Forgejo issue or returns an existing open
// issue with the same trimmed title when req.DedupeByTitle is true.
func (d *Driver) CreateIssue(ctx context.Context, req forgetypes.CreateIssueRequest) (res *forgetypes.IssueResult, err error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return nil, errors.New("gitea: issue title is required")
	}

	if req.DedupeByTitle {
		existing, findErr := d.findOpenIssueByTitle(ctx, title)
		if findErr != nil {
			return nil, findErr
		}
		if existing != nil {
			return &forgetypes.IssueResult{
				Number:       existing.Number,
				URL:          existing.HTMLURL,
				Deduplicated: true,
			}, nil
		}
	}

	bodyText := forgetypes.AppendFooterAttribution(req.Body, req.Attribution)
	payloadMap := map[string]any{
		"title": title,
		"body":  bodyText,
	}
	if assignees := forgetypes.NormalizeAssignees(req.Assignees); len(assignees) > 0 {
		payloadMap["assignees"] = assignees
	}

	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("gitea: marshal create issue request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitea: build create issue request: %w", err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitea: create issue: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read create issue response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: create issue returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Number  int32  `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitea: decode create issue response: %w", err)
	}

	if labels := forgetypes.NormalizeLabels(req.Labels); len(labels) > 0 {
		if labelErr := d.applyLabels(ctx, parsed.Number, labels); labelErr != nil {
			return nil, labelErr
		}
	}

	return &forgetypes.IssueResult{
		Number:       parsed.Number,
		URL:          strings.TrimSpace(parsed.HTMLURL),
		Deduplicated: false,
	}, nil
}

type giteaIssue struct {
	Number  int32  `json:"number"`
	Title   string `json:"title"`
	HTMLURL string `json:"html_url"`
}

func (d *Driver) findOpenIssueByTitle(ctx context.Context, title string) (*giteaIssue, error) {
	for page := 1; page <= forgetypes.MaxReviewPages; page++ {
		items, rawCount, err := d.listOpenIssuesPage(ctx, page)
		if err != nil {
			return nil, err
		}
		for i := range items {
			if strings.TrimSpace(items[i].Title) == title {
				items[i].HTMLURL = strings.TrimSpace(items[i].HTMLURL)
				return &items[i], nil
			}
		}
		if rawCount < forgetypes.ReviewPageSize {
			break
		}
	}
	return nil, nil
}

func (d *Driver) listOpenIssuesPage(ctx context.Context, page int) (items []giteaIssue, rawCount int, err error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("type", "issues")
	q.Set("limit", strconv.Itoa(forgetypes.ReviewPageSize))
	q.Set("page", strconv.Itoa(page))
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), q.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("gitea: build list issues request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("gitea: list issues: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, 0, fmt.Errorf("gitea: read list issues response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("gitea: list issues returned HTTP %d", resp.StatusCode)
	}

	var out []giteaIssue
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, 0, fmt.Errorf("gitea: decode list issues response: %w", err)
	}
	return out, len(out), nil
}

// CommentOnPR posts a markdown comment on an existing Gitea/Forgejo pull request.
func (d *Driver) CommentOnPR(ctx context.Context, req forgetypes.CommentOnPRRequest) (res *forgetypes.CommentResult, err error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive")
	}
	bodyText := forgetypes.AppendFooterAttribution(req.Body, req.Attribution)
	if strings.TrimSpace(bodyText) == "" {
		return nil, errors.New("gitea: comment body is required")
	}

	payload, err := json.Marshal(map[string]string{"body": bodyText})
	if err != nil {
		return nil, fmt.Errorf("gitea: marshal PR #%d comment: %w", req.PRNumber, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), req.PRNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitea: build comment request for PR #%d: %w", req.PRNumber, err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitea: post comment on PR #%d: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read comment response for PR #%d: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: post comment on PR #%d returned HTTP %d", req.PRNumber, resp.StatusCode)
	}

	var parsed struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitea: decode comment response for PR #%d: %w", req.PRNumber, err)
	}
	return &forgetypes.CommentResult{
		ID:  parsed.ID,
		URL: strings.TrimSpace(parsed.HTMLURL),
	}, nil
}

// PushToPR fetches PR metadata, verifies the PR is open and its author matches
// req.AllowedAuthors (fail closed), and pushes validated file changes onto the
// PR head branch with Co-authored-by attribution.
func (d *Driver) PushToPR(ctx context.Context, req forgetypes.PushToPRRequest) (*forgetypes.PRResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive")
	}
	if req.Diff == nil || (len(req.Diff.Additions) == 0 && len(req.Diff.Deletions) == 0) {
		return nil, errors.New("gitea: push_to_pr requires non-empty diff")
	}
	if len(req.AllowedAuthors) == 0 {
		return nil, errors.New("forge: push_to_pr denied: allowedAuthors allowlist is empty")
	}

	info, err := d.GetPullRequestInfo(ctx, req.PRNumber)
	if err != nil {
		return nil, err
	}
	if info.State != faberv1alpha1.PullRequestStateOpen {
		return nil, fmt.Errorf("gitea: push_to_pr denied: PR #%d is %s, not open", req.PRNumber, info.State)
	}
	if err := forgetypes.ValidatePushToPRAuthor(info.Author, req.AllowedAuthors); err != nil {
		return nil, err
	}

	baseBranch := strings.TrimSpace(info.BaseRef)
	if baseBranch == "" {
		baseBranch = d.defaultBranch
	}
	if err := forgetypes.ValidateTargetBranch(info.HeadRef, baseBranch); err != nil {
		return nil, err
	}

	headline := strings.TrimSpace(req.Headline)
	if headline == "" {
		headline = fmt.Sprintf("fix: update PR #%d", req.PRNumber)
	}
	commitBody := forgetypes.BuildPushToPRCommitBody(req)
	commitMsg := headline
	if commitBody != "" {
		commitMsg = headline + "\n\n" + commitBody
	}

	fileOps, err := d.buildFileOps(ctx, info.HeadRef, req.Diff)
	if err != nil {
		return nil, err
	}
	if len(fileOps) == 0 {
		return nil, errors.New("gitea: push_to_pr produced no file operations")
	}
	commitSHA, err := d.commitFiles(ctx, info.HeadRef, commitMsg, fileOps)
	if err != nil {
		return nil, err
	}

	return &forgetypes.PRResult{
		Number:    int32(req.PRNumber), // #nosec G115 -- pull request numbers are bounded positive integers
		URL:       info.HTMLURL,
		Branch:    info.HeadRef,
		CommitSHA: commitSHA,
		Verified:  false,
		Author:    info.Author,
	}, nil
}

// EnableAutoMerge schedules merge-when-checks-succeed on a Gitea/Forgejo pull request.
func (d *Driver) EnableAutoMerge(ctx context.Context, req forgetypes.AutoMergeRequest) (*forgetypes.AutoMergeResult, error) {
	return d.mergePR(ctx, req, true)
}

// MergePR merges an open Gitea/Forgejo pull request immediately.
func (d *Driver) MergePR(ctx context.Context, req forgetypes.AutoMergeRequest) (*forgetypes.AutoMergeResult, error) {
	return d.mergePR(ctx, req, false)
}

func (d *Driver) mergePR(ctx context.Context, req forgetypes.AutoMergeRequest, autoMerge bool) (res *forgetypes.AutoMergeResult, err error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive")
	}
	method, err := forgetypes.NormalizeMergeMethod(req.MergeMethod)
	if err != nil {
		return nil, err
	}

	payloadMap := map[string]any{
		"Do":                        string(method),
		"merge_when_checks_succeed": autoMerge,
	}
	if strings.TrimSpace(req.CommitTitle) != "" {
		payloadMap["MergeTitleField"] = strings.TrimSpace(req.CommitTitle)
	}
	if strings.TrimSpace(req.CommitMessage) != "" {
		payloadMap["MergeMessageField"] = strings.TrimSpace(req.CommitMessage)
	}
	if strings.TrimSpace(req.ExpectedHead) != "" {
		payloadMap["head_commit_id"] = strings.TrimSpace(req.ExpectedHead)
	}

	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("gitea: marshal merge PR #%d request: %w", req.PRNumber, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), req.PRNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitea: build merge PR #%d request: %w", req.PRNumber, err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitea: merge PR #%d: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return nil, fmt.Errorf("gitea: read merge PR #%d response: %w", req.PRNumber, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return nil, fmt.Errorf("gitea: merge PR #%d returned HTTP %d", req.PRNumber, resp.StatusCode)
	}

	merged := !autoMerge || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent
	return &forgetypes.AutoMergeResult{
		PRNumber:    int32(req.PRNumber), // #nosec G115 -- pull request numbers are bounded positive integers
		Enabled:     autoMerge,
		Merged:      merged,
		MergeMethod: method,
	}, nil
}
