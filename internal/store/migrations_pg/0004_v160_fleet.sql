-- 0004_v160_fleet.sql: Multi-approval checkpoints and federated fleet hub tables.

ALTER TABLE run_checkpoints ADD COLUMN IF NOT EXISTS approvals_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE run_checkpoints ADD COLUMN IF NOT EXISTS required_approvals INTEGER NOT NULL DEFAULT 1;

CREATE TABLE IF NOT EXISTS fleet_clusters (
    cluster_id        TEXT PRIMARY KEY,
    display_name      TEXT NOT NULL DEFAULT '',
    region            TEXT NOT NULL DEFAULT '',
    version           TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'online',
    summary_json      TEXT NOT NULL DEFAULT '{}',
    last_heartbeat_at TIMESTAMPTZ NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL,
    updated_at        TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS fleet_run_summaries (
    cluster_id     TEXT NOT NULL,
    run_id         TEXT NOT NULL,
    namespace      TEXT NOT NULL DEFAULT '',
    policy_name    TEXT NOT NULL DEFAULT '',
    phase          TEXT NOT NULL DEFAULT '',
    tier           INTEGER NOT NULL DEFAULT 0,
    cost_usd       DOUBLE PRECISION NOT NULL DEFAULT 0,
    pr_url         TEXT NOT NULL DEFAULT '',
    approval_state TEXT NOT NULL DEFAULT '',
    summary_json   TEXT NOT NULL DEFAULT '{}',
    started_at     TIMESTAMPTZ NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (cluster_id, run_id)
);

CREATE INDEX IF NOT EXISTS idx_fleet_run_summaries_started
    ON fleet_run_summaries (started_at DESC, run_id DESC);

CREATE INDEX IF NOT EXISTS idx_fleet_run_summaries_cluster_phase
    ON fleet_run_summaries (cluster_id, phase, started_at DESC);

CREATE INDEX IF NOT EXISTS idx_fleet_run_summaries_approval
    ON fleet_run_summaries (approval_state, started_at DESC);

CREATE TABLE IF NOT EXISTS fleet_commands (
    id             TEXT PRIMARY KEY,
    cluster_id     TEXT NOT NULL,
    run_id         TEXT NOT NULL DEFAULT '',
    action         TEXT NOT NULL,
    actor          TEXT NOT NULL DEFAULT '',
    groups_json    TEXT NOT NULL DEFAULT '[]',
    comment        TEXT NOT NULL DEFAULT '',
    reason         TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'pending',
    result_message TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL,
    acked_at       TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_fleet_commands_cluster_status
    ON fleet_commands (cluster_id, status, created_at ASC);
