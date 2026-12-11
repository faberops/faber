package gitea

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
	endpoint := fmt.Sprintf("%s/repos/%s/%s", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	var metadata forgetypes.RepositoryMetadata
	_, err := d.doJSON(ctx, http.MethodGet, endpoint, "probe repository", nil, &metadata, 64*1024, http.StatusOK)
	return metadata.Validate(err)
}

func (d *Driver) doJSON(ctx context.Context, method, endpoint, op string, body, out any, maxBytes int64, okStatuses ...int) (int, error) {
	return forgetypes.DoJSON(ctx, forgetypes.HTTPRequest{
		Client:      d.httpClient,
		Method:      method,
		URL:         endpoint,
		Body:        body,
		SetHeaders:  d.setHeaders,
		MaxBytes:    maxBytes,
		OKStatuses:  okStatuses,
		Provider:    "gitea",
		Operation:   op,
		RedactToken: d.token,
	}, out)
}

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
	payloadMap := map[string]any{"body": req.Body, "event": providerEvent}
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
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), req.PRNumber)
	var parsed struct {
		ID    int64  `json:"id"`
		State string `json:"state"`
	}
	if _, err := d.doJSON(ctx, http.MethodPost, endpoint, fmt.Sprintf("create PR #%d review", req.PRNumber), payloadMap, &parsed, 128*1024, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
	}
	return &forgetypes.PRReviewResult{ID: parsed.ID, Event: event}, nil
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
	endpoint := fmt.Sprintf("%s/repos/%s/%s/statuses/%s", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), url.PathEscape(strings.TrimSpace(req.SHA)))
	var parsed struct {
		ID    int64  `json:"id"`
		State string `json:"state"`
	}
	if _, err := d.doJSON(ctx, http.MethodPost, endpoint, "create commit status", payloadMap, &parsed, 64*1024, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
	}
	return &forgetypes.CommitStatusResult{ID: parsed.ID, State: req.State}, nil
}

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
	endpoint := fmt.Sprintf("%s/repos/%s/%s/collaborators/%s/permission", d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), url.PathEscape(login))
	var parsed struct {
		Permission string `json:"permission"`
	}
	status, err := d.doJSON(ctx, http.MethodGet, endpoint, "get collaborator permission", nil, &parsed, 64*1024, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, err
	}
	if status == http.StatusNotFound {
		return forgetypes.CollaboratorPermissionNone, nil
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
