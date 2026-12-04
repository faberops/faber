package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// RecordPackageObservation upserts an observation while preserving the earliest first_seen_at.
func (s *sqlStore) RecordPackageObservation(ctx context.Context, obs *PackageObservation) (*PackageObservation, error) {
	b := s.b
	if err := validatePackageObservation(obs); err != nil {
		return nil, err
	}
	now := b.now()
	firstSeen := obs.FirstSeenAt.UTC()
	if obs.FirstSeenAt.IsZero() {
		firstSeen = now
	}
	updatedAt := obs.UpdatedAt.UTC()
	if obs.UpdatedAt.IsZero() {
		updatedAt = now
	}
	metaJSON, err := encodePackageObservationMetadata(obs.Metadata)
	if err != nil {
		return nil, err
	}

	row := b.queryRow(ctx, `
INSERT INTO package_observations (
    tenant_namespace, repo, manager, package_name, version, digest,
    first_seen_at, release_published_at, updated_at, metadata_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (tenant_namespace, repo, manager, package_name, version) DO UPDATE SET
    digest = CASE WHEN excluded.digest <> '' THEN excluded.digest ELSE package_observations.digest END,
    first_seen_at = CASE WHEN excluded.first_seen_at < package_observations.first_seen_at THEN excluded.first_seen_at ELSE package_observations.first_seen_at END,
    release_published_at = COALESCE(excluded.release_published_at, package_observations.release_published_at),
    updated_at = excluded.updated_at,
    metadata_json = CASE WHEN excluded.metadata_json <> '' THEN excluded.metadata_json ELSE package_observations.metadata_json END
RETURNING tenant_namespace, repo, manager, package_name, version, digest,
          first_seen_at, release_published_at, updated_at, metadata_json`,
		obs.TenantNamespace,
		obs.Repo,
		obs.Manager,
		obs.PackageName,
		obs.Version,
		obs.Digest,
		b.encodeTime(firstSeen),
		b.encodeNullTime(obs.ReleasePublishedAt),
		b.encodeTime(updatedAt),
		metaJSON,
	)
	stored, err := scanPackageObservationWith(b, row)
	if err != nil {
		return nil, fmt.Errorf("store: record package observation: %w", err)
	}
	*obs = stored
	return &stored, nil
}

// GetPackageObservation fetches one package observation, returning ErrNotFound when absent.
func (s *sqlStore) GetPackageObservation(ctx context.Context, tenantNamespace, repo, manager, packageName, version string) (*PackageObservation, error) {
	b := s.b
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return nil, errors.New("store: package observation tenant_namespace is required")
	}
	row := b.queryRow(ctx, `
SELECT tenant_namespace, repo, manager, package_name, version, digest,
       first_seen_at, release_published_at, updated_at, metadata_json
FROM package_observations
WHERE tenant_namespace = ? AND repo = ? AND manager = ? AND package_name = ? AND version = ?`,
		tenantNamespace,
		strings.TrimSpace(repo),
		strings.TrimSpace(manager),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
	)
	obs, err := scanPackageObservationWith(b, row)
	if b.isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get package observation: %w", err)
	}
	return &obs, nil
}

// ListPackageObservations returns package observations scoped to filter.TenantNamespace.
func (s *sqlStore) ListPackageObservations(ctx context.Context, filter PackageObservationFilter) (out []PackageObservation, err error) {
	b := s.b
	tenant := strings.TrimSpace(filter.TenantNamespace)
	if tenant == "" {
		return nil, errors.New("store: list package observations requires tenant_namespace")
	}
	repo := strings.TrimSpace(filter.Repo)
	manager := strings.TrimSpace(filter.Manager)
	pkg := strings.TrimSpace(filter.PackageName)
	limit := clampUpgradeListLimit(filter.Limit)

	rows, err := b.query(ctx, `
SELECT tenant_namespace, repo, manager, package_name, version, digest,
       first_seen_at, release_published_at, updated_at, metadata_json
FROM package_observations
WHERE tenant_namespace = ?
  AND (? = '' OR repo = ?)
  AND (? = '' OR manager = ?)
  AND (? = '' OR package_name = ?)
ORDER BY updated_at DESC, package_name ASC, version ASC
LIMIT ?`,
		tenant,
		repo, repo,
		manager, manager,
		pkg, pkg,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list package observations: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		obs, scanErr := scanPackageObservationWith(b, rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan package observation: %w", scanErr)
		}
		out = append(out, obs)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate package observations: %w", err)
	}
	return out, nil
}

