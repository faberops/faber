-- 0003_v140_state.sql: Persistent trigger cursors and global system pause state.

CREATE TABLE IF NOT EXISTS trigger_cursors (
    key        TEXT PRIMARY KEY,
    cursor     TEXT NOT NULL DEFAULT '',
    etag       TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS system_pause_state (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    paused     INTEGER NOT NULL DEFAULT 0,
    reason     TEXT NOT NULL DEFAULT '',
    actor      TEXT NOT NULL DEFAULT '',
    origin     TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);
