package datasource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultGrafanaAPIBaseURL is the default Grafana.com dashboard API base URL.
const DefaultGrafanaAPIBaseURL = "https://grafana.com"

// GrafanaDashboardsClient queries Grafana.com dashboard revisions with ETag caching.
type GrafanaDashboardsClient struct {
	baseURL string
	fetcher *SafeFetcher
}

// NewGrafanaDashboardsClient constructs a read-only Grafana dashboards datasource client.
func NewGrafanaDashboardsClient(baseURL string, cfg HTTPConfig) (*GrafanaDashboardsClient, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultGrafanaAPIBaseURL
	}
	if len(cfg.AllowedHosts) == 0 {
		parsed, err := url.Parse(base)
		if err != nil || parsed.Host == "" {
			return nil, fmt.Errorf("datasource: invalid grafana base url %q", base)
		}
		cfg.AllowedHosts = []string{parsed.Host}
	}
	f, err := NewSafeFetcher(cfg)
	if err != nil {
		return nil, err
	}
	return &GrafanaDashboardsClient{baseURL: base, fetcher: f}, nil
}

// Name returns "grafana-dashboards".
func (c *GrafanaDashboardsClient) Name() string {
	return "grafana-dashboards"
}

// ListReleases queries /api/dashboards/{id}/revisions for a numeric Grafana dashboard ID.
func (c *GrafanaDashboardsClient) ListReleases(ctx context.Context, pkg PackageQuery) ([]Release, error) {
	id := strings.TrimSpace(pkg.PackageName)
	if id == "" {
		return nil, errors.New("datasource: grafana dashboard id is required")
	}
	if _, err := strconv.Atoi(id); err != nil {
		return nil, fmt.Errorf("datasource: invalid grafana dashboard id %q: %w", id, err)
	}

	endpoint := fmt.Sprintf("%s/api/dashboards/%s/revisions", c.baseURL, url.PathEscape(id))
	cacheKey := "grafana-dashboards:" + id
	body, _, err := c.fetcher.FetchCached(ctx, cacheKey, endpoint, "application/json")
	if err != nil {
		return nil, err
	}

	var raw struct {
		Items []struct {
			Revision  int    `json:"revision"`
			CreatedAt string `json:"createdAt"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("datasource: decode grafana revisions for %s: %w", id, err)
	}
	out := make([]Release, 0, len(raw.Items))
	for _, item := range raw.Items {
		if item.Revision <= 0 {
			continue
		}
		var pub *time.Time
		if ts := parseTimestamp(item.CreatedAt); !ts.IsZero() {
			pub = &ts
		}
		out = append(out, Release{
			Version:     strconv.Itoa(item.Revision),
			PublishedAt: pub,
			SourceURL:   fmt.Sprintf("%s/grafana/dashboards/%s", c.baseURL, id),
		})
	}
	return out, nil
}
