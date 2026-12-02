package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

func scanSQLitePackageObservation(scanner interface{ Scan(...any) error }) (PackageObservation, error) {
	var (
		obs         PackageObservation
		firstRaw    string
		publishedNS sql.NullString
		updatedRaw  string
		metaJSON    string
	)
	if err := scanner.Scan(
		&obs.TenantNamespace,
		&obs.Repo,
		&obs.Manager,
		&obs.PackageName,
		&obs.Version,
		&obs.Digest,
		&firstRaw,
		&publishedNS,
		&updatedRaw,
		&metaJSON,
	); err != nil {
		return PackageObservation{}, err
	}
	firstSeen, err := parseTime(firstRaw)
	if err != nil {
		return PackageObservation{}, fmt.Errorf("store: parse observation first_seen_at: %w", err)
	}
	updatedAt, err := parseTime(updatedRaw)
	if err != nil {
		return PackageObservation{}, fmt.Errorf("store: parse observation updated_at: %w", err)
	}
	obs.FirstSeenAt = firstSeen
	obs.UpdatedAt = updatedAt
	if publishedNS.Valid && strings.TrimSpace(publishedNS.String) != "" {
		pub, err := parseTime(publishedNS.String)
		if err != nil {
			return PackageObservation{}, fmt.Errorf("store: parse observation release_published_at: %w", err)
		}
		obs.ReleasePublishedAt = &pub
	}
	if meta, err := decodePackageObservationMetadata(metaJSON); err != nil {
		return PackageObservation{}, err
	} else {
		obs.Metadata = meta
	}
	return obs, nil
}

func scanSQLiteVersionQuarantine(scanner interface{ Scan(...any) error }) (VersionQuarantine, error) {
	var (
		q          VersionQuarantine
		createdRaw string
		expiresNS  sql.NullString
	)
	if err := scanner.Scan(
		&q.ID,
		&q.TenantNamespace,
		&q.Repo,
		&q.PackageName,
		&q.Version,
		&q.Reason,
		&q.RunID,
		&createdRaw,
		&expiresNS,
	); err != nil {
		return VersionQuarantine{}, err
	}
	createdAt, err := parseTime(createdRaw)
	if err != nil {
		return VersionQuarantine{}, fmt.Errorf("store: parse quarantine created_at: %w", err)
	}
	q.CreatedAt = createdAt
	if expiresNS.Valid && strings.TrimSpace(expiresNS.String) != "" {
		exp, err := parseTime(expiresNS.String)
		if err != nil {
			return VersionQuarantine{}, fmt.Errorf("store: parse quarantine expires_at: %w", err)
		}
		q.ExpiresAt = &exp
	}
	return q, nil
}

