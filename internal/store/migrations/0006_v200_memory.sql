-- 0006_v200_memory.sql: Slim FTS5 operational memory with Gold/Silver/Bronze quarantine,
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
    created_at          TEXT NOT NULL,
    updated_at          TEXT NOT NULL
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

CREATE TABLE IF NOT EXISTS memory_reinforcements (
    memory_id  TEXT NOT NULL REFERENCES memory_entries(id) ON DELETE CASCADE,
    run_id     TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (memory_id, run_id)
);

CREATE VIRTUAL TABLE IF NOT EXISTS memory_entries_fts USING fts5(
    summary,
    content,
    source,
    content='memory_entries',
    content_rowid='rowid',
    tokenize='porter unicode61'
);

CREATE TRIGGER IF NOT EXISTS memory_entries_fts_ai AFTER INSERT ON memory_entries BEGIN
    INSERT INTO memory_entries_fts(rowid, summary, content, source)
    VALUES (new.rowid, new.summary, new.content, new.source);
END;

CREATE TRIGGER IF NOT EXISTS memory_entries_fts_ad AFTER DELETE ON memory_entries BEGIN
    INSERT INTO memory_entries_fts(memory_entries_fts, rowid, summary, content, source)
    VALUES ('delete', old.rowid, old.summary, old.content, old.source);
END;

CREATE TRIGGER IF NOT EXISTS memory_entries_fts_au AFTER UPDATE ON memory_entries BEGIN
    INSERT INTO memory_entries_fts(memory_entries_fts, rowid, summary, content, source)
    VALUES ('delete', old.rowid, old.summary, old.content, old.source);
    INSERT INTO memory_entries_fts(rowid, summary, content, source)
    VALUES (new.rowid, new.summary, new.content, new.source);
END;
