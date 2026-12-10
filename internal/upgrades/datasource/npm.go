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
)

// DefaultNPMBaseURL is the default npm registry root.
const DefaultNPMBaseURL = "https://registry.npmjs.org"

// NPMClient queries a read-only npm registry with SSRF protection and ETag caching.
type NPMClient struct {
	baseURL string
	fetcher *SafeFetcher
}

// NewNPMClient constructs a read-only npm registry datasource client.
func NewNPMClient(baseURL string, cfg HTTPConfig) (*NPMClient, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultNPMBaseURL
	}
	if len(cfg.AllowedHosts) == 0 {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Host == "" {
			return nil, fmt.Errorf("datasource: invalid npm base url %q", base)
		}
		cfg.AllowedHosts = []string{parsed.Host}
	}
	f, err := NewSafeFetcher(cfg)
	if err != nil {
		return nil, err
	}
	return &NPMClient{baseURL: base, fetcher: f}, nil
}

// Name returns "npm".
func (c *NPMClient) Name() string { return "npm" }

// ListReleases queries GET /{package} and extracts published versions and timestamps.
func (c *NPMClient) ListReleases(ctx context.Context, pkg PackageQuery) ([]Release, error) {
	name := strings.TrimSpace(pkg.PackageName)
	if name == "" {
		return nil, errors.New("datasource: npm package name is required")
	}
	if strings.ContainsAny(name, "\\?# \t\r\n") || strings.Contains(name, "..") {
		return nil, fmt.Errorf("datasource: invalid npm package name %q", name)
	}
	escaped := strings.ReplaceAll(url.PathEscape(name), "%40", "@")
	endpoint := fmt.Sprintf("%s/%s", c.baseURL, escaped)
	body, _, err := c.fetcher.FetchCached(ctx, "npm:"+strings.ToLower(name), endpoint, "application/json")
	if err != nil {
		return nil, err
	}
	var raw struct {
		Versions map[string]json.RawMessage `json:"versions"`
		Time     map[string]string          `json:"time"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("datasource: decode npm metadata for %s: %w", name, err)
	}
	versions := make([]string, 0, len(raw.Versions))
	for v := range raw.Versions {
		if strings.TrimSpace(v) != "" {
			versions = append(versions, v)
		}
	}
	sort.Strings(versions)
	out := make([]Release, 0, len(versions))
	for _, v := range versions {
		rel := Release{Version: v, Prerelease: strings.Contains(v, "-")}
		if tsRaw := strings.TrimSpace(raw.Time[v]); tsRaw != "" {
			if ts, tErr := time.Parse(time.RFC3339, tsRaw); tErr == nil {
				rel.PublishedAt = &ts
			} else if ts, tErr := time.Parse(time.RFC3339Nano, tsRaw); tErr == nil {
				rel.PublishedAt = &ts
			}
		}
		out = append(out, rel)
	}
	return out, nil
}
