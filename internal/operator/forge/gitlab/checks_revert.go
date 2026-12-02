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

// GetPRChecks queries GitLab commit statuses and pipelines for headSHA (resolving
// the MR head SHA when omitted) and returns the normalized aggregate CI state.
func (d *Driver) GetPRChecks(ctx context.Context, prNumber int, headSHA string) (*forgetypes.PRChecksResult, error) {
	sha := strings.TrimSpace(headSHA)
	if sha == "" {
		if prNumber <= 0 {
			return nil, errors.New("gitlab: merge request iid or headSHA is required for GetPRChecks")
		}
		info, err := d.GetPullRequestInfo(ctx, prNumber)
		if err != nil {
			return nil, err
		}
		sha = strings.TrimSpace(info.HeadSHA)
		if sha == "" {
			return nil, fmt.Errorf("gitlab: MR !%d has empty head SHA", prNumber)
		}
	}

	statuses, err := d.listCommitStatuses(ctx, sha)
	if err != nil {
		return nil, err
	}
	pipelines, err := d.listPipelinesForSHA(ctx, sha)
	if err != nil {
		return nil, err
	}

	combined := make([]forgetypes.PRCheckSummary, 0, len(statuses)+len(pipelines))
	combined = append(combined, statuses...)
	combined = append(combined, pipelines...)

	state := forgetypes.AggregatePRCheckState(combined)
	return &forgetypes.PRChecksResult{
		PRNumber: int32(prNumber), // #nosec G115 -- merge request iids are bounded positive integers
		HeadSHA:  sha,
		State:    state,
		Checks:   combined,
		Summary:  forgetypes.FormatPRChecksSummary(state, combined),
	}, nil
}

func (d *Driver) listCommitStatuses(ctx context.Context, sha string) (out []forgetypes.PRCheckSummary, err error) {
	endpoint := fmt.Sprintf("%s/projects/%s/repository/commits/%s/statuses?per_page=100",
		d.apiBaseURL, d.projectID, url.PathEscape(sha))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitlab: build commit statuses request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: list commit statuses: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read commit statuses response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: list commit statuses returned HTTP %d", resp.StatusCode)
	}

	var raw []struct {
		Name        string `json:"name"`
		Status      string `json:"status"`
		Description string `json:"description"`
		TargetURL   string `json:"target_url"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("gitlab: decode commit statuses response: %w", err)
	}

	out = make([]forgetypes.PRCheckSummary, 0, len(raw))
	for _, s := range raw {
		out = append(out, forgetypes.PRCheckSummary{
			Name:        strings.TrimSpace(s.Name),
			State:       mapGitLabCIState(s.Status),
			Conclusion:  strings.TrimSpace(s.Status),
			DetailsURL:  strings.TrimSpace(s.TargetURL),
			Description: strings.TrimSpace(s.Description),
		})
	}
	return out, nil
}

func (d *Driver) listPipelinesForSHA(ctx context.Context, sha string) (out []forgetypes.PRCheckSummary, err error) {
	q := url.Values{}
	q.Set("sha", sha)
	q.Set("per_page", "20")
	endpoint := fmt.Sprintf("%s/projects/%s/pipelines?%s", d.apiBaseURL, d.projectID, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("gitlab: build list pipelines request: %w", err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab: list pipelines: %w", forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("gitlab: read list pipelines response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab: list pipelines returned HTTP %d", resp.StatusCode)
	}

	var raw []struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
		WebURL string `json:"web_url"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("gitlab: decode list pipelines response: %w", err)
	}

	out = make([]forgetypes.PRCheckSummary, 0, len(raw))
	for _, p := range raw {
		out = append(out, forgetypes.PRCheckSummary{
			Name:       fmt.Sprintf("pipeline-%d", p.ID),
			State:      mapGitLabCIState(p.Status),
			Conclusion: strings.TrimSpace(p.Status),
			DetailsURL: strings.TrimSpace(p.WebURL),
		})
	}
	return out, nil
}

func mapGitLabCIState(raw string) forgetypes.PRCheckState {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "success", "skipped":
		return forgetypes.PRCheckStatePassing
	case "created", "waiting_for_resource", "preparing", "pending", "running", "manual", "scheduled":
		return forgetypes.PRCheckStatePending
	default:
		return forgetypes.PRCheckStateFailing
	}
}

