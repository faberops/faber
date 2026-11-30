// Package github adapts internal/gitops/github's GitHub App client onto the
// unified forge interface while preserving 1-hour installation tokens and
// Verified GraphQL createCommitOnBranch commits verbatim.
package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	faberv1alpha1 "github.com/faberops/faber/api/v1alpha1"
	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/gitops/forge/forgetypes"
	ghclient "github.com/faberops/faber/internal/gitops/github"
	"github.com/faberops/faber/internal/observability"
)

const tokenRefreshSkew = 5 * time.Minute

// Config configures a GitHub forge driver backed by either a GitHub App or
// a static fine-grained personal access token.
type Config struct {
	Owner          string
	Repo           string
	DefaultBranch  string
	BranchPrefix   string
	AppID          int64
	InstallationID int64
	PrivateKeyPEM  []byte
	Token          string
	APIBaseURL     string
	HTTPClient     *http.Client
	Metrics        *observability.Metrics
	Now            func() time.Time
}

// Driver wraps an internal/gitops/github.Client for a single GitHub repository.
type Driver struct {
	client        *ghclient.Client
	owner         string
	repo          string
	defaultBranch string
	branchPrefix  string
	apiBaseURL    string
	httpClient    *http.Client
	now           func() time.Time

	mu             sync.Mutex
	cachedToken    string
	tokenExpiresAt time.Time
}

// New constructs a GitHub forge Driver from App or static token credentials.
func New(cfg Config) (*Driver, error) {
	hc := forgetypes.EnsureHTTPClient(cfg.HTTPClient)
	c, err := ghclient.NewClient(ghclient.ClientConfig{
		AppID:          cfg.AppID,
		InstallationID: cfg.InstallationID,
		PrivateKeyPEM:  cfg.PrivateKeyPEM,
		StaticToken:    cfg.Token,
		APIBaseURL:     cfg.APIBaseURL,
		HTTPClient:     hc,
		Metrics:        cfg.Metrics,
		Now:            cfg.Now,
	})
	if err != nil {
		return nil, err
	}
	drv, err := NewWithClient(c, cfg.Owner, cfg.Repo, cfg.DefaultBranch, cfg.BranchPrefix, cfg.Now)
	if err != nil {
		return nil, err
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	drv.apiBaseURL = baseURL
	drv.httpClient = hc
	return drv, nil
}

// NewWithClient adapts an existing internal/gitops/github.Client onto the Forge interface.
func NewWithClient(c *ghclient.Client, owner, repo, defaultBranch, branchPrefix string, nowFn func() time.Time) (*Driver, error) {
	if c == nil {
		return nil, errors.New("forge/github: github client is required")
	}
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	if owner == "" || repo == "" {
		return nil, errors.New("forge/github: owner and repo are required")
	}
	defaultBranch = strings.TrimSpace(defaultBranch)
	if defaultBranch == "" {
		defaultBranch = forgetypes.DefaultBaseBranch
	}
	branchPrefix = forgetypes.NormalizeBranchPrefix(branchPrefix)
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Driver{
		client:        c,
		owner:         owner,
		repo:          repo,
		defaultBranch: defaultBranch,
		branchPrefix:  branchPrefix,
		now:           nowFn,
	}, nil
}

// Provider returns faberv1alpha1.ForgeProviderGitHub.
func (d *Driver) Provider() faberv1alpha1.ForgeProvider {
	return faberv1alpha1.ForgeProviderGitHub
}

// FetchFile reads a single file from the repository at ref (defaulting to the
// configured default branch). Missing files return (nil, false, nil).
func (d *Driver) FetchFile(ctx context.Context, ref, filePath string) (content []byte, found bool, err error) {
	cleaned, err := forgetypes.CleanRepoPath(filePath)
	if err != nil {
		return nil, false, err
	}
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = d.defaultBranch
	}

	if d.httpClient == nil || d.apiBaseURL == "" {
		bundle, bundleErr := d.FetchRepoBundle(ctx, targetRef, nil)
		if bundleErr != nil {
			return nil, false, bundleErr
		}
		return forgetypes.ExtractFileFromBundle(bundle, cleaned)
	}

	token, err := d.getToken(ctx)
	if err != nil {
		return nil, false, forgetypes.SanitizeError(err)
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s",
		d.apiBaseURL,
		url.PathEscape(d.owner),
		url.PathEscape(d.repo),
		forgetypes.EscapeRepoPath(cleaned),
		url.QueryEscape(targetRef),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, forgetypes.SanitizeError(err, token)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github.raw+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "faberops-faber")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, false, forgetypes.SanitizeError(err, token)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = forgetypes.SanitizeError(closeErr, token)
		}
	}()

	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return nil, false, forgetypes.SanitizeError(fmt.Errorf("forge/github: fetch file %q returned HTTP %d: %w", cleaned, resp.StatusCode, readErr), token)
		}
		return nil, false, forgetypes.SanitizeError(fmt.Errorf("forge/github: fetch file %q returned HTTP %d: %s", cleaned, resp.StatusCode, strings.TrimSpace(string(msg))), token)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, forgetypes.MaxSingleFileBytes+1))
	if err != nil {
		return nil, false, forgetypes.SanitizeError(err, token)
	}
	if len(data) > forgetypes.MaxSingleFileBytes {
		data = data[:forgetypes.MaxSingleFileBytes]
	}
	return data, true, nil
}

