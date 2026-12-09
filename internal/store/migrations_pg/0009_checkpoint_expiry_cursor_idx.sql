-- 0009_checkpoint_expiry_cursor_idx.sql: Index expired approval finalization
-- cursor scans ordered by (expires_at, run_id) without sorting.

CREATE INDEX IF NOT EXISTS idx_run_checkpoints_decision_expires_run
    ON run_checkpoints (decision, expires_at, run_id);
