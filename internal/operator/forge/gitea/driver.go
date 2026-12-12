// Package gitea implements the unified forge driver against Forgejo and Gitea REST API v1.
package gitea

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

var errBatchUnsupported = errors.New("gitea: batch contents endpoint unsupported")

// Config configures a Forgejo or Gitea REST API v1 forge driver for one repository.
type Config struct {
	Provider      faberv1beta1.ForgeProvider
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

// Driver implements forge.Forge for Forgejo and Gitea instances using token auth.
type Driver struct {
	provider      faberv1beta1.ForgeProvider
	apiBaseURL    string
	owner         string
	repo          string
	defaultBranch string
	branchPrefix  string
	token         string
	httpClient    *http.Client
	metrics       *observability.Metrics
	now           func() time.Time
}

// New constructs a validated Forgejo or Gitea REST API v1 forge Driver.
func New(cfg Config) (*Driver, error) {
	provider := cfg.Provider
	if provider == "" {
		provider = faberv1beta1.ForgeProviderGitea
	}
	if provider != faberv1beta1.ForgeProviderGitea && provider != faberv1beta1.ForgeProviderForgejo {
		return nil, fmt.Errorf("gitea: unsupported provider %q", provider)
	}

	owner := strings.Trim(strings.TrimSpace(cfg.Owner), "/")
	repo := strings.Trim(strings.TrimSpace(cfg.Repo), "/")
	if owner == "" || repo == "" {
		return nil, errors.New("gitea: owner and repo are required")
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		return nil, errors.New("gitea: api token is required")
	}

	rawBase := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	rawBase = strings.TrimSuffix(rawBase, "/api/v1")
	parsed, err := url.Parse(rawBase)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errors.New("gitea: baseUrl must be a valid http or https URL")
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
		provider:      provider,
		apiBaseURL:    rawBase + "/api/v1",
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

// Provider returns faberv1beta1.ForgeProviderGitea or faberv1beta1.ForgeProviderForgejo.
func (d *Driver) Provider() faberv1beta1.ForgeProvider {
	return d.provider
}

// FetchFile reads a single raw file from the Gitea/Forgejo repository at ref.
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
	endpoint := fmt.Sprintf("%s/repos/%s/%s/raw/%s?ref=%s",
		d.apiBaseURL,
		url.PathEscape(d.owner),
		url.PathEscape(d.repo),
		forgetypes.EscapeRepoPath(cleaned),
		url.QueryEscape(targetRef),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, forgetypes.SanitizeError(err, d.token)
	}
	req.Header.Set("Authorization", "token "+d.token)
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
			return nil, false, forgetypes.SanitizeError(fmt.Errorf("%s: fetch file %q returned HTTP %d: %w", d.provider, cleaned, resp.StatusCode, readErr), d.token)
		}
		return nil, false, forgetypes.SanitizeError(fmt.Errorf("%s: fetch file %q returned HTTP %d: %s", d.provider, cleaned, resp.StatusCode, strings.TrimSpace(string(msg))), d.token)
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
		return nil, fmt.Errorf("gitea: branch %q not found on %s/%s", targetRef, d.owner, d.repo)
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

// SyncPullRequest creates the deterministic branch if missing, commits file
// changes via the Contents API and opens or updates the single open pull request.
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
		return nil, fmt.Errorf("gitea: default branch %q does not exist", defaultBranch)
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

	fileOps, err := d.buildFileOps(ctx, branch, req.Diff)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}
	if len(fileOps) == 0 {
		d.recordPRMetric(req.PolicyName, observability.PRActionSkipped)
		return &forgetypes.SyncPRResult{
			Status: &faberv1beta1.PullRequestStatus{
				Branch: branch,
				State:  faberv1beta1.PullRequestStateSkipped,
			},
			Action: observability.PRActionSkipped,
		}, nil
	}

	commitSHA, err := d.commitFiles(ctx, branch, commitMsg, fileOps)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}

	prTitle := formatPRTitle(headline, req.Draft)
	prBody := forgetypes.BuildPRBody(req)

	existing, err := d.findOpenPR(ctx, branch, defaultBranch)
	if err != nil {
		d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
		return nil, err
	}

	var (
		prNum  int32
		prURL  string
		action observability.PRAction
	)
	if existing != nil {
		prNum, prURL, err = d.updatePR(ctx, existing.Number, prTitle, prBody)
		if err != nil {
			d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
			return nil, err
		}
		action = observability.PRActionUpdated
	} else {
		prNum, prURL, err = d.createPR(ctx, prTitle, prBody, branch, defaultBranch)
		if err != nil {
			d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
			return nil, err
		}
		action = observability.PRActionOpened
	}

	if labels := forgetypes.NormalizeLabels(req.Labels); len(labels) > 0 {
		if err := d.applyLabels(ctx, prNum, labels); err != nil {
			d.recordPRMetric(req.PolicyName, observability.PRActionFailed)
			return nil, err
		}
	}

	d.recordPRMetric(req.PolicyName, action)
	return &forgetypes.SyncPRResult{
		Status: &faberv1beta1.PullRequestStatus{
			URL:       prURL,
			Number:    prNum,
			Branch:    branch,
			CommitSHA: commitSHA,
			Verified:  false,
			State:     faberv1beta1.PullRequestStateOpen,
		},
		Action: action,
	}, nil
}

