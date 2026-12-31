-- Store operator-defined acceptance checks separately from project build and
-- unit tests. After the project checks pass, the worker runs these checks
-- against the resulting behavior. A failure triggers the same correction loop.
--
-- Nullable + ';'-separated, mirroring check_commands: NULL means "no acceptance
-- gate" so existing projects are unaffected. The dispatcher reads it at
-- job-lease time and renders ACCEPTANCE_COMMANDS into the worker Job.

BEGIN;

ALTER TABLE projects ADD COLUMN acceptance_checks text;

COMMIT;
