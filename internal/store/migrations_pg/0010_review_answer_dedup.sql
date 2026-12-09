-- 0010_review_answer_dedup.sql: Durable atomic deduplication for same-head PR review comments.

CREATE TABLE IF NOT EXISTS review_answer_dedup (
    dedup_key  TEXT PRIMARY KEY,
    created_at TEXT NOT NULL
);