// GetPullRequestInfo fetches the current Forgejo/Gitea pull request state and head metadata.
func (d *Driver) GetPullRequestInfo(ctx context.Context, prNumber int) (info *forgetypes.PRInfo, err error) {
	if prNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build get PR #%d request: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: get PR #%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read PR #%d response: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: get PR #%d returned HTTP %d", prNumber, resp.StatusCode)
	}

	var parsed struct {
		State          string  `json:"state"`
		Merged         bool    `json:"merged"`
		MergedAt       *string `json:"merged_at"`
		MergeCommitSHA string  `json:"merge_commit_sha"`
		HTMLURL        string  `json:"html_url"`
		User           *struct {
			Login string `json:"login"`
		} `json:"user"`
		Head *struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
		Base *struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitea: decode PR #%d response: %w", prNumber, err)
	}

	out := &forgetypes.PRInfo{
		HTMLURL: strings.TrimSpace(parsed.HTMLURL),
	}
	if parsed.User != nil {
		out.Author = strings.TrimSpace(parsed.User.Login)
	}
	if parsed.Head != nil {
		out.HeadSHA = strings.TrimSpace(parsed.Head.SHA)
		out.HeadRef = strings.TrimSpace(parsed.Head.Ref)
	}
	if parsed.Base != nil {
		out.BaseRef = strings.TrimSpace(parsed.Base.Ref)
	}
	if parsed.Merged || (parsed.MergedAt != nil && strings.TrimSpace(*parsed.MergedAt) != "") {
		out.State = faberv1beta1.PullRequestStateMerged
		out.MergeCommitSHA = strings.TrimSpace(parsed.MergeCommitSHA)
		return out, nil
	}
	switch strings.ToLower(strings.TrimSpace(parsed.State)) {
	case "open":
		out.State = faberv1beta1.PullRequestStateOpen
	case "closed":
		out.State = faberv1beta1.PullRequestStateClosed
	default:
		return nil, fmt.Errorf("gitea: PR #%d returned unrecognized state %q", prNumber, parsed.State)
	}
	return out, nil
}

// ListPullRequestReviews fetches Forgejo/Gitea pull request reviews normalized
// to GitHub-compatible review states (REQUEST_CHANGES -> CHANGES_REQUESTED).
func (d *Driver) ListPullRequestReviews(ctx context.Context, prNumber int) ([]forgetypes.PRReviewFeedback, error) {
	if prNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive")
	}
	raw, err := d.listRawReviews(ctx, prNumber)
	if err != nil {
		return nil, err
	}

	out := make([]forgetypes.PRReviewFeedback, 0, len(raw))
	for _, r := range raw {
		author := ""
		if r.User != nil {
			author = strings.TrimSpace(r.User.Login)
		}
		out = append(out, forgetypes.PRReviewFeedback{
			ReviewID:      r.ID,
			Author:        author,
			State:         normalizeReviewState(r.State, r.Dismissed),
			Body:          strings.TrimSpace(r.Body),
			SubmittedAt:   forgetypes.ParseTimestamp(r.SubmittedAt),
			HeadCommitSHA: strings.TrimSpace(r.CommitID),
		})
	}
	return out, nil
}

