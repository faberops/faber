-- 0008_v241_run_trust_decision.sql: Persist effective trust decision on runs
-- so Shadow Scorecard accurately counts Observe runs with dry_run=0.

ALTER TABLE runs ADD COLUMN IF NOT EXISTS trust_decision TEXT NOT NULL DEFAULT '';