// RecordPackageObservation upserts an observation in SQLite while preserving the earliest first_seen_at.
func (s *SQLiteStore) RecordPackageObservation(ctx context.Context, obs *PackageObservation) (*PackageObservation, error) {
	if err := validatePackageObservation(obs); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	firstSeen := obs.FirstSeenAt.UTC()
	if obs.FirstSeenAt.IsZero() {
		firstSeen = now
	}
	updatedAt := obs.UpdatedAt.UTC()
	if obs.UpdatedAt.IsZero() {
		updatedAt = now
	}
	var published sql.NullString
	if obs.ReleasePublishedAt != nil && !obs.ReleasePublishedAt.IsZero() {
		published = sql.NullString{String: formatTime(obs.ReleasePublishedAt.UTC()), Valid: true}
	}
	metaJSON, err := encodePackageObservationMetadata(obs.Metadata)
	if err != nil {
		return nil, err
	}

	row := s.db.QueryRowContext(ctx, `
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
		formatTime(firstSeen),
		published,
		formatTime(updatedAt),
		metaJSON,
	)
	stored, err := scanSQLitePackageObservation(row)
	if err != nil {
		return nil, fmt.Errorf("store: record package observation: %w", err)
	}
	*obs = stored
	return &stored, nil
}

// GetPackageObservation fetches one package observation from SQLite, returning ErrNotFound when absent.
func (s *SQLiteStore) GetPackageObservation(ctx context.Context, tenantNamespace, repo, manager, packageName, version string) (*PackageObservation, error) {
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return nil, errors.New("store: package observation tenant_namespace is required")
	}
	row := s.db.QueryRowContext(ctx, `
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
	obs, err := scanSQLitePackageObservation(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get package observation: %w", err)
	}
	return &obs, nil
}

// ListPackageObservations returns package observations scoped to filter.TenantNamespace in SQLite.
func (s *SQLiteStore) ListPackageObservations(ctx context.Context, filter PackageObservationFilter) (out []PackageObservation, err error) {
	tenant := strings.TrimSpace(filter.TenantNamespace)
	if tenant == "" {
		return nil, errors.New("store: list package observations requires tenant_namespace")
	}
	repo := strings.TrimSpace(filter.Repo)
	manager := strings.TrimSpace(filter.Manager)
	pkg := strings.TrimSpace(filter.PackageName)
	limit := clampUpgradeListLimit(filter.Limit)

	rows, err := s.db.QueryContext(ctx, `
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
		obs, scanErr := scanSQLitePackageObservation(rows)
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

// DeletePackageObservation removes one package observation in SQLite.
func (s *SQLiteStore) DeletePackageObservation(ctx context.Context, tenantNamespace, repo, manager, packageName, version string) error {
	tenant := strings.TrimSpace(tenantNamespace)
	if tenant == "" {
		return errors.New("store: delete package observation requires tenant_namespace")
	}
	res, err := s.db.ExecContext(ctx, `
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
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete package observation rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// AddVersionQuarantine records or updates a version quarantine in SQLite.
func (s *SQLiteStore) AddVersionQuarantine(ctx context.Context, q *VersionQuarantine) error {
	if err := validateVersionQuarantine(q); err != nil {
		return err
	}
	if strings.TrimSpace(q.ID) == "" {
		q.ID = uuid.NewString()
	}
	createdAt := q.CreatedAt.UTC()
	if q.CreatedAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	var expires sql.NullString
	if q.ExpiresAt != nil && !q.ExpiresAt.IsZero() {
		expires = sql.NullString{String: formatTime(q.ExpiresAt.UTC()), Valid: true}
	}

	row := s.db.QueryRowContext(ctx, `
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
		formatTime(createdAt),
		expires,
	)
	stored, err := scanSQLiteVersionQuarantine(row)
	if err != nil {
		return fmt.Errorf("store: add version quarantine: %w", err)
	}
	*q = stored
	return nil
}

// GetVersionQuarantine fetches one version quarantine by ID in SQLite, returning ErrNotFound when absent.
func (s *SQLiteStore) GetVersionQuarantine(ctx context.Context, id string) (*VersionQuarantine, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("store: get version quarantine requires id")
	}
	row := s.db.QueryRowContext(ctx, `
SELECT id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
FROM version_quarantines
WHERE id = ?`, id)
	q, err := scanSQLiteVersionQuarantine(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get version quarantine: %w", err)
	}
	return &q, nil
}

// RemoveVersionQuarantine deletes a version quarantine in SQLite, returning ErrNotFound when absent.
func (s *SQLiteStore) RemoveVersionQuarantine(ctx context.Context, tenantNamespace, repo, packageName, version string) error {
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return errors.New("store: remove version quarantine requires tenant_namespace")
	}
	res, err := s.db.ExecContext(ctx, `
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
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: remove version quarantine rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// RemoveVersionQuarantineByID deletes a version quarantine by ID in SQLite, returning ErrNotFound when absent.
func (s *SQLiteStore) RemoveVersionQuarantineByID(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("store: remove version quarantine requires id")
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM version_quarantines WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: remove version quarantine by id: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: remove version quarantine by id rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// IsVersionQuarantined reports whether an active (non-expired) quarantine exists in SQLite.
func (s *SQLiteStore) IsVersionQuarantined(ctx context.Context, tenantNamespace, repo, packageName, version string, now time.Time) (bool, *VersionQuarantine, error) {
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return false, nil, errors.New("store: check version quarantine requires tenant_namespace")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	row := s.db.QueryRowContext(ctx, `
SELECT id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
FROM version_quarantines
WHERE tenant_namespace = ? AND repo = ? AND package_name = ? AND version = ?
  AND (expires_at IS NULL OR expires_at > ?)`,
		tenantNamespace,
		strings.TrimSpace(repo),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
		formatTime(now),
	)
	q, err := scanSQLiteVersionQuarantine(row)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("store: check version quarantine: %w", err)
	}
	return true, &q, nil
}

// ListVersionQuarantines lists quarantines scoped to filter.TenantNamespace in SQLite.
func (s *SQLiteStore) ListVersionQuarantines(ctx context.Context, filter VersionQuarantineFilter) (out []VersionQuarantine, err error) {
	tenant := strings.TrimSpace(filter.TenantNamespace)
	if tenant == "" {
		return nil, errors.New("store: list version quarantines requires tenant_namespace")
	}
	repo := strings.TrimSpace(filter.Repo)
	pkg := strings.TrimSpace(filter.PackageName)
	now := filter.Now.UTC()
	if filter.Now.IsZero() {
		now = time.Now().UTC()
	}
	includeExpired := 0
	if filter.IncludeExpired {
		includeExpired = 1
	}
	limit := clampUpgradeListLimit(filter.Limit)

	rows, err := s.db.QueryContext(ctx, `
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
		includeExpired, formatTime(now),
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list version quarantines: %w", err)
	}
	defer func() {
		err = errors.Join(err, rows.Close())
	}()

	for rows.Next() {
		q, scanErr := scanSQLiteVersionQuarantine(rows)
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

// GetDatasourceCache fetches one cached datasource response from SQLite, returning ErrNotFound when absent.
func (s *SQLiteStore) GetDatasourceCache(ctx context.Context, cacheKey string) (*DatasourceCacheEntry, error) {
	cacheKey = strings.TrimSpace(cacheKey)
	if cacheKey == "" {
		return nil, errors.New("store: datasource cache_key is required")
	}
	var (
		entry      DatasourceCacheEntry
		fetchedRaw string
	)
	err := s.db.QueryRowContext(ctx, `
SELECT cache_key, etag, last_modified, body_json, fetched_at
FROM datasource_cache
WHERE cache_key = ?`, cacheKey).Scan(
		&entry.CacheKey,
		&entry.ETag,
		&entry.LastModified,
		&entry.BodyJSON,
		&fetchedRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get datasource cache: %w", err)
	}
	fetchedAt, err := parseTime(fetchedRaw)
	if err != nil {
		return nil, fmt.Errorf("store: parse datasource cache fetched_at: %w", err)
	}
	entry.FetchedAt = fetchedAt
	return &entry, nil
}

// PutDatasourceCache upserts one cached datasource response in SQLite.
func (s *SQLiteStore) PutDatasourceCache(ctx context.Context, entry *DatasourceCacheEntry) error {
	if err := validateDatasourceCacheEntry(entry); err != nil {
		return err
	}
	fetchedAt := entry.FetchedAt.UTC()
	if entry.FetchedAt.IsZero() {
		fetchedAt = time.Now().UTC()
	}
	entry.FetchedAt = fetchedAt

	if _, err := s.db.ExecContext(ctx, `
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
		formatTime(fetchedAt),
	); err != nil {
		return fmt.Errorf("store: put datasource cache: %w", err)
	}
	return nil
}