// DeletePackageObservation removes one package observation.
func (s *sqlStore) DeletePackageObservation(ctx context.Context, tenantNamespace, repo, manager, packageName, version string) error {
	b := s.b
	tenant := strings.TrimSpace(tenantNamespace)
	if tenant == "" {
		return errors.New("store: delete package observation requires tenant_namespace")
	}
	affected, err := b.exec(ctx, `
DELETE FROM package_observations
WHERE tenant_namespace = ? AND repo = ? AND manager = ? AND package_name = ? AND version = ?`,
		tenant,
		strings.TrimSpace(repo),
		strings.TrimSpace(manager),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
	)
	if err != nil {
		return fmt.Errorf("store: delete package observation: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// AddVersionQuarantine records or updates a version quarantine.
func (s *sqlStore) AddVersionQuarantine(ctx context.Context, q *VersionQuarantine) error {
	b := s.b
	if err := validateVersionQuarantine(q); err != nil {
		return err
	}
	if strings.TrimSpace(q.ID) == "" {
		q.ID = uuid.NewString()
	}
	createdAt := q.CreatedAt.UTC()
	if q.CreatedAt.IsZero() {
		createdAt = b.now()
	}

	row := b.queryRow(ctx, `
INSERT INTO version_quarantines (
    id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (tenant_namespace, repo, package_name, version) DO UPDATE SET
    reason = excluded.reason,
    run_id = CASE WHEN excluded.run_id <> '' THEN excluded.run_id ELSE version_quarantines.run_id END,
    expires_at = excluded.expires_at
RETURNING id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at`,
		q.ID,
		q.TenantNamespace,
		q.Repo,
		q.PackageName,
		q.Version,
		q.Reason,
		q.RunID,
		b.encodeTime(createdAt),
		b.encodeNullTime(q.ExpiresAt),
	)
	stored, err := scanVersionQuarantineWith(b, row)
	if err != nil {
		return fmt.Errorf("store: add version quarantine: %w", err)
	}
	*q = stored
	return nil
}

// GetVersionQuarantine fetches one version quarantine by ID, returning ErrNotFound when absent.
func (s *sqlStore) GetVersionQuarantine(ctx context.Context, id string) (*VersionQuarantine, error) {
	b := s.b
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("store: get version quarantine requires id")
	}
	row := b.queryRow(ctx, `
SELECT id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
FROM version_quarantines
WHERE id = ?`, id)
	q, err := scanVersionQuarantineWith(b, row)
	if b.isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get version quarantine: %w", err)
	}
	return &q, nil
}

// RemoveVersionQuarantine deletes a version quarantine, returning ErrNotFound when absent.
func (s *sqlStore) RemoveVersionQuarantine(ctx context.Context, tenantNamespace, repo, packageName, version string) error {
	b := s.b
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return errors.New("store: remove version quarantine requires tenant_namespace")
	}
	affected, err := b.exec(ctx, `
DELETE FROM version_quarantines
WHERE tenant_namespace = ? AND repo = ? AND package_name = ? AND version = ?`,
		tenantNamespace,
		strings.TrimSpace(repo),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
	)
	if err != nil {
		return fmt.Errorf("store: remove version quarantine: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// RemoveVersionQuarantineByID deletes a version quarantine by ID, returning ErrNotFound when absent.
func (s *sqlStore) RemoveVersionQuarantineByID(ctx context.Context, id string) error {
	b := s.b
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("store: remove version quarantine requires id")
	}
	affected, err := b.exec(ctx, `DELETE FROM version_quarantines WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: remove version quarantine by id: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// IsVersionQuarantined reports whether an active (non-expired) quarantine exists.
func (s *sqlStore) IsVersionQuarantined(ctx context.Context, tenantNamespace, repo, packageName, version string, now time.Time) (bool, *VersionQuarantine, error) {
	b := s.b
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return false, nil, errors.New("store: check version quarantine requires tenant_namespace")
	}
	if now.IsZero() {
		now = b.now()
	} else {
		now = now.UTC()
	}
	row := b.queryRow(ctx, `
SELECT id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
FROM version_quarantines
WHERE tenant_namespace = ? AND repo = ? AND package_name = ? AND version = ?
  AND (expires_at IS NULL OR expires_at > ?)`,
		tenantNamespace,
		strings.TrimSpace(repo),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
		b.encodeTime(now),
	)
	q, err := scanVersionQuarantineWith(b, row)
	if b.isNoRows(err) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("store: check version quarantine: %w", err)
	}
	return true, &q, nil
}

// ListVersionQuarantines lists quarantines scoped to filter.TenantNamespace.
func (s *sqlStore) ListVersionQuarantines(ctx context.Context, filter VersionQuarantineFilter) (out []VersionQuarantine, err error) {
	b := s.b
	tenant := strings.TrimSpace(filter.TenantNamespace)
	if tenant == "" {
		return nil, errors.New("store: list version quarantines requires tenant_namespace")
	}
	repo := strings.TrimSpace(filter.Repo)
	pkg := strings.TrimSpace(filter.PackageName)
	now := filter.Now.UTC()
	if filter.Now.IsZero() {
		now = b.now()
	}
	includeExpired := 0
	if filter.IncludeExpired {
		includeExpired = 1
	}
	limit := clampUpgradeListLimit(filter.Limit)

	rows, err := b.query(ctx, `
SELECT id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
FROM version_quarantines
WHERE tenant_namespace = ?
  AND (? = '' OR repo = ?)
  AND (? = '' OR package_name = ?)
  AND (? = 1 OR expires_at IS NULL OR expires_at > ?)
ORDER BY created_at DESC, package_name ASC, version ASC
LIMIT ?`,
		tenant,
		repo, repo,
		pkg, pkg,
		includeExpired, b.encodeTime(now),
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list version quarantines: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		q, scanErr := scanVersionQuarantineWith(b, rows)
		if scanErr != nil {
			return nil, fmt.Errorf("store: scan version quarantine: %w", scanErr)
		}
		out = append(out, q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate version quarantines: %w", err)
	}
	return out, nil
}

// GetDatasourceCache fetches one cached datasource response, returning ErrNotFound when absent.
func (s *sqlStore) GetDatasourceCache(ctx context.Context, cacheKey string) (*DatasourceCacheEntry, error) {
	b := s.b
	cacheKey = strings.TrimSpace(cacheKey)
	if cacheKey == "" {
		return nil, errors.New("store: datasource cache_key is required")
	}
	var entry DatasourceCacheEntry
	fetchedDest, parseFetched := b.newTimeDest()
	err := b.queryRow(ctx, `
SELECT cache_key, etag, last_modified, body_json, fetched_at
FROM datasource_cache
WHERE cache_key = ?`, cacheKey).Scan(
		&entry.CacheKey,
		&entry.ETag,
		&entry.LastModified,
		&entry.BodyJSON,
		fetchedDest,
	)
	if b.isNoRows(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get datasource cache: %w", err)
	}
	entry.FetchedAt, err = parseFetched()
	if err != nil {
		return nil, fmt.Errorf("store: parse datasource cache fetched_at: %w", err)
	}
	return &entry, nil
}

// PutDatasourceCache upserts one cached datasource response.
func (s *sqlStore) PutDatasourceCache(ctx context.Context, entry *DatasourceCacheEntry) error {
	b := s.b
	if err := validateDatasourceCacheEntry(entry); err != nil {
		return err
	}
	fetchedAt := entry.FetchedAt.UTC()
	if entry.FetchedAt.IsZero() {
		fetchedAt = b.now()
	}
	entry.FetchedAt = fetchedAt

	if _, err := b.exec(ctx, `
INSERT INTO datasource_cache (cache_key, etag, last_modified, body_json, fetched_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (cache_key) DO UPDATE SET
    etag = excluded.etag,
    last_modified = excluded.last_modified,
    body_json = excluded.body_json,
    fetched_at = excluded.fetched_at`,
		entry.CacheKey,
		entry.ETag,
		entry.LastModified,
		entry.BodyJSON,
		b.encodeTime(fetchedAt),
	); err != nil {
		return fmt.Errorf("store: put datasource cache: %w", err)
	}
	return nil
}
