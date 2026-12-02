-- 0006_v220_upgrades.sql: Tenant-partitioned dependency observations, version quarantines,
-- and ETag-cached upstream datasource responses.

CREATE TABLE IF NOT EXISTS package_observations (
    tenant_namespace     TEXT NOT NULL,
    repo                 TEXT NOT NULL,
    manager              TEXT NOT NULL,
    package_name         TEXT NOT NULL,
    version              TEXT NOT NULL,
    digest               TEXT NOT NULL DEFAULT '',
    first_seen_at        TIMESTAMPTZ NOT NULL,
    release_published_at TIMESTAMPTZ,
    updated_at           TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_namespace, repo, manager, package_name, version)
);

CREATE INDEX IF NOT EXISTS idx_package_observations_tenant_repo_updated
    ON package_observations (tenant_namespace, repo, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_package_observations_tenant_pkg
    ON package_observations (tenant_namespace, repo, package_name, updated_at DESC);

CREATE TABLE IF NOT EXISTS version_quarantines (
    id               TEXT PRIMARY KEY,
    tenant_namespace TEXT NOT NULL,
    repo             TEXT NOT NULL,
    package_name     TEXT NOT NULL,
    version          TEXT NOT NULL,
    reason           TEXT NOT NULL DEFAULT '',
    run_id           TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL,
    expires_at       TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_version_quarantines_unique
    ON version_quarantines (tenant_namespace, repo, package_name, version);

CREATE INDEX IF NOT EXISTS idx_version_quarantines_tenant_repo_created
    ON version_quarantines (tenant_namespace, repo, created_at DESC);

CREATE TABLE IF NOT EXISTS datasource_cache (
    cache_key     TEXT PRIMARY KEY,
    etag          TEXT NOT NULL DEFAULT '',
    last_modified TEXT NOT NULL DEFAULT '',
    body_json     TEXT NOT NULL DEFAULT '',
    fetched_at    TIMESTAMPTZ NOT NULL
);
