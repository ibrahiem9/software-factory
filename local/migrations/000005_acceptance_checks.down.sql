-- Reverse 000005: drop the per-project acceptance gate. Additive + nullable, so
-- dropping it loses only the configured acceptance commands themselves.

BEGIN;

ALTER TABLE projects DROP COLUMN acceptance_checks;

COMMIT;
