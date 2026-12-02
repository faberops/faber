package gitlab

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

const gitlabProviderName = "gitlab"

// gitlabDiffRefs holds the merge request diff coordinates required to anchor
// an inline discussion.
type gitlabDiffRefs struct {
	BaseSHA  string `json:"base_sha"`
	HeadSHA  string `json:"head_sha"`
	StartSHA string `json:"start_sha"`
}

// getMRDiffRefs fetches the diff coordinates of a merge request.
func (d *Driver) getMRDiffRefs(ctx context.Context, prNumber int) (*gitlabDiffRefs, error) {
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d", d.apiBaseURL, d.projectID, prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitlab: build get MR !%d request: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: get MR !%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read MR !%d response: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: get MR !%d returned HTTP %d", prNumber, resp.StatusCode)
	}

	var parsed struct {
		DiffRefs *gitlabDiffRefs `json:"diff_refs"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitlab: decode MR !%d response: %w", prNumber, err)
	}
	if parsed.DiffRefs == nil {
		return nil, fmt.Errorf("gitlab: MR !%d returned no diff refs", prNumber)
	}
	return parsed.DiffRefs, nil
}

// createMRDiscussion posts a discussion on a merge request. A non-nil position
// anchors the discussion to a diff line.
func (d *Driver) createMRDiscussion(ctx context.Context, prNumber int, bodyText string, position map[string]any) (int64, error) {
	payloadMap := map[string]any{"body": bodyText}
	if position != nil {
		payloadMap["position"] = position
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return 0, fmt.Errorf("gitlab: marshal MR !%d discussion: %w", prNumber, err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d/discussions", d.apiBaseURL, d.projectID, prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, fmt.Errorf("gitlab: build MR !%d discussion request: %w", prNumber, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("gitlab: create MR !%d discussion: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return 0, fmt.Errorf("gitlab: read MR !%d discussion response: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("gitlab: create MR !%d discussion returned HTTP %d", prNumber, resp.StatusCode)
	}

	var parsed struct {
		ID    string `json:"id"`
		Notes []struct {
			ID int64 `json:"id"`
		} `json:"notes"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, fmt.Errorf("gitlab: decode MR !%d discussion response: %w", prNumber, err)
	}
	if len(parsed.Notes) > 0 {
		return parsed.Notes[0].ID, nil
	}
	return 0, nil
}

// approveMR approves a merge request through the GitLab approve endpoint.
func (d *Driver) approveMR(ctx context.Context, prNumber int) error {
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d/approve", d.apiBaseURL, d.projectID, prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("gitlab: build approve MR !%d request: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab: approve MR !%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("gitlab: read approve MR !%d response: %w", prNumber, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitlab: approve MR !%d returned HTTP %d", prNumber, resp.StatusCode)
	}
	return nil
}

// CreatePRReview publishes a structured review on a GitLab merge request.
// The review body becomes a merge request note and inline comments become
// diff discussions. The APPROVE event additionally calls the approve endpoint.
func (d *Driver) CreatePRReview(ctx context.Context, req forgetypes.PRReviewRequest) (*forgetypes.PRReviewResult, error) {
	if err := forgetypes.ValidatePRReviewRequest(req); err != nil {
		return nil, err
	}
	event, err := forgetypes.NormalizeReviewEvent(req.Event)
	if err != nil {
		return nil, err
	}
	if event == forgetypes.ReviewEventRequestChanges {
		return nil, forgetypes.NewUnsupportedError(gitlabProviderName, "request changes review")
	}

	var diffRefs *gitlabDiffRefs
	if len(req.Comments) > 0 {
		diffRefs, err = d.getMRDiffRefs(ctx, req.PRNumber)
		if err != nil {
			return nil, err
		}
	}

	var firstNoteID int64
	if body := strings.TrimSpace(req.Body); body != "" {
		noteID, noteErr := d.createMRDiscussion(ctx, req.PRNumber, body, nil)
		if noteErr != nil {
			return nil, noteErr
		}
		firstNoteID = noteID
	}

	for _, comment := range req.Comments {
		side, sideErr := forgetypes.NormalizeReviewSide(comment.Side)
		if sideErr != nil {
			return nil, sideErr
		}
		position := map[string]any{
			"base_sha":      diffRefs.BaseSHA,
			"head_sha":      diffRefs.HeadSHA,
			"start_sha":     diffRefs.StartSHA,
			"position_type": "text",
		}
		if side == forgetypes.ReviewSideLeft {
			position["old_path"] = strings.TrimSpace(comment.Path)
			position["old_line"] = comment.Line
		} else {
			position["new_path"] = strings.TrimSpace(comment.Path)
			position["new_line"] = comment.Line
		}
		if _, discErr := d.createMRDiscussion(ctx, req.PRNumber, forgetypes.RenderReviewCommentBody(comment), position); discErr != nil {
			return nil, discErr
		}
	}

	if event == forgetypes.ReviewEventApprove {
		if err := d.approveMR(ctx, req.PRNumber); err != nil {
			return nil, err
		}
	}

	return &forgetypes.PRReviewResult{
		ID:    firstNoteID,
		Event: event,
	}, nil
}

