// Package gitlab implements the unified forge driver against GitLab REST API v4.
package gitlab

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

const (
	// DefaultBaseURL is the default public GitLab instance base URL.
	DefaultBaseURL = "https://gitlab.com"
)

// Config configures a GitLab REST API v4 forge driver for one repository.
type Config struct {
	BaseURL       string
	Owner         string
	Repo          string
	DefaultBranch string
	BranchPrefix  string
	Token         string
	HTTPClient    *http.Client
	Metrics       *observability.Metrics
	Now           func() time.Time
}

// Driver implements forge.Forge for GitLab (SaaS or self-hosted) using PRIVATE-TOKEN auth.
type Driver struct {
	apiBaseURL    string
	projectID     string
	owner         string
	repo          string
	defaultBranch string
	branchPrefix  string
	token         string
	httpClient    *http.Client
	metrics       *observability.Metrics
	now           func() time.Time
}

// New constructs a validated GitLab REST API v4 forge Driver.
func New(cfg Config) (*Driver, error) {
	owner := strings.Trim(strings.TrimSpace(cfg.Owner), "/")
	repo := strings.Trim(strings.TrimSpace(cfg.Repo), "/")
	if owner == "" || repo == "" {
		return nil, errors.New("gitlab: owner and repo are required")
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("gitlab: api token is required")
	}

	rawBase := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if rawBase == "" {
		rawBase = DefaultBaseURL
	}
	rawBase = strings.TrimSuffix(rawBase, "/api/v4")
	parsed, err := url.Parse(rawBase)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("gitlab: baseUrl must be a valid http or https URL")
	}

	defaultBranch := strings.TrimSpace(cfg.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = forgetypes.DefaultBaseBranch
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Driver{
		apiBaseURL:    rawBase + "/api/v4",
		projectID:     url.PathEscape(owner + "/" + repo),
		owner:         owner,
		repo:          repo,
		defaultBranch: defaultBranch,
		branchPrefix:  forgetypes.NormalizeBranchPrefix(cfg.BranchPrefix),
		token:         token,
		httpClient:    forgetypes.EnsureHTTPClient(cfg.HTTPClient),
		metrics:       cfg.Metrics,
		now:           nowFn,
	}, nil
}

// Provider returns faberv1beta1.ForgeProviderGitLab.
func (d *Driver) Provider() faberv1beta1.ForgeProvider {
	return faberv1beta1.ForgeProviderGitLab
}

// FetchFile reads a single raw file from the GitLab repository at ref.
// Missing files return (nil, false, nil).
func (d *Driver) FetchFile(ctx context.Context, ref, filePath string) (content []byte, found bool, err error) {
	cleaned, err := forgetypes.CleanRepoPath(filePath)
	if err != nil {
		return nil, false, err
	}
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = d.defaultBranch
	}
	endpoint := fmt.Sprintf("%s/projects/%s/repository/files/%s/raw?ref=%s",
		d.apiBaseURL,
		d.projectID,
		url.PathEscape(cleaned),
		url.QueryEscape(targetRef),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, forgetypes.SanitizeError(err, d.token)
	}
	req.Header.Set("PRIVATE-TOKEN", d.token)
	req.Header.Set("User-Agent", "faberops-faber")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, false, forgetypes.SanitizeError(err, d.token)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = forgetypes.SanitizeError(closeErr, d.token)
		}
	}()

	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return nil, false, forgetypes.SanitizeError(fmt.Errorf("gitlab: fetch file %q returned HTTP %d: %w", cleaned, resp.StatusCode, readErr), d.token)
		}
		return nil, false, forgetypes.SanitizeError(fmt.Errorf("gitlab: fetch file %q returned HTTP %d: %s", cleaned, resp.StatusCode, strings.TrimSpace(string(msg))), d.token)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, forgetypes.MaxSingleFileBytes+1))
	if err != nil {
		return nil, false, forgetypes.SanitizeError(err, d.token)
	}
	if len(data) > forgetypes.MaxSingleFileBytes {
		data = data[:forgetypes.MaxSingleFileBytes]
	}
	return data, true, nil
}

