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
	"strconv"
	"strings"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// CreateIssue creates a new GitLab issue or returns an existing open issue with
// the same trimmed title when req.DedupeByTitle is true.
func (d *Driver) CreateIssue(ctx context.Context, req forgetypes.CreateIssueRequest) (res *forgetypes.IssueResult, err error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return nil, errors.New("gitlab: issue title is required")
	}

	if req.DedupeByTitle {
		existing, findErr := d.findOpenIssueByTitle(ctx, title)
		if findErr != nil {
			return nil, findErr
		}
		if existing != nil {
			return &forgetypes.IssueResult{
				Number:       existing.IID,
				URL:          existing.WebURL,
				Deduplicated: true,
			}, nil
		}
	}

	description := forgetypes.AppendFooterAttribution(req.Body, req.Attribution)
	payloadMap := map[string]any{
		"title":       title,
		"description": description,
	}
	if labels := forgetypes.NormalizeLabels(req.Labels); len(labels) > 0 {
		payloadMap["labels"] = strings.Join(labels, ",")
	}
	if assignees := forgetypes.NormalizeAssignees(req.Assignees); len(assignees) > 0 {
		ids, lookupErr := d.resolveUserIDs(ctx, assignees)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if len(ids) > 0 {
			payloadMap["assignee_ids"] = ids
		}
	}

	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("gitlab: marshal create issue request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/issues", d.apiBaseURL, d.projectID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitlab: build create issue request: %w", err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitlab: create issue: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read create issue response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: create issue returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		IID    int32  `json:"iid"`
		WebURL string `json:"web_url"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitlab: decode create issue response: %w", err)
	}
	return &forgetypes.IssueResult{
		Number:       parsed.IID,
		URL:          strings.TrimSpace(parsed.WebURL),
		Deduplicated: false,
	}, nil
}

type gitlabIssue struct {
	IID    int32  `json:"iid"`
	Title  string `json:"title"`
	WebURL string `json:"web_url"`
}

func (d *Driver) findOpenIssueByTitle(ctx context.Context, title string) (issue *gitlabIssue, err error) {
	q := url.Values{}
	q.Set("state", "opened")
	q.Set("search", title)
	q.Set("in", "title")
	q.Set("per_page", strconv.Itoa(forgetypes.ReviewPageSize))
	endpoint := fmt.Sprintf("%s/projects/%s/issues?%s", d.apiBaseURL, d.projectID, q.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitlab: build list issues request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: list issues: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read list issues response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: list issues returned HTTP %d", resp.StatusCode)
	}

	var items []gitlabIssue
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("gitlab: decode list issues response: %w", err)
	}
	for i := range items {
		if strings.TrimSpace(items[i].Title) == title {
			items[i].WebURL = strings.TrimSpace(items[i].WebURL)
			return &items[i], nil
		}
	}
	return nil, nil
}

func (d *Driver) resolveUserIDs(ctx context.Context, usernames []string) ([]int64, error) {
	ids := make([]int64, 0, len(usernames))
	for _, uname := range usernames {
		id, found, err := d.lookupUserID(ctx, uname)
		if err != nil {
			return nil, err
		}
		if found {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (d *Driver) lookupUserID(ctx context.Context, username string) (id int64, found bool, err error) {
	q := url.Values{}
	q.Set("username", username)
	endpoint := fmt.Sprintf("%s/users?%s", d.apiBaseURL, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, false, fmt.Errorf("gitlab: build lookup user %q request: %w", username, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, false, fmt.Errorf("gitlab: lookup user %q: %w", username, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, false, fmt.Errorf("gitlab: read lookup user %q response: %w", username, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return 0, false, fmt.Errorf("gitlab: lookup user %q returned HTTP %d", username, resp.StatusCode)
	}

	var users []struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	}
	if err := json.Unmarshal(body, &users); err != nil {
		return 0, false, fmt.Errorf("gitlab: decode lookup user %q response: %w", username, err)
	}
	for _, u := range users {
		if strings.EqualFold(strings.TrimSpace(u.Username), username) && u.ID > 0 {
			return u.ID, true, nil
		}
	}
	return 0, false, nil
}

// CommentOnPR posts a markdown note on an existing GitLab Merge Request.
func (d *Driver) CommentOnPR(ctx context.Context, req forgetypes.CommentOnPRRequest) (res *forgetypes.CommentResult, err error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive")
	}
	noteBody := forgetypes.AppendFooterAttribution(req.Body, req.Attribution)
	if strings.TrimSpace(noteBody) == "" {
		return nil, errors.New("gitlab: comment body is required")
	}

	payload, err := json.Marshal(map[string]string{"body": noteBody})
	if err != nil {
		return nil, fmt.Errorf("gitlab: marshal MR !%d note: %w", req.PRNumber, err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d/notes",
		d.apiBaseURL, d.projectID, req.PRNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitlab: build MR !%d note request: %w", req.PRNumber, err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitlab: post note on MR !%d: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read MR !%d note response: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: post note on MR !%d returned HTTP %d", req.PRNumber, resp.StatusCode)
	}

	var parsed struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitlab: decode MR !%d note response: %w", req.PRNumber, err)
	}
	return &forgetypes.CommentResult{
		ID: parsed.ID,
	}, nil
}

// PushToPR fetches MR metadata, verifies the MR is open and its author matches
// req.AllowedAuthors (fail closed), and pushes validated file changes onto the
// MR source branch with Co-authored-by attribution.
func (d *Driver) PushToPR(ctx context.Context, req forgetypes.PushToPRRequest) (*forgetypes.PRResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive")
	}
	if req.Diff == nil || (len(req.Diff.Additions) == 0 && len(req.Diff.Deletions) == 0) {
		return nil, errors.New("gitlab: push_to_pr requires non-empty diff")
	}
	if len(req.AllowedAuthors) == 0 {
		return nil, errors.New("forge: push_to_pr denied: allowedAuthors allowlist is empty")
	}

	info, err := d.GetPullRequestInfo(ctx, req.PRNumber)
	if err != nil {
		return nil, err
	}
	if info.State != faberv1alpha1.PullRequestStateOpen {
		return nil, fmt.Errorf("gitlab: push_to_pr denied: MR !%d is %s, not open", req.PRNumber, info.State)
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
		headline = fmt.Sprintf("fix: update MR !%d", req.PRNumber)
	}
	commitBody := forgetypes.BuildPushToPRCommitBody(req)
	commitMsg := headline
	if commitBody != "" {
		commitMsg = headline + "\n\n" + commitBody
	}

	actions, err := d.buildCommitActions(ctx, info.HeadRef, true, req.Diff)
	if err != nil {
		return nil, err
	}
	commitSHA, err := d.createCommit(ctx, info.HeadRef, commitMsg, actions)
	if err != nil {
		return nil, err
	}

	return &forgetypes.PRResult{
		Number:    int32(req.PRNumber), // #nosec G115 -- merge request IIDs are bounded positive integers
		URL:       info.HTMLURL,
		Branch:    info.HeadRef,
		CommitSHA: commitSHA,
		Verified:  false,
		Author:    info.Author,
	}, nil
}

// EnableAutoMerge schedules merge-when-pipeline-succeeds on a GitLab Merge Request.
func (d *Driver) EnableAutoMerge(ctx context.Context, req forgetypes.AutoMergeRequest) (*forgetypes.AutoMergeResult, error) {
	return d.mergeMR(ctx, req, true)
}

// MergePR merges an open GitLab Merge Request immediately.
func (d *Driver) MergePR(ctx context.Context, req forgetypes.AutoMergeRequest) (*forgetypes.AutoMergeResult, error) {
	return d.mergeMR(ctx, req, false)
}

func (d *Driver) mergeMR(ctx context.Context, req forgetypes.AutoMergeRequest, autoMerge bool) (res *forgetypes.AutoMergeResult, err error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive")
	}
	method, err := forgetypes.NormalizeMergeMethod(req.MergeMethod)
	if err != nil {
		return nil, err
	}

	payloadMap := map[string]any{
		"squash": method == forgetypes.MergeMethodSquash,
	}
	if autoMerge {
		payloadMap["merge_when_pipeline_succeeds"] = true
	}
	if strings.TrimSpace(req.ExpectedHead) != "" {
		payloadMap["sha"] = strings.TrimSpace(req.ExpectedHead)
	}
	msg := strings.TrimSpace(req.CommitTitle)
	if body := strings.TrimSpace(req.CommitMessage); body != "" {
		if msg != "" {
			msg = msg + "\n\n" + body
		} else {
			msg = body
		}
	}
	if msg != "" {
		if method == forgetypes.MergeMethodSquash {
			payloadMap["squash_commit_message"] = msg
		} else {
			payloadMap["merge_commit_message"] = msg
		}
	}

	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, fmt.Errorf("gitlab: marshal merge MR !%d request: %w", req.PRNumber, err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d/merge",
		d.apiBaseURL, d.projectID, req.PRNumber)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("gitlab: build merge MR !%d request: %w", req.PRNumber, err)
	}
	d.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gitlab: merge MR !%d: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read merge MR !%d response: %w", req.PRNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return nil, fmt.Errorf("gitlab: merge MR !%d returned HTTP %d", req.PRNumber, resp.StatusCode)
	}

	var parsed struct {
		State          string `json:"state"`
		MergeCommitSHA string `json:"merge_commit_sha"`
		SquashCommit   string `json:"squash_commit_sha"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("gitlab: decode merge MR !%d response: %w", req.PRNumber, err)
		}
	}
	commitSHA := strings.TrimSpace(parsed.MergeCommitSHA)
	if commitSHA == "" {
		commitSHA = strings.TrimSpace(parsed.SquashCommit)
	}
	merged := strings.EqualFold(strings.TrimSpace(parsed.State), "merged") || !autoMerge
	return &forgetypes.AutoMergeResult{
		PRNumber:    int32(req.PRNumber), // #nosec G115 -- merge request IIDs are bounded positive integers
		Enabled:     autoMerge,
		Merged:      merged,
		MergeMethod: method,
		CommitSHA:   commitSHA,
	}, nil
}