// SetCommitStatus publishes a commit status for a reviewed commit SHA.
// GitLab has no error state, so the error state is published as failed.
func (d *Driver) SetCommitStatus(ctx context.Context, req forgetypes.CommitStatusRequest) (*forgetypes.CommitStatusResult, error) {
	if err := forgetypes.ValidateCommitStatusRequest(req); err != nil {
		return nil, err
	}
	state, err := gitlabCommitStatusState(req.State)
	if err != nil {
		return nil, err
	}
	payloadMap := map[string]any{
		"state":       state,
		"name":        strings.TrimSpace(req.Context),
		"description": forgetypes.TruncateCommitStatusDescription(req.Description),
	}
	if strings.TrimSpace(req.TargetURL) != "" {
		payloadMap["target_url"] = strings.TrimSpace(req.TargetURL)
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("gitlab: marshal commit status request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/statuses/%s",
		d.apiBaseURL, d.projectID, url.PathEscape(strings.TrimSpace(req.SHA)))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitlab: build commit status request: %w", err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitlab: create commit status: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read commit status response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: create commit status returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		ID    int64  `json:"id"`
		SHA   string `json:"sha"`
		State string `json:"status"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitlab: decode commit status response: %w", err)
	}
	return &forgetypes.CommitStatusResult{
		ID:    parsed.ID,
		State: req.State,
	}, nil
}

// gitlabCommitStatusState maps a Faber commit status state onto a GitLab state.
func gitlabCommitStatusState(state forgetypes.CommitStatusState) (string, error) {
	switch state {
	case forgetypes.CommitStatusStatePending:
		return "pending", nil
	case forgetypes.CommitStatusStateSuccess:
		return "success", nil
	case forgetypes.CommitStatusStateFailure, forgetypes.CommitStatusStateError:
		return "failed", nil
	default:
		return "", fmt.Errorf("gitlab: unknown commit status state %q", string(state))
	}
}

// CheckCollaboratorPermission resolves the project access level of a member.
// A missing member resolves to none so callers fail closed.
func (d *Driver) CheckCollaboratorPermission(ctx context.Context, username string) (forgetypes.CollaboratorPermission, error) {
	login := strings.TrimSpace(username)
	if login == "" {
		return forgetypes.CollaboratorPermissionNone, errors.New("forge/gitlab: username is required")
	}
	endpoint := fmt.Sprintf("%s/projects/%s/members/all/%s",
		d.apiBaseURL, d.projectID, url.PathEscape(login))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitlab: build member request for %q: %w", login, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitlab: get member %q: %w", login, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode == http.StatusNotFound {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitlab: drain member body: %w", forgetypes.SanitizeError(copyErr, d.token))
		}
		return forgetypes.CollaboratorPermissionNone, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitlab: read member %q response: %w", login, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitlab: get member %q returned HTTP %d", login, resp.StatusCode)
	}

	var parsed struct {
		AccessLevel int `json:"access_level"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return forgetypes.CollaboratorPermissionNone, fmt.Errorf("gitlab: decode member %q response: %w", login, err)
	}
	return gitlabAccessLevelPermission(parsed.AccessLevel), nil
}

// gitlabAccessLevelPermission maps a GitLab access level onto a collaborator permission.
func gitlabAccessLevelPermission(accessLevel int) forgetypes.CollaboratorPermission {
	switch accessLevel {
	case 50:
		return forgetypes.CollaboratorPermissionAdmin
	case 40:
		return forgetypes.CollaboratorPermissionMaintain
	case 30:
		return forgetypes.CollaboratorPermissionWrite
	case 20, 10:
		return forgetypes.CollaboratorPermissionRead
	default:
		return forgetypes.CollaboratorPermissionNone
	}
}
