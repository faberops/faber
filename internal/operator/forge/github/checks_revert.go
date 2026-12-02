package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/operator/forge/forgetypes"
)

// GetPRChecks queries GitHub Check Runs and Commit Statuses for headSHA (resolving
// the PR head SHA when omitted) and returns the normalized aggregate CI state.
func (c *Client) GetPRChecks(ctx context.Context, token, owner, repo string, prNumber int, headSHA string) (*forgetypes.PRChecksResult, error) {
	sha := strings.TrimSpace(headSHA)
	if sha == "" {
		if prNumber <= 0 {
			return nil, errors.New("github: prNumber or headSHA is required for GetPRChecks")
		}
		info, err := c.GetPullRequestInfo(ctx, token, owner, repo, prNumber)
		if err != nil {
			return nil, err
		}
		sha = strings.TrimSpace(info.HeadSHA)
		if sha == "" {
			return nil, fmt.Errorf("github: PR #%d has empty head SHA", prNumber)
		}
	}

	checks, err := c.listCheckRuns(ctx, token, owner, repo, sha)
	if err != nil {
		return nil, err
	}
	statuses, err := c.listCombinedCommitStatuses(ctx, token, owner, repo, sha)
	if err != nil {
		return nil, err
	}

	combined := make([]forgetypes.PRCheckSummary, 0, len(checks)+len(statuses))
	combined = append(combined, checks...)
	combined = append(combined, statuses...)

	state := forgetypes.AggregatePRCheckState(combined)
	return &forgetypes.PRChecksResult{
		PRNumber: int32(prNumber), // #nosec G115 -- pull request numbers are bounded positive integers
		HeadSHA:  sha,
		State:    state,
		Checks:   combined,
		Summary:  forgetypes.FormatPRChecksSummary(state, combined),
	}, nil
}