// FetchRepoBundle downloads a repository tar.gz archive at ref and enriches it
// with recent commit history for commitPaths.
func (d *Driver) FetchRepoBundle(ctx context.Context, ref string, commitPaths []string) (*sandbox.RepoBundle, error) {
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = d.defaultBranch
	}

	headSHA, exists, err := d.getBranchHeadSHA(ctx, targetRef)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("gitlab: branch %q not found on %s/%s", targetRef, d.owner, d.repo)
	}

	archive, err := d.downloadArchive(ctx, headSHA)
	if err != nil {
		return nil, err
	}

	var recent []sandbox.CommitHistoryEntry
	seenSHA := make(map[string]struct{})
	pathsToQuery := commitPaths
	if len(pathsToQuery) == 0 {
		pathsToQuery = []string{""}
	}
	for _, p := range pathsToQuery {
		commits, listErr := d.listPathCommits(ctx, headSHA, p, forgetypes.DefaultCommitLogLimit)
		if listErr != nil {
			continue
		}
		for _, cm := range commits {
			if _, ok := seenSHA[cm.SHA]; ok {
				continue
			}
			seenSHA[cm.SHA] = struct{}{}
			recent = append(recent, cm)
		}
	}

	return &sandbox.RepoBundle{
		Archive:       archive,
		BaseCommitSHA: headSHA,
		DefaultBranch: targetRef,
		RecentCommits: recent,
	}, nil
}

// SyncPullRequest creates the deterministic branch if missing, writes an atomic
// multi-file commit via GitLab Commits API and opens or updates a single Merge Request.
func (d *Driver) SyncPullRequest(ctx context.Context, req forgetypes.SyncPRRequest) (*forgetypes.SyncPRResult, error) {
	defaultBranch := strings.TrimSpace(req.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = d.defaultBranch
	}
	branchPrefix := strings.TrimSpace(req.BranchPrefix)
	if branchPrefix == "" {
		branchPrefix = d.branchPrefix
	}

	branch, err := forgetypes.DeterministicBranchName(branchPrefix, req.PolicyName, req.DedupeKey, defaultBranch)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}

	if req.DryRun || req.Diff == nil || (len(req.Diff.Additions) == 0 && len(req.Diff.Deletions) == 0) {
		d.recordPRMetric(req.PolicyName, observability.PRActionSkipped)
		return &forgetypes.SyncPRResult{
			Status: &faberv1beta1.PullRequestStatus{
				Branch: branch,
				State:  faberv1beta1.PullRequestStateSkipped,
			},
			Action: observability.PRActionSkipped,
		}, nil
	}

	_, baseExists, err := d.getBranchHeadSHA(ctx, defaultBranch)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}
	if !baseExists {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, fmt.Errorf("gitlab: default branch %q does not exist", defaultBranch)
	}

	_, branchExists, err := d.getBranchHeadSHA(ctx, branch)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}
	if !branchExists {
		if err := d.createBranch(ctx, branch, defaultBranch); err != nil {
			d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
			return nil, err
		}
	}

	headline := forgetypes.BuildPRTitle(req)
	commitBody := forgetypes.BuildCommitBody(req)
	commitMsg := headline
	if commitBody != "" {
		commitMsg = headline + "\n\n" + commitBody
	}

	actions, err := d.buildCommitActions(ctx, branch, branchExists, req.Diff)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}

	commitSHA, err := d.createCommit(ctx, branch, commitMsg, actions)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}

	mrTitle := formatMRTitle(headline, req.Draft)
	mrBody := forgetypes.BuildPRBody(req)
	labels := forgetypes.NormalizeLabels(req.Labels)

	existing, err := d.findOpenMR(ctx, branch, defaultBranch)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}

	var (
		mrIID  int32
		mrURL  string
		action observability.PRAction
	)
	if existing != nil {
		mrIID, mrURL, err = d.updateMR(ctx, existing.IID, mrTitle, mrBody, labels)
		if err != nil {
			d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
			return nil, err
		}
		action = observability.PRActionUpdated
	} else {
		mrIID, mrURL, err = d.createMR(ctx, branch, defaultBranch, mrTitle, mrBody, labels)
		if err != nil {
			d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
			return nil, err
		}
		action = observability.PRActionOpened
	}

	d.recordPRMetric(req.PolicyName, action)
	return &forgetypes.SyncPRResult{
		Status: &faberv1beta1.PullRequestStatus{
			URL:       mrURL,
			Number:    mrIID,
			Branch:    branch,
			CommitSHA: commitSHA,
			Verified:  false,
			State:     faberv1beta1.PullRequestStateOpen,
		},
		Action: action,
	}, nil
}

