-- Reverse of 000001_init.up.sql. Drops children before parents.
-- The sessions <-> checkpoints cycle is broken by dropping the deferred FKs first.

BEGIN;

ALTER TABLE IF EXISTS checkpoints DROP CONSTRAINT IF EXISTS checkpoints_summarization_session_id_fkey;
ALTER TABLE IF EXISTS sessions    DROP CONSTRAINT IF EXISTS sessions_checkpoint_id_fkey;

DROP TABLE IF EXISTS audit_events;
DROP TABLE IF EXISTS artifacts;
DROP TABLE IF EXISTS handoffs;
DROP TABLE IF EXISTS session_usage;
DROP TABLE IF EXISTS checkpoints;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS jobs;
DROP TABLE IF EXISTS tasks;
DROP TABLE IF EXISTS git_provider_installations;
DROP TABLE IF EXISTS projects;

DROP FUNCTION IF EXISTS set_updated_at();

COMMIT;