func (c *Client) listCheckRuns(ctx context.Context, token, owner, repo, sha string) (out []forgetypes.PRCheckSummary, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/check-runs?per_page=100",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build check-runs request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: list check-runs for %s: %w", sha, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read check-runs response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: list check-runs returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		CheckRuns []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			DetailsURL string `json:"details_url"`
			HTMLURL    string `json:"html_url"`
		} `json:"check_runs"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("github: decode check-runs response: %w", err)
	}

	out = make([]forgetypes.PRCheckSummary, 0, len(parsed.CheckRuns))
	for _, cr := range parsed.CheckRuns {
		st := mapGitHubCheckRunState(cr.Status, cr.Conclusion)
		details := strings.TrimSpace(cr.DetailsURL)
		if details == "" {
			details = strings.TrimSpace(cr.HTMLURL)
		}
		out = append(out, forgetypes.PRCheckSummary{
			Name:       strings.TrimSpace(cr.Name),
			State:      st,
			Conclusion: strings.TrimSpace(cr.Conclusion),
			DetailsURL: details,
		})
	}
	return out, nil
}

func mapGitHubCheckRunState(status, conclusion string) forgetypes.PRCheckState {
	if !strings.EqualFold(strings.TrimSpace(status), "completed") {
		return forgetypes.PRCheckStatePending
	}
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "success", "neutral", "skipped":
		return forgetypes.PRCheckStatePassing
	case "":
		return forgetypes.PRCheckStatePending
	default:
		return forgetypes.PRCheckStateFailing
	}
}

func (c *Client) listCombinedCommitStatuses(ctx context.Context, token, owner, repo, sha string) (out []forgetypes.PRCheckSummary, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/status",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build commit status request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: get combined status for %s: %w", sha, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read combined status response: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: get combined status returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		State      string `json:"state"`
		TotalCount int    `json:"total_count"`
		Statuses   []struct {
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("github: decode combined status response: %w", err)
	}

	if len(parsed.Statuses) == 0 {
		if parsed.TotalCount > 0 {
			return []forgetypes.PRCheckSummary{{
				Name:  "combined-status",
				State: mapGitHubCommitStatusState(parsed.State),
			}}, nil
		}
		return nil, nil
	}

	out = make([]forgetypes.PRCheckSummary, 0, len(parsed.Statuses))
	for _, s := range parsed.Statuses {
		out = append(out, forgetypes.PRCheckSummary{
			Name:        strings.TrimSpace(s.Context),
			State:       mapGitHubCommitStatusState(s.State),
			Conclusion:  strings.TrimSpace(s.State),
			DetailsURL:  strings.TrimSpace(s.TargetURL),
			Description: strings.TrimSpace(s.Description),
		})
	}
	return out, nil
}

func mapGitHubCommitStatusState(raw string) forgetypes.PRCheckState {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "success":
		return forgetypes.PRCheckStatePassing
	case "pending":
		return forgetypes.PRCheckStatePending
	default:
		return forgetypes.PRCheckStateFailing
	}
}

// CreateRevertPR opens an idempotent revert pull request on a deterministic branch
// (default faber/revert-pr-<num>) reversing the merged pull request's file changes.
func (c *Client) CreateRevertPR(ctx context.Context, token, owner, repo, defaultBranch string, req forgetypes.RevertPRRequest) (*forgetypes.RevertPRResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("github: pull request number must be positive for CreateRevertPR")
	}
	baseBranch := strings.TrimSpace(req.DefaultBranch)
	if baseBranch == "" {
		baseBranch = strings.TrimSpace(defaultBranch)
	}
	if baseBranch == "" {
		baseBranch = defaultBaseBranch
	}

	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		var err error
		branch, err = forgetypes.DeterministicRevertBranchName(req.PRNumber, baseBranch)
		if err != nil {
			return nil, err
		}
	} else if err := ValidateTargetBranch(branch, baseBranch); err != nil {
		return nil, err
	}

	// Idempotency: return existing open revert PR on the deterministic branch.
	existing, err := c.findOpenPR(ctx, token, owner, repo, branch, baseBranch)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		headOID := ""
		if sha, ok, headErr := c.GetBranchHeadOID(ctx, token, owner, repo, branch); headErr == nil && ok {
			headOID = sha
		}
		return &forgetypes.RevertPRResult{
			Number:       existing.Number,
			URL:          existing.HTMLURL,
			Branch:       branch,
			CommitSHA:    headOID,
			Deduplicated: true,
		}, nil
	}

	revertDiff := req.RevertDiff
	mergeSHA := strings.TrimSpace(req.MergeCommitSHA)
	if revertDiff == nil || (len(revertDiff.Additions) == 0 && len(revertDiff.Deletions) == 0) {
		var buildErr error
		revertDiff, mergeSHA, buildErr = c.buildRevertDiffForPR(ctx, token, owner, repo, req.PRNumber, mergeSHA)
		if buildErr != nil {
			return nil, buildErr
		}
		req.MergeCommitSHA = mergeSHA
	}
	if revertDiff == nil || (len(revertDiff.Additions) == 0 && len(revertDiff.Deletions) == 0) {
		return nil, fmt.Errorf("github: PR #%d has no revertible file changes", req.PRNumber)
	}

	baseOID, exists, err := c.GetBranchHeadOID(ctx, token, owner, repo, baseBranch)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("github: default branch %q does not exist", baseBranch)
	}

	headOID, branchExists, err := c.GetBranchHeadOID(ctx, token, owner, repo, branch)
	if err != nil {
		return nil, err
	}
	if !branchExists {
		if err := c.CreateBranch(ctx, token, owner, repo, branch, baseBranch, baseOID); err != nil {
			return nil, err
		}
		headOID = baseOID
	}

	title := forgetypes.BuildRevertPRTitle(req)
	commitBody := forgetypes.AppendCoAuthoredBy(strings.TrimSpace(req.Reason), req.Attribution)
	commitRes, err := c.CreateCommitOnBranch(ctx, token, CreateCommitRequest{
		Owner:           owner,
		Repo:            repo,
		Branch:          branch,
		DefaultBranch:   baseBranch,
		ExpectedHeadOID: headOID,
		Headline:        title,
		Body:            commitBody,
		Additions:       revertDiff.Additions,
		Deletions:       revertDiff.Deletions,
	})
	if err != nil {
		return nil, err
	}

	prBody := forgetypes.BuildRevertPRBody(req)
	prNum, prURL, err := c.createPullRequest(ctx, token, owner, repo, title, prBody, branch, baseBranch, false)
	if err != nil {
		return nil, err
	}
	if labels := normalizeLabels(req.Labels); len(labels) > 0 {
		if err := c.addPullRequestLabels(ctx, token, owner, repo, prNum, labels); err != nil {
			return nil, err
		}
	}
	return &forgetypes.RevertPRResult{
		Number:       prNum,
		URL:          prURL,
		Branch:       branch,
		CommitSHA:    commitRes.OID,
		Verified:     commitRes.Verified,
		Deduplicated: false,
	}, nil
}

type githubPRFile struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	PreviousFilename string `json:"previous_filename"`
}

func (c *Client) buildRevertDiffForPR(
	ctx context.Context,
	token, owner, repo string,
	prNumber int,
	mergeSHAHint string,
) (*sandbox.DiffResult, string, error) {
	mergeSHA, baseSHA, err := c.getPRMergeMetadata(ctx, token, owner, repo, prNumber)
	if err != nil {
		return nil, "", err
	}
	if mergeSHA == "" {
		mergeSHA = strings.TrimSpace(mergeSHAHint)
	}
	parentSHA := baseSHA
	if mergeSHA != "" {
		if p, pErr := c.getCommitFirstParentSHA(ctx, token, owner, repo, mergeSHA); pErr == nil && p != "" {
			parentSHA = p
		}
	}
	if parentSHA == "" {
		return nil, mergeSHA, fmt.Errorf("github: could not resolve pre-merge parent commit for PR #%d", prNumber)
	}

	files, err := c.listPRFiles(ctx, token, owner, repo, prNumber)
	if err != nil {
		return nil, mergeSHA, err
	}

	diff := &sandbox.DiffResult{}
	for _, f := range files {
		filePath := strings.TrimSpace(f.Filename)
		if filePath == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(f.Status)) {
		case "added":
			diff.Deletions = append(diff.Deletions, sandbox.FileChange{Path: filePath})
		case "renamed":
			diff.Deletions = append(diff.Deletions, sandbox.FileChange{Path: filePath})
			prev := strings.TrimSpace(f.PreviousFilename)
			if prev != "" {
				data, found, fetchErr := c.fetchRawFileAtRef(ctx, token, owner, repo, parentSHA, prev)
				if fetchErr != nil {
					return nil, mergeSHA, fetchErr
				}
				if found {
					diff.Additions = append(diff.Additions, sandbox.FileChange{Path: prev, Content: data})
				}
			}
		default:
			// modified or removed: restore file from pre-merge parent commit.
			data, found, fetchErr := c.fetchRawFileAtRef(ctx, token, owner, repo, parentSHA, filePath)
			if fetchErr != nil {
				return nil, mergeSHA, fetchErr
			}
			if found {
				diff.Additions = append(diff.Additions, sandbox.FileChange{Path: filePath, Content: data})
			}
		}
	}
	diff.ChangedFiles = len(diff.Additions) + len(diff.Deletions)
	return diff, mergeSHA, nil
}

func (c *Client) getPRMergeMetadata(ctx context.Context, token, owner, repo string, prNumber int) (mergeSHA, baseSHA string, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", fmt.Errorf("github: build get PR #%d metadata request: %w", prNumber, err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("github: get PR #%d metadata: %w", prNumber, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", "", fmt.Errorf("github: read PR #%d metadata: %w", prNumber, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("github: get PR #%d metadata returned HTTP %d", prNumber, resp.StatusCode)
	}

	var parsed struct {
		MergeCommitSHA string `json:"merge_commit_sha"`
		Base           struct {
			SHA string `json:"sha"`
		} `json:"base"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", "", fmt.Errorf("github: decode PR #%d metadata: %w", prNumber, err)
	}
	return strings.TrimSpace(parsed.MergeCommitSHA), strings.TrimSpace(parsed.Base.SHA), nil
}

