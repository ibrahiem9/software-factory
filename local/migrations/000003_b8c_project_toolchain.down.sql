-- Reverse B8c: drop the per-project toolchain columns. Both are additive and
-- nullable, so dropping them restores the Go-only single-image model with no
-- data-loss concern beyond the per-project overrides themselves.

BEGIN;

ALTER TABLE projects DROP COLUMN check_commands;
ALTER TABLE projects DROP COLUMN worker_image;

COMMIT;
