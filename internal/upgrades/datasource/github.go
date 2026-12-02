package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// DefaultGitHubAPIBaseURL is the default GitHub REST API root.
const DefaultGitHubAPIBaseURL = "https://api.github.com"

const (
	defaultGitHubReleasesPerPage  = 25
	fallbackGitHubReleasesPerPage = 10
	defaultGitHubTagsPerPage      = 100
	fallbackGitHubTagsPerPage     = 30
)

// GitHubCompareFile represents one changed file returned by GitHub's compare API.
type GitHubCompareFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch,omitempty"`
	BlobURL   string `json:"blobUrl,omitempty"`
}

// GitHubCompareCommit represents one commit entry in a GitHub compare response.
type GitHubCompareCommit struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
}

// GitHubCompareResult holds the commits and changed files between two tags.
type GitHubCompareResult struct {
	BaseTag  string                `json:"baseTag"`
	HeadTag  string                `json:"headTag"`
	AheadBy  int                   `json:"aheadBy"`
	HeadSHA  string                `json:"headSha,omitempty"`
	Commits  []GitHubCompareCommit `json:"commits,omitempty"`
	Files    []GitHubCompareFile   `json:"files,omitempty"`
	Cached   bool                  `json:"cached,omitempty"`
	HTMLURL  string                `json:"htmlUrl,omitempty"`
	TotalCnt int                   `json:"totalCommits,omitempty"`
}

// GitHubClient queries GitHub Releases, Tags, and Compare endpoints with SSRF protection and ETag caching.
type GitHubClient struct {
	baseURL string
	mode    string // "github-releases" or "github-tags"
	fetcher *SafeFetcher
}

// NewGitHubReleasesClient constructs a read-only GitHub Releases datasource client.
func NewGitHubReleasesClient(baseURL string, cfg HTTPConfig) (*GitHubClient, error) {
	return newGitHubClient("github-releases", baseURL, cfg)
}

// NewGitHubTagsClient constructs a read-only GitHub Tags datasource client.
func NewGitHubTagsClient(baseURL string, cfg HTTPConfig) (*GitHubClient, error) {
	return newGitHubClient("github-tags", baseURL, cfg)
}

func newGitHubClient(mode, baseURL string, cfg HTTPConfig) (*GitHubClient, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultGitHubAPIBaseURL
	}
	if len(cfg.AllowedHosts) == 0 {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Host == "" {
			return nil, fmt.Errorf("datasource: invalid github base url %q", base)
		}
		cfg.AllowedHosts = []string{parsed.Host}
	}
	f, err := NewSafeFetcher(cfg)
	if err != nil {
		return nil, err
	}
	return &GitHubClient{baseURL: base, mode: mode, fetcher: f}, nil
}

// Name returns "github-releases" or "github-tags".
func (c *GitHubClient) Name() string {
	return c.mode
}

// ListReleases queries either /releases or /tags depending on the client mode.
func (c *GitHubClient) ListReleases(ctx context.Context, pkg PackageQuery) ([]Release, error) {
	owner, repo, err := splitOwnerRepo(pkg.PackageName)
	if err != nil {
		return nil, err
	}
	if c.mode == "github-tags" {
		return c.ListTags(ctx, owner, repo)
	}
	return c.ListGitHubReleases(ctx, owner, repo)
}

