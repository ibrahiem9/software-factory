-- Reverse 000006: drop the PR-approval gate columns and re-narrow
-- jobs.result_code to the 000002 set (without 'awaiting_approval').
--
-- The dropped columns are additive + nullable, so dropping them loses only the
-- gate toggle and any pending-PR payloads (a parked task's pushed branch is
-- unaffected — it lives in the Git host, not here).
--
-- The restored result_code CHECK is added NOT VALID, mirroring 000002.down: it
-- re-enforces the narrower rule for new inserts/updates without scanning the
-- existing rows, so the down does not fail on any job already written with
-- result_code = 'awaiting_approval' (the wrong failure mode for a rollback, and
-- it would wedge a full down-to-zero that is about to drop the table anyway).
-- Re-applying 000006.up drops and re-adds the widened (validated) constraint, so
-- this self-heals on the next up.

BEGIN;

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        'completed', 'blocked', 'halted', 'rate_limited', 'infra_error',
        'plan_complete', 'needs_more_context',
        'dev_complete',
        'pass', 'fail_tests', 'fail_lint',
        'docs_complete', 'nothing_to_doc',
        'approved', 'request_changes', 'request_doc_changes',
        'request_replan', 'changes_rejected',
        'pr_opened',
        'block', 'stub_error'
    )) NOT VALID;

ALTER TABLE tasks DROP COLUMN pending_pr;

ALTER TABLE projects DROP COLUMN require_pr_approval;

COMMIT;