// ListPullRequestReviewComments fetches inline review comments across all
// non-dismissed pull request reviews on Forgejo/Gitea.
func (d *Driver) ListPullRequestReviewComments(ctx context.Context, prNumber int) ([]forgetypes.PRReviewFeedback, error) {
	if prNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive")
	}
	reviews, err := d.listRawReviews(ctx, prNumber)
	if err != nil {
		return nil, err
	}

	var all []forgetypes.PRReviewFeedback
	for _, r := range reviews {
		if r.Dismissed {
			continue
		}
		if r.CommentsCount != nil && *r.CommentsCount == 0 {
			continue
		}
		comments, err := d.listCommentsForReview(ctx, prNumber, r.ID, normalizeReviewState(r.State, r.Dismissed))
		if err != nil {
			return nil, err
		}
		all = append(all, comments...)
	}
	return all, nil
}

// ClosePullRequestWithComment posts an optional comment and closes the pull request.
func (d *Driver) ClosePullRequestWithComment(ctx context.Context, prNumber int, comment string) error {
	if prNumber <= 0 {
		return errors.New("gitea: pull request number must be positive")
	}
	if trimmed := strings.TrimSpace(comment); trimmed != "" {
		if err := d.createIssueComment(ctx, prNumber, trimmed); err != nil {
			return err
		}
	}
	return d.closePR(ctx, prNumber)
}

func (d *Driver) getBranchHeadSHA(ctx context.Context, branch string) (sha string, exists bool, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/branches/%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), forgetypes.EscapeBranchPath(branch))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, fmt.Errorf("gitea: build get branch %q request: %w", branch, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("gitea: get branch %q: %w", branch, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode == http.StatusNotFound {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return "", false, fmt.Errorf("gitea: drain 404 branch body: %w", forgetypes.SanitizeError(copyErr, d.token))
		}
		return "", false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", false, fmt.Errorf("gitea: read branch %q response: %w", branch, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("gitea: get branch %q returned HTTP %d", branch, resp.StatusCode)
	}

	var parsed struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("gitea: decode branch %q response: %w", branch, err)
	}
	if parsed.Commit.ID == "" {
		return "", false, fmt.Errorf("gitea: branch %q returned empty commit sha", branch)
	}
	return parsed.Commit.ID, true, nil
}

func (d *Driver) createBranch(ctx context.Context, branch, oldBranch string) (err error) {
	if err := forgetypes.ValidateTargetBranch(branch, oldBranch); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{
		"new_branch_name": branch,
		"old_branch_name": oldBranch,
	})
	if err != nil {
		return fmt.Errorf("gitea: marshal create branch request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/branches",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("gitea: build create branch %q request: %w", branch, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitea: create branch %q: %w", branch, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 16*1024)); copyErr != nil {
		return fmt.Errorf("gitea: read create branch %q response: %w", branch, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitea: create branch %q returned HTTP %d", branch, resp.StatusCode)
	}
	return nil
}

func (d *Driver) downloadArchive(ctx context.Context, sha string) (data []byte, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/archive/%s.tar.gz",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), url.PathEscape(sha))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build archive request: %w", err)
	}
	req.Header.Set("Authorization", "token "+d.token)
	req.Header.Set("Accept", "application/octet-stream, */*")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: download archive: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: download archive returned HTTP %d", resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, forgetypes.MaxArchiveDownloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("gitea: read archive body: %w", forgetypes.SanitizeError(err, d.token))
	}
	if len(data) > forgetypes.MaxArchiveDownloadBytes {
		return nil, fmt.Errorf("gitea: repository archive exceeds %d byte cap", forgetypes.MaxArchiveDownloadBytes)
	}
	return data, nil
}

