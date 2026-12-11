CREATE INDEX IF NOT EXISTS idx_runs_started_id
    ON runs (started_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_runs_namespace_started_id
    ON runs (namespace, started_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_run_steps_kind_run
    ON run_steps (kind, run_id);