// CreateRevertPR opens an idempotent GitLab revert Merge Request on a deterministic
// branch (default faber/revert-pr-<num>) reversing the merged MR.
func (d *Driver) CreateRevertPR(ctx context.Context, req forgetypes.RevertPRRequest) (*forgetypes.RevertPRResult, error) {
	if req.PRNumber <= 0 {
		return nil, errors.New("gitlab: merge request iid must be positive for CreateRevertPR")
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

	// Idempotency: return existing open revert MR on the deterministic branch.
	existing, err := d.findOpenMR(ctx, branch, baseBranch)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		headSHA := ""
		if sha, ok, headErr := d.getBranchHeadSHA(ctx, branch); headErr == nil && ok {
			headSHA = sha
		}
		return &forgetypes.RevertPRResult{
			Number:       existing.IID,
			URL:          existing.WebURL,
			Branch:       branch,
			CommitSHA:    headSHA,
			Deduplicated: true,
		}, nil
	}

	_, baseExists, err := d.getBranchHeadSHA(ctx, baseBranch)
	if err != nil {
		return nil, err
	}
	if !baseExists {
		return nil, fmt.Errorf("gitlab: default branch %q does not exist", baseBranch)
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
	var commitSHA string
	if req.RevertDiff != nil && (len(req.RevertDiff.Additions) > 0 || len(req.RevertDiff.Deletions) > 0) {
		commitBody := forgetypes.AppendCoAuthoredBy(strings.TrimSpace(req.Reason), req.Attribution)
		commitMsg := title
		if commitBody != "" {
			commitMsg = title + "\n\n" + commitBody
		}
		actions, actErr := d.buildCommitActions(ctx, branch, branchExists, req.RevertDiff)
		if actErr != nil {
			return nil, actErr
		}
		commitSHA, err = d.createCommit(ctx, branch, commitMsg, actions)
		if err != nil {
			return nil, err
		}
	} else {
		mergeSHA := strings.TrimSpace(req.MergeCommitSHA)
		if mergeSHA == "" {
			mergeSHA, err = d.getMRMergeCommitSHA(ctx, req.PRNumber)
			if err != nil {
				return nil, err
			}
		}
		if mergeSHA == "" {
			return nil, fmt.Errorf("gitlab: MR !%d has no merge commit SHA to revert", req.PRNumber)
		}
		req.MergeCommitSHA = mergeSHA
		commitSHA, err = d.revertCommitOnBranch(ctx, mergeSHA, branch)
		if err != nil {
			return nil, err
		}
	}

	mrBody := forgetypes.BuildRevertPRBody(req)
	labels := forgetypes.NormalizeLabels(req.Labels)
	mrIID, mrURL, err := d.createMR(ctx, branch, baseBranch, title, mrBody, labels)
	if err != nil {
		return nil, err
	}
	return &forgetypes.RevertPRResult{
		Number:       mrIID,
		URL:          mrURL,
		Branch:       branch,
		CommitSHA:    commitSHA,
		Verified:     false,
		Deduplicated: false,
	}, nil
}

func (d *Driver) getMRMergeCommitSHA(ctx context.Context, prNumber int) (sha string, err error) {
	endpoint := fmt.Sprintf("%s/projects/%s/merge_requests/%d", d.apiBaseURL, d.projectID, prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("gitlab: build get MR !%d request: %w", prNumber, err)
	}
	d.setHeaders(req)

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitlab: get MR !%d: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("gitlab: read MR !%d response: %w", prNumber, forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitlab: get MR !%d returned HTTP %d", prNumber, resp.StatusCode)
	}
	var parsed struct {
		MergeCommitSHA  string `json:"merge_commit_sha"`
		SquashCommitSHA string `json:"squash_commit_sha"`
		SHA             string `json:"sha"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("gitlab: decode MR !%d response: %w", prNumber, err)
	}
	for _, cand := range []string{parsed.MergeCommitSHA, parsed.SquashCommitSHA, parsed.SHA} {
		if trimmed := strings.TrimSpace(cand); trimmed != "" {
			return trimmed, nil
		}
	}
	return "", nil
}

func (d *Driver) revertCommitOnBranch(ctx context.Context, commitSHA, branch string) (revertSHA string, err error) {
	payload, err := json.Marshal(map[string]string{"branch": branch})
	if err != nil {
		return "", fmt.Errorf("gitlab: marshal revert commit request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/repository/commits/%s/revert",
		d.apiBaseURL, d.projectID, url.PathEscape(commitSHA))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("gitlab: build revert commit request: %w", err)
	}
	d.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitlab: revert commit %s: %w", commitSHA, forgetypes.SanitizeError(err, d.token))
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return "", fmt.Errorf("gitlab: read revert commit response: %w", forgetypes.SanitizeError(err, d.token))
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gitlab: revert commit %s returned HTTP %d", commitSHA, resp.StatusCode)
	}
	var parsed struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("gitlab: decode revert commit response: %w", err)
	}
	return strings.TrimSpace(parsed.ID), nil
}
