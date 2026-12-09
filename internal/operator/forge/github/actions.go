package github

import (
	"context"
	"errors"
	"fmt"
	"strings"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// CreateIssue creates a new GitHub issue or returns an existing open issue with
// the same trimmed title when req.DedupeByTitle is true.
func (d *Driver) CreateIssue(ctx context.Context, req forgetypes.CreateIssueRequest) (*forgetypes.IssueResult, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return nil, errors.New("forge/github: issue title is required")
	}
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}

	if req.DedupeByTitle {
		num, htmlURL, found, findErr := d.client.FindOpenIssueByTitle(ctx, token, d.owner, d.repo, title)
		if findErr != nil {
			return nil, forgetypes.SanitizeError(findErr, token)
		}
		if found {
			return &forgetypes.IssueResult{
				Number:       num,
				URL:          htmlURL,
				Deduplicated: true,
			}, nil
		}
	}

	body := forgetypes.AppendFooterAttribution(req.Body, req.Attribution)
	labels := forgetypes.NormalizeLabels(req.Labels)
	assignees := forgetypes.NormalizeAssignees(req.Assignees)

	num, htmlURL, err := d.client.CreateIssue(ctx, token, d.owner, d.repo, title, body, labels, assignees)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return &forgetypes.IssueResult{
		Number:       num,
		URL:          htmlURL,
		Deduplicated: false,
	}, nil
}

// CommentOnPR posts a markdown comment on an existing GitHub pull request.
func (d *Driver) CommentOnPR(ctx context.Context, req forgetypes.CommentOnPRRequest) (*forgetypes.CommentResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("forge/github: pull request number must be positive")
	}
	body := forgetypes.AppendFooterAttribution(req.Body, req.Attribution)
	if strings.TrimSpace(body) == "" {
		return nil, errors.New("forge/github: comment body is required")
	}

	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	id, htmlURL, err := d.client.PostIssueComment(ctx, token, d.owner, d.repo, req.PRNumber, body)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return &forgetypes.CommentResult{
		ID:  id,
		URL: htmlURL,
	}, nil
}

// PushToPR fetches pull request metadata, enforces that the PR is open and its
// author matches req.AllowedAuthors (fail closed), and pushes a GitHub-signed
// GraphQL commit onto the PR head branch with Co-authored-by attribution.
func (d *Driver) PushToPR(ctx context.Context, req forgetypes.PushToPRRequest) (*forgetypes.PRResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("forge/github: pull request number must be positive")
	}
	if req.Diff == nil || (len(req.Diff.Additions) == 0 && len(req.Diff.Deletions) == 0) {
		return nil, errors.New("forge/github: push_to_pr requires non-empty diff")
	}
	if len(req.AllowedAuthors) == 0 {
		return nil, errors.New("forge: push_to_pr denied: allowedAuthors allowlist is empty")
	}

	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	info, err := d.client.GetPullRequestInfo(ctx, token, d.owner, d.repo, req.PRNumber)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	if info.State != faberv1beta1.PullRequestStateOpen {
		return nil, fmt.Errorf("forge/github: push_to_pr denied: PR #%d is %s, not open", req.PRNumber, info.State)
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
	if strings.TrimSpace(info.HeadSHA) == "" {
		return nil, fmt.Errorf("forge/github: PR #%d has empty head SHA", req.PRNumber)
	}

	headline := strings.TrimSpace(req.Headline)
	if headline == "" {
		headline = fmt.Sprintf("fix: update PR #%d", req.PRNumber)
	}
	commitBody := forgetypes.BuildPushToPRCommitBody(req)

	commitRes, err := d.client.CreateCommitOnBranch(ctx, token, CreateCommitRequest{
		Owner:           d.owner,
		Repo:            d.repo,
		Branch:          info.HeadRef,
		DefaultBranch:   baseBranch,
		ExpectedHeadOID: info.HeadSHA,
		Headline:        headline,
		Body:            commitBody,
		Additions:       req.Diff.Additions,
		Deletions:       req.Diff.Deletions,
	})
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}

	return &forgetypes.PRResult{
		Number:    int32(req.PRNumber), // #nosec G115 -- pull request numbers are bounded positive integers
		URL:       info.HTMLURL,
		Branch:    info.HeadRef,
		CommitSHA: commitRes.OID,
		Verified:  commitRes.Verified,
		Author:    info.Author,
	}, nil
}

// EnableAutoMerge enables GitHub GraphQL auto-merge on an open pull request.
func (d *Driver) EnableAutoMerge(ctx context.Context, req forgetypes.AutoMergeRequest) (*forgetypes.AutoMergeResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("forge/github: pull request number must be positive")
	}
	method, err := forgetypes.NormalizeMergeMethod(req.MergeMethod)
	if err != nil {
		return nil, err
	}
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	info, err := d.client.GetPullRequestInfo(ctx, token, d.owner, d.repo, req.PRNumber)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	if info.State != faberv1beta1.PullRequestStateOpen {
		return nil, fmt.Errorf("forge/github: cannot enable auto-merge on PR #%d in state %s", req.PRNumber, info.State)
	}
	expectedHead := strings.TrimSpace(req.ExpectedHead)
	if expectedHead == "" {
		expectedHead = info.HeadSHA
	}
	if err := d.client.EnablePullRequestAutoMerge(ctx, token, info.NodeID, string(method), req.CommitTitle, req.CommitMessage, expectedHead); err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return &forgetypes.AutoMergeResult{
		PRNumber:    int32(req.PRNumber), // #nosec G115 -- pull request numbers are bounded positive integers
		Enabled:     true,
		Merged:      false,
		MergeMethod: method,
	}, nil
}

// MergePR merges an open GitHub pull request directly via the REST merge endpoint.
func (d *Driver) MergePR(ctx context.Context, req forgetypes.AutoMergeRequest) (*forgetypes.AutoMergeResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("forge/github: pull request number must be positive")
	}
	method, err := forgetypes.NormalizeMergeMethod(req.MergeMethod)
	if err != nil {
		return nil, err
	}
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	sha, err := d.client.MergePullRequest(ctx, token, d.owner, d.repo, req.PRNumber, string(method), req.CommitTitle, req.CommitMessage, req.ExpectedHead)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return &forgetypes.AutoMergeResult{
		PRNumber:    int32(req.PRNumber), // #nosec G115 -- pull request numbers are bounded positive integers
		Enabled:     false,
		Merged:      true,
		MergeMethod: method,
		CommitSHA:   sha,
	}, nil
}

// AddReaction adds an emoji reaction to a GitHub issue, pull request, issue comment,
// or pull request review comment.
func (d *Driver) AddReaction(ctx context.Context, req forgetypes.AddReactionRequest) error {
	if req.TargetID <= 0 {
		return errors.New("forge/github: reaction target ID must be positive")
	}
	if strings.TrimSpace(string(req.Reaction)) == "" {
		return errors.New("forge/github: reaction content is required")
	}
	token, err := d.getToken(ctx)
	if err != nil {
		return forgetypes.SanitizeError(err)
	}
	if err := d.client.AddReaction(ctx, token, d.owner, d.repo, req.TargetKind, req.TargetID, req.Reaction); err != nil {
		return forgetypes.SanitizeError(err, token)
	}
	return nil
}
