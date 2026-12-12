package gitea

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// CreateIssue creates a new Gitea/Forgejo issue or returns an existing open
// issue with the same trimmed title when req.DedupeByTitle is true.
func (d *Driver) CreateIssue(ctx context.Context, req forgetypes.CreateIssueRequest) (*forgetypes.IssueResult, error) {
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
			return &forgetypes.IssueResult{Number: existing.Number, URL: existing.HTMLURL, Deduplicated: true}, nil
		}
	}
	payloadMap := map[string]any{"title": title, "body": forgetypes.AppendFooterAttribution(req.Body, req.Attribution)}
	if assignees := forgetypes.NormalizeAssignees(req.Assignees); len(assignees) > 0 {
		payloadMap["assignees"] = assignees
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	var parsed struct {
		Number  int32  `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if _, err := d.doJSON(ctx, http.MethodPost, endpoint, "create issue", payloadMap, &parsed, 128*1024, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
	}
	if labels := forgetypes.NormalizeLabels(req.Labels); len(labels) > 0 {
		if labelErr := d.applyLabels(ctx, parsed.Number, labels); labelErr != nil {
			return nil, labelErr
		}
	}
	return &forgetypes.IssueResult{Number: parsed.Number, URL: strings.TrimSpace(parsed.HTMLURL)}, nil
}

type giteaIssue struct {
	Number  int32  `json:"number"`
	Title   string `json:"title"`
	HTMLURL string `json:"html_url"`
}

func (d *Driver) findOpenIssueByTitle(ctx context.Context, title string) (*giteaIssue, error) {
	for page := 1; page <= forgetypes.MaxReviewPages; page++ {
		q := url.Values{"state": {"open"}, "type": {"issues"}, "limit": {strconv.Itoa(forgetypes.ReviewPageSize)}, "page": {strconv.Itoa(page)}}
		endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), q.Encode())
		var items []giteaIssue
		if _, err := d.doJSON(ctx, http.MethodGet, endpoint, "list issues", nil, &items, 512*1024, http.StatusOK); err != nil {
			return nil, err
		}
		for i := range items {
			if strings.TrimSpace(items[i].Title) == title {
				items[i].HTMLURL = strings.TrimSpace(items[i].HTMLURL)
				return &items[i], nil
			}
		}
		if len(items) < forgetypes.ReviewPageSize {
			break
		}
	}
	return nil, nil
}

// CommentOnPR posts a markdown comment on an existing Gitea/Forgejo pull request.
func (d *Driver) CommentOnPR(ctx context.Context, req forgetypes.CommentOnPRRequest) (*forgetypes.CommentResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive")
	}
	bodyText := forgetypes.AppendFooterAttribution(req.Body, req.Attribution)
	if strings.TrimSpace(bodyText) == "" {
		return nil, errors.New("gitea: comment body is required")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), req.PRNumber)
	var parsed struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if _, err := d.doJSON(ctx, http.MethodPost, endpoint, fmt.Sprintf("post comment on PR #%d", req.PRNumber), map[string]string{"body": bodyText}, &parsed, 128*1024, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
	}
	return &forgetypes.CommentResult{ID: parsed.ID, URL: strings.TrimSpace(parsed.HTMLURL)}, nil
}

// PushToPR fetches PR metadata, verifies the PR is open and its author matches
// req.AllowedAuthors (fail closed), and pushes validated file changes onto the PR head branch.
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
	if info.State != faberv1beta1.PullRequestStateOpen {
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
	commitMsg := headline
	if commitBody := forgetypes.BuildPushToPRCommitBody(req); commitBody != "" {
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

func (d *Driver) mergePR(ctx context.Context, req forgetypes.AutoMergeRequest, autoMerge bool) (*forgetypes.AutoMergeResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive")
	}
	method, err := forgetypes.NormalizeMergeMethod(req.MergeMethod)
	if err != nil {
		return nil, err
	}
	payloadMap := map[string]any{"Do": string(method), "merge_when_checks_succeed": autoMerge}
	if strings.TrimSpace(req.CommitTitle) != "" {
		payloadMap["MergeTitleField"] = strings.TrimSpace(req.CommitTitle)
	}
	if strings.TrimSpace(req.CommitMessage) != "" {
		payloadMap["MergeMessageField"] = strings.TrimSpace(req.CommitMessage)
	}
	if strings.TrimSpace(req.ExpectedHead) != "" {
		payloadMap["head_commit_id"] = strings.TrimSpace(req.ExpectedHead)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), req.PRNumber)
	status, err := d.doJSON(ctx, http.MethodPost, endpoint, fmt.Sprintf("merge PR #%d", req.PRNumber), payloadMap, nil, 64*1024, http.StatusOK, http.StatusCreated, http.StatusNoContent)
	if err != nil {
		return nil, forgetypes.MergeError(err, d.token)
	}
	merged := !autoMerge || status == http.StatusOK || status == http.StatusNoContent
	return &forgetypes.AutoMergeResult{
		PRNumber:    int32(req.PRNumber), // #nosec G115 -- pull request numbers are bounded positive integers
		Enabled:     autoMerge,
		Merged:      merged,
		MergeMethod: method,
	}, nil
}
