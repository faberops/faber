package datasource

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// HelmIndexClient queries classic HTTP(S) Helm chart repository index.yaml files
// with SSRF protection, redirect host allowlisting, and ETag caching.
type HelmIndexClient struct {
	fetcher *SafeFetcher
}

// NewHelmIndexClient constructs a read-only Helm index.yaml datasource client.
func NewHelmIndexClient(cfg HTTPConfig) (*HelmIndexClient, error) {
	f, err := NewSafeFetcher(cfg)
	if err != nil {
		return nil, err
	}
	return &HelmIndexClient{fetcher: f}, nil
}

// Name returns "helm-index".
func (c *HelmIndexClient) Name() string {
	return "helm-index"
}

type helmIndexDocument struct {
	Entries map[string][]struct {
		Version    string   `yaml:"version"`
		AppVersion string   `yaml:"appVersion"`
		Digest     string   `yaml:"digest"`
		Created    string   `yaml:"created"`
		Sources    []string `yaml:"sources"`
		Deprecated bool     `yaml:"deprecated"`
	} `yaml:"entries"`
}

// ListReleases fetches <pkg.RegistryURL>/index.yaml and extracts releases for pkg.PackageName.
func (c *HelmIndexClient) ListReleases(ctx context.Context, pkg PackageQuery) ([]Release, error) {
	chartName := strings.TrimSpace(pkg.PackageName)
	repoURL := strings.TrimRight(strings.TrimSpace(pkg.RegistryURL), "/")
	if chartName == "" || repoURL == "" {
		return nil, errors.New("datasource: helm-index requires packageName and registryUrl")
	}
	indexURL := repoURL
	if !strings.HasSuffix(strings.ToLower(indexURL), "/index.yaml") {
		indexURL += "/index.yaml"
	}
	cacheKey := "helm-index:" + strings.ToLower(indexURL)

	body, _, err := c.fetcher.FetchCached(ctx, cacheKey, indexURL, "application/x-yaml, text/yaml, */*")
	if err != nil {
		return nil, err
	}

	var doc helmIndexDocument
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("datasource: parse helm index %s: %w", indexURL, err)
	}

	entries := doc.Entries[chartName]
	out := make([]Release, 0, len(entries))
	for _, e := range entries {
		ver := strings.TrimSpace(e.Version)
		if ver == "" || e.Deprecated {
			continue
		}
		var pub *time.Time
		if ts := parseTimestamp(e.Created); !ts.IsZero() {
			pub = &ts
		}
		srcURL := ""
		for _, s := range e.Sources {
			if strings.Contains(strings.ToLower(s), "github.com/") {
				srcURL = strings.TrimSpace(s)
				break
			}
		}
		if srcURL == "" && len(e.Sources) > 0 {
			srcURL = strings.TrimSpace(e.Sources[0])
		}
		meta := map[string]string{}
		if e.AppVersion != "" {
			meta["appVersion"] = strings.TrimSpace(e.AppVersion)
		}
		out = append(out, Release{
			Version:     ver,
			Digest:      strings.TrimSpace(e.Digest),
			PublishedAt: pub,
			SourceURL:   srcURL,
			Metadata:    meta,
		})
	}
	return out, nil
}
