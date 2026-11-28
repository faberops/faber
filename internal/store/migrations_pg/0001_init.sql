-- 0001_init.sql: Initial PostgreSQL persistence schema for faber runs, steps,
-- artifacts, events and HITL approval checkpoints.

CREATE TABLE IF NOT EXISTS runs (
    id               TEXT PRIMARY KEY,
    namespace        TEXT NOT NULL,
    name             TEXT NOT NULL,
    policy_name      TEXT NOT NULL,
    repo_name        TEXT NOT NULL,
    dedupe_key       TEXT NOT NULL DEFAULT '',
    target_path      TEXT NOT NULL DEFAULT '',
    root_cause       TEXT NOT NULL DEFAULT '',
    trigger_source   TEXT NOT NULL DEFAULT '',
    phase            TEXT NOT NULL,
    tier             INTEGER NOT NULL DEFAULT 0,
    dry_run          BOOLEAN NOT NULL DEFAULT FALSE,
    input_json       TEXT NOT NULL DEFAULT '',
    output_json      TEXT NOT NULL DEFAULT '',
    model_primary    TEXT NOT NULL DEFAULT '',
    model_verifier   TEXT NOT NULL DEFAULT '',
    steps            INTEGER NOT NULL DEFAULT 0,
    input_tokens     BIGINT NOT NULL DEFAULT 0,
    cached_tokens    BIGINT NOT NULL DEFAULT 0,
    output_tokens    BIGINT NOT NULL DEFAULT 0,
    reasoning_tokens BIGINT NOT NULL DEFAULT 0,
    cost_usd         DOUBLE PRECISION NOT NULL DEFAULT 0,
    pr_url           TEXT NOT NULL DEFAULT '',
    pr_number        INTEGER NOT NULL DEFAULT 0,
    pr_branch        TEXT NOT NULL DEFAULT '',
    pr_commit_sha    TEXT NOT NULL DEFAULT '',
    pr_verified      BOOLEAN NOT NULL DEFAULT FALSE,
    pr_state         TEXT NOT NULL DEFAULT '',
    lesson           TEXT NOT NULL DEFAULT '',
    suggested_rule   TEXT NOT NULL DEFAULT '',
    error            TEXT NOT NULL DEFAULT '',
    started_at       TIMESTAMPTZ NOT NULL,
    finished_at      TIMESTAMPTZ,
    updated_at       TIMESTAMPTZ NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_runs_ns_name ON runs (namespace, name);
CREATE INDEX IF NOT EXISTS idx_runs_policy_started ON runs (policy_name, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_runs_dedupe_finished ON runs (policy_name, dedupe_key, finished_at DESC);
CREATE INDEX IF NOT EXISTS idx_runs_phase_started ON runs (phase, started_at DESC);

CREATE TABLE IF NOT EXISTS run_steps (
    id            TEXT PRIMARY KEY,
    run_id        TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    seq           INTEGER NOT NULL,
    kind          TEXT NOT NULL,
    model         TEXT NOT NULL DEFAULT '',
    name          TEXT NOT NULL DEFAULT '',
    payload_json  TEXT NOT NULL DEFAULT '',
    truncated     BOOLEAN NOT NULL DEFAULT FALSE,
    raw_blob_id   TEXT NOT NULL DEFAULT '',
    duration_ms   BIGINT NOT NULL DEFAULT 0,
    input_tokens  BIGINT NOT NULL DEFAULT 0,
    cached_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    cost_usd      DOUBLE PRECISION NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_run_steps_run_seq ON run_steps (run_id, seq);

CREATE TABLE IF NOT EXISTS artifacts (
    id           TEXT PRIMARY KEY,
    run_id       TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    kind         TEXT NOT NULL,
    content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
    size_bytes   BIGINT NOT NULL,
    body         BYTEA NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_artifacts_run_id ON artifacts (run_id, created_at ASC);

CREATE TABLE IF NOT EXISTS run_events (
    id           BIGSERIAL PRIMARY KEY,
    run_id       TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    policy_name  TEXT NOT NULL DEFAULT '',
    type         TEXT NOT NULL,
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_at   TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_run_events_run_id ON run_events (run_id, id ASC);
CREATE INDEX IF NOT EXISTS idx_run_events_policy ON run_events (policy_name, id ASC);

CREATE TABLE IF NOT EXISTS run_checkpoints (
    run_id           TEXT PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    policy_namespace TEXT NOT NULL,
    policy_name      TEXT NOT NULL,
    repo_name        TEXT NOT NULL,
    checkpoint_blob  BYTEA NOT NULL,
    decision         TEXT NOT NULL,
    decided_by       TEXT NOT NULL DEFAULT '',
    decided_at       TIMESTAMPTZ,
    comment          TEXT NOT NULL DEFAULT '',
    expires_at       TIMESTAMPTZ NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL,
    updated_at       TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_run_checkpoints_decision_expires ON run_checkpoints (decision, expires_at);