func (c *Client) getCommitFirstParentSHA(ctx context.Context, token, owner, repo, sha string) (parent string, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("github: build get commit %s request: %w", sha, err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("github: get commit %s: %w", sha, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("github: read commit %s: %w", sha, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github: get commit %s returned HTTP %d", sha, resp.StatusCode)
	}
	var parsed struct {
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("github: decode commit %s: %w", sha, err)
	}
	if len(parsed.Parents) == 0 {
		return "", nil
	}
	return strings.TrimSpace(parsed.Parents[0].SHA), nil
}

func (c *Client) listPRFiles(ctx context.Context, token, owner, repo string, prNumber int) (files []githubPRFile, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/files?per_page=100",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build list PR #%d files request: %w", prNumber, err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: list PR #%d files: %w", prNumber, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read PR #%d files: %w", prNumber, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: list PR #%d files returned HTTP %d", prNumber, resp.StatusCode)
	}
	if err := json.Unmarshal(body, &files); err != nil {
		return nil, fmt.Errorf("github: decode PR #%d files: %w", prNumber, err)
	}
	return files, nil
}

func (c *Client) fetchRawFileAtRef(ctx context.Context, token, owner, repo, ref, filePath string) (content []byte, found bool, err error) {
	cleaned, err := forgetypes.CleanRepoPath(filePath)
	if err != nil {
		return nil, false, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s",
		c.apiBaseURL,
		url.PathEscape(owner),
		url.PathEscape(repo),
		forgetypes.EscapeRepoPath(cleaned),
		url.QueryEscape(ref),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, fmt.Errorf("github: build fetch file %q request: %w", cleaned, err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Accept", "application/vnd.github.raw+json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("github: fetch file %q at %s: %w", cleaned, ref, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("github: fetch file %q at %s returned HTTP %d", cleaned, ref, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, forgetypes.MaxSingleFileBytes))
	if err != nil {
		return nil, false, fmt.Errorf("github: read file %q at %s: %w", cleaned, ref, err)
	}
	return data, true, nil
}

// GetPRChecks queries GitHub Check Runs and Commit Statuses for a pull request head SHA.
func (d *Driver) GetPRChecks(ctx context.Context, prNumber int, headSHA string) (*forgetypes.PRChecksResult, error) {
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	res, err := d.client.GetPRChecks(ctx, token, d.owner, d.repo, prNumber, headSHA)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return res, nil
}

// CreateRevertPR opens an idempotent revert pull request on GitHub reversing a merged PR.
func (d *Driver) CreateRevertPR(ctx context.Context, req forgetypes.RevertPRRequest) (*forgetypes.RevertPRResult, error) {
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	res, err := d.client.CreateRevertPR(ctx, token, d.owner, d.repo, d.defaultBranch, req)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return res, nil
}
