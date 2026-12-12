package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// ProbeRepository checks read access to repository metadata.
func (d *Driver) ProbeRepository(ctx context.Context) error {
	endpoint := fmt.Sprintf("%s/projects/%s", d.apiBaseURL, d.projectID)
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
		Provider:    "gitlab",
		Operation:   op,
		RedactToken: d.token,
	}, out)
}

// CreateIssue creates a new GitLab issue or returns an existing open issue with
// the same trimmed title when req.DedupeByTitle is true.
func (d *Driver) CreateIssue(ctx context.Context, req forgetypes.CreateIssueRequest) (*forgetypes.IssueResult, error) {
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
			return &forgetypes.IssueResult{Number: existing.IID, URL: existing.WebURL, Deduplicated: true}, nil
		}
	}
	payloadMap := map[string]any{"title": title, "description": forgetypes.AppendFooterAttribution(req.Body, req.Attribution)}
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
	endpoint := fmt.Sprintf("%s/projects/%s/issues", d.apiBaseURL, d.projectID)
	var parsed struct {
		IID    int32  `json:"iid"`
		WebURL string `json:"web_url"`
	}
	if _, err := d.doJSON(ctx, http.MethodPost, endpoint, "create issue", payloadMap, &parsed, 128*1024, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
	}
	return &forgetypes.IssueResult{Number: parsed.IID, URL: strings.TrimSpace(parsed.WebURL)}, nil
}

type gitlabIssue struct {
	IID    int32  `json:"iid"`
	Title  string `json:"title"`
	WebURL string `json:"web_url"`
}

func (d *Driver) findOpenIssueByTitle(ctx context.Context, title string) (*gitlabIssue, error) {
	q := url.Values{"state": {"opened"}, "search": {title}, "in": {"title"}, "per_page": {strconv.Itoa(forgetypes.ReviewPageSize)}}
	endpoint := fmt.Sprintf("%s/projects/%s/issues?%s", d.apiBaseURL, d.projectID, q.Encode())
	var items []gitlabIssue
	if _, err := d.doJSON(ctx, http.MethodGet, endpoint, "list issues", nil, &items, 512*1024, http.StatusOK); err != nil {
		return nil, err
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

func (d *Driver) lookupUserID(ctx context.Context, username string) (int64, bool, error) {
	endpoint := fmt.Sprintf("%s/users?%s", d.apiBaseURL, url.Values{"username": {username}}.Encode())
	var users []struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	}
	if _, err := d.doJSON(ctx, http.MethodGet, endpoint, fmt.Sprintf("lookup user %q", username), nil, &users, 64*1024, http.StatusOK); err != nil {
		return 0, false, err
	}
	for _, u := range users {
		if strings.EqualFold(strings.TrimSpace(u.Username), username) && u.ID > 0 {
			return u.ID, true, nil
		}
	}
	return 0, false, nil
}

// CommentOnPR posts a markdown note on an existing GitLab Merge Request.
func (d *Driver) CommentOnPR(ctx context.Context, req forgetypes.CommentOnPRRequest) (*forgetypes.CommentResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive")
	}
	noteBody := forgetypes.AppendFooterAttribution(req.Body, req.Attribution)
	if strings.TrimSpace(noteBody) == "" {
		return nil, errors.New("gitlab: comment body is required")
	}
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d/notes", d.apiBaseURL, d.projectID, req.PRNumber)
	var parsed struct {
		ID int64 `json:"id"`
	}
	if _, err := d.doJSON(ctx, http.MethodPost, endpoint, fmt.Sprintf("post note on MR !%d", req.PRNumber), map[string]string{"body": noteBody}, &parsed, 128*1024, http.StatusCreated, http.StatusOK); err != nil {
		return nil, err
	}
	return &forgetypes.CommentResult{ID: parsed.ID}, nil
}

// PushToPR fetches MR metadata, verifies the MR is open and its author matches
// req.AllowedAuthors (fail closed), and pushes validated file changes onto the MR source branch.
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
	if info.State != faberv1beta1.PullRequestStateOpen {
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
	commitMsg := headline
	if commitBody := forgetypes.BuildPushToPRCommitBody(req); commitBody != "" {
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

func (d *Driver) mergeMR(ctx context.Context, req forgetypes.AutoMergeRequest, autoMerge bool) (*forgetypes.AutoMergeResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive")
	}
	method, err := forgetypes.NormalizeMergeMethod(req.MergeMethod)
	if err != nil {
		return nil, err
	}
	payloadMap := map[string]any{"squash": method == forgetypes.MergeMethodSquash}
	if autoMerge {
		payloadMap["merge_when_pipeline_succeeds"] = true
	}
	if strings.TrimSpace(req.ExpectedHead) != "" {
		payloadMap["sha"] = strings.TrimSpace(req.ExpectedHead)
	}
	msg := strings.TrimSpace(req.CommitTitle)
	if body := strings.TrimSpace(req.CommitMessage); body != "" {
		if msg != "" {
			msg += "\n\n" + body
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
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d/merge", d.apiBaseURL, d.projectID, req.PRNumber)
	var parsed struct {
		State          string `json:"state"`
		MergeCommitSHA string `json:"merge_commit_sha"`
		SquashCommit   string `json:"squash_commit_sha"`
	}
	if _, err := d.doJSON(ctx, http.MethodPut, endpoint, fmt.Sprintf("merge MR !%d", req.PRNumber), payloadMap, &parsed, 128*1024, http.StatusOK, http.StatusAccepted); err != nil {
		return nil, forgetypes.MergeError(err, d.token)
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
