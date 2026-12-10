package gitlab

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	return d.createPRReview(ctx, req, "", nil)
}

// DeliverPRCommentReview recovers each note separately because GitLab publishes
// the summary and inline discussions with independent requests.
func (d *Driver) DeliverPRCommentReview(ctx context.Context, req forgetypes.PRReviewRequest, marker string, recovering bool) (*forgetypes.PRReviewResult, bool, error) {
	var seen map[int]int64
	if recovering {
		seen = make(map[int]int64)
		wanted := make(map[int]string, len(req.Comments)+1)
		if strings.TrimSpace(req.Body) != "" {
			wanted[0] = reviewPartMarker(marker, 0)
		}
		for i := range req.Comments {
			wanted[i+1] = reviewPartMarker(marker, i+1)
		}
		if err := d.visitReviewAnswerNotes(ctx, req.PRNumber, func(note gitlabNote) bool {
			for i, part := range wanted {
				if forgetypes.HasReviewAnswerMarker(note.Body, part) {
					seen[i] = note.ID
					delete(wanted, i)
					break
				}
			}
			return len(wanted) == 0
		}); err != nil {
			return nil, false, err
		}
		if len(wanted) == 0 {
			return nil, true, nil
		}
	}
	result, err := d.createPRReview(ctx, req, marker, seen)
	return result, false, err
}

func reviewPartMarker(marker string, part int) string {
	if marker == "" {
		return ""
	}
	// A published summary must not reveal the markers of missing inline notes.
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s:%d", marker, part)))
}

// FindPRAnswer looks for a conversation comment from an interrupted write.
func (d *Driver) FindPRAnswer(ctx context.Context, prNumber int, marker string, _ bool) (bool, error) {
	found := false
	err := d.visitReviewAnswerNotes(ctx, prNumber, func(note gitlabNote) bool {
		found = note.Position == nil && forgetypes.HasReviewAnswerMarker(note.Body, marker)
		return found
	})
	return found, err
}

func (d *Driver) visitReviewAnswerNotes(ctx context.Context, prNumber int, visit func(gitlabNote) bool) error {
	for page := 1; ; page++ {
		discussions, err := d.fetchDiscussionsPage(ctx, prNumber, page)
		if err != nil || len(discussions) == 0 {
			return err
		}
		for _, discussion := range discussions {
			for _, note := range discussion.Notes {
				if !note.System && visit(note) {
					return nil
				}
			}
		}
	}
}

func (d *Driver) createPRReview(ctx context.Context, req forgetypes.PRReviewRequest, marker string, seen map[int]int64) (*forgetypes.PRReviewResult, error) {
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
	for i := range req.Comments {
		if seen[i+1] == 0 {
			diffRefs, err = d.getMRDiffRefs(ctx, req.PRNumber)
			if err != nil {
				return nil, err
			}
			break
		}
	}

	firstNoteID := seen[0]
	if body := strings.TrimSpace(req.Body); body != "" && firstNoteID == 0 {
		body = forgetypes.AppendReviewAnswerMarker(body, reviewPartMarker(marker, 0))
		noteID, noteErr := d.createMRDiscussion(ctx, req.PRNumber, body, nil)
		if noteErr != nil {
			return nil, noteErr
		}
		firstNoteID = noteID
	}

	for i, comment := range req.Comments {
		if seen[i+1] != 0 {
			continue
		}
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
		body := forgetypes.AppendReviewAnswerMarker(forgetypes.RenderReviewCommentBody(comment), reviewPartMarker(marker, i+1))
		if _, discErr := d.createMRDiscussion(ctx, req.PRNumber, body, position); discErr != nil {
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