// FetchRepoBundle downloads a repository tarball at ref (defaulting to the
// configured default branch) and enriches it with Layer 2 commit history.
func (d *Driver) FetchRepoBundle(ctx context.Context, ref string, commitPaths []string) (*sandbox.RepoBundle, error) {
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = d.defaultBranch
	}
	bundle, err := d.client.FetchRepoBundle(ctx, d.owner, d.repo, targetRef, commitPaths)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	return bundle, nil
}

// SyncPullRequest writes a GitHub-signed GraphQL createCommitOnBranch commit on
// the deterministic branch and opens or updates the single open pull request.
func (d *Driver) SyncPullRequest(ctx context.Context, req forgetypes.SyncPRRequest) (*forgetypes.SyncPRResult, error) {
	owner := strings.TrimSpace(req.Owner)
	if owner == "" {
		owner = d.owner
	}
	repo := strings.TrimSpace(req.Repo)
	if repo == "" {
		repo = d.repo
	}
	defaultBranch := strings.TrimSpace(req.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = d.defaultBranch
	}
	branchPrefix := strings.TrimSpace(req.BranchPrefix)
	if branchPrefix == "" {
		branchPrefix = d.branchPrefix
	}

	var attr *ghclient.Attribution
	if req.Attribution != nil {
		attr = &ghclient.Attribution{
			Enabled: req.Attribution.Enabled,
			Name:    req.Attribution.Name,
			Email:   req.Attribution.Email,
		}
	}

	res, err := d.client.SyncPullRequest(ctx, ghclient.SyncPRRequest{
		Owner:           owner,
		Repo:            repo,
		DefaultBranch:   defaultBranch,
		BranchPrefix:    branchPrefix,
		PolicyName:      req.PolicyName,
		DedupeKey:       req.DedupeKey,
		RunID:           req.RunID,
		DryRun:          req.DryRun,
		Draft:           req.Draft,
		Labels:          append([]string(nil), req.Labels...),
		Title:           req.Title,
		Summary:         req.Summary,
		RootCause:       req.RootCause,
		Lesson:          req.Lesson,
		SuggestedRule:   req.SuggestedRule,
		VerifierSummary: req.VerifierSummary,
		VerifierModel:   req.VerifierModel,
		Diff:            req.Diff,
		Validation:      req.Validation,
		Attribution:     attr,
	})
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	return &forgetypes.SyncPRResult{
		Status: res.Status,
		Action: res.Action,
	}, nil
}

// GetPullRequestInfo fetches the current state and head metadata of a GitHub pull request.
func (d *Driver) GetPullRequestInfo(ctx context.Context, prNumber int) (*forgetypes.PRInfo, error) {
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	info, err := d.client.GetPullRequestInfo(ctx, token, d.owner, d.repo, prNumber)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return &forgetypes.PRInfo{
		State:   info.State,
		HeadSHA: info.HeadSHA,
		HeadRef: info.HeadRef,
		BaseRef: info.BaseRef,
		Author:  info.Author,
		NodeID:  info.NodeID,
		HTMLURL: info.HTMLURL,
	}, nil
}

// ListPullRequestReviews lists normalized top-level GitHub pull request reviews.
func (d *Driver) ListPullRequestReviews(ctx context.Context, prNumber int) ([]forgetypes.PRReviewFeedback, error) {
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	items, err := d.client.ListPullRequestReviews(ctx, token, d.owner, d.repo, prNumber)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return convertFeedback(items), nil
}

// ListPullRequestReviewComments lists normalized inline GitHub pull request review comments.
func (d *Driver) ListPullRequestReviewComments(ctx context.Context, prNumber int) ([]forgetypes.PRReviewFeedback, error) {
	token, err := d.getToken(ctx)
	if err != nil {
		return nil, forgetypes.SanitizeError(err)
	}
	items, err := d.client.ListPullRequestReviewComments(ctx, token, d.owner, d.repo, prNumber)
	if err != nil {
		return nil, forgetypes.SanitizeError(err, token)
	}
	return convertFeedback(items), nil
}

// ClosePullRequestWithComment posts an optional comment and closes the GitHub pull request.
func (d *Driver) ClosePullRequestWithComment(ctx context.Context, prNumber int, comment string) error {
	token, err := d.getToken(ctx)
	if err != nil {
		return forgetypes.SanitizeError(err)
	}
	if err := d.client.ClosePullRequestWithComment(ctx, token, d.owner, d.repo, prNumber, comment); err != nil {
		return forgetypes.SanitizeError(err, token)
	}
	return nil
}

func (d *Driver) getToken(ctx context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()
	if d.cachedToken != "" && now.Add(tokenRefreshSkew).Before(d.tokenExpiresAt) {
		return d.cachedToken, nil
	}
	tok, exp, err := d.client.MintInstallationToken(ctx, d.repo)
	if err != nil {
		return "", err
	}
	if exp.IsZero() {
		exp = now.Add(50 * time.Minute)
	}
	d.cachedToken = tok
	d.tokenExpiresAt = exp
	return tok, nil
}

func convertFeedback(in []ghclient.PRReviewFeedback) []forgetypes.PRReviewFeedback {
	if len(in) == 0 {
		return nil
	}
	out := make([]forgetypes.PRReviewFeedback, len(in))
	for i, item := range in {
		out[i] = forgetypes.PRReviewFeedback{
			ReviewID:      item.ReviewID,
			CommentID:     item.CommentID,
			Author:        item.Author,
			State:         item.State,
			Path:          item.Path,
			Line:          item.Line,
			Body:          item.Body,
			SubmittedAt:   item.SubmittedAt,
			HeadCommitSHA: item.HeadCommitSHA,
		}
	}
	return out
}
