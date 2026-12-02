// Package datasource implements SSRF-safe, redirect-hardened, ETag-cached
// read-only upstream version and metadata clients for Faber's upgrade engine.
package datasource

import (
	"context"
	"time"
)

// PackageQuery describes one upstream release lookup request.
type PackageQuery struct {
	// PackageName is the package identifier (for example "owner/repo", "cert-manager", "1860", or "ghcr.io/org/app").
	PackageName string
	// RegistryURL is an optional Helm index URL or OCI registry URL.
	RegistryURL string
	// CurrentVersion optionally hints prefix or flavor filtering.
	CurrentVersion string
}

// Release describes one upstream package release or revision returned by a datasource.
type Release struct {
	// Version is the raw tag, chart version, or integer revision string.
	Version string `json:"version"`
	// Digest is an optional content digest (sha256:...) or Git commit SHA.
	Digest string `json:"digest,omitempty"`
	// PublishedAt records the upstream release publication timestamp when known.
	PublishedAt *time.Time `json:"publishedAt,omitempty"`
	// Prerelease reports whether the upstream datasource marks this release as prerelease.
	Prerelease bool `json:"prerelease,omitempty"`
	// SourceURL holds an optional upstream HTML or source repository URL.
	SourceURL string `json:"sourceUrl,omitempty"`
	// Title holds an optional release title.
	Title string `json:"title,omitempty"`
	// Body holds optional release notes text.
	Body string `json:"body,omitempty"`
	// Metadata holds optional datasource-specific fields.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// Client fetches available releases from one upstream datasource backend.
type Client interface {
	// Name returns the canonical datasource name (for example "github-releases", "helm-index").
	Name() string
	// ListReleases queries upstream releases for pkg.
	ListReleases(ctx context.Context, pkg PackageQuery) ([]Release, error)
}
