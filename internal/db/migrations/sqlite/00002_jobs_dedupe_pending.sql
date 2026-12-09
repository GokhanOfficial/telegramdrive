-- Jobs: dedupe keys coalesce only into pending jobs, and terminal jobs
-- record when they finished. Keep identical in both dialects.
--
-- A running job may already have read the state a new enqueue is about, so
-- the new enqueue must get a run of its own; the queue keeps jobs of one
-- key from running concurrently (jobs_running_dedupe_key serves that check).

-- +goose Up
DROP INDEX jobs_active_dedupe_key;
CREATE UNIQUE INDEX jobs_pending_dedupe_key
    ON jobs (dedupe_key) WHERE state = 'pending';
CREATE INDEX jobs_running_dedupe_key
    ON jobs (dedupe_key) WHERE state = 'running';
ALTER TABLE jobs ADD COLUMN finished_at TIMESTAMP;

-- +goose Down
-- Fails if a key has both a pending and a running job; finish or remove
-- one of them first.
ALTER TABLE jobs DROP COLUMN finished_at;
DROP INDEX jobs_running_dedupe_key;
DROP INDEX jobs_pending_dedupe_key;
CREATE UNIQUE INDEX jobs_active_dedupe_key
    ON jobs (dedupe_key) WHERE state IN ('pending', 'running');
