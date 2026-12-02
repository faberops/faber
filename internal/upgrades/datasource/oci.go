package datasource

import (
	"context"
	"errors"
	"strings"

	"github.com/faberops/faber/internal/engine/ocitool"
)

// OCIClient wraps ocitool.Client to list tags, resolve digests, and fetch image configs
// under ocitool's SSRF, allowlist, and registry auth guards.
type OCIClient struct {
	client *ocitool.Client
}

// NewOCIClient constructs an OCIClient backed by an existing guarded ocitool.Client.
func NewOCIClient(client *ocitool.Client) (*OCIClient, error) {
	if client == nil {
		return nil, errors.New("datasource: ocitool client is required")
	}
	return &OCIClient{client: client}, nil
}

// Name returns the canonical datasource identifier.
func (c *OCIClient) Name() string {
	return "oci"
}

// ListReleases lists repository tags via ocitool.Client.
func (c *OCIClient) ListReleases(ctx context.Context, pkg PackageQuery) ([]Release, error) {
	repo := strings.TrimPrefix(strings.TrimSpace(pkg.PackageName), "oci://")
	if repo == "" {
		return nil, errors.New("datasource: oci package name is required")
	}
	if !strings.Contains(repo, "/") {
		repo = "docker.io/library/" + repo
	} else if first, _, ok := strings.Cut(repo, "/"); ok && !strings.Contains(first, ".") && !strings.Contains(first, ":") && first != "localhost" {
		repo = "docker.io/" + repo
	}
	res, err := c.client.ListTags(ctx, ocitool.ListTagsRequest{
		Repository: repo,
		MaxTags:    ocitool.MaxTagsLimit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Release, 0, len(res.Tags))
	for _, tag := range res.Tags {
		out = append(out, Release{Version: tag})
	}
	return out, nil
}

// ResolveDigest resolves a tagged or digested OCI reference to its content digest.
func (c *OCIClient) ResolveDigest(ctx context.Context, reference string) (ocitool.ResolveDigestResult, error) {
	return c.client.ResolveDigest(ctx, ocitool.ResolveDigestRequest{Reference: reference})
}

// FetchImageConfig reads an OCI image manifest and its config blob.
func (c *OCIClient) FetchImageConfig(ctx context.Context, reference string) (ocitool.ImageConfigResult, error) {
	return c.client.FetchImageConfig(ctx, ocitool.FetchImageConfigRequest{Reference: reference})
}
