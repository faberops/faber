package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func scanPostgresPackageObservation(scanner interface{ Scan(...any) error }) (PackageObservation, error) {
	var (
		obs         PackageObservation
		firstSeen   time.Time
		publishedNT sql.NullTime
		updatedAt   time.Time
		metaJSON    string
	)
	if err := scanner.Scan(
		&obs.TenantNamespace,
		&obs.Repo,
		&obs.Manager,
		&obs.PackageName,
		&obs.Version,
		&obs.Digest,
		&firstSeen,
		&publishedNT,
		&updatedAt,
		&metaJSON,
	); err != nil {
		return PackageObservation{}, err
	}
	obs.FirstSeenAt = firstSeen.UTC()
	obs.UpdatedAt = updatedAt.UTC()
	if publishedNT.Valid {
		pub := publishedNT.Time.UTC()
		obs.ReleasePublishedAt = &pub
	}
	if meta, err := decodePackageObservationMetadata(metaJSON); err != nil {
		return PackageObservation{}, err
	} else {
		obs.Metadata = meta
	}
	return obs, nil
}

func scanPostgresVersionQuarantine(scanner interface{ Scan(...any) error }) (VersionQuarantine, error) {
	var (
		q         VersionQuarantine
		createdAt time.Time
		expiresNT sql.NullTime
	)
	if err := scanner.Scan(
		&q.ID,
		&q.TenantNamespace,
		&q.Repo,
		&q.PackageName,
		&q.Version,
		&q.Reason,
		&q.RunID,
		&createdAt,
		&expiresNT,
	); err != nil {
		return VersionQuarantine{}, err
	}
	q.CreatedAt = createdAt.UTC()
	if expiresNT.Valid {
		exp := expiresNT.Time.UTC()
		q.ExpiresAt = &exp
	}
	return q, nil
}

// RecordPackageObservation upserts an observation in PostgreSQL while preserving the earliest first_seen_at.
func (s *PostgresStore) RecordPackageObservation(ctx context.Context, obs *PackageObservation) (*PackageObservation, error) {
	if err := validatePackageObservation(obs); err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	firstSeen := obs.FirstSeenAt.UTC().Truncate(time.Microsecond)
	if obs.FirstSeenAt.IsZero() {
		firstSeen = now
	}
	updatedAt := obs.UpdatedAt.UTC().Truncate(time.Microsecond)
	if obs.UpdatedAt.IsZero() {
		updatedAt = now
	}
	var published sql.NullTime
	if obs.ReleasePublishedAt != nil && !obs.ReleasePublishedAt.IsZero() {
		published = sql.NullTime{Time: obs.ReleasePublishedAt.UTC().Truncate(time.Microsecond), Valid: true}
	}
	metaJSON, err := encodePackageObservationMetadata(obs.Metadata)
	if err != nil {
		return nil, err
	}

	row := s.pool.QueryRow(ctx, `
INSERT INTO package_observations (
    tenant_namespace, repo, manager, package_name, version, digest,
    first_seen_at, release_published_at, updated_at, metadata_json
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (tenant_namespace, repo, manager, package_name, version) DO UPDATE SET
    digest = CASE WHEN EXCLUDED.digest <> '' THEN EXCLUDED.digest ELSE package_observations.digest END,
    first_seen_at = LEAST(package_observations.first_seen_at, EXCLUDED.first_seen_at),
    release_published_at = COALESCE(EXCLUDED.release_published_at, package_observations.release_published_at),
    updated_at = EXCLUDED.updated_at,
    metadata_json = CASE WHEN EXCLUDED.metadata_json <> '' THEN EXCLUDED.metadata_json ELSE package_observations.metadata_json END
RETURNING tenant_namespace, repo, manager, package_name, version, digest,
          first_seen_at, release_published_at, updated_at, metadata_json`,
		obs.TenantNamespace,
		obs.Repo,
		obs.Manager,
		obs.PackageName,
		obs.Version,
		obs.Digest,
		firstSeen,
		published,
		updatedAt,
		metaJSON,
	)
	stored, err := scanPostgresPackageObservation(row)
	if err != nil {
		return nil, fmt.Errorf("store: record package observation: %w", err)
	}
	*obs = stored
	return &stored, nil
}

// GetPackageObservation fetches one package observation from PostgreSQL, returning ErrNotFound when absent.
func (s *PostgresStore) GetPackageObservation(ctx context.Context, tenantNamespace, repo, manager, packageName, version string) (*PackageObservation, error) {
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return nil, errors.New("store: package observation tenant_namespace is required")
	}
	row := s.pool.QueryRow(ctx, `
SELECT tenant_namespace, repo, manager, package_name, version, digest,
       first_seen_at, release_published_at, updated_at, metadata_json
FROM package_observations
WHERE tenant_namespace = $1 AND repo = $2 AND manager = $3 AND package_name = $4 AND version = $5`,
		tenantNamespace,
		strings.TrimSpace(repo),
		strings.TrimSpace(manager),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
	)
	obs, err := scanPostgresPackageObservation(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get package observation: %w", err)
	}
	return &obs, nil
}

