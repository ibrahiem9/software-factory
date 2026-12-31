-- Each project can select its worker image and deterministic checks.
--
-- Both columns are nullable: NULL means "fall back to the dispatcher's global
-- WORKER_IMAGE / CHECK_COMMANDS", so existing Go projects need no change. The
-- dispatcher reads them at job-lease time and renders the per-task Job
-- (internal/dispatcher). init_script_path already exists (000001, reserved).

BEGIN;

-- Per-project worker image. NULL → dispatcher's global WORKER_IMAGE env.
ALTER TABLE projects ADD COLUMN worker_image text;

-- Per-project deterministic checks (the worker's ExecCheckRunner argv source,
-- ';'-separated). NULL → the global CHECK_COMMANDS forwarded from harness-config.
ALTER TABLE projects ADD COLUMN check_commands text;

COMMIT;