func (d *Driver) listPathCommits(ctx context.Context, ref, filePath string, limit int) (out []sandbox.CommitHistoryEntry, err error) {
	if limit <= 0 {
		limit = forgetypes.DefaultCommitLogLimit
	}
	q := url.Values{}
	if ref != "" {
		q.Set("sha", ref)
	}
	if trimmed := strings.TrimSpace(filePath); trimmed != "" {
		q.Set("path", trimmed)
	}
	q.Set("limit", strconv.Itoa(limit))

	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits?%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build list commits request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: list commits: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read commits response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: list commits returned HTTP %d", resp.StatusCode)
	}

	var raw []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
			Author  struct {
				Name  string `json:"name"`
				Email string `json:"email"`
				Date  string `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("gitea: decode commits response: %w", err)
	}

	out = make([]sandbox.CommitHistoryEntry, 0, len(raw))
	for _, item := range raw {
		author := item.Commit.Author.Name
		if item.Commit.Author.Email != "" {
			author = fmt.Sprintf("%s <%s>", item.Commit.Author.Name, item.Commit.Author.Email)
		}
		var files []string
		if trimmed := strings.TrimSpace(filePath); trimmed != "" {
			files = []string{trimmed}
		}
		out = append(out, sandbox.CommitHistoryEntry{
			SHA:     item.SHA,
			Author:  author,
			Date:    item.Commit.Author.Date,
			Message: item.Commit.Message,
			Files:   files,
		})
	}
	return out, nil
}

type fileOp struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
	Content   string `json:"content,omitempty"`
	SHA       string `json:"sha,omitempty"`
}

func (d *Driver) buildFileOps(ctx context.Context, branch string, diff *sandbox.DiffResult) ([]fileOp, error) {
	ops := make([]fileOp, 0, len(diff.Additions)+len(diff.Deletions))
	for _, a := range diff.Additions {
		existingSHA, exists, err := d.getFileSHA(ctx, branch, a.Path)
		if err != nil {
			return nil, err
		}
		op := fileOp{
			Operation: "create",
			Path:      a.Path,
			Content:   base64.StdEncoding.EncodeToString(a.Content),
		}
		if exists {
			op.Operation = "update"
			op.SHA = existingSHA
		}
		ops = append(ops, op)
	}
	for _, del := range diff.Deletions {
		existingSHA, exists, err := d.getFileSHA(ctx, branch, del.Path)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		ops = append(ops, fileOp{
			Operation: "delete",
			Path:      del.Path,
			SHA:       existingSHA,
		})
	}
	return ops, nil
}

func (d *Driver) getFileSHA(ctx context.Context, branch, filePath string) (sha string, exists bool, err error) {
	q := url.Values{}
	q.Set("ref", branch)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s?%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), forgetypes.EscapeBranchPath(filePath), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, fmt.Errorf("gitea: build get file %q request: %w", filePath, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("gitea: get file %q: %w", filePath, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode == http.StatusNotFound {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return "", false, fmt.Errorf("gitea: drain 404 file %q body: %w", filePath, forgetypes.SanitizeError(copyErr, d.token))
		}
		return "", false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", false, fmt.Errorf("gitea: read file %q response: %w", filePath, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("gitea: get file %q returned HTTP %d", filePath, resp.StatusCode)
	}

	var parsed struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("gitea: decode file %q response: %w", filePath, err)
	}
	return parsed.SHA, true, nil
}

func (d *Driver) commitFiles(ctx context.Context, branch, message string, ops []fileOp) (string, error) {
	sha, err := d.commitFilesBatch(ctx, branch, message, ops)
	if err == nil {
		return sha, nil
	}
	if !errors.Is(err, errBatchUnsupported) {
		return "", err
	}
	return d.commitFilesSequential(ctx, branch, message, ops)
}

func (d *Driver) commitFilesBatch(ctx context.Context, branch, message string, ops []fileOp) (sha string, err error) {
	payload, err := json.Marshal(map[string]any{
		"branch":  branch,
		"message": message,
		"files":   ops,
	})
	if err != nil {
		return "", fmt.Errorf("gitea: marshal batch contents request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("gitea: build batch contents request: %w", err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitea: batch commit contents: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("gitea: read batch contents response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return "", errBatchUnsupported
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitea: batch commit contents returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("gitea: decode batch contents response: %w", err)
	}
	if parsed.Commit.SHA == "" {
		return "", errors.New("gitea: batch commit returned empty commit sha")
	}
	return parsed.Commit.SHA, nil
}

func (d *Driver) commitFilesSequential(ctx context.Context, branch, message string, ops []fileOp) (string, error) {
	var lastSHA string
	for _, op := range ops {
		sha, err := d.applySingleFileOp(ctx, branch, message, op)
		if err != nil {
			return "", err
		}
		lastSHA = sha
	}
	if lastSHA == "" {
		return "", errors.New("gitea: file commit returned empty commit sha")
	}
	return lastSHA, nil
}

func (d *Driver) applySingleFileOp(ctx context.Context, branch, message string, op fileOp) (sha string, err error) {
	var method string
	bodyMap := map[string]any{
		"branch":  branch,
		"message": message,
	}
	switch op.Operation {
	case "create":
		method = http.MethodPost
		bodyMap["content"] = op.Content
	case "update":
		method = http.MethodPut
		bodyMap["content"] = op.Content
		bodyMap["sha"] = op.SHA
	case "delete":
		method = http.MethodDelete
		bodyMap["sha"] = op.SHA
	default:
		return "", fmt.Errorf("gitea: unsupported file operation %q", op.Operation)
	}

	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return "", fmt.Errorf("gitea: marshal %s %q request: %w", op.Operation, op.Path, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), forgetypes.EscapeBranchPath(op.Path))
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("gitea: build %s %q request: %w", op.Operation, op.Path, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitea: %s %q: %w", op.Operation, op.Path, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("gitea: read %s %q response: %w", op.Operation, op.Path, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitea: %s %q returned HTTP %d", op.Operation, op.Path, resp.StatusCode)
	}

	var parsed struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("gitea: decode %s %q response: %w", op.Operation, op.Path, err)
	}
	return parsed.Commit.SHA, nil
}

type giteaPR struct {
	Number  int32  `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Head    *struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base *struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (d *Driver) findOpenPR(ctx context.Context, headBranch, baseBranch string) (pr *giteaPR, err error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("limit", "50")
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build list PRs request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: list open PRs: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read list PRs response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: list open PRs returned HTTP %d", resp.StatusCode)
	}

	var prs []giteaPR
	if err := json.Unmarshal(body, &prs); err != nil {
		return nil, fmt.Errorf("gitea: decode open PRs: %w", err)
	}
	for i := range prs {
		p := &prs[i]
		if p.Head != nil && p.Base != nil && p.Head.Ref == headBranch && p.Base.Ref == baseBranch {
			return p, nil
		}
	}
	return nil, nil
}