// ListPackageObservations returns package observations scoped to filter.TenantNamespace in PostgreSQL.
func (s *PostgresStore) ListPackageObservations(ctx context.Context, filter PackageObservationFilter) ([]PackageObservation, error) {
	tenant := strings.TrimSpace(filter.TenantNamespace)
	if tenant == "" {
		return nil, errors.New("store: list package observations requires tenant_namespace")
	}
	repo := strings.TrimSpace(filter.Repo)
	manager := strings.TrimSpace(filter.Manager)
	pkg := strings.TrimSpace(filter.PackageName)
	limit := clampUpgradeListLimit(filter.Limit)

	rows, err := s.pool.Query(ctx, `
SELECT tenant_namespace, repo, manager, package_name, version, digest,
       first_seen_at, release_published_at, updated_at, metadata_json
FROM package_observations
WHERE tenant_namespace = $1
  AND ($2 = '' OR repo = $2)
  AND ($3 = '' OR manager = $3)
  AND ($4 = '' OR package_name = $4)
ORDER BY updated_at DESC, package_name ASC, version ASC
LIMIT $5`,
		tenant, repo, manager, pkg, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list package observations: %w", err)
	}
	defer rows.Close()

	var out []PackageObservation
	for rows.Next() {
		obs, scanErr := scanPostgresPackageObservation(rows)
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

// DeletePackageObservation removes one package observation in PostgreSQL.
func (s *PostgresStore) DeletePackageObservation(ctx context.Context, tenantNamespace, repo, manager, packageName, version string) error {
	tenant := strings.TrimSpace(tenantNamespace)
	if tenant == "" {
		return errors.New("store: delete package observation requires tenant_namespace")
	}
	tag, err := s.pool.Exec(ctx, `
DELETE FROM package_observations
WHERE tenant_namespace = $1 AND repo = $2 AND manager = $3 AND package_name = $4 AND version = $5`,
		tenant,
		strings.TrimSpace(repo),
		strings.TrimSpace(manager),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
	)
	if err != nil {
		return fmt.Errorf("store: delete package observation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AddVersionQuarantine records or updates a version quarantine in PostgreSQL.
func (s *PostgresStore) AddVersionQuarantine(ctx context.Context, q *VersionQuarantine) error {
	if err := validateVersionQuarantine(q); err != nil {
		return err
	}
	if strings.TrimSpace(q.ID) == "" {
		q.ID = uuid.NewString()
	}
	createdAt := q.CreatedAt.UTC().Truncate(time.Microsecond)
	if q.CreatedAt.IsZero() {
		createdAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	var expires sql.NullTime
	if q.ExpiresAt != nil && !q.ExpiresAt.IsZero() {
		expires = sql.NullTime{Time: q.ExpiresAt.UTC().Truncate(time.Microsecond), Valid: true}
	}

	row := s.pool.QueryRow(ctx, `
INSERT INTO version_quarantines (
    id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (tenant_namespace, repo, package_name, version) DO UPDATE SET
    reason = EXCLUDED.reason,
    run_id = CASE WHEN EXCLUDED.run_id <> '' THEN EXCLUDED.run_id ELSE version_quarantines.run_id END,
    expires_at = EXCLUDED.expires_at
RETURNING id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at`,
		q.ID,
		q.TenantNamespace,
		q.Repo,
		q.PackageName,
		q.Version,
		q.Reason,
		q.RunID,
		createdAt,
		expires,
	)
	stored, err := scanPostgresVersionQuarantine(row)
	if err != nil {
		return fmt.Errorf("store: add version quarantine: %w", err)
	}
	*q = stored
	return nil
}

// GetVersionQuarantine fetches one version quarantine by ID in PostgreSQL, returning ErrNotFound when absent.
func (s *PostgresStore) GetVersionQuarantine(ctx context.Context, id string) (*VersionQuarantine, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("store: get version quarantine requires id")
	}
	row := s.pool.QueryRow(ctx, `
SELECT id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
FROM version_quarantines
WHERE id = $1`, id)
	q, err := scanPostgresVersionQuarantine(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get version quarantine: %w", err)
	}
	return &q, nil
}

// RemoveVersionQuarantine deletes a version quarantine in PostgreSQL, returning ErrNotFound when absent.
func (s *PostgresStore) RemoveVersionQuarantine(ctx context.Context, tenantNamespace, repo, packageName, version string) error {
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return errors.New("store: remove version quarantine requires tenant_namespace")
	}
	tag, err := s.pool.Exec(ctx, `
DELETE FROM version_quarantines
WHERE tenant_namespace = $1 AND repo = $2 AND package_name = $3 AND version = $4`,
		tenantNamespace,
		strings.TrimSpace(repo),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
	)
	if err != nil {
		return fmt.Errorf("store: remove version quarantine: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RemoveVersionQuarantineByID deletes a version quarantine by ID in PostgreSQL, returning ErrNotFound when absent.
func (s *PostgresStore) RemoveVersionQuarantineByID(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("store: remove version quarantine requires id")
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM version_quarantines WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("store: remove version quarantine by id: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// IsVersionQuarantined reports whether an active (non-expired) quarantine exists in PostgreSQL.
func (s *PostgresStore) IsVersionQuarantined(ctx context.Context, tenantNamespace, repo, packageName, version string, now time.Time) (bool, *VersionQuarantine, error) {
	tenantNamespace = strings.TrimSpace(tenantNamespace)
	if tenantNamespace == "" {
		return false, nil, errors.New("store: check version quarantine requires tenant_namespace")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	row := s.pool.QueryRow(ctx, `
SELECT id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
FROM version_quarantines
WHERE tenant_namespace = $1 AND repo = $2 AND package_name = $3 AND version = $4
  AND (expires_at IS NULL OR expires_at > $5)`,
		tenantNamespace,
		strings.TrimSpace(repo),
		strings.TrimSpace(packageName),
		strings.TrimSpace(version),
		now,
	)
	q, err := scanPostgresVersionQuarantine(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("store: check version quarantine: %w", err)
	}
	return true, &q, nil
}

// ListVersionQuarantines lists quarantines scoped to filter.TenantNamespace in PostgreSQL.
func (s *PostgresStore) ListVersionQuarantines(ctx context.Context, filter VersionQuarantineFilter) ([]VersionQuarantine, error) {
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
	limit := clampUpgradeListLimit(filter.Limit)

	rows, err := s.pool.Query(ctx, `
SELECT id, tenant_namespace, repo, package_name, version, reason, run_id, created_at, expires_at
FROM version_quarantines
WHERE tenant_namespace = $1
  AND ($2 = '' OR repo = $2)
  AND ($3 = '' OR package_name = $3)
  AND ($4::boolean OR expires_at IS NULL OR expires_at > $5)
ORDER BY created_at DESC, package_name ASC, version ASC
LIMIT $6`,
		tenant, repo, pkg, filter.IncludeExpired, now, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list version quarantines: %w", err)
	}
	defer rows.Close()

	var out []VersionQuarantine
	for rows.Next() {
		q, scanErr := scanPostgresVersionQuarantine(rows)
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

// GetDatasourceCache fetches one cached datasource response from PostgreSQL, returning ErrNotFound when absent.
func (s *PostgresStore) GetDatasourceCache(ctx context.Context, cacheKey string) (*DatasourceCacheEntry, error) {
	cacheKey = strings.TrimSpace(cacheKey)
	if cacheKey == "" {
		return nil, errors.New("store: datasource cache_key is required")
	}
	var (
		entry     DatasourceCacheEntry
		fetchedAt time.Time
	)
	err := s.pool.QueryRow(ctx, `
SELECT cache_key, etag, last_modified, body_json, fetched_at
FROM datasource_cache
WHERE cache_key = $1`, cacheKey).Scan(
		&entry.CacheKey,
		&entry.ETag,
		&entry.LastModified,
		&entry.BodyJSON,
		&fetchedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get datasource cache: %w", err)
	}
	entry.FetchedAt = fetchedAt.UTC()
	return &entry, nil
}

// PutDatasourceCache upserts one cached datasource response in PostgreSQL.
func (s *PostgresStore) PutDatasourceCache(ctx context.Context, entry *DatasourceCacheEntry) error {
	if err := validateDatasourceCacheEntry(entry); err != nil {
		return err
	}
	fetchedAt := entry.FetchedAt.UTC().Truncate(time.Microsecond)
	if entry.FetchedAt.IsZero() {
		fetchedAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	entry.FetchedAt = fetchedAt

	if _, err := s.pool.Exec(ctx, `
INSERT INTO datasource_cache (cache_key, etag, last_modified, body_json, fetched_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (cache_key) DO UPDATE SET
    etag = EXCLUDED.etag,
    last_modified = EXCLUDED.last_modified,
    body_json = EXCLUDED.body_json,
    fetched_at = EXCLUDED.fetched_at`,
		entry.CacheKey,
		entry.ETag,
		entry.LastModified,
		entry.BodyJSON,
		fetchedAt,
	); err != nil {
		return fmt.Errorf("store: put datasource cache: %w", err)
	}
	return nil
}
