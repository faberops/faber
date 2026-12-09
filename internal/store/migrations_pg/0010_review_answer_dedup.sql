-- 0010_review_answer_dedup.sql: Durable atomic deduplication for same-head PR review comments.

CREATE TABLE IF NOT EXISTS review_answer_dedup (
    dedup_key   TEXT PRIMARY KEY,
    marker      TEXT NOT NULL,
    lease_token TEXT NOT NULL,
    lease_until BIGINT NOT NULL,
    confirmed   INTEGER NOT NULL DEFAULT 0
);
