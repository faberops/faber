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
	"strings"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// CreatePullRequestReview publishes a structured review on a GitHub pull request.
// The event is always sent as one of COMMENT, REQUEST_CHANGES or APPROVE.
// Inline comments are anchored to a diff path, line and side.
func (c *Client) CreatePullRequestReview(ctx context.Context, token, owner, repo string, req forgetypes.PRReviewRequest) (*forgetypes.PRReviewResult, error) {
	if err := forgetypes.ValidatePRReviewRequest(req); err != nil {
		return nil, err
	}
	event, err := forgetypes.NormalizeReviewEvent(req.Event)
	if err != nil {
		return nil, err
	}

	payloadMap := map[string]any{
		"commit_id": strings.TrimSpace(req.CommitSHA),
		"body":      req.Body,
		"event":     string(event),
	}
	if len(req.Comments) > 0 {
		comments := make([]map[string]any, 0, len(req.Comments))
		for _, comment := range req.Comments {
			side, sideErr := forgetypes.NormalizeReviewSide(comment.Side)
			if sideErr != nil {
				return nil, sideErr
			}
			entry := map[string]any{
				"path": strings.TrimSpace(comment.Path),
				"line": comment.Line,
				"side": side,
				"body": forgetypes.RenderReviewCommentBody(comment),
			}
			if comment.StartLine > 0 && comment.StartLine < comment.Line {
				startSide := side
				if strings.TrimSpace(comment.StartSide) != "" {
					if normStart, err := forgetypes.NormalizeReviewSide(comment.StartSide); err == nil {
						startSide = normStart
					}
				}
				entry["start_line"] = comment.StartLine
				entry["start_side"] = startSide
			}
			comments = append(comments, entry)
		}
		payloadMap["comments"] = comments
	}

	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("github: marshal PR #%d review request: %w", req.PRNumber, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), req.PRNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("github: build PR #%d review request: %w", req.PRNumber, err)
	}
	c.setTokenHeaders(httpReq, token)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("github: create PR #%d review: %w", req.PRNumber, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read PR #%d review response: %w", req.PRNumber, err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("github: create PR #%d review returned HTTP %d", req.PRNumber, resp.StatusCode)
	}

	var parsed struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("github: decode PR #%d review response: %w", req.PRNumber, err)
	}
	return &forgetypes.PRReviewResult{
		ID:    parsed.ID,
		URL:   strings.TrimSpace(parsed.HTMLURL),
		Event: event,
	}, nil
}

// CreateCommitStatus publishes a commit status for a reviewed commit SHA.
func (c *Client) CreateCommitStatus(ctx context.Context, token, owner, repo string, req forgetypes.CommitStatusRequest) (*forgetypes.CommitStatusResult, error) {
	if err := forgetypes.ValidateCommitStatusRequest(req); err != nil {
		return nil, err
	}
	payloadMap := map[string]any{
		"state":       string(req.State),
		"context":     strings.TrimSpace(req.Context),
		"description": forgetypes.TruncateCommitStatusDescription(req.Description),
	}
	if strings.TrimSpace(req.TargetURL) != "" {
		payloadMap["target_url"] = strings.TrimSpace(req.TargetURL)
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("github: marshal commit status request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/statuses/%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(strings.TrimSpace(req.SHA)))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("github: build commit status request: %w", err)
	}
	c.setTokenHeaders(httpReq, token)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("github: create commit status: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read commit status response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: create commit status returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		ID    int64  `json:"id"`
		URL   string `json:"url"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("github: decode commit status response: %w", err)
	}
	return &forgetypes.CommitStatusResult{
		ID:    parsed.ID,
		URL:   strings.TrimSpace(parsed.URL),
		State: req.State,
	}, nil
}

// GetCollaboratorPermission resolves the repository permission of a user.
// A missing collaborator resolves to none so callers fail closed.
func (c *Client) GetCollaboratorPermission(ctx context.Context, token, owner, repo, username string) (forgetypes.CollaboratorPermission, error) {
	login := strings.TrimSpace(username)
	if login == "" {
		return forgetypes.CollaboratorPermissionNone, errors.New("github: username is required")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/collaborators/%s/permission",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(login))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("github: build collaborator permission request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("github: get collaborator permission for %q: %w", login, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode == http.StatusNotFound {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return forgetypes.CollaboratorPermissionNone, fmt.Errorf("github: drain collaborator permission body: %w", copyErr)
		}
		return forgetypes.CollaboratorPermissionNone, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("github: read collaborator permission response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("github: get collaborator permission returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Permission string `json:"permission"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("github: decode collaborator permission response: %w", err)
	}
	return forgetypes.ParseCollaboratorPermission(parsed.Permission), nil
}

// CreatePRReview publishes a structured review on a GitHub pull request.
func (d *Driver) CreatePRReview(ctx context.Context, req forgetypes.PRReviewRequest) (*forgetypes.PRReviewResult, error) {
	if err := forgetypes.ValidatePRReviewRequest(req); err != nil {
		return nil, err
	}
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	res, err := d.client.CreatePullRequestReview(ctx, token, d.owner, d.repo, req)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return res, nil
}

// SetCommitStatus publishes a commit status for a reviewed commit SHA.
func (d *Driver) SetCommitStatus(ctx context.Context, req forgetypes.CommitStatusRequest) (*forgetypes.CommitStatusResult, error) {
	if err := forgetypes.ValidateCommitStatusRequest(req); err != nil {
		return nil, err
	}
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	res, err := d.client.CreateCommitStatus(ctx, token, d.owner, d.repo, req)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return res, nil
}

// CheckCollaboratorPermission resolves the repository permission of a user.
func (d *Driver) CheckCollaboratorPermission(ctx context.Context, username string) (forgetypes.CollaboratorPermission, error) {
	login := strings.TrimSpace(username)
	if login == "" {
		return forgetypes.CollaboratorPermissionNone, errors.New("forge/github: username is required")
	}
	token, err := d.getToken(ctx)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, forgetypes.SanitizeError(err)
	}
	perm, err := d.client.GetCollaboratorPermission(ctx, token, d.owner, d.repo, login)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, forgetypes.SanitizeError(err, token)
	}
	return perm, nil
}

// FindPRAnswer looks for a previously submitted review or conversation comment.
func (d *Driver) FindPRAnswer(ctx context.Context, prNumber int, marker string, review bool) (bool, error) {
	token, err := d.getToken(ctx)
	if err != nil {
		return false, forgetypes.SanitizeError(err)
	}
	base := fmt.Sprintf("%s/repos/%s/%s", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	endpoint := fmt.Sprintf("%s/issues/%d/comments", base, prNumber)
	if review {
		endpoint = fmt.Sprintf("%s/pulls/%d/reviews", base, prNumber)
	}
	found, err := forgetypes.FindReviewAnswerInPages(ctx, d.httpClient, endpoint, "per_page", marker, func(req *http.Request) {
		d.client.setTokenHeaders(req, token)
	})
	return found, forgetypes.SanitizeError(err, token)
}
