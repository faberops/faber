package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	defaultUpgradeListLimit = 200
	maxUpgradeListLimit     = 1000
)

// PackageObservationMetadata persists the latest scan soak and cluster pre-flight
// metadata alongside a PackageObservation so /api/v1/upgrades survives restarts.
type PackageObservationMetadata struct {
	AutomationName    string     `json:"automationName,omitempty"`
	CurrentVersion    string     `json:"currentVersion,omitempty"`
	UpdateType        string     `json:"updateType,omitempty"`
	SoakReadyAt       *time.Time `json:"soakReadyAt,omitempty"`
	ClusterHealth     string     `json:"clusterHealth,omitempty"`
	PreflightDeferred bool       `json:"preflightDeferred,omitempty"`
	PreflightReason   string     `json:"preflightReason,omitempty"`
	ExternallyExposed bool       `json:"externallyExposed,omitempty"`
	ActiveCVEs        []string   `json:"activeCves,omitempty"`
	BypassSoak        bool       `json:"bypassSoak,omitempty"`
	BypassSoakReason  string     `json:"bypassSoakReason,omitempty"`
}

// PackageObservation records when a package version or digest was first observed
// for accurate minimumReleaseAge soak enforcement, partitioned by TenantNamespace.
type PackageObservation struct {
	TenantNamespace    string                      `json:"tenantNamespace"`
	Repo               string                      `json:"repo"`
	Manager            string                      `json:"manager"`
	PackageName        string                      `json:"packageName"`
	Version            string                      `json:"version"`
	Digest             string                      `json:"digest,omitempty"`
	FirstSeenAt        time.Time                   `json:"firstSeenAt"`
	ReleasePublishedAt *time.Time                  `json:"releasePublishedAt,omitempty"`
	UpdatedAt          time.Time                   `json:"updatedAt"`
	Metadata           *PackageObservationMetadata `json:"metadata,omitempty"`
}

// PackageObservationFilter restricts ListPackageObservations queries.
type PackageObservationFilter struct {
	// TenantNamespace is required and enforces owning-Automation tenant isolation.
	TenantNamespace string
	Repo            string
	Manager         string
	PackageName     string
	Limit           int
}