// GetPullRequestInfo fetches the current GitLab Merge Request state and head metadata.
func (d *Driver) GetPullRequestInfo(ctx context.Context, prNumber int) (info *forgetypes.PRInfo, err error) {
	if prNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive")
	}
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
		State           string  `json:"state"`
		MergedAt        *string `json:"merged_at"`
		MergeCommitSHA  string  `json:"merge_commit_sha"`
		SquashCommitSHA string  `json:"squash_commit_sha"`
		SHA             string  `json:"sha"`
		SourceBranch    string  `json:"source_branch"`
		TargetBranch    string  `json:"target_branch"`
		WebURL          string  `json:"web_url"`
		Author          *struct {
			Username string `json:"username"`
		} `json:"author"`
		DiffRefs *struct {
			HeadSHA string `json:"head_sha"`
		} `json:"diff_refs"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitlab: decode MR !%d response: %w", prNumber, err)
	}

	headSHA := strings.TrimSpace(parsed.SHA)
	if headSHA == "" && parsed.DiffRefs != nil {
		headSHA = strings.TrimSpace(parsed.DiffRefs.HeadSHA)
	}
	author := ""
	if parsed.Author != nil {
		author = strings.TrimSpace(parsed.Author.Username)
	}
	out := &forgetypes.PRInfo{
		HeadSHA: headSHA,
		HeadRef: strings.TrimSpace(parsed.SourceBranch),
		BaseRef: strings.TrimSpace(parsed.TargetBranch),
		Author:  author,
		HTMLURL: strings.TrimSpace(parsed.WebURL),
	}
	if parsed.MergedAt != nil && strings.TrimSpace(*parsed.MergedAt) != "" {
		out.State = faberv1beta1.PullRequestStateMerged
		out.MergeCommitSHA = forgetypes.FallbackText(parsed.MergeCommitSHA, strings.TrimSpace(parsed.SquashCommitSHA))
		return out, nil
	}
	switch strings.ToLower(strings.TrimSpace(parsed.State)) {
	case "opened":
		out.State = faberv1beta1.PullRequestStateOpen
	case "merged":
		out.State = faberv1beta1.PullRequestStateMerged
		out.MergeCommitSHA = forgetypes.FallbackText(parsed.MergeCommitSHA, strings.TrimSpace(parsed.SquashCommitSHA))
	case "closed":
		out.State = faberv1beta1.PullRequestStateClosed
	default:
		return nil, fmt.Errorf("gitlab: MR !%d returned unrecognized state %q", prNumber, parsed.State)
	}
	return out, nil
}

// ListPullRequestReviews returns top-level (non-diff) MR discussion notes mapped
// onto normalized PRReviewFeedback items.
func (d *Driver) ListPullRequestReviews(ctx context.Context, prNumber int) ([]forgetypes.PRReviewFeedback, error) {
	if prNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive")
	}
	discussions, err := d.listDiscussions(ctx, prNumber)
	if err != nil {
		return nil, err
	}

	var out []forgetypes.PRReviewFeedback
	for _, disc := range discussions {
		for _, n := range disc.Notes {
			if n.System || n.Position != nil || n.Resolved {
				continue
			}
			body := strings.TrimSpace(n.Body)
			if body == "" {
				continue
			}
			state := "COMMENTED"
			if n.Resolvable {
				state = "CHANGES_REQUESTED"
			}
			out = append(out, forgetypes.PRReviewFeedback{
				ReviewID:    n.ID,
				Author:      noteAuthor(n.Author),
				State:       state,
				Body:        body,
				SubmittedAt: noteTimestamp(n.CreatedAt, n.UpdatedAt),
			})
		}
	}
	return out, nil
}

// ListPullRequestReviewComments returns inline diff discussion notes mapped
// onto normalized PRReviewFeedback items.
func (d *Driver) ListPullRequestReviewComments(ctx context.Context, prNumber int) ([]forgetypes.PRReviewFeedback, error) {
	if prNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive")
	}
	discussions, err := d.listDiscussions(ctx, prNumber)
	if err != nil {
		return nil, err
	}

	var out []forgetypes.PRReviewFeedback
	for _, disc := range discussions {
		for _, n := range disc.Notes {
			if n.System || n.Position == nil || n.Resolved {
				continue
			}
			body := strings.TrimSpace(n.Body)
			if body == "" {
				continue
			}
			path := strings.TrimSpace(n.Position.NewPath)
			if path == "" {
				path = strings.TrimSpace(n.Position.OldPath)
			}
			line := 0
			if n.Position.NewLine != nil && *n.Position.NewLine > 0 {
				line = *n.Position.NewLine
			} else if n.Position.OldLine != nil && *n.Position.OldLine > 0 {
				line = *n.Position.OldLine
			}
			state := "COMMENTED"
			if n.Resolvable {
				state = "CHANGES_REQUESTED"
			}
			out = append(out, forgetypes.PRReviewFeedback{
				ReviewID:      n.ID,
				CommentID:     n.ID,
				Author:        noteAuthor(n.Author),
				State:         state,
				Path:          path,
				Line:          line,
				Body:          body,
				SubmittedAt:   noteTimestamp(n.CreatedAt, n.UpdatedAt),
				HeadCommitSHA: strings.TrimSpace(n.Position.HeadSHA),
			})
		}
	}
	return out, nil
}

// ClosePullRequestWithComment posts an optional note on the MR and transitions it to closed.
func (d *Driver) ClosePullRequestWithComment(ctx context.Context, prNumber int, comment string) error {
	if prNumber <= 0 {
		return errors.New("gitlab: merge request iid must be positive")
	}
	if trimmed := strings.TrimSpace(comment); trimmed != "" {
		if err := d.createMRNote(ctx, prNumber, trimmed); err != nil {
			return err
		}
	}
	return d.closeMR(ctx, prNumber)
}

func (d *Driver) getBranchHeadSHA(ctx context.Context, branch string) (sha string, exists bool, err error) {
	endpoint := fmt.Sprintf("%s/projects/%s/repository/branches/%s",
		d.apiBaseURL, d.projectID, url.PathEscape(branch))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, fmt.Errorf("gitlab: build get branch %q request: %w", branch, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("gitlab: get branch %q: %w", branch, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode == http.StatusNotFound {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return "", false, fmt.Errorf("gitlab: drain 404 branch body: %w", forgetypes.SanitizeError(copyErr, d.token))
		}
		return "", false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", false, fmt.Errorf("gitlab: read branch %q response: %w", branch, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("gitlab: get branch %q returned HTTP %d", branch, resp.StatusCode)
	}

	var parsed struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("gitlab: decode branch %q response: %w", branch, err)
	}
	if parsed.Commit.ID == "" {
		return "", false, fmt.Errorf("gitlab: branch %q returned empty commit sha", branch)
	}
	return parsed.Commit.ID, true, nil
}

func (d *Driver) createBranch(ctx context.Context, branch, ref string) (err error) {
	if err := forgetypes.ValidateTargetBranch(branch, ref); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{
		"branch": branch,
		"ref":    ref,
	})
	if err != nil {
		return fmt.Errorf("gitlab: marshal create branch request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/repository/branches", d.apiBaseURL, d.projectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("gitlab: build create branch %q request: %w", branch, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab: create branch %q: %w", branch, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 16*1024)); copyErr != nil {
		return fmt.Errorf("gitlab: read create branch %q response: %w", branch, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitlab: create branch %q returned HTTP %d", branch, resp.StatusCode)
	}
	return nil
}

func (d *Driver) downloadArchive(ctx context.Context, sha string) (data []byte, err error) {
	q := url.Values{}
	if sha != "" {
		q.Set("sha", sha)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/repository/archive.tar.gz?%s", d.apiBaseURL, d.projectID, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitlab: build archive request: %w", err)
	}
	req.Header.Set("PRIVATE-TOKEN", d.token)
	req.Header.Set("Accept", "application/octet-stream, */*")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: download archive: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: download archive returned HTTP %d", resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, forgetypes.MaxArchiveDownloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read archive body: %w", forgetypes.SanitizeError(err, d.token))
	}
	if len(data) > forgetypes.MaxArchiveDownloadBytes {
		return nil, fmt.Errorf("gitlab: repository archive exceeds %d byte cap", forgetypes.MaxArchiveDownloadBytes)
	}
	return data, nil
}

func (d *Driver) listPathCommits(ctx context.Context, ref, filePath string, limit int) (out []sandbox.CommitHistoryEntry, err error) {
	if limit <= 0 {
		limit = forgetypes.DefaultCommitLogLimit
	}
	q := url.Values{}
	if ref != "" {
		q.Set("ref_name", ref)
	}
	if trimmed := strings.TrimSpace(filePath); trimmed != "" {
		q.Set("path", trimmed)
	}
	q.Set("per_page", strconv.Itoa(limit))

	endpoint := fmt.Sprintf("%s/projects/%s/repository/commits?%s", d.apiBaseURL, d.projectID, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitlab: build list commits request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: list commits: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read commits response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: list commits returned HTTP %d", resp.StatusCode)
	}

	var raw []struct {
		ID           string `json:"id"`
		Message      string `json:"message"`
		AuthorName   string `json:"author_name"`
		AuthorEmail  string `json:"author_email"`
		AuthoredDate string `json:"authored_date"`
		CreatedAt    string `json:"created_at"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("gitlab: decode commits response: %w", err)
	}

	out = make([]sandbox.CommitHistoryEntry, 0, len(raw))
	for _, item := range raw {
		author := item.AuthorName
		if item.AuthorEmail != "" {
			author = fmt.Sprintf("%s <%s>", item.AuthorName, item.AuthorEmail)
		}
		date := item.AuthoredDate
		if date == "" {
			date = item.CreatedAt
		}
		var files []string
		if trimmed := strings.TrimSpace(filePath); trimmed != "" {
			files = []string{trimmed}
		}
		out = append(out, sandbox.CommitHistoryEntry{
			SHA:     item.ID,
			Author:  author,
			Date:    date,
			Message: item.Message,
			Files:   files,
		})
	}
	return out, nil
}

