-- 0003_v150_learning.sql: Active learning feedback signals and synthesized rules proposals.

CREATE TABLE IF NOT EXISTS learning_signals (
    id                      TEXT PRIMARY KEY,
    repo_namespace          TEXT NOT NULL,
    repo_name               TEXT NOT NULL,
    policy_name             TEXT NOT NULL DEFAULT '',
    run_id                  TEXT NOT NULL DEFAULT '',
    source                  TEXT NOT NULL,
    pr_number               INTEGER NOT NULL DEFAULT 0,
    actor                   TEXT NOT NULL DEFAULT '',
    summary                 TEXT NOT NULL DEFAULT '',
    rule_candidate          TEXT NOT NULL DEFAULT '',
    fingerprint             TEXT NOT NULL UNIQUE,
    created_at              TIMESTAMPTZ NOT NULL,
    consumed_by_proposal_id TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_learning_signals_repo_created
    ON learning_signals (repo_namespace, repo_name, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_learning_signals_unconsumed
    ON learning_signals (repo_namespace, repo_name, consumed_by_proposal_id, created_at DESC);

CREATE TABLE IF NOT EXISTS learning_proposals (
    id              TEXT PRIMARY KEY,
    repo_namespace  TEXT NOT NULL,
    repo_name       TEXT NOT NULL,
    rules_file      TEXT NOT NULL DEFAULT '',
    rules_markdown  TEXT NOT NULL DEFAULT '',
    signal_ids_json TEXT NOT NULL DEFAULT '[]',
    pr_number       INTEGER NOT NULL DEFAULT 0,
    pr_url          TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'pending',
    created_at      TIMESTAMPTZ NOT NULL,
    updated_at      TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_learning_proposals_repo_created
    ON learning_proposals (repo_namespace, repo_name, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_learning_proposals_status
    ON learning_proposals (status, created_at DESC);
