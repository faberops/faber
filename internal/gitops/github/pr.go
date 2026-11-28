package github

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

	faberv1alpha1 "github.com/janpuc/faber/api/v1alpha1"
	"github.com/janpuc/faber/internal/engine/sandbox"
	"github.com/janpuc/faber/internal/observability"
)

const (
	defaultBranchPrefix = "agent/"
	defaultBaseBranch   = "main"
)

// SyncPRRequest carries validated diff, validation summary and run metadata to
// create or update a single GitHub-signed pull request for a target branch key.
type SyncPRRequest struct {
	Owner           string
	Repo            string
	DefaultBranch   string
	BranchPrefix    string
	PolicyName      string
	DedupeKey       string
	RunID           string
	DryRun          bool
	Draft           bool
	Labels          []string
	Title           string
	Summary         string
	RootCause       string
	Lesson          string
	SuggestedRule   string
	VerifierSummary string
	VerifierModel   string
	Diff            *sandbox.DiffResult
	Validation      *sandbox.ValidationResult
}

// SyncPRResult returns the updated PullRequestStatus and Prometheus action label.
type SyncPRResult struct {
	Status *faberv1alpha1.PullRequestStatus
	Action observability.PRAction
}

// DeterministicBranchName builds <branchPrefix><policy>/<sanitized-key> and
// unconditionally refuses targeting defaultBranch, main or master.
func DeterministicBranchName(branchPrefix, policyName, dedupeKey, defaultBranch string) (string, error) {
	prefix := strings.TrimSpace(branchPrefix)
	if prefix == "" {
		prefix = defaultBranchPrefix
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	pol := sanitizeBranchSegment(policyName)
	if pol == "" {
		pol = "policy"
	}
	key := sanitizeBranchSegment(dedupeKey)
	if key == "" {
		key = "default"
	}
	branch := prefix + pol + "/" + key
	if err := ValidateTargetBranch(branch, defaultBranch); err != nil {
		return "", err
	}
	return branch, nil
}

// ValidateTargetBranch unconditionally rejects empty, malformed or default branch targets.
func ValidateTargetBranch(branch, defaultBranch string) error {
	b := strings.TrimSpace(branch)
	if b == "" {
		return errors.New("github: target branch is empty")
	}
	base := strings.TrimSpace(defaultBranch)
	if base == "" {
		base = defaultBaseBranch
	}
	if strings.EqualFold(b, base) || strings.EqualFold(b, "main") || strings.EqualFold(b, "master") {
		return fmt.Errorf("github: refusing to target default branch %q", b)
	}
	if strings.Contains(b, "..") || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.HasPrefix(b, "refs/") {
		return fmt.Errorf("github: invalid target branch name %q", b)
	}
	return nil
}

// SyncPullRequest writes a single GitHub-signed commit via GraphQL createCommitOnBranch
// on the deterministic branch and opens or updates the single open PR for that branch.
func (c *Client) SyncPullRequest(ctx context.Context, req SyncPRRequest) (*SyncPRResult, error) {
	defaultBranch := strings.TrimSpace(req.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = defaultBaseBranch
	}
	branch, err := DeterministicBranchName(req.BranchPrefix, req.PolicyName, req.DedupeKey, defaultBranch)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}

	if req.DryRun {
		c.recordPRMetric(req.PolicyName, observability.PRActionSkipped, false)
		return &SyncPRResult{
			Status: &faberv1alpha1.PullRequestStatus{
				Branch: branch,
				State:  faberv1alpha1.PullRequestStateSkipped,
			},
			Action: observability.PRActionSkipped,
		}, nil
	}

	if req.Diff == nil || (len(req.Diff.Additions) == 0 && len(req.Diff.Deletions) == 0) {
		c.recordPRMetric(req.PolicyName, observability.PRActionSkipped, false)
		return &SyncPRResult{
			Status: &faberv1alpha1.PullRequestStatus{
				Branch: branch,
				State:  faberv1alpha1.PullRequestStateSkipped,
			},
			Action: observability.PRActionSkipped,
		}, nil
	}

	token, _, err := c.MintInstallationToken(ctx, req.Repo)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}

	baseOID, exists, err := c.GetBranchHeadOID(ctx, token, req.Owner, req.Repo, defaultBranch)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}
	if !exists {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, fmt.Errorf("github: default branch %q does not exist", defaultBranch)
	}

	headOID, branchExists, err := c.GetBranchHeadOID(ctx, token, req.Owner, req.Repo, branch)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}
	if !branchExists {
		if err := c.CreateBranch(ctx, token, req.Owner, req.Repo, branch, defaultBranch, baseOID); err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
			return nil, err
		}
		headOID = baseOID
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("chore(%s): %s", req.PolicyName, fallbackText(req.Summary, "automated GitOps remediation"))
	}
	if len(title) > 120 {
		title = title[:120]
	}

	commitRes, err := c.CreateCommitOnBranch(ctx, token, CreateCommitRequest{
		Owner:           req.Owner,
		Repo:            req.Repo,
		Branch:          branch,
		DefaultBranch:   defaultBranch,
		ExpectedHeadOID: headOID,
		Headline:        title,
		Body:            buildCommitBody(req),
		Additions:       req.Diff.Additions,
		Deletions:       req.Diff.Deletions,
	})
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, false)
		return nil, err
	}

	prBody := BuildPRBody(req)
	existing, err := c.findOpenPR(ctx, token, req.Owner, req.Repo, branch, defaultBranch)
	if err != nil {
		c.recordPRMetric(req.PolicyName, observability.PRActionFailed, commitRes.Verified)
		return nil, err
	}

	var (
		prNum  int32
		prURL  string
		action observability.PRAction
	)
	if existing != nil {
		prNum, prURL, err = c.updatePullRequest(ctx, token, req.Owner, req.Repo, existing.Number, title, prBody)
		if err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, commitRes.Verified)
			return nil, err
		}
		action = observability.PRActionUpdated
	} else {
		prNum, prURL, err = c.createPullRequest(ctx, token, req.Owner, req.Repo, title, prBody, branch, defaultBranch, req.Draft)
		if err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, commitRes.Verified)
			return nil, err
		}
		action = observability.PRActionOpened
	}

	if labels := normalizeLabels(req.Labels); len(labels) > 0 {
		if err := c.addPullRequestLabels(ctx, token, req.Owner, req.Repo, prNum, labels); err != nil {
			c.recordPRMetric(req.PolicyName, observability.PRActionFailed, commitRes.Verified)
			return nil, err
		}
	}

	c.recordPRMetric(req.PolicyName, action, commitRes.Verified)
	return &SyncPRResult{
		Status: &faberv1alpha1.PullRequestStatus{
			URL:       prURL,
			Number:    prNum,
			Branch:    branch,
			CommitSHA: commitRes.OID,
			Verified:  commitRes.Verified,
			State:     faberv1alpha1.PullRequestStateOpen,
		},
		Action: action,
	}, nil
}

