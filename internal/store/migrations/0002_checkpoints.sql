-- 0002_checkpoints.sql: Checkpointed HITL approval storage for WaitingApproval runs.

CREATE TABLE IF NOT EXISTS run_checkpoints (
    run_id           TEXT PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    policy_namespace TEXT NOT NULL,
    policy_name      TEXT NOT NULL,
    repo_name        TEXT NOT NULL,
    checkpoint_blob  BLOB NOT NULL,
    decision         TEXT NOT NULL,
    decided_by       TEXT NOT NULL DEFAULT '',
    decided_at       TEXT,
    comment          TEXT NOT NULL DEFAULT '',
    expires_at       TEXT NOT NULL,
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_run_checkpoints_decision_expires ON run_checkpoints (decision, expires_at);
