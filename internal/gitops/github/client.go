package github

import (
	"bytes"
	"context"
	"crypto/rsa"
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

	"github.com/faberops/faber/internal/engine/sandbox"
	"github.com/faberops/faber/internal/observability"
)

const (
	// DefaultAPIBaseURL is the public GitHub REST and GraphQL API root.
	DefaultAPIBaseURL = "https://api.github.com"

	maxArchiveDownloadBytes = 64 * 1024 * 1024 // 64 MiB tarball cap
	defaultCommitLogLimit   = 10
)

// ClientConfig configures a GitHub client for one GitOpsRepository using either
// GitHub App credentials (recommended for Verified commits) or a static fine-grained
// personal access token (quickstart mode).
type ClientConfig struct {
	AppID          int64
	InstallationID int64
	PrivateKeyPEM  []byte
	StaticToken    string
	APIBaseURL     string
	HTTPClient     *http.Client
	Metrics        *observability.Metrics
	Now            func() time.Time
}

// Client talks to the GitHub REST and GraphQL APIs using ephemeral 1-hour
// GitHub App installation tokens minted per run, or an optional static bearer token.
type Client struct {
	appID          int64
	installationID int64
	privateKey     *rsa.PrivateKey
	staticToken    string
	apiBaseURL     string
	httpClient     *http.Client
	metrics        *observability.Metrics
	now            func() time.Time
}

// NewClient constructs a GitHub Client using either a static bearer token
// (quickstart mode) or GitHub App credentials after validating its RSA PEM private key.
func NewClient(cfg ClientConfig) (*Client, error) {
	staticToken := strings.TrimSpace(cfg.StaticToken)
	var key *rsa.PrivateKey
	if staticToken == "" {
		if cfg.AppID <= 0 {
			return nil, errors.New("github: AppID must be positive")
		}
		if cfg.InstallationID <= 0 {
			return nil, errors.New("github: InstallationID must be positive")
		}
		parsed, err := ParseRSAPrivateKey(cfg.PrivateKeyPEM)
		if err != nil {
			return nil, err
		}
		key = parsed
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultAPIBaseURL
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Client{
		appID:          cfg.AppID,
		installationID: cfg.InstallationID,
		privateKey:     key,
		staticToken:    staticToken,
		apiBaseURL:     baseURL,
		httpClient:     hc,
		metrics:        cfg.Metrics,
		now:            nowFn,
	}, nil
}

// CreateCommitRequest specifies a single signed GraphQL createCommitOnBranch mutation.
type CreateCommitRequest struct {
	Owner           string
	Repo            string
	Branch          string
	DefaultBranch   string
	ExpectedHeadOID string
	Headline        string
	Body            string
	Additions       []sandbox.FileChange
	Deletions       []sandbox.FileChange
}

// CommitResult captures the OID and GitHub signature verification status returned
// by GraphQL createCommitOnBranch.
type CommitResult struct {
	OID            string
	URL            string
	Verified       bool
	SignatureState string
}

// FetchRepoBundle mints an ephemeral installation token, downloads the repository
// tarball archive at defaultBranch and fetches recent commit messages for
// historyPaths so Layer 2 git log works offline inside a zero-egress sandbox.
func (c *Client) FetchRepoBundle(ctx context.Context, owner, repo, defaultBranch string, historyPaths []string) (*sandbox.RepoBundle, error) {
	if strings.TrimSpace(defaultBranch) == "" {
		defaultBranch = "main"
	}
	token, _, err := c.MintInstallationToken(ctx, repo)
	if err != nil {
		return nil, err
	}

	headOID, exists, err := c.GetBranchHeadOID(ctx, token, owner, repo, defaultBranch)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("github: default branch %q not found on %s/%s", defaultBranch, owner, repo)
	}

	archive, err := c.DownloadArchive(ctx, token, owner, repo, headOID)
	if err != nil {
		return nil, err
	}

	var recent []sandbox.CommitHistoryEntry
	seenSHA := make(map[string]struct{})
	pathsToQuery := historyPaths
	if len(pathsToQuery) == 0 {
		pathsToQuery = []string{""}
	}
	for _, p := range pathsToQuery {
		commits, listErr := c.ListPathCommits(ctx, token, owner, repo, headOID, p, defaultCommitLogLimit)
		if listErr != nil {
			// History enrichment is best-effort; do not fail run if commit listing fails.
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
		BaseCommitSHA: headOID,
		DefaultBranch: defaultBranch,
		RecentCommits: recent,
	}, nil
}

// DownloadArchive downloads a tar.gz snapshot of owner/repo at ref.
func (c *Client) DownloadArchive(ctx context.Context, token, owner, repo, ref string) (data []byte, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/tarball/%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build archive request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: download archive: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: download archive returned HTTP %d", resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxArchiveDownloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("github: read archive body: %w", err)
	}
	if len(data) > maxArchiveDownloadBytes {
		return nil, fmt.Errorf("github: repository archive exceeds %d byte cap", maxArchiveDownloadBytes)
	}
	return data, nil
}

