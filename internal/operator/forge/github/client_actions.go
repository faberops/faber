package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

const enableAutoMergeMutation = `
mutation EnablePullRequestAutoMerge($input: EnablePullRequestAutoMergeInput!) {
  enablePullRequestAutoMerge(input: $input) {
    pullRequest {
      id
      autoMergeRequest {
        mergeMethod
      }
    }
  }
}`

// FindOpenIssueByTitle scans open repository issues (skipping pull requests)
// and returns the first issue whose trimmed title matches title.
func (c *Client) FindOpenIssueByTitle(ctx context.Context, token, owner, repo, title string) (number int32, htmlURL string, found bool, err error) {
	want := strings.TrimSpace(title)
	if want == "" {
		return 0, "", false, errors.New("github: issue title is required")
	}
	for page := 1; page <= maxReviewPages; page++ {
		q := url.Values{"state": {"open"}, "per_page": {strconv.Itoa(reviewPageSize)}, "page": {strconv.Itoa(page)}}
		endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s", c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), q.Encode())
		var raw []struct {
			Number      int32           `json:"number"`
			Title       string          `json:"title"`
			HTMLURL     string          `json:"html_url"`
			PullRequest json.RawMessage `json:"pull_request"`
		}
		if _, err := c.doJSON(ctx, token, http.MethodGet, endpoint, "list issues", nil, &raw, 1024*1024, http.StatusOK); err != nil {
			return 0, "", false, err
		}
		for _, r := range raw {
			isPR := len(bytes.TrimSpace(r.PullRequest)) > 0 && string(bytes.TrimSpace(r.PullRequest)) != "null"
			if !isPR && strings.TrimSpace(r.Title) == want {
				return r.Number, strings.TrimSpace(r.HTMLURL), true, nil
			}
		}
		if len(raw) < reviewPageSize {
			break
		}
	}
	return 0, "", false, nil
}

