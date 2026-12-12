package gitea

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

// GetPRChecks queries Gitea/Forgejo combined commit status for headSHA (resolving
// the PR head SHA when omitted) and returns the normalized aggregate CI state.
func (d *Driver) GetPRChecks(ctx context.Context, prNumber int, headSHA string) (res *forgetypes.PRChecksResult, err error) {
	sha := strings.TrimSpace(headSHA)
	if sha == "" {
		if prNumber <= 0 {
			return nil, errors.New("gitea: pull request number or headSHA is required for GetPRChecks")
		}
		info, infoErr := d.GetPullRequestInfo(ctx, prNumber)
		if infoErr != nil {
			return nil, infoErr
		}
		sha = strings.TrimSpace(info.HeadSHA)
		if sha == "" {
			return nil, fmt.Errorf("gitea: PR #%d has empty head SHA", prNumber)
		}
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits/%s/status",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), url.PathEscape(sha))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build combined status request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: get combined status: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read combined status response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode == http.StatusNotFound {
		return &forgetypes.PRChecksResult{
			PRNumber: int32(prNumber), // #nosec G115 -- pull request numbers are bounded positive integers
			HeadSHA:  sha,
			State:    forgetypes.PRCheckStatePassing,
			Summary:  forgetypes.FormatPRChecksSummary(forgetypes.PRCheckStatePassing, nil),
		}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: get combined status returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		State      string `json:"state"`
		TotalCount int    `json:"total_count"`
		Statuses   []struct {
			Context     string `json:"context"`
			Status      string `json:"status"`
			State       string `json:"state"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("gitea: decode combined status response: %w", err)
	}

	checks := make([]forgetypes.PRCheckSummary, 0, len(parsed.Statuses))
	for _, s := range parsed.Statuses {
		rawState := strings.TrimSpace(s.Status)
		if rawState == "" {
			rawState = strings.TrimSpace(s.State)
		}
		checks = append(checks, forgetypes.PRCheckSummary{
			Name:        strings.TrimSpace(s.Context),
			State:       mapGiteaStatusState(rawState),
			Conclusion:  rawState,
			DetailsURL:  strings.TrimSpace(s.TargetURL),
			Description: strings.TrimSpace(s.Description),
		})
	}
	if len(checks) == 0 && parsed.TotalCount > 0 && strings.TrimSpace(parsed.State) != "" {
		checks = append(checks, forgetypes.PRCheckSummary{
			Name:       "combined-status",
			State:      mapGiteaStatusState(parsed.State),
			Conclusion: strings.TrimSpace(parsed.State),
		})
	}

	state := forgetypes.AggregatePRCheckState(checks)
	return &forgetypes.PRChecksResult{
		PRNumber: int32(prNumber), // #nosec G115 -- pull request numbers are bounded positive integers
		HeadSHA:  sha,
		State:    state,
		Checks:   checks,
		Summary:  forgetypes.FormatPRChecksSummary(state, checks),
	}, nil
}

func mapGiteaStatusState(raw string) forgetypes.PRCheckState {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "success":
		return forgetypes.PRCheckStatePassing
	case "pending":
		return forgetypes.PRCheckStatePending
	default:
		return forgetypes.PRCheckStateFailing
	}
}

// CreateRevertPR opens an idempotent Gitea/Forgejo revert pull request on a deterministic
// branch (default faber/revert/pr-<num>) reversing the merged pull request's file changes.
func (d *Driver) CreateRevertPR(ctx context.Context, req forgetypes.RevertPRRequest) (*forgetypes.RevertPRResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitea: pull request number must be positive for CreateRevertPR")
	}
	baseBranch := strings.TrimSpace(req.DefaultBranch)
	if baseBranch == "" {
		baseBranch = d.defaultBranch
	}

	branch := strings.TrimSpace(req.Branch)
	if branch == "" {
		var err error
		branch, err = forgetypes.DeterministicRevertBranchName(req.PRNumber, baseBranch)
		if err != nil {
			return nil, err
		}
	} else if err := forgetypes.ValidateTargetBranch(branch, baseBranch); err != nil {
		return nil, err
	}

	// Idempotency: return existing open revert PR on the deterministic branch.
	existing, err := d.findOpenPR(ctx, branch, baseBranch)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		headSHA := ""
		if sha, ok, headErr := d.getBranchHeadSHA(ctx, branch); headErr == nil && ok {
			headSHA = sha
		}
		return &forgetypes.RevertPRResult{
			Number:       existing.Number,
			URL:          existing.HTMLURL,
			Branch:       branch,
			CommitSHA:    headSHA,
			Deduplicated: true,
		}, nil
	}

	revertDiff := req.RevertDiff
	if revertDiff == nil || (len(revertDiff.Additions) == 0 && len(revertDiff.Deletions) == 0) {
		var mergeSHA string
		revertDiff, mergeSHA, err = d.buildRevertDiffForPR(ctx, req.PRNumber, req.MergeCommitSHA)
		if err != nil {
			return nil, err
		}
		req.MergeCommitSHA = mergeSHA
	}
	if revertDiff == nil || (len(revertDiff.Additions) == 0 && len(revertDiff.Deletions) == 0) {
		return nil, fmt.Errorf("gitea: PR #%d has no revertible file changes", req.PRNumber)
	}

	_, baseExists, err := d.getBranchHeadSHA(ctx, baseBranch)
	if err != nil {
		return nil, err
	}
	if !baseExists {
		return nil, fmt.Errorf("gitea: default branch %q does not exist", baseBranch)
	}

	_, branchExists, err := d.getBranchHeadSHA(ctx, branch)
	if err != nil {
		return nil, err
	}
	if !branchExists {
		if err := d.createBranch(ctx, branch, baseBranch); err != nil {
			return nil, err
		}
	}

	title := forgetypes.BuildRevertPRTitle(req)
	commitBody := forgetypes.AppendCoAuthoredBy(strings.TrimSpace(req.Reason), req.Attribution)
	commitMsg := title
	if commitBody != "" {
		commitMsg = title + "\n\n" + commitBody
	}

	fileOps, err := d.buildFileOps(ctx, branch, revertDiff)
	if err != nil {
		return nil, err
	}
	if len(fileOps) == 0 {
		return nil, fmt.Errorf("gitea: PR #%d revert produced no file operations", req.PRNumber)
	}
	commitSHA, err := d.commitFiles(ctx, branch, commitMsg, fileOps)
	if err != nil {
		return nil, err
	}

	prBody := forgetypes.BuildRevertPRBody(req)
	prNum, prURL, err := d.createPR(ctx, title, prBody, branch, baseBranch)
	if err != nil {
		return nil, err
	}
	if labels := forgetypes.NormalizeLabels(req.Labels); len(labels) > 0 {
		if err := d.applyLabels(ctx, prNum, labels); err != nil {
			return nil, err
		}
	}
	return &forgetypes.RevertPRResult{
		Number:       prNum,
		URL:          prURL,
		Branch:       branch,
		CommitSHA:    commitSHA,
		Verified:     false,
		Deduplicated: false,
	}, nil
}

type giteaPRFile struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	PreviousFilename string `json:"previous_filename"`
}

func (d *Driver) buildRevertDiffForPR(ctx context.Context, prNumber int, mergeSHAHint string) (*sandbox.DiffResult, string, error) {
	mergeSHA, baseSHA, err := d.getPRMergeMetadata(ctx, prNumber)
	if err != nil {
		return nil, "", err
	}
	if mergeSHA == "" {
		mergeSHA = strings.TrimSpace(mergeSHAHint)
	}
	parentSHA := baseSHA
	if mergeSHA != "" {
		if p, pErr := d.getCommitFirstParentSHA(ctx, mergeSHA); pErr == nil && p != "" {
			parentSHA = p
		}
	}
	if parentSHA == "" {
		return nil, mergeSHA, fmt.Errorf("gitea: could not resolve pre-merge parent commit for PR #%d", prNumber)
	}

	files, err := d.listPRFiles(ctx, prNumber)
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
				data, found, fetchErr := d.FetchFile(ctx, parentSHA, prev)
				if fetchErr != nil {
					return nil, mergeSHA, fetchErr
				}
				if found {
					diff.Additions = append(diff.Additions, sandbox.FileChange{Path: prev, Content: data})
				}
			}
		default:
			data, found, fetchErr := d.FetchFile(ctx, parentSHA, filePath)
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

func (d *Driver) getPRMergeMetadata(ctx context.Context, prNumber int) (mergeSHA, baseSHA string, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", fmt.Errorf("gitea: build get PR #%d metadata request: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("gitea: get PR #%d metadata: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", "", fmt.Errorf("gitea: read PR #%d metadata: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("gitea: get PR #%d metadata returned HTTP %d", prNumber, resp.StatusCode)
	}

	var parsed struct {
		MergedCommitSHA string `json:"merged_commit_sha"`
		Base            struct {
			SHA string `json:"sha"`
		} `json:"base"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", "", fmt.Errorf("gitea: decode PR #%d metadata: %w", prNumber, err)
	}
	return strings.TrimSpace(parsed.MergedCommitSHA), strings.TrimSpace(parsed.Base.SHA), nil
}

func (d *Driver) getCommitFirstParentSHA(ctx context.Context, sha string) (parent string, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/commits/%s",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), url.PathEscape(sha))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("gitea: build get commit %s request: %w", sha, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitea: get commit %s: %w", sha, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("gitea: read commit %s: %w", sha, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitea: get commit %s returned HTTP %d", sha, resp.StatusCode)
	}
	var parsed struct {
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("gitea: decode commit %s: %w", sha, err)
	}
	if len(parsed.Parents) == 0 {
		return "", nil
	}
	return strings.TrimSpace(parsed.Parents[0].SHA), nil
}

func (d *Driver) listPRFiles(ctx context.Context, prNumber int) (files []giteaPRFile, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/files?limit=100",
		d.apiBaseURL, url.PathEscape(d.owner), url.PathEscape(d.repo), prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitea: build list PR #%d files request: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: list PR #%d files: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("gitea: read PR #%d files: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitea: list PR #%d files returned HTTP %d", prNumber, resp.StatusCode)
	}
	if err := json.Unmarshal(body, &files); err != nil {
		return nil, fmt.Errorf("gitea: decode PR #%d files: %w", prNumber, err)
	}
	return files, nil
}