type githubReleasePayload struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	HTMLURL     string `json:"html_url"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	PublishedAt string `json:"published_at"`
}

func (item githubReleasePayload) toRelease() (Release, bool) {
	tag := strings.TrimSpace(item.TagName)
	if item.Draft || tag == "" {
		return Release{}, false
	}
	var pub *time.Time
	if ts := parseTimestamp(item.PublishedAt); !ts.IsZero() {
		pub = &ts
	}
	return Release{
		Version:     tag,
		PublishedAt: pub,
		Prerelease:  item.Prerelease,
		SourceURL:   strings.TrimSpace(item.HTMLURL),
		Title:       strings.TrimSpace(item.Name),
		Body:        item.Body,
	}, true
}

// ListGitHubReleases lists non-draft GitHub releases for owner/repo with ETag caching.
// It requests per_page=25 by default and automatically falls back on ErrResponseTooLarge
// to per_page=10, then /releases/latest (supplemented with tags?per_page=30), and finally
// tags?per_page=30 so release-heavy repositories never fail discovery on the 4 MiB response cap.
func (c *GitHubClient) ListGitHubReleases(ctx context.Context, owner, repo string) ([]Release, error) {
	for _, perPage := range []int{defaultGitHubReleasesPerPage, fallbackGitHubReleasesPerPage} {
		rels, err := c.fetchGitHubReleasesPage(ctx, owner, repo, perPage)
		if err == nil {
			return rels, nil
		}
		if !errors.Is(err, ErrResponseTooLarge) {
			return nil, err
		}
	}

	// Both paginated release listings exceeded MaxResponseBytes: fall back to /releases/latest
	// and supplement with tags?per_page=30 when available.
	latest, latestErr := c.fetchLatestGitHubRelease(ctx, owner, repo)
	tags, tagsErr := c.listTagsWithPerPage(ctx, owner, repo, fallbackGitHubTagsPerPage)
	if latestErr != nil {
		if tagsErr == nil {
			return tags, nil
		}
		return nil, latestErr
	}

	out := make([]Release, 0, len(latest)+len(tags))
	seen := make(map[string]struct{}, len(latest)+len(tags))
	for _, rel := range latest {
		out = append(out, rel)
		seen[rel.Version] = struct{}{}
	}
	if tagsErr == nil {
		for _, t := range tags {
			if _, exists := seen[t.Version]; !exists {
				seen[t.Version] = struct{}{}
				out = append(out, t)
			}
		}
	}
	return out, nil
}

func (c *GitHubClient) fetchGitHubReleasesPage(ctx context.Context, owner, repo string, perPage int) ([]Release, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=%d",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), perPage)
	cacheKey := fmt.Sprintf("github-releases:%s/%s:%d", strings.ToLower(owner), strings.ToLower(repo), perPage)

	body, _, err := c.fetcher.FetchCached(ctx, cacheKey, endpoint, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}

	var raw []githubReleasePayload
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("datasource: decode github releases for %s/%s: %w", owner, repo, err)
	}
	out := make([]Release, 0, len(raw))
	for _, item := range raw {
		if rel, ok := item.toRelease(); ok {
			out = append(out, rel)
		}
	}
	return out, nil
}

func (c *GitHubClient) fetchLatestGitHubRelease(ctx context.Context, owner, repo string) ([]Release, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/latest",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo))
	cacheKey := fmt.Sprintf("github-releases-latest:%s/%s", strings.ToLower(owner), strings.ToLower(repo))

	body, _, err := c.fetcher.FetchCached(ctx, cacheKey, endpoint, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}

	var raw githubReleasePayload
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("datasource: decode latest github release for %s/%s: %w", owner, repo, err)
	}
	if rel, ok := raw.toRelease(); ok {
		return []Release{rel}, nil
	}
	return nil, nil
}

// ListTags lists GitHub tags and their commit SHAs for owner/repo with ETag caching.
func (c *GitHubClient) ListTags(ctx context.Context, owner, repo string) ([]Release, error) {
	rels, err := c.listTagsWithPerPage(ctx, owner, repo, defaultGitHubTagsPerPage)
	if err != nil && errors.Is(err, ErrResponseTooLarge) {
		return c.listTagsWithPerPage(ctx, owner, repo, fallbackGitHubTagsPerPage)
	}
	return rels, err
}

func (c *GitHubClient) listTagsWithPerPage(ctx context.Context, owner, repo string, perPage int) ([]Release, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/%s/tags?per_page=%d",
		c.baseURL, url.PathEscape(owner), url.PathEscape(repo), perPage)
	cacheKey := fmt.Sprintf("github-tags:%s/%s:%d", strings.ToLower(owner), strings.ToLower(repo), perPage)

	body, _, err := c.fetcher.FetchCached(ctx, cacheKey, endpoint, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}

	var raw []struct {
		Name   string `json:"name"`
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("datasource: decode github tags for %s/%s: %w", owner, repo, err)
	}
	out := make([]Release, 0, len(raw))
	for _, item := range raw {
		name := strings.TrimSpace(item.Name)
		if name == "" {
			continue
		}
		out = append(out, Release{
			Version: name,
			Digest:  strings.TrimSpace(item.Commit.SHA),
		})
	}
	return out, nil
}

// Compare queries GitHub's /compare/{oldTag}...{newTag} endpoint with ETag caching.
func (c *GitHubClient) Compare(ctx context.Context, owner, repo, oldTag, newTag string) (*GitHubCompareResult, error) {
	owner = strings.TrimSpace(owner)
	repo = strings.TrimSpace(repo)
	oldTag = strings.TrimSpace(oldTag)
	newTag = strings.TrimSpace(newTag)
	if owner == "" || repo == "" || oldTag == "" || newTag == "" {
		return nil, errors.New("datasource: owner, repo, oldTag, and newTag are required for compare")
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s",
		c.baseURL,
		url.PathEscape(owner),
		url.PathEscape(repo),
		url.PathEscape(oldTag),
		url.PathEscape(newTag),
	)
	cacheKey := fmt.Sprintf("github-compare:%s/%s:%s...%s", strings.ToLower(owner), strings.ToLower(repo), oldTag, newTag)

	body, fromCache, err := c.fetcher.FetchCached(ctx, cacheKey, endpoint, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}

	var raw struct {
		HTMLURL      string `json:"html_url"`
		AheadBy      int    `json:"ahead_by"`
		TotalCommits int    `json:"total_commits"`
		Commits      []struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message string `json:"message"`
			} `json:"commit"`
		} `json:"commits"`
		Files []struct {
			Filename  string `json:"filename"`
			Status    string `json:"status"`
			Additions int    `json:"additions"`
			Deletions int    `json:"deletions"`
			Patch     string `json:"patch"`
			BlobURL   string `json:"blob_url"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("datasource: decode github compare for %s/%s: %w", owner, repo, err)
	}

	res := &GitHubCompareResult{
		BaseTag:  oldTag,
		HeadTag:  newTag,
		AheadBy:  raw.AheadBy,
		TotalCnt: raw.TotalCommits,
		HTMLURL:  strings.TrimSpace(raw.HTMLURL),
		Cached:   fromCache,
	}
	for _, cm := range raw.Commits {
		sha := strings.TrimSpace(cm.SHA)
		firstLine := strings.TrimSpace(strings.SplitN(cm.Commit.Message, "\n", 2)[0])
		res.Commits = append(res.Commits, GitHubCompareCommit{SHA: sha, Message: firstLine})
		if sha != "" {
			res.HeadSHA = sha
		}
	}
	for _, f := range raw.Files {
		res.Files = append(res.Files, GitHubCompareFile{
			Filename:  strings.TrimSpace(f.Filename),
			Status:    strings.TrimSpace(f.Status),
			Additions: f.Additions,
			Deletions: f.Deletions,
			Patch:     f.Patch,
			BlobURL:   strings.TrimSpace(f.BlobURL),
		})
	}
	return res, nil
}

func splitOwnerRepo(raw string) (string, string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://github.com/")
	s = strings.TrimPrefix(s, "http://github.com/")
	s = strings.TrimPrefix(s, "github.com/")
	s = strings.TrimSuffix(s, ".git")
	parts := strings.Split(strings.Trim(s, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("datasource: invalid github repository %q (want owner/repo)", raw)
	}
	return parts[0], parts[1], nil
}

func parseTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}