// CreateIssue opens a new issue in owner/repo with optional labels and assignees.
func (c *Client) CreateIssue(ctx context.Context, token, owner, repo, title, bodyText string, labels, assignees []string) (int32, string, error) {
	trimmedTitle := strings.TrimSpace(title)
	if trimmedTitle == "" {
		return 0, "", errors.New("github: issue title is required")
	}
	payloadMap := map[string]any{"title": trimmedTitle, "body": bodyText}
	if len(labels) > 0 {
		payloadMap["labels"] = labels
	}
	if len(assignees) > 0 {
		payloadMap["assignees"] = assignees
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues", c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo))
	var parsed struct {
		Number  int32  `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if _, err := c.doJSON(ctx, token, http.MethodPost, endpoint, "create issue", payloadMap, &parsed, 128*1024, http.StatusCreated, http.StatusOK); err != nil {
		return 0, "", err
	}
	return parsed.Number, strings.TrimSpace(parsed.HTMLURL), nil
}

// PostIssueComment posts a markdown comment on an issue or pull request and
// returns the created comment ID and HTML URL.
func (c *Client) PostIssueComment(ctx context.Context, token, owner, repo string, number int, bodyText string) (int64, string, error) {
	if number <= 0 {
		return 0, "", errors.New("github: pull request number must be positive")
	}
	if strings.TrimSpace(bodyText) == "" {
		return 0, "", errors.New("github: comment body is required")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	var parsed struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if _, err := c.doJSON(ctx, token, http.MethodPost, endpoint, fmt.Sprintf("post comment on PR #%d", number), map[string]string{"body": bodyText}, &parsed, 128*1024, http.StatusCreated, http.StatusOK); err != nil {
		return 0, "", err
	}
	return parsed.ID, strings.TrimSpace(parsed.HTMLURL), nil
}

// EnablePullRequestAutoMerge enables GitHub auto-merge via the GraphQL
// enablePullRequestAutoMerge mutation.
func (c *Client) EnablePullRequestAutoMerge(ctx context.Context, token, nodeID, mergeMethod, commitTitle, commitBody, expectedHeadOID string) error {
	if strings.TrimSpace(nodeID) == "" {
		return errors.New("github: pull request node_id is required to enable auto-merge")
	}
	input := map[string]any{
		"pullRequestId": strings.TrimSpace(nodeID),
		"mergeMethod":   strings.ToUpper(strings.TrimSpace(mergeMethod)),
	}
	if strings.TrimSpace(commitTitle) != "" {
		input["commitHeadline"] = strings.TrimSpace(commitTitle)
	}
	if strings.TrimSpace(commitBody) != "" {
		input["commitBody"] = strings.TrimSpace(commitBody)
	}
	if strings.TrimSpace(expectedHeadOID) != "" {
		input["expectedHeadOid"] = strings.TrimSpace(expectedHeadOID)
	}
	var gqlResp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.doJSON(ctx, token, http.MethodPost, c.apiBaseURL+"/graphql", "graphql enablePullRequestAutoMerge", map[string]any{"query": enableAutoMergeMutation, "variables": map[string]any{"input": input}}, &gqlResp, 128*1024, http.StatusOK); err != nil {
		return err
	}
	if len(gqlResp.Errors) > 0 {
		return fmt.Errorf("github: graphql enablePullRequestAutoMerge error: %s", gqlResp.Errors[0].Message)
	}
	return nil
}

// MergePullRequest merges an open GitHub pull request using the REST merge endpoint.
func (c *Client) MergePullRequest(ctx context.Context, token, owner, repo string, number int, mergeMethod, commitTitle, commitMessage, expectedHeadSHA string) (string, error) {
	if number <= 0 {
		return "", errors.New("github: pull request number must be positive")
	}
	payloadMap := map[string]any{"merge_method": strings.ToLower(strings.TrimSpace(mergeMethod))}
	if strings.TrimSpace(commitTitle) != "" {
		payloadMap["commit_title"] = strings.TrimSpace(commitTitle)
	}
	if strings.TrimSpace(commitMessage) != "" {
		payloadMap["commit_message"] = strings.TrimSpace(commitMessage)
	}
	if strings.TrimSpace(expectedHeadSHA) != "" {
		payloadMap["sha"] = strings.TrimSpace(expectedHeadSHA)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge", c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	var parsed struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	_, err := c.doJSON(ctx, token, http.MethodPut, endpoint, fmt.Sprintf("merge PR #%d", number), payloadMap, &parsed, 128*1024, http.StatusOK)
	if err != nil {
		var httpErr *forgetypes.HTTPError
		if errors.As(err, &httpErr) {
			msg := forgetypes.ExtractAPIMessage(httpErr.Body)
			if httpErr.StatusCode == http.StatusMethodNotAllowed || httpErr.StatusCode == http.StatusConflict {
				if msg != "" {
					return "", fmt.Errorf("github: merge PR #%d returned HTTP %d (%s): %w", number, httpErr.StatusCode, msg, forgetypes.ErrMergeNotReady)
				}
				return "", fmt.Errorf("github: merge PR #%d returned HTTP %d: %w", number, httpErr.StatusCode, forgetypes.ErrMergeNotReady)
			}
			if msg != "" {
				return "", fmt.Errorf("github: merge PR #%d returned HTTP %d: %s", number, httpErr.StatusCode, msg)
			}
		}
		return "", err
	}
	if !parsed.Merged {
		return "", fmt.Errorf("github: merge PR #%d did not complete", number)
	}
	return strings.TrimSpace(parsed.SHA), nil
}

// AddReaction adds an emoji reaction to a GitHub issue, pull request, issue comment,
// or pull request review comment.
func (c *Client) AddReaction(ctx context.Context, token, owner, repo string, targetKind forgetypes.ReactionTargetKind, targetID int64, reaction forgetypes.Reaction) error {
	if targetID <= 0 {
		return errors.New("github: reaction target ID must be positive")
	}
	content := strings.TrimSpace(string(reaction))
	if content == "" {
		return errors.New("github: reaction content is required")
	}
	var pathFmt string
	switch targetKind {
	case forgetypes.ReactionTargetIssue:
		pathFmt = "%s/repos/%s/%s/issues/%d/reactions"
	case forgetypes.ReactionTargetIssueComment:
		pathFmt = "%s/repos/%s/%s/issues/comments/%d/reactions"
	case forgetypes.ReactionTargetPRReviewComment:
		pathFmt = "%s/repos/%s/%s/pulls/comments/%d/reactions"
	default:
		return fmt.Errorf("github: unsupported reaction target kind %q", targetKind)
	}
	endpoint := fmt.Sprintf(pathFmt, c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), targetID)
	_, err := c.doJSON(ctx, token, http.MethodPost, endpoint, fmt.Sprintf("add reaction %q", content), map[string]string{"content": content}, nil, 64*1024, http.StatusOK, http.StatusCreated)
	return err
}
