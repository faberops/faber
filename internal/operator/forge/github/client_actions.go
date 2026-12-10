package github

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
		q := url.Values{}
		q.Set("state", "open")
		q.Set("per_page", strconv.Itoa(reviewPageSize))
		q.Set("page", strconv.Itoa(page))
		endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s",
			c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), q.Encode())

		items, rawCount, pageErr := c.listIssuesPage(ctx, token, endpoint)
		if pageErr != nil {
			return 0, "", false, pageErr
		}
		for _, item := range items {
			if item.IsPR {
				continue
			}
			if strings.TrimSpace(item.Title) == want {
				return item.Number, item.HTMLURL, true, nil
			}
		}
		if rawCount < reviewPageSize {
			break
		}
	}
	return 0, "", false, nil
}

type githubIssueItem struct {
	Number  int32
	Title   string
	HTMLURL string
	IsPR    bool
}

func (c *Client) listIssuesPage(ctx context.Context, token, endpoint string) (items []githubIssueItem, rawCount int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("github: build list issues request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("github: list issues: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, 0, fmt.Errorf("github: read list issues response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("github: list issues returned HTTP %d", resp.StatusCode)
	}

	var raw []struct {
		Number      int32           `json:"number"`
		Title       string          `json:"title"`
		HTMLURL     string          `json:"html_url"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, 0, fmt.Errorf("github: decode list issues response: %w", err)
	}
	out := make([]githubIssueItem, 0, len(raw))
	for _, r := range raw {
		out = append(out, githubIssueItem{
			Number:  r.Number,
			Title:   r.Title,
			HTMLURL: strings.TrimSpace(r.HTMLURL),
			IsPR:    len(bytes.TrimSpace(r.PullRequest)) > 0 && string(bytes.TrimSpace(r.PullRequest)) != "null",
		})
	}
	return out, len(raw), nil
}

// CreateIssue opens a new issue in owner/repo with optional labels and assignees.
func (c *Client) CreateIssue(ctx context.Context, token, owner, repo, title, bodyText string, labels, assignees []string) (number int32, htmlURL string, err error) {
	trimmedTitle := strings.TrimSpace(title)
	if trimmedTitle == "" {
		return 0, "", errors.New("github: issue title is required")
	}
	payloadMap := map[string]any{
		"title": trimmedTitle,
		"body":  bodyText,
	}
	if len(labels) > 0 {
		payloadMap["labels"] = labels
	}
	if len(assignees) > 0 {
		payloadMap["assignees"] = assignees
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return 0, "", fmt.Errorf("github: marshal create issue request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("github: build create issue request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("github: create issue: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return 0, "", fmt.Errorf("github: read create issue response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("github: create issue returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Number  int32  `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, "", fmt.Errorf("github: decode create issue response: %w", err)
	}
	return parsed.Number, strings.TrimSpace(parsed.HTMLURL), nil
}

// PostIssueComment posts a markdown comment on an issue or pull request and
// returns the created comment ID and HTML URL.
func (c *Client) PostIssueComment(ctx context.Context, token, owner, repo string, number int, bodyText string) (id int64, htmlURL string, err error) {
	if number <= 0 {
		return 0, "", errors.New("github: pull request number must be positive")
	}
	if strings.TrimSpace(bodyText) == "" {
		return 0, "", errors.New("github: comment body is required")
	}
	payload, err := json.Marshal(map[string]string{"body": bodyText})
	if err != nil {
		return 0, "", fmt.Errorf("github: marshal PR #%d comment: %w", number, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("github: build comment request for PR #%d: %w", number, err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("github: post comment on PR #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return 0, "", fmt.Errorf("github: read comment response for PR #%d: %w", number, err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("github: post comment on PR #%d returned HTTP %d", number, resp.StatusCode)
	}

	var parsed struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, "", fmt.Errorf("github: decode comment response for PR #%d: %w", number, err)
	}
	return parsed.ID, strings.TrimSpace(parsed.HTMLURL), nil
}

// EnablePullRequestAutoMerge enables GitHub auto-merge via the GraphQL
// enablePullRequestAutoMerge mutation.
func (c *Client) EnablePullRequestAutoMerge(ctx context.Context, token, nodeID, mergeMethod, commitTitle, commitBody, expectedHeadOID string) (err error) {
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

	gqlBody, err := json.Marshal(map[string]any{
		"query":     enableAutoMergeMutation,
		"variables": map[string]any{"input": input},
	})
	if err != nil {
		return fmt.Errorf("github: marshal enable auto-merge mutation: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+"/graphql", bytes.NewReader(gqlBody))
	if err != nil {
		return fmt.Errorf("github: build enable auto-merge request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github: graphql enablePullRequestAutoMerge: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return fmt.Errorf("github: read enable auto-merge response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github: graphql enablePullRequestAutoMerge returned HTTP %d", resp.StatusCode)
	}

	var gqlResp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &gqlResp); err != nil {
		return fmt.Errorf("github: decode enable auto-merge response: %w", err)
	}
	if len(gqlResp.Errors) > 0 {
		return fmt.Errorf("github: graphql enablePullRequestAutoMerge error: %s", gqlResp.Errors[0].Message)
	}
	return nil
}

// MergePullRequest merges an open GitHub pull request using the REST merge endpoint.
func (c *Client) MergePullRequest(ctx context.Context, token, owner, repo string, number int, mergeMethod, commitTitle, commitMessage, expectedHeadSHA string) (sha string, err error) {
	if number <= 0 {
		return "", errors.New("github: pull request number must be positive")
	}
	payloadMap := map[string]any{
		"merge_method": strings.ToLower(strings.TrimSpace(mergeMethod)),
	}
	if strings.TrimSpace(commitTitle) != "" {
		payloadMap["commit_title"] = strings.TrimSpace(commitTitle)
	}
	if strings.TrimSpace(commitMessage) != "" {
		payloadMap["commit_message"] = strings.TrimSpace(commitMessage)
	}
	if strings.TrimSpace(expectedHeadSHA) != "" {
		payloadMap["sha"] = strings.TrimSpace(expectedHeadSHA)
	}

	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return "", fmt.Errorf("github: marshal merge PR #%d request: %w", number, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("github: build merge PR #%d request: %w", number, err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("github: merge PR #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return "", fmt.Errorf("github: read merge PR #%d response: %w", number, err)
	}
	if resp.StatusCode != http.StatusOK {
		var errBody struct {
			Message string `json:"message"`
		}
		msg := ""
		if uerr := json.Unmarshal(body, &errBody); uerr == nil {
			msg = strings.TrimSpace(errBody.Message)
		}
		if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusConflict {
			if msg != "" {
				return "", fmt.Errorf("github: merge PR #%d returned HTTP %d (%s): %w", number, resp.StatusCode, msg, forgetypes.ErrMergeNotReady)
			}
			return "", fmt.Errorf("github: merge PR #%d returned HTTP %d: %w", number, resp.StatusCode, forgetypes.ErrMergeNotReady)
		}
		if msg != "" {
			return "", fmt.Errorf("github: merge PR #%d returned HTTP %d: %s", number, resp.StatusCode, msg)
		}
		return "", fmt.Errorf("github: merge PR #%d returned HTTP %d", number, resp.StatusCode)
	}

	var parsed struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("github: decode merge PR #%d response: %w", number, err)
	}
	if !parsed.Merged {
		return "", fmt.Errorf("github: merge PR #%d did not complete", number)
	}
	return strings.TrimSpace(parsed.SHA), nil
}

// AddReaction adds an emoji reaction to a GitHub issue, pull request, issue comment,
// or pull request review comment. Both HTTP 201 (created) and HTTP 200 (already
// reacted) are treated as success.
func (c *Client) AddReaction(
	ctx context.Context,
	token, owner, repo string,
	targetKind forgetypes.ReactionTargetKind,
	targetID int64,
	reaction forgetypes.Reaction,
) (err error) {
	if targetID <= 0 {
		return errors.New("github: reaction target ID must be positive")
	}
	content := strings.TrimSpace(string(reaction))
	if content == "" {
		return errors.New("github: reaction content is required")
	}

	var endpoint string
	switch targetKind {
	case forgetypes.ReactionTargetIssue:
		endpoint = fmt.Sprintf("%s/repos/%s/%s/issues/%d/reactions",
			c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), targetID)
	case forgetypes.ReactionTargetIssueComment:
		endpoint = fmt.Sprintf("%s/repos/%s/%s/issues/comments/%d/reactions",
			c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), targetID)
	case forgetypes.ReactionTargetPRReviewComment:
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls/comments/%d/reactions",
			c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), targetID)
	default:
		return fmt.Errorf("github: unsupported reaction target kind %q", targetKind)
	}

	payload, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		return fmt.Errorf("github: marshal reaction request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("github: build reaction request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github: add reaction %q: %w", content, err)
	}
	defer func() {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
			err = errors.Join(err, copyErr)
		}
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("github: add reaction %q returned HTTP %d", content, resp.StatusCode)
	}
	return nil
}