// VersionQuarantine blocks a known-bad package version from being re-proposed
// until manually cleared or past ExpiresAt, partitioned by TenantNamespace.
type VersionQuarantine struct {
	ID              string     `json:"id"`
	TenantNamespace string     `json:"tenantNamespace"`
	Repo            string     `json:"repo"`
	PackageName     string     `json:"packageName"`
	Version         string     `json:"version"`
	Reason          string     `json:"reason,omitempty"`
	RunID           string     `json:"runId,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	ExpiresAt       *time.Time `json:"expiresAt,omitempty"`
}

// VersionQuarantineFilter restricts ListVersionQuarantines queries.
type VersionQuarantineFilter struct {
	// TenantNamespace is required and enforces owning-Automation tenant isolation.
	TenantNamespace string
	Repo            string
	PackageName     string
	IncludeExpired  bool
	Now             time.Time
	Limit           int
}

// DatasourceCacheEntry stores one HTTP ETag/Last-Modified cached upstream datasource payload.
type DatasourceCacheEntry struct {
	CacheKey     string    `json:"cacheKey"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"lastModified,omitempty"`
	BodyJSON     string    `json:"bodyJson"`
	FetchedAt    time.Time `json:"fetchedAt"`
}

// UpgradeStore persists tenant-partitioned package observations, version quarantines,
// and ETag-cached upstream datasource responses.
type UpgradeStore interface {
	// RecordPackageObservation upserts an observation while preserving the earliest first_seen_at.
	RecordPackageObservation(ctx context.Context, obs *PackageObservation) (*PackageObservation, error)
	// GetPackageObservation fetches one package observation, returning ErrNotFound when absent.
	GetPackageObservation(ctx context.Context, tenantNamespace, repo, manager, packageName, version string) (*PackageObservation, error)
	// ListPackageObservations returns package observations scoped to filter.TenantNamespace.
	ListPackageObservations(ctx context.Context, filter PackageObservationFilter) ([]PackageObservation, error)
	// DeletePackageObservation deletes one package observation, returning ErrNotFound when absent.
	DeletePackageObservation(ctx context.Context, tenantNamespace, repo, manager, packageName, version string) error

	// AddVersionQuarantine records or updates a version quarantine scoped to TenantNamespace.
	AddVersionQuarantine(ctx context.Context, q *VersionQuarantine) error
	// GetVersionQuarantine fetches one version quarantine by its unique ID, returning ErrNotFound when absent.
	GetVersionQuarantine(ctx context.Context, id string) (*VersionQuarantine, error)
	// RemoveVersionQuarantine deletes a version quarantine, returning ErrNotFound when absent.
	RemoveVersionQuarantine(ctx context.Context, tenantNamespace, repo, packageName, version string) error
	// RemoveVersionQuarantineByID deletes a version quarantine by its unique ID, returning ErrNotFound when absent.
	RemoveVersionQuarantineByID(ctx context.Context, id string) error
	// IsVersionQuarantined reports whether an active (non-expired) quarantine matches.
	IsVersionQuarantined(ctx context.Context, tenantNamespace, repo, packageName, version string, now time.Time) (bool, *VersionQuarantine, error)
	// ListVersionQuarantines lists quarantines scoped to filter.TenantNamespace.
	ListVersionQuarantines(ctx context.Context, filter VersionQuarantineFilter) ([]VersionQuarantine, error)

	// GetDatasourceCache fetches one cached datasource response, returning ErrNotFound when absent.
	GetDatasourceCache(ctx context.Context, cacheKey string) (*DatasourceCacheEntry, error)
	// PutDatasourceCache upserts one cached datasource response by CacheKey.
	PutDatasourceCache(ctx context.Context, entry *DatasourceCacheEntry) error
}

func validatePackageObservation(obs *PackageObservation) error {
	if obs == nil {
		return errors.New("store: package observation is nil")
	}
	obs.TenantNamespace = strings.TrimSpace(obs.TenantNamespace)
	obs.Repo = strings.TrimSpace(obs.Repo)
	obs.Manager = strings.TrimSpace(obs.Manager)
	obs.PackageName = strings.TrimSpace(obs.PackageName)
	obs.Version = strings.TrimSpace(obs.Version)
	obs.Digest = strings.TrimSpace(obs.Digest)
	if obs.TenantNamespace == "" {
		return errors.New("store: package observation tenant_namespace is required")
	}
	if obs.Repo == "" {
		return errors.New("store: package observation repo is required")
	}
	if obs.Manager == "" {
		return errors.New("store: package observation manager is required")
	}
	if obs.PackageName == "" {
		return errors.New("store: package observation package_name is required")
	}
	if obs.Version == "" {
		return errors.New("store: package observation version is required")
	}
	return nil
}

func validateVersionQuarantine(q *VersionQuarantine) error {
	if q == nil {
		return errors.New("store: version quarantine is nil")
	}
	q.TenantNamespace = strings.TrimSpace(q.TenantNamespace)
	q.Repo = strings.TrimSpace(q.Repo)
	q.PackageName = strings.TrimSpace(q.PackageName)
	q.Version = strings.TrimSpace(q.Version)
	q.Reason = strings.TrimSpace(q.Reason)
	q.RunID = strings.TrimSpace(q.RunID)
	if q.TenantNamespace == "" {
		return errors.New("store: version quarantine tenant_namespace is required")
	}
	if q.Repo == "" {
		return errors.New("store: version quarantine repo is required")
	}
	if q.PackageName == "" {
		return errors.New("store: version quarantine package_name is required")
	}
	if q.Version == "" {
		return errors.New("store: version quarantine version is required")
	}
	return nil
}

func validateDatasourceCacheEntry(entry *DatasourceCacheEntry) error {
	if entry == nil {
		return errors.New("store: datasource cache entry is nil")
	}
	entry.CacheKey = strings.TrimSpace(entry.CacheKey)
	entry.ETag = strings.TrimSpace(entry.ETag)
	entry.LastModified = strings.TrimSpace(entry.LastModified)
	if entry.CacheKey == "" {
		return errors.New("store: datasource cache_key is required")
	}
	return nil
}

func clampUpgradeListLimit(limit int) int {
	if limit <= 0 {
		return defaultUpgradeListLimit
	}
	if limit > maxUpgradeListLimit {
		return maxUpgradeListLimit
	}
	return limit
}

func encodePackageObservationMetadata(meta *PackageObservationMetadata) (string, error) {
	if meta == nil {
		return "", nil
	}
	clean := PackageObservationMetadata{
		AutomationName:    strings.TrimSpace(meta.AutomationName),
		CurrentVersion:    strings.TrimSpace(meta.CurrentVersion),
		UpdateType:        strings.TrimSpace(meta.UpdateType),
		ClusterHealth:     strings.TrimSpace(meta.ClusterHealth),
		PreflightDeferred: meta.PreflightDeferred,
		PreflightReason:   strings.TrimSpace(meta.PreflightReason),
		ExternallyExposed: meta.ExternallyExposed,
		BypassSoak:        meta.BypassSoak,
		BypassSoakReason:  strings.TrimSpace(meta.BypassSoakReason),
	}
	if meta.SoakReadyAt != nil && !meta.SoakReadyAt.IsZero() {
		t := meta.SoakReadyAt.UTC()
		clean.SoakReadyAt = &t
	}
	if len(meta.ActiveCVEs) > 0 {
		clean.ActiveCVEs = make([]string, 0, len(meta.ActiveCVEs))
		for _, cve := range meta.ActiveCVEs {
			if trimmed := strings.TrimSpace(cve); trimmed != "" {
				clean.ActiveCVEs = append(clean.ActiveCVEs, trimmed)
			}
		}
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return "", fmt.Errorf("store: marshal package observation metadata: %w", err)
	}
	return string(raw), nil
}

func decodePackageObservationMetadata(raw string) (*PackageObservationMetadata, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var meta PackageObservationMetadata
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		return nil, fmt.Errorf("store: decode package observation metadata: %w", err)
	}
	if meta.SoakReadyAt != nil {
		t := meta.SoakReadyAt.UTC()
		meta.SoakReadyAt = &t
	}
	return &meta, nil
}