// ListPathCommits fetches recent commits touching filePath (or repo root when empty).
func (c *Client) ListPathCommits(ctx context.Context, token, owner, repo, ref, filePath string, limit int) (out []sandbox.CommitHistoryEntry, err error) {
	if limit <= 0 {
		limit = defaultCommitLogLimit
	}
	q := url.Values{}
	if ref != "" {
		q.Set("sha", ref)
	}
	if strings.TrimSpace(filePath) != "" {
		q.Set("path", strings.TrimSpace(filePath))
	}
	q.Set("per_page", strconv.Itoa(limit))

	endpoint := fmt.Sprintf("%s/repos/%s/%s/commits?%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("github: build commits request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: list commits: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read commits response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: list commits returned HTTP %d", resp.StatusCode)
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
		return nil, fmt.Errorf("github: decode commits response: %w", err)
	}

	out = make([]sandbox.CommitHistoryEntry, 0, len(raw))
	for _, item := range raw {
		author := item.Commit.Author.Name
		if item.Commit.Author.Email != "" {
			author = fmt.Sprintf("%s <%s>", item.Commit.Author.Name, item.Commit.Author.Email)
		}
		var files []string
		if strings.TrimSpace(filePath) != "" {
			files = []string{strings.TrimSpace(filePath)}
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

// GetBranchHeadOID returns the commit SHA of heads/<branch>, or exists=false on 404.
func (c *Client) GetBranchHeadOID(ctx context.Context, token, owner, repo, branch string) (oid string, exists bool, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/ref/heads/%s",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo), escapeBranchPath(branch))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, fmt.Errorf("github: build get ref request: %w", err)
	}
	c.setTokenHeaders(req, token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("github: get branch ref %q: %w", branch, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode == http.StatusNotFound {
		if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024)); copyErr != nil {
			return "", false, fmt.Errorf("github: drain 404 branch ref body: %w", copyErr)
		}
		return "", false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", false, fmt.Errorf("github: read branch ref response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("github: get branch ref %q returned HTTP %d", branch, resp.StatusCode)
	}

	var parsed struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("github: decode branch ref response: %w", err)
	}
	if parsed.Object.SHA == "" {
		return "", false, fmt.Errorf("github: branch ref %q returned empty SHA", branch)
	}
	return parsed.Object.SHA, true, nil
}

// CreateBranch creates refs/heads/<branch> pointing at baseOID after verifying
// branch is never defaultBranch.
func (c *Client) CreateBranch(ctx context.Context, token, owner, repo, branch, defaultBranch, baseOID string) (err error) {
	if err := ValidateTargetBranch(branch, defaultBranch); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{
		"ref": "refs/heads/" + branch,
		"sha": baseOID,
	})
	if err != nil {
		return fmt.Errorf("github: marshal create ref request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/git/refs",
		c.apiBaseURL, url.PathEscape(owner), url.PathEscape(repo))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("github: build create ref request: %w", err)
	}
	c.setTokenHeaders(req, token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github: create branch %q: %w", branch, err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if readErr != nil {
		return fmt.Errorf("github: read create branch response %q: %w", branch, readErr)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github: create branch %q returned HTTP %d: %s", branch, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

const createCommitOnBranchMutation = `
mutation CreateCommitOnBranch($input: CreateCommitOnBranchInput!) {
  createCommitOnBranch(input: $input) {
    commit {
      oid
      url
      signature {
        isValid
        state
      }
    }
  }
}`

// CreateCommitOnBranch writes a single GitHub-signed commit via GitHub's GraphQL
// createCommitOnBranch mutation so GitHub marks it Verified under branch protection.
func (c *Client) CreateCommitOnBranch(ctx context.Context, token string, req CreateCommitRequest) (res *CommitResult, err error) {
	if err := ValidateTargetBranch(req.Branch, req.DefaultBranch); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.ExpectedHeadOID) == "" {
		return nil, errors.New("github: expectedHeadOid is required")
	}

	type fileAddition struct {
		Path     string `json:"path"`
		Contents string `json:"contents"`
	}
	type fileDeletion struct {
		Path string `json:"path"`
	}
	fileChanges := map[string]any{}
	if len(req.Additions) > 0 {
		adds := make([]fileAddition, 0, len(req.Additions))
		for _, a := range req.Additions {
			adds = append(adds, fileAddition{
				Path:     a.Path,
				Contents: base64.StdEncoding.EncodeToString(a.Content),
			})
		}
		fileChanges["additions"] = adds
	}
	if len(req.Deletions) > 0 {
		dels := make([]fileDeletion, 0, len(req.Deletions))
		for _, d := range req.Deletions {
			dels = append(dels, fileDeletion{Path: d.Path})
		}
		fileChanges["deletions"] = dels
	}

	msg := map[string]string{
		"headline": req.Headline,
	}
	if strings.TrimSpace(req.Body) != "" {
		msg["body"] = req.Body
	}

	gqlBody, err := json.Marshal(map[string]any{
		"query": createCommitOnBranchMutation,
		"variables": map[string]any{
			"input": map[string]any{
				"branch": map[string]string{
					"repositoryNameWithOwner": req.Owner + "/" + req.Repo,
					"branchName":              req.Branch,
				},
				"message":         msg,
				"fileChanges":     fileChanges,
				"expectedHeadOid": req.ExpectedHeadOID,
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("github: marshal graphql mutation: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBaseURL+"/graphql", bytes.NewReader(gqlBody))
	if err != nil {
		return nil, fmt.Errorf("github: build graphql request: %w", err)
	}
	c.setTokenHeaders(httpReq, token)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("github: graphql createCommitOnBranch: %w", err)
	}
	defer func() {
		err = errors.Join(err, resp.Body.Close())
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("github: read graphql response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github: graphql createCommitOnBranch returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Data struct {
			CreateCommitOnBranch struct {
				Commit struct {
					OID       string `json:"oid"`
					URL       string `json:"url"`
					Signature *struct {
						IsValid bool   `json:"isValid"`
						State   string `json:"state"`
					} `json:"signature"`
				} `json:"commit"`
			} `json:"createCommitOnBranch"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("github: decode graphql response: %w", err)
	}
	if len(parsed.Errors) > 0 {
		msgs := make([]string, 0, len(parsed.Errors))
		for _, e := range parsed.Errors {
			msgs = append(msgs, e.Message)
		}
		return nil, fmt.Errorf("github: graphql createCommitOnBranch error: %s", strings.Join(msgs, ", "))
	}

	cm := parsed.Data.CreateCommitOnBranch.Commit
	if cm.OID == "" {
		return nil, errors.New("github: createCommitOnBranch returned empty commit oid")
	}
	res = &CommitResult{
		OID: cm.OID,
		URL: cm.URL,
	}
	if cm.Signature != nil {
		res.Verified = cm.Signature.IsValid
		res.SignatureState = cm.Signature.State
	}
	return res, nil
}

func (c *Client) setTokenHeaders(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
}

func escapeBranchPath(branch string) string {
	parts := strings.Split(branch, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}
