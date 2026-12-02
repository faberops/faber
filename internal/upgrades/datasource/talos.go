package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// DefaultTalosFactoryBaseURL is the default Talos Image Factory API root.
const DefaultTalosFactoryBaseURL = "https://factory.talos.dev"

// TalosFactoryClient queries Talos Image Factory supported versions with ETag caching.
type TalosFactoryClient struct {
	baseURL string
	fetcher *SafeFetcher
}

// NewTalosFactoryClient constructs a read-only Talos Factory datasource client.
func NewTalosFactoryClient(baseURL string, cfg HTTPConfig) (*TalosFactoryClient, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultTalosFactoryBaseURL
	}
	if len(cfg.AllowedHosts) == 0 {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Host == "" {
			return nil, fmt.Errorf("datasource: invalid talos factory base url %q", base)
		}
		cfg.AllowedHosts = []string{parsed.Host}
	}
	f, err := NewSafeFetcher(cfg)
	if err != nil {
		return nil, err
	}
	return &TalosFactoryClient{baseURL: base, fetcher: f}, nil
}

// Name returns "talos-factory".
func (c *TalosFactoryClient) Name() string {
	return "talos-factory"
}

// ListReleases queries GET /versions from Talos Image Factory.
func (c *TalosFactoryClient) ListReleases(ctx context.Context, _ PackageQuery) ([]Release, error) {
	endpoint := c.baseURL + "/versions"
	cacheKey := "talos-factory:versions:" + strings.ToLower(c.baseURL)
	body, _, err := c.fetcher.FetchCached(ctx, cacheKey, endpoint, "application/json")
	if err != nil {
		return nil, err
	}

	var versions []string
	if err := json.Unmarshal(body, &versions); err != nil {
		return nil, fmt.Errorf("datasource: decode talos factory versions: %w", err)
	}
	out := make([]Release, 0, len(versions))
	for _, v := range versions {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		out = append(out, Release{
			Version:    trimmed,
			Prerelease: strings.Contains(trimmed, "-"),
			SourceURL:  "https://github.com/siderolabs/talos",
		})
	}
	return out, nil
}
