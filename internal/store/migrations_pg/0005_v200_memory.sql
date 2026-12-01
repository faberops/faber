-- 0005_v200_memory.sql: Slim tsvector operational memory with Gold/Silver/Bronze quarantine,
-- strict owning-Automation tenant_namespace partitioning, and cascading forget.

CREATE TABLE IF NOT EXISTS memory_entries (
    id                  TEXT PRIMARY KEY,
    tenant_namespace    TEXT NOT NULL,
    automation_name     TEXT NOT NULL DEFAULT '',
    tier                TEXT NOT NULL CHECK (tier IN ('gold', 'silver', 'bronze')),
    source              TEXT NOT NULL,
    summary             TEXT NOT NULL DEFAULT '',
    content             TEXT NOT NULL DEFAULT '',
    reinforcement_count INTEGER NOT NULL DEFAULT 1,
    verified_run_id     TEXT NOT NULL DEFAULT '',
    parent_id           TEXT REFERENCES memory_entries(id) ON DELETE CASCADE,
    fingerprint         TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL,
    search_tsv          TSVECTOR GENERATED ALWAYS AS (
        setweight(to_tsvector('english', coalesce(summary, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(content, '')), 'B') ||
        setweight(to_tsvector('english', coalesce(source, '')), 'C')
    ) STORED
);

CREATE INDEX IF NOT EXISTS idx_memory_entries_tenant_tier_updated
    ON memory_entries (tenant_namespace, tier, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_memory_entries_tenant_auto_updated
    ON memory_entries (tenant_namespace, automation_name, updated_at DESC);

CREATE INDEX IF NOT EXISTS idx_memory_entries_parent
    ON memory_entries (parent_id);

CREATE UNIQUE INDEX IF NOT EXISTS idx_memory_entries_tenant_fingerprint
    ON memory_entries (tenant_namespace, fingerprint)
    WHERE fingerprint <> '';

CREATE INDEX IF NOT EXISTS idx_memory_entries_search_tsv
    ON memory_entries USING GIN (search_tsv);

CREATE TABLE IF NOT EXISTS memory_reinforcements (
    memory_id  TEXT NOT NULL REFERENCES memory_entries(id) ON DELETE CASCADE,
    run_id     TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (memory_id, run_id)
);