func (d *Driver) createPR(ctx context.Context, title, prBody, head, base string) (number int32, htmlURL string, err error) {
	payload, err := json.Marshal(map[string]string{
		"title": title,
		"body":  prBody,
		"head":  head,
		"base":  base,
	})
	if err != nil {
		return 0, "", fmt.Errorf("gitea: marshal create PR request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("gitea: build create PR request: %w", err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("gitea: create PR: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, "", fmt.Errorf("gitea: read create PR response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("gitea: create PR returned HTTP %d", resp.StatusCode)
	}

	var pr giteaPR
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, "", fmt.Errorf("gitea: decode create PR response: %w", err)
	}
	return pr.Number, pr.HTMLURL, nil
}

func (d *Driver) updatePR(ctx context.Context, number int32, title, prBody string) (prNum int32, htmlURL string, err error) {
	payload, err := json.Marshal(map[string]string{
		"title": title,
		"body":  prBody,
	})
	if err != nil {
		return 0, "", fmt.Errorf("gitea: marshal update PR #%d request: %w", number, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("gitea: build update PR #%d request: %w", number, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("gitea: update PR #%d: %w", number, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, "", fmt.Errorf("gitea: read update PR #%d response: %w", number, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return 0, "", fmt.Errorf("gitea: update PR #%d returned HTTP %d", number, resp.StatusCode)
	}

	var pr giteaPR
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, "", fmt.Errorf("gitea: decode update PR #%d response: %w", number, err)
	}
	return pr.Number, pr.HTMLURL, nil
}

func (d *Driver) applyLabels(ctx context.Context, number int32, wantNames []string) error {
	repoLabels, err := d.listRepoLabels(ctx)
	if err != nil {
		return err
	}
	byName := make(map[string]int64, len(repoLabels))
	for _, l := range repoLabels {
		byName[strings.ToLower(strings.TrimSpace(l.Name))] = l.ID
	}
	var ids []int64
	for _, name := range wantNames {
		if id, ok := byName[strings.ToLower(strings.TrimSpace(name))]; ok && id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return d.addIssueLabels(ctx, number, ids)
}

type giteaLabel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (d *Driver) listRepoLabels(ctx context.Context) (labels []giteaLabel, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/labels?limit=100",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build list labels request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: list repo labels: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read repo labels response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: list repo labels returned HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, &labels); err != nil {
		return nil, fmt.Errorf("gitea: decode repo labels response: %w", err)
	}
	return labels, nil
}

func (d *Driver) addIssueLabels(ctx context.Context, number int32, labelIDs []int64) (err error) {
	payload, err := json.Marshal(map[string][]int64{"labels": labelIDs})
	if err != nil {
		return fmt.Errorf("gitea: marshal add labels request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("gitea: build add labels request for PR #%d: %w", number, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitea: add labels to PR #%d: %w", number, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("gitea: read add labels response for PR #%d: %w", number, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("gitea: add labels to PR #%d returned HTTP %d", number, resp.StatusCode)
	}
	return nil
}

type giteaReview struct {
	ID   int64 `json:"id"`
	User *struct {
		Login string `json:"login"`
	} `json:"user"`
	State         string `json:"state"`
	Body          string `json:"body"`
	SubmittedAt   string `json:"submitted_at"`
	CommitID      string `json:"commit_id"`
	Dismissed     bool   `json:"dismissed"`
	CommentsCount *int   `json:"comments_count"`
}

func (d *Driver) listRawReviews(ctx context.Context, prNumber int) ([]giteaReview, error) {
	var all []giteaReview
	for page := 1; page <= forgetypes.MaxReviewPages; page++ {
		batch, err := d.fetchReviewsPage(ctx, prNumber, page)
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

func (d *Driver) fetchReviewsPage(ctx context.Context, prNumber, page int) (items []giteaReview, err error) {
	q := url.Values{}
	q.Set("limit", strconv.Itoa(forgetypes.ReviewPageSize))
	q.Set("page", strconv.Itoa(page))
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews?%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), prNumber, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build list reviews request for PR #%d: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: list reviews for PR #%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read reviews response for PR #%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: list reviews for PR #%d returned HTTP %d", prNumber, resp.StatusCode)
	}

	if err := json.Unmarshal(body, &items); err != nil {
		return nil, fmt.Errorf("gitea: decode reviews response for PR #%d: %w", prNumber, err)
	}
	return items, nil
}

func (d *Driver) listCommentsForReview(ctx context.Context, prNumber int, reviewID int64, parentState string) (out []forgetypes.PRReviewFeedback, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews/%d/comments",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), prNumber, reviewID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build list review comments request for PR #%d: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: list review comments for PR #%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read review comments response for PR #%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: list review comments for PR #%d returned HTTP %d", prNumber, resp.StatusCode)
	}

	var raw []struct {
		ID                  int64 `json:"id"`
		PullRequestReviewID int64 `json:"pull_request_review_id"`
		User                *struct {
			Login string `json:"login"`
		} `json:"user"`
		Path             string `json:"path"`
		Position         int    `json:"position"`
		OriginalPosition int    `json:"original_position"`
		Body             string `json:"body"`
		CommitID         string `json:"commit_id"`
		OriginalCommitID string `json:"original_commit_id"`
		CreatedAt        string `json:"created_at"`
		UpdatedAt        string `json:"updated_at"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("gitea: decode review comments response for PR #%d: %w", prNumber, err)
	}

	out = make([]forgetypes.PRReviewFeedback, 0, len(raw))
	for _, c := range raw {
		author := ""
		if c.User != nil {
			author = strings.TrimSpace(c.User.Login)
		}
		rid := c.PullRequestReviewID
		if rid == 0 {
			rid = reviewID
		}
		line := c.Position
		if line <= 0 {
			line = c.OriginalPosition
		}
		sha := strings.TrimSpace(c.CommitID)
		if sha == "" {
			sha = strings.TrimSpace(c.OriginalCommitID)
		}
		ts := forgetypes.ParseTimestamp(c.CreatedAt)
		if ts.IsZero() {
			ts = forgetypes.ParseTimestamp(c.UpdatedAt)
		}
		state := parentState
		if state == "" {
			state = "COMMENTED"
		}
		out = append(out, forgetypes.PRReviewFeedback{
			ReviewID:      rid,
			CommentID:     c.ID,
			Author:        author,
			State:         state,
			Path:          strings.TrimSpace(c.Path),
			Line:          line,
			Body:          strings.TrimSpace(c.Body),
			SubmittedAt:   ts,
			HeadCommitSHA: sha,
		})
	}
	return out, nil
}

func (d *Driver) createIssueComment(ctx context.Context, prNumber int, bodyText string) (err error) {
	payload, err := json.Marshal(map[string]string{"body": bodyText})
	if err != nil {
		return fmt.Errorf("gitea: marshal PR #%d comment: %w", prNumber, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("gitea: build comment request for PR #%d: %w", prNumber, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitea: post comment on PR #%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("gitea: read comment response for PR #%d: %w", prNumber, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gitea: post comment on PR #%d returned HTTP %d", prNumber, resp.StatusCode)
	}
	return nil
}

func (d *Driver) closePR(ctx context.Context, prNumber int) (err error) {
	payload, err := json.Marshal(map[string]string{"state": "closed"})
	if err != nil {
		return fmt.Errorf("gitea: marshal close PR #%d request: %w", prNumber, err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("gitea: build close PR #%d request: %w", prNumber, err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitea: close PR #%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("gitea: read close PR #%d response: %w", prNumber, forgetypes.SanitizeError(copyErr, d.token))
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("gitea: close PR #%d returned HTTP %d", prNumber, resp.StatusCode)
	}
	return nil
}

func (d *Driver) setHeaders(req *http.Request) {
	req.Header.Set("Authorization", "token "+d.token)
	req.Header.Set("Accept", "application/json")
}

func (d *Driver) recordPRMetric(policyName string, action observability.PRAction) {
	if d.metrics != nil && policyName != "" {
		d.metrics.IncPR(policyName, action, false)
	}
}

func formatPRTitle(title string, draft bool) string {
	if !draft {
		return title
	}
	lower := strings.ToLower(title)
	if strings.HasPrefix(lower, "wip:") || strings.HasPrefix(lower, "draft:") {
		return title
	}
	return "WIP: " + title
}

func normalizeReviewState(raw string, dismissed bool) string {
	if dismissed {
		return "DISMISSED"
	}
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "REQUEST_CHANGES", "CHANGES_REQUESTED":
		return "CHANGES_REQUESTED"
	case "APPROVED":
		return "APPROVED"
	case "COMMENT", "COMMENTED":
		return "COMMENTED"
	case "PENDING":
		return "PENDING"
	case "DISMISSED":
		return "DISMISSED"
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}
