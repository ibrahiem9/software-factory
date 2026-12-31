-- Reverse B5: drop the per-task budget column. Additive + nullable, so dropping
-- it restores the no-cap behavior with no data concern beyond the overrides.

BEGIN;

ALTER TABLE projects DROP COLUMN task_budget_usd;

COMMIT;
