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
	"strings"

	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// giteaReviewEvent maps a Faber review event onto a Gitea review event.
func giteaReviewEvent(event forgetypes.ReviewEvent) (string, error) {
	switch event {
	case forgetypes.ReviewEventComment:
		return "COMMENT", nil
	case forgetypes.ReviewEventRequestChanges:
		return "REQUEST_CHANGES", nil
	case forgetypes.ReviewEventApprove:
		return "APPROVED", nil
	default:
		return "", fmt.Errorf("gitea: unknown review event %q", string(event))
	}
}

// CreatePRReview publishes a structured review on a Gitea or Forgejo pull request.
func (d *Driver) CreatePRReview(ctx context.Context, req forgetypes.PRReviewRequest) (*forgetypes.PRReviewResult, error) {
	if err := forgetypes.ValidatePRReviewRequest(req); err != nil {
		return nil, err
	}
	event, err := forgetypes.NormalizeReviewEvent(req.Event)
	if err != nil {
		return nil, err
	}
	providerEvent, err := giteaReviewEvent(event)
	if err != nil {
		return nil, err
	}

	payloadMap := map[string]any{
		"body":  req.Body,
		"event": providerEvent,
	}
	if len(req.Comments) > 0 {
		comments := make([]map[string]any, 0, len(req.Comments))
		for _, comment := range req.Comments {
			side, sideErr := forgetypes.NormalizeReviewSide(comment.Side)
			if sideErr != nil {
				return nil, sideErr
			}
			comments = append(comments, map[string]any{
				"path": strings.TrimSpace(comment.Path),
				"body": forgetypes.RenderReviewCommentBody(comment),
				"line": comment.Line,
				"side": side,
			})
		}
		payloadMap["comments"] = comments
	}

	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("gitea: marshal PR #%d review request: %w", req.PRNumber, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), req.PRNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitea: build PR #%d review request: %w", req.PRNumber, err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitea: create PR #%d review: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read PR #%d review response: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: create PR #%d review returned HTTP %d", req.PRNumber, resp.StatusCode)
	}

	var parsed struct {
		ID    int64  `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitea: decode PR #%d review response: %w", req.PRNumber, err)
	}
	return &forgetypes.PRReviewResult{
		ID:    parsed.ID,
		Event: event,
	}, nil
}

// SetCommitStatus publishes a commit status for a reviewed commit SHA.
func (d *Driver) SetCommitStatus(ctx context.Context, req forgetypes.CommitStatusRequest) (*forgetypes.CommitStatusResult, error) {
	if err := forgetypes.ValidateCommitStatusRequest(req); err != nil {
		return nil, err
	}
	state, err := giteaCommitStatusState(req.State)
	if err != nil {
		return nil, err
	}
	payloadMap := map[string]any{
		"state":       state,
		"context":     strings.TrimSpace(req.Context),
		"description": forgetypes.TruncateCommitStatusDescription(req.Description),
	}
	if strings.TrimSpace(req.TargetURL) != "" {
		payloadMap["target_url"] = strings.TrimSpace(req.TargetURL)
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("gitea: marshal commit status request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/statuses/%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), url.PathEscape(strings.TrimSpace(req.SHA)))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitea: build commit status request: %w", err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitea: create commit status: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read commit status response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: create commit status returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		ID    int64  `json:"id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitea: decode commit status response: %w", err)
	}
	return &forgetypes.CommitStatusResult{
		ID:    parsed.ID,
		State: req.State,
	}, nil
}

// giteaCommitStatusState maps a Faber commit status state onto a Gitea state.
func giteaCommitStatusState(state forgetypes.CommitStatusState) (string, error) {
	switch state {
	case forgetypes.CommitStatusStatePending:
		return "pending", nil
	case forgetypes.CommitStatusStateSuccess:
		return "success", nil
	case forgetypes.CommitStatusStateFailure:
		return "failure", nil
	case forgetypes.CommitStatusStateError:
		return "error", nil
	default:
		return "", fmt.Errorf("gitea: unknown commit status state %q", string(state))
	}
}

// CheckCollaboratorPermission resolves the repository permission of a user.
// A missing collaborator resolves to none so callers fail closed.
func (d *Driver) CheckCollaboratorPermission(ctx context.Context, username string) (forgetypes.CollaboratorPermission, error) {
	login := strings.TrimSpace(username)
	if login == "" {
		return forgetypes.CollaboratorPermissionNone, errors.New("forge/gitea: username is required")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/collaborators/%s/permission",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), url.PathEscape(login))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitea: build collaborator permission request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitea: get collaborator permission for %q: %w", login, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode == http.StatusNotFound {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitea: drain collaborator permission body: %w", forgetypes.SanitizeError(copyErr, d.token))
		}
		return forgetypes.CollaboratorPermissionNone, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitea: read collaborator permission response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitea: get collaborator permission returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Permission string `json:"permission"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitea: decode collaborator permission response: %w", err)
	}
	return forgetypes.ParseCollaboratorPermission(parsed.Permission), nil
}

// FindPRAnswer looks for a previously submitted review or conversation comment.
func (d *Driver) FindPRAnswer(ctx context.Context, prNumber int, marker string, review bool) (bool, error) {
	base := fmt.Sprintf("%s/repos/%s/%s", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	endpoint := fmt.Sprintf("%s/issues/%d/comments", base, prNumber)
	if review {
		endpoint = fmt.Sprintf("%s/pulls/%d/reviews", base, prNumber)
	}
	found, err := forgetypes.FindReviewAnswerInPages(ctx, d.httpClient, endpoint, "limit", marker, d.setHeaders)
	return found, forgetypes.SanitizeError(err, d.token)
}
