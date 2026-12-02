package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// DefaultPyPIBaseURL is the default Python Package Index JSON API root.
const DefaultPyPIBaseURL = "https://pypi.org"

var pypiPrereleaseRe = regexp.MustCompile(`(?i)(?:a|b|rc|dev|alpha|beta)\d*`)

// PyPIClient queries the read-only PyPI JSON API with SSRF protection and ETag caching.
type PyPIClient struct {
	baseURL string
	fetcher *SafeFetcher
}

// NewPyPIClient constructs a read-only PyPI datasource client.
func NewPyPIClient(baseURL string, cfg HTTPConfig) (*PyPIClient, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultPyPIBaseURL
	}
	if len(cfg.AllowedHosts) == 0 {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Host == "" {
			return nil, fmt.Errorf("datasource: invalid pypi base url %q", base)
		}
		cfg.AllowedHosts = []string{parsed.Host}
	}
	f, err := NewSafeFetcher(cfg)
	if err != nil {
		return nil, err
	}
	return &PyPIClient{baseURL: base, fetcher: f}, nil
}

// Name returns "pypi".
func (c *PyPIClient) Name() string {
	return "pypi"
}

// ListReleases queries GET /pypi/{package}/json and extracts non-yanked versions
// along with their earliest upload timestamps.
func (c *PyPIClient) ListReleases(ctx context.Context, pkg PackageQuery) ([]Release, error) {
	name := strings.TrimSpace(pkg.PackageName)
	if name == "" {
		return nil, errors.New("datasource: pypi package name is required")
	}
	if strings.ContainsAny(name, "/\\?# \t\r\n") || strings.Contains(name, "..") {
		return nil, fmt.Errorf("datasource: invalid pypi package name %q", name)
	}

	endpoint := fmt.Sprintf("%s/pypi/%s/json", c.baseURL, url.PathEscape(name))
	cacheKey := "pypi:" + strings.ToLower(name)
	body, _, err := c.fetcher.FetchCached(ctx, cacheKey, endpoint, "application/json")
	if err != nil {
		return nil, err
	}

	var raw struct {
		Info struct {
			Version     string            `json:"version"`
			HomePage    string            `json:"home_page"`
			ProjectURL  string            `json:"project_url"`
			PackageURL  string            `json:"package_url"`
			ProjectURLs map[string]string `json:"project_urls"`
		} `json:"info"`
		Releases map[string][]struct {
			UploadTimeISO8601 string `json:"upload_time_iso_8601"`
			UploadTime        string `json:"upload_time"`
			Yanked            bool   `json:"yanked"`
		} `json:"releases"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("datasource: decode pypi metadata for %s: %w", name, err)
	}

	sourceURL := selectPyPISourceURL(raw.Info.ProjectURLs, raw.Info.HomePage, raw.Info.ProjectURL, raw.Info.PackageURL)
	versions := make([]string, 0, len(raw.Releases))
	for ver := range raw.Releases {
		if strings.TrimSpace(ver) != "" {
			versions = append(versions, ver)
		}
	}
	sort.Strings(versions)

	out := make([]Release, 0, len(versions))
	for _, ver := range versions {
		files := raw.Releases[ver]
		var (
			earliest   time.Time
			hasLive    bool
			anyPresent = len(files) > 0
		)
		for _, f := range files {
			if f.Yanked {
				continue
			}
			hasLive = true
			ts := parsePyPITimestamp(f.UploadTimeISO8601)
			if ts.IsZero() {
				ts = parsePyPITimestamp(f.UploadTime)
			}
			if !ts.IsZero() && (earliest.IsZero() || ts.Before(earliest)) {
				earliest = ts
			}
		}
		if anyPresent && !hasLive {
			continue
		}
		var pub *time.Time
		if !earliest.IsZero() {
			t := earliest.UTC()
			pub = &t
		}
		trimmed := strings.TrimSpace(ver)
		out = append(out, Release{
			Version:     trimmed,
			PublishedAt: pub,
			Prerelease:  pypiPrereleaseRe.MatchString(trimmed),
			SourceURL:   sourceURL,
		})
	}

	if len(out) == 0 && strings.TrimSpace(raw.Info.Version) != "" {
		v := strings.TrimSpace(raw.Info.Version)
		out = append(out, Release{
			Version:    v,
			Prerelease: pypiPrereleaseRe.MatchString(v),
			SourceURL:  sourceURL,
		})
	}
	return out, nil
}

func selectPyPISourceURL(urls map[string]string, fallbacks ...string) string {
	for _, key := range []string{"Source", "Source Code", "Repository", "Homepage", "GitHub"} {
		for k, v := range urls {
			if strings.EqualFold(strings.TrimSpace(k), key) && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	for _, fb := range fallbacks {
		if trimmed := strings.TrimSpace(fb); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parsePyPITimestamp(raw string) time.Time {
	if ts := parseTimestamp(raw); !ts.IsZero() {
		return ts
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}