type commitAction struct {
	Action   string `json:"action"`
	FilePath string `json:"file_path"`
	Content  string `json:"content,omitempty"`
	Encoding string `json:"encoding,omitempty"`
}

func (d *Driver) buildCommitActions(ctx context.Context, branch string, branchExists bool, diff *sandbox.DiffResult) ([]commitAction, error) {
	actions := make([]commitAction, 0, len(diff.Additions)+len(diff.Deletions))
	for _, a := range diff.Additions {
		action := "update"
		if a.IsNew {
			if !branchExists {
				action = "create"
			} else {
				exists, err := d.fileExistsOnBranch(ctx, branch, a.Path)
				if err != nil {
					return nil, err
				}
				if !exists {
					action = "create"
				}
			}
		}
		actions = append(actions, commitAction{
			Action:   action,
			FilePath: a.Path,
			Content:  base64.StdEncoding.EncodeToString(a.Content),
			Encoding: "base64",
		})
	}
	for _, del := range diff.Deletions {
		actions = append(actions, commitAction{
			Action:   "delete",
			FilePath: del.Path,
		})
	}
	return actions, nil
}

func (d *Driver) fileExistsOnBranch(ctx context.Context, branch, filePath string) (exists bool, err error) {
	q := url.Values{}
	q.Set("ref", branch)
	endpoint := fmt.Sprintf("%s/projects/%s/repository/files/%s?%s",
		d.apiBaseURL, d.projectID, url.PathEscape(filePath), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return false, fmt.Errorf("gitlab: build check file %q request: %w", filePath, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("gitlab: check file %q: %w", filePath, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4*1024)); copyErr != nil {
		return false, fmt.Errorf("gitlab: drain file %q check body: %w", filePath, forgetypes.SanitizeError(copyErr, d.token))
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("gitlab: check file %q returned HTTP %d", filePath, resp.StatusCode)
	}
}

func (d *Driver) createCommit(ctx context.Context, branch, message string, actions []commitAction) (sha string, err error) {
	payload, err := json.Marshal(map[string]any{
		"branch":         branch,
		"commit_message": message,
		"actions":        actions,
	})
	if err != nil {
		return "", fmt.Errorf("gitlab: marshal commit request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/repository/commits", d.apiBaseURL, d.projectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("gitlab: build commit request: %w", err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitlab: create commit: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("gitlab: read commit response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitlab: create commit returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("gitlab: decode commit response: %w", err)
	}
	if parsed.ID == "" {
		return "", errors.New("gitlab: create commit returned empty sha")
	}
	return parsed.ID, nil
}

type gitlabMR struct {
	IID    int32  `json:"iid"`
	WebURL string `json:"web_url"`
	State  string `json:"state"`
}

func (d *Driver) findOpenMR(ctx context.Context, sourceBranch, targetBranch string) (mr *gitlabMR, err error) {
	q := url.Values{}
	q.Set("state", "opened")
	q.Set("source_branch", sourceBranch)
	q.Set("target_branch", targetBranch)
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests?%s", d.apiBaseURL, d.projectID, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitlab: build list MRs request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: list open MRs: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read list MRs response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: list open MRs returned HTTP %d", resp.StatusCode)
	}

	var mrs []gitlabMR
	if err := json.Unmarshal(body, &mrs); err != nil {
		return nil, fmt.Errorf("gitlab: decode open MRs: %w", err)
	}
	if len(mrs) == 0 {
		return nil, nil
	}
	return &mrs[0], nil
}

func (d *Driver) createMR(ctx context.Context, sourceBranch, targetBranch, title, description string, labels []string) (iid int32, webURL string, err error) {
	bodyMap := map[string]any{
		"source_branch": sourceBranch,
		"target_branch": targetBranch,
		"title":         title,
		"description":   description,
	}
	if len(labels) > 0 {
		bodyMap["labels"] = strings.Join(labels, ",")
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return 0, "", fmt.Errorf("gitlab: marshal create MR request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests", d.apiBaseURL, d.projectID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("gitlab: build create MR request: %w", err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("gitlab: create MR: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, "", fmt.Errorf("gitlab: read create MR response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("gitlab: create MR returned HTTP %d", resp.StatusCode)
	}

	var mr gitlabMR
	if err := json.Unmarshal(body, &mr); err != nil {
		return 0, "", fmt.Errorf("gitlab: decode create MR response: %w", err)
	}
	return mr.IID, mr.WebURL, nil
}

func (d *Driver) updateMR(ctx context.Context, iid int32, title, description string, labels []string) (mrIID int32, webURL string, err error) {
	bodyMap := map[string]any{
		"title":       title,
		"description": description,
	}
	if len(labels) > 0 {
		bodyMap["labels"] = strings.Join(labels, ",")
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return 0, "", fmt.Errorf("gitlab: marshal update MR !%d request: %w", iid, err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d", d.apiBaseURL, d.projectID, iid)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("gitlab: build update MR !%d request: %w", iid, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("gitlab: update MR !%d: %w", iid, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, "", fmt.Errorf("gitlab: read update MR !%d response: %w", iid, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("gitlab: update MR !%d returned HTTP %d", iid, resp.StatusCode)
	}

	var mr gitlabMR
	if err := json.Unmarshal(body, &mr); err != nil {
		return 0, "", fmt.Errorf("gitlab: decode update MR !%d response: %w", iid, err)
	}
	return mr.IID, mr.WebURL, nil
}

type gitlabDiscussion struct {
	ID    string       `json:"id"`
	Notes []gitlabNote `json:"notes"`
}

type gitlabNote struct {
	ID         int64  `json:"id"`
	Body       string `json:"body"`
	System     bool   `json:"system"`
	Resolvable bool   `json:"resolvable"`
	Resolved   bool   `json:"resolved"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	Author     *struct {
		Username string `json:"username"`
	} `json:"author"`
	Position *struct {
		NewPath string `json:"new_path"`
		OldPath string `json:"old_path"`
		NewLine *int   `json:"new_line"`
		OldLine *int   `json:"old_line"`
		HeadSHA string `json:"head_sha"`
	} `json:"position"`
}

func (d *Driver) listDiscussions(ctx context.Context, prNumber int) ([]gitlabDiscussion, error) {
	var all []gitlabDiscussion
	for page := 1; page <= forgetypes.MaxReviewPages; page++ {
		batch, err := d.fetchDiscussionsPage(ctx, prNumber, page)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < forgetypes.ReviewPageSize {
			break
		}
	}
	return all, nil
}

func (d *Driver) fetchDiscussionsPage(ctx context.Context, prNumber, page int) (items []gitlabDiscussion, err error) {
	q := url.Values{}
	q.Set("per_page", strconv.Itoa(forgetypes.ReviewPageSize))
	q.Set("page", strconv.Itoa(page))
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d/discussions?%s",
		d.apiBaseURL, d.projectID, prNumber, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitlab: build list discussions request for MR !%d: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: list discussions for MR !%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read discussions response for MR !%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: list discussions for MR !%d returned HTTP %d", prNumber, resp.StatusCode)
	}

	var parsed []gitlabDiscussion
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitlab: decode discussions response for MR !%d: %w", prNumber, err)
	}
	return parsed, nil
}

func (d *Driver) createMRNote(ctx context.Context, prNumber int, noteBody string) (err error) {
	payload, err := json.Marshal(map[string]string{"body": noteBody})
	if err != nil {
		return fmt.Errorf("gitlab: marshal MR !%d note: %w", prNumber, err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d/notes", d.apiBaseURL, d.projectID, prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("gitlab: build note request for MR !%d: %w", prNumber, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab: post note on MR !%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("gitlab: read note response for MR !%d: %w", prNumber, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitlab: post note on MR !%d returned HTTP %d", prNumber, resp.StatusCode)
	}
	return nil
}

func (d *Driver) closeMR(ctx context.Context, prNumber int) (err error) {
	payload, err := json.Marshal(map[string]string{"state_event": "close"})
	if err != nil {
		return fmt.Errorf("gitlab: marshal close MR !%d request: %w", prNumber, err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d", d.apiBaseURL, d.projectID, prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("gitlab: build close MR !%d request: %w", prNumber, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab: close MR !%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("gitlab: read close MR !%d response: %w", prNumber, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitlab: close MR !%d returned HTTP %d", prNumber, resp.StatusCode)
	}
	return nil
}

func (d *Driver) setHeaders(req *http.Request) {
	req.Header.Set("PRIVATE-TOKEN", d.token)
	req.Header.Set("Accept", "application/json")
}

func (d *Driver) recordPRMetric(policyName string, action observability.PRAction) {
	if d.metrics != nil && policyName != "" {
		d.metrics.IncPR(policyName, action, false)
	}
}

func formatMRTitle(title string, draft bool) string {
	if !draft {
		return title
	}
	if strings.HasPrefix(strings.ToLower(title), "draft:") {
		return title
	}
	return "Draft: " + title
}

func noteAuthor(a *struct {
	Username string `json:"username"`
}) string {
	if a == nil {
		return ""
	}
	return strings.TrimSpace(a.Username)
}

func noteTimestamp(createdAt, updatedAt string) time.Time {
	if ts := forgetypes.ParseTimestamp(createdAt); !ts.IsZero() {
		return ts
	}
	return forgetypes.ParseTimestamp(updatedAt)
}
