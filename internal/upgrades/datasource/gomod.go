package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
)

// DefaultGoProxyBaseURL is the default Go module proxy root.
const DefaultGoProxyBaseURL = "https://proxy.golang.org"

// GoModClient queries a read-only Go module proxy with SSRF protection and ETag caching.
type GoModClient struct {
	baseURL string
	fetcher *SafeFetcher
}

// NewGoModClient constructs a read-only Go module proxy datasource client.
func NewGoModClient(baseURL string, cfg HTTPConfig) (*GoModClient, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultGoProxyBaseURL
	}
	if len(cfg.AllowedHosts) == 0 {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Host == "" {
			return nil, fmt.Errorf("datasource: invalid goproxy base url %q", base)
		}
		cfg.AllowedHosts = []string{parsed.Host}
	}
	f, err := NewSafeFetcher(cfg)
	if err != nil {
		return nil, err
	}
	return &GoModClient{baseURL: base, fetcher: f}, nil
}

// Name returns "gomod".
func (c *GoModClient) Name() string { return "gomod" }

// ListReleases queries GET /{escapedModule}/@v/list (falling back to /@latest).
func (c *GoModClient) ListReleases(ctx context.Context, pkg PackageQuery) ([]Release, error) {
	mod := strings.TrimSpace(pkg.PackageName)
	if mod == "" {
		return nil, errors.New("datasource: gomod module path is required")
	}
	if strings.ContainsAny(mod, "\\?# \t\r\n") || strings.Contains(mod, "..") {
		return nil, fmt.Errorf("datasource: invalid gomod module path %q", mod)
	}
	escaped := escapeGoModulePath(mod)
	endpoint := fmt.Sprintf("%s/%s/@v/list", c.baseURL, escaped)
	body, _, err := c.fetcher.FetchCached(ctx, "gomod:"+strings.ToLower(mod), endpoint, "text/plain")
	if err != nil {
		return nil, err
	}
	var versions []string
	for _, line := range strings.Split(string(body), "\n") {
		if v := strings.TrimSpace(line); v != "" {
			versions = append(versions, v)
		}
	}
	if len(versions) == 0 {
		latestEndpoint := fmt.Sprintf("%s/%s/@latest", c.baseURL, escaped)
		lBody, _, lErr := c.fetcher.FetchCached(ctx, "gomod-latest:"+strings.ToLower(mod), latestEndpoint, "application/json")
		if lErr == nil {
			var info struct {
				Version string `json:"Version"`
				Time    string `json:"Time"`
			}
			if json.Unmarshal(lBody, &info) == nil && strings.TrimSpace(info.Version) != "" {
				rel := Release{Version: strings.TrimSpace(info.Version), Prerelease: strings.Contains(info.Version, "-")}
				if ts, tErr := time.Parse(time.RFC3339, strings.TrimSpace(info.Time)); tErr == nil {
					rel.PublishedAt = &ts
				}
				return []Release{rel}, nil
			}
		}
	}
	sort.Strings(versions)
	out := make([]Release, 0, len(versions))
	for _, v := range versions {
		out = append(out, Release{Version: v, Prerelease: strings.Contains(v, "-")})
	}
	return out, nil
}

func escapeGoModulePath(path string) string {
	var b strings.Builder
	for _, r := range path {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
