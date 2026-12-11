package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// ProbeRepository checks read access to repository metadata.
func (d *Driver) ProbeRepository(ctx context.Context) error {
	token, err := d.getToken(ctx)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	var metadata forgetypes.RepositoryMetadata
	_, err = d.client.doJSON(ctx, token, http.MethodGet, endpoint, "probe repository", nil, &metadata, 64*1024, http.StatusOK)
	return metadata.Validate(err)
}

func (c *Client) doJSON(ctx context.Context, token, method, endpoint, op string, body, out any, maxBytes int64, okStatuses ...int) (int, error) {
	return forgetypes.DoJSON(ctx, forgetypes.HTTPRequest{
		Client:     c.httpClient,
		Method:     method,
		URL:        endpoint,
		Body:       body,
		SetHeaders: func(r *http.Request) { c.setTokenHeaders(r, token) },
		MaxBytes:   maxBytes,
		OKStatuses: okStatuses,
		Provider:   "github",
		Operation:  op,
	}, out)
}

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

	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), req.PRNumber)
	var parsed struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
	}
	if _, err := c.doJSON(ctx, token, http.MethodPost, endpoint, fmt.Sprintf("create PR #%d review", req.PRNumber), payloadMap, &parsed, 128*1024, http.StatusOK, http.StatusCreated); err != nil {
		return nil, err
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
	endpoint := fmt.Sprintf("%s/repos/%s/%s/statuses/%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(strings.TrimSpace(req.SHA)))
	var parsed struct {
		ID    int64  `json:"id"`
		URL   string `json:"url"`
		State string `json:"state"`
	}
	if _, err := c.doJSON(ctx, token, http.MethodPost, endpoint, "create commit status", payloadMap, &parsed, 64*1024, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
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
	var parsed struct {
		Permission string `json:"permission"`
	}
	status, err := c.doJSON(ctx, token, http.MethodGet, endpoint, "get collaborator permission", nil, &parsed, 64*1024, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, err
	}
	if status == http.StatusNotFound {
		return forgetypes.CollaboratorPermissionNone, nil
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
