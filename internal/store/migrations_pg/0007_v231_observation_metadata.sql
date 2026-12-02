-- 0007_v231_observation_metadata.sql: Persist scan soak and cluster pre-flight metadata
-- alongside package_observations so /api/v1/upgrades survives controller restarts.

ALTER TABLE package_observations ADD COLUMN IF NOT EXISTS metadata_json TEXT NOT NULL DEFAULT '';