type githubPR struct {
	Number  int32  `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
}

func (c *Client) findOpenPR(ctx context.Context, token, owner, repo, branch, base string) (pr *githubPR, err error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("head", owner+":"+branch)
	q.Set("base", base)
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls?%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build list pulls request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: list open pulls: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read list pulls response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: list open pulls returned HTTP %d", resp.StatusCode)
	}

	var prs []githubPR
	if err := json.Unmarshal(body, &prs); err != nil {
		return nil, fmt.Errorf("github: decode open pulls: %w", err)
	}
	if len(prs) == 0 {
		return nil, nil
	}
	return &prs[0], nil
}

func (c *Client) createPullRequest(ctx context.Context, token, owner, repo, title, prBody, head, base string, draft bool) (number int32, htmlURL string, err error) {
	bodyMap := map[string]any{
		"title": title,
		"body":  prBody,
		"head":  head,
		"base":  base,
	}
	if draft {
		bodyMap["draft"] = true
	}
	payload, err := json.Marshal(bodyMap)
	if err != nil {
		return 0, "", fmt.Errorf("github: marshal create pull request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("github: build create pull request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("github: create pull request: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, "", fmt.Errorf("github: read create pull response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("github: create pull request returned HTTP %d", resp.StatusCode)
	}

	var pr githubPR
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, "", fmt.Errorf("github: decode create pull response: %w", err)
	}
	return pr.Number, pr.HTMLURL, nil
}

func (c *Client) addPullRequestLabels(ctx context.Context, token, owner, repo string, number int32, labels []string) (err error) {
	payload, err := json.Marshal(map[string][]string{
		"labels": labels,
	})
	if err != nil {
		return fmt.Errorf("github: marshal add labels request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/labels",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("github: build add labels request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github: add labels to PR #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024)); copyErr != nil {
		return fmt.Errorf("github: read add labels response for PR #%d: %w", number, copyErr)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("github: add labels to PR #%d returned HTTP %d", number, resp.StatusCode)
	}
	return nil
}

func normalizeLabels(labels []string) []string {
	if len(labels) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(labels))
	out := make([]string, 0, len(labels))
	for _, raw := range labels {
		label := strings.TrimSpace(raw)
		if label == "" {
			continue
		}
		if _, ok := seen[label]; ok {
			continue
		}
		seen[label] = struct{}{}
		out = append(out, label)
	}
	return out
}

func (c *Client) updatePullRequest(ctx context.Context, token, owner, repo string, number int32, title, prBody string) (prNumber int32, htmlURL string, err error) {
	payload, err := json.Marshal(map[string]string{
		"title": title,
		"body":  prBody,
	})
	if err != nil {
		return 0, "", fmt.Errorf("github: marshal update pull request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fmt.Errorf("github: build update pull request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("github: update pull request #%d: %w", number, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return 0, "", fmt.Errorf("github: read update pull response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("github: update pull request #%d returned HTTP %d", number, resp.StatusCode)
	}

	var pr githubPR
	if err := json.Unmarshal(body, &pr); err != nil {
		return 0, "", fmt.Errorf("github: decode update pull response: %w", err)
	}
	return pr.Number, pr.HTMLURL, nil
}

// BuildPRBody renders structured evidence, changed files, offline validation
// summary and optional suggestedRule proposal for human review.
func BuildPRBody(req SyncPRRequest) string {
	var b strings.Builder
	b.WriteString("## Summary\n\n")
	b.WriteString(fallbackText(req.Summary, "Automated GitOps maintenance update generated by faber."))
	b.WriteString("\n\n## Evidence\n\n")
	fmt.Fprintf(&b, "- Policy: `%s`\n", req.PolicyName)
	if req.DedupeKey != "" {
		fmt.Fprintf(&b, "- Dedupe key: `%s`\n", req.DedupeKey)
	}
	if req.RunID != "" {
		fmt.Fprintf(&b, "- Run ID: `%s`\n", req.RunID)
	}
	if strings.TrimSpace(req.RootCause) != "" {
		fmt.Fprintf(&b, "- Root cause: %s\n", strings.TrimSpace(req.RootCause))
	}

	if req.Diff != nil {
		b.WriteString("\n## Changed Files\n\n")
		for _, a := range req.Diff.Additions {
			status := "modified"
			if a.IsNew {
				status = "added"
			}
			fmt.Fprintf(&b, "- `%s` (%s)\n", a.Path, status)
		}
		for _, d := range req.Diff.Deletions {
			fmt.Fprintf(&b, "- `%s` (deleted)\n", d.Path)
		}
	}

	if req.Validation != nil {
		b.WriteString("\n## Offline Sandbox Validation\n\n")
		if req.Validation.Passed {
			b.WriteString("Status: passed\n\n")
		} else {
			b.WriteString("Status: failed\n\n")
		}
		for _, cmd := range req.Validation.Commands {
			fmt.Fprintf(&b, "- `%s`: exit %d (%s)\n", cmd.Command, cmd.ExitCode, fallbackText(cmd.Duration, "0s"))
		}
	}

	if strings.TrimSpace(req.VerifierSummary) != "" {
		b.WriteString("\n## Independent Verifier\n\n")
		if strings.TrimSpace(req.VerifierModel) != "" {
			fmt.Fprintf(&b, "- Model: `%s`\n", strings.TrimSpace(req.VerifierModel))
		}
		b.WriteString(strings.TrimSpace(req.VerifierSummary))
		b.WriteString("\n")
	}

	if strings.TrimSpace(req.SuggestedRule) != "" {
		b.WriteString("\n## Suggested Rule (Requires Human Approval)\n\n")
		b.WriteString(strings.TrimSpace(req.SuggestedRule))
		b.WriteString("\n")
	}

	return b.String()
}

func buildCommitBody(req SyncPRRequest) string {
	var parts []string
	if strings.TrimSpace(req.Summary) != "" {
		parts = append(parts, strings.TrimSpace(req.Summary))
	}
	if strings.TrimSpace(req.RootCause) != "" {
		parts = append(parts, "Root cause: "+strings.TrimSpace(req.RootCause))
	}
	if req.PolicyName != "" {
		parts = append(parts, "Policy: "+req.PolicyName)
	}
	if req.RunID != "" {
		parts = append(parts, "Run: "+req.RunID)
	}
	return strings.Join(parts, "\n\n")
}

func (c *Client) recordPRMetric(policyName string, action observability.PRAction, verified bool) {
	if c.metrics != nil && policyName != "" {
		c.metrics.IncPR(policyName, action, verified)
	}
}

func sanitizeBranchSegment(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-.")
	if len(out) > 64 {
		out = strings.TrimRight(out[:64], "-.")
	}
	return out
}

func fallbackText(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return strings.TrimSpace(s)
}
