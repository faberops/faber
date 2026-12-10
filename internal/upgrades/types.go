// Package upgrades implements Faber's deterministic zero-cost dependency scanner,
// upgrade policy planner, surgical file patcher, and upstream evidence builder.
package upgrades

import (
	"strings"

	faberv1beta1 "github.com/faberops/faber/api/v1beta1"
)

// NormalizeDatasource canonicalizes Renovate and Faber datasource identifiers,
// stripping supported custom.* prefixes (such as custom.talos-factory and
// custom.grafana-dashboards).
func NormalizeDatasource(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "custom.grafana-dashboards", "grafana-dashboards":
		return "grafana-dashboards"
	case "custom.talos-factory", "talos-factory":
		return "talos-factory"
	case "pypi":
		return "pypi"
	case "gomod", "go-mod", "goproxy":
		return "gomod"
	case "npm":
		return "npm"
	case "github-releases", "github-tags", "github-actions", "docker", "oci", "helm", "helm-index":
		return s
	default:
		return s
	}
}

// UpdateType classifies the semantic magnitude of a dependency update.
type UpdateType string

const (
	// UpdateTypeNone indicates no version or digest change.
	UpdateTypeNone UpdateType = ""
	// UpdateTypeDigest indicates a digest-only update on the same tag/version.
	UpdateTypeDigest UpdateType = "digest"
	// UpdateTypePatch indicates a patch-level version update (or integer revision bump).
	UpdateTypePatch UpdateType = "patch"
	// UpdateTypeMinor indicates a minor-level version update.
	UpdateTypeMinor UpdateType = "minor"
	// UpdateTypeMajor indicates a major-level version update.
	UpdateTypeMajor UpdateType = "major"
)

// Span records exact 1-based line and byte offsets for a replaceable token in a file.
type Span struct {
	// Line is the 1-based line number containing the token.
	Line int `json:"line"`
	// StartOffset is the inclusive byte offset into the source file.
	StartOffset int `json:"startOffset"`
	// EndOffset is the exclusive byte offset into the source file.
	EndOffset int `json:"endOffset"`
	// MatchText is the exact byte slice expected at [StartOffset:EndOffset].
	MatchText string `json:"matchText"`
}

// Valid reports whether the span has a well-formed non-empty byte range.
func (s Span) Valid() bool {
	return s.StartOffset >= 0 && s.EndOffset > s.StartOffset && len(s.MatchText) == s.EndOffset-s.StartOffset
}

// Dependency represents one pinned dependency extracted deterministically from a repository file.
type Dependency struct {
	// File is the slash-normalized repository-relative file path.
	File string `json:"file"`
	// Line is the 1-based line number of the primary version/tag token.
	Line int `json:"line"`
	// VersionSpan locates the primary version or tag token for surgical replacement.
	VersionSpan Span `json:"versionSpan"`
	// DigestSpan optionally locates a separate digest or commit SHA token for surgical replacement.
	DigestSpan *Span `json:"digestSpan,omitempty"`

	// Manager identifies the extractor that discovered this dependency.
	Manager faberv1beta1.DependencyManager `json:"manager"`
	// Datasource identifies the upstream version lookup backend (for example oci, docker, helm,
	// github-releases, github-tags, grafana-dashboards, or talos-factory).
	Datasource string `json:"datasource"`
	// PackageName is the canonical package identifier (for example ghcr.io/org/app or actions/checkout).
	PackageName string `json:"packageName"`
	// RegistryURL is an optional Helm repository or OCI registry URL associated with PackageName.
	RegistryURL string `json:"registryUrl,omitempty"`

	// CurrentValue is the currently pinned version or tag string.
	CurrentValue string `json:"currentValue"`
	// CurrentDigest is the optional currently pinned content digest (sha256:...) or Git commit SHA.
	CurrentDigest string `json:"currentDigest,omitempty"`

	// Versioning selects the comparison strategy (semver, semver-coerced, docker, loose, integer).
	Versioning string `json:"versioning,omitempty"`
	// ExtractVersion is an optional regex extracting the comparable version from raw upstream tags.
	ExtractVersion string `json:"extractVersion,omitempty"`

	// DepType provides sub-classification within a manager (for example oci-repository, helm-release).
	DepType string `json:"depType,omitempty"`
	// WorkloadName identifies the owning Kubernetes workload, HelmRelease, or app directory.
	WorkloadName string `json:"workloadName,omitempty"`
	// SharedSourceRef identifies a shared Flux OCIRepository or HelmRepository referenced by this dep.
	SharedSourceRef string `json:"sharedSourceRef,omitempty"`
	// AffectedReleases lists consumer HelmRelease identifiers referencing this shared OCIRepository.
	AffectedReleases []string `json:"affectedReleases,omitempty"`
	// ChartSources lists upstream source URLs discovered in Helm Chart.yaml metadata.
	ChartSources []string `json:"chartSources,omitempty"`
	// DeployedEnvKeys lists sorted deduplicated env/config/flag keys detected in the owning app.
	DeployedEnvKeys []string `json:"deployedEnvKeys,omitempty"`
	// Metadata holds optional extractor-specific hints.
	Metadata map[string]string `json:"metadata,omitempty"`
}

// ScanOptions configures deterministic repository scanning.
type ScanOptions struct {
	// Managers restricts scanning to the listed extractors. Empty enables all managers.
	Managers []faberv1beta1.DependencyManager
	// MaxFileBytes skips files larger than this cap. Defaults to 2 MiB.
	MaxFileBytes int64
	// IgnoreDirs lists directory basenames skipped during ScanDir.
	IgnoreDirs []string
}
