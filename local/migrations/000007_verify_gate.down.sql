-- Reverse 000007: drop the verification-gate columns and re-narrow
-- jobs.result_code to the 000006 set (without the verify outcomes).
--
-- The dropped columns are additive + nullable/defaulted, so dropping them loses
-- only the gate config + the run/verify distinction (a pushed branch is
-- unaffected — it lives in the Git host, not here).
--
-- The restored result_code CHECK is added NOT VALID, mirroring 000002/000006.down:
-- it re-enforces the narrower rule for new inserts/updates without scanning
-- existing rows, so the down does not fail on any job already written with
-- result_code = 'verify_passed'/'verify_failed'. Re-applying 000007.up drops and
-- re-adds the widened (validated) constraint, so this self-heals on the next up.

BEGIN;

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        'completed', 'blocked', 'halted', 'rate_limited', 'infra_error',
        'awaiting_approval',
        'plan_complete', 'needs_more_context',
        'dev_complete',
        'pass', 'fail_tests', 'fail_lint',
        'docs_complete', 'nothing_to_doc',
        'approved', 'request_changes', 'request_doc_changes',
        'request_replan', 'changes_rejected',
        'pr_opened',
        'block', 'stub_error'
    )) NOT VALID;

ALTER TABLE jobs DROP COLUMN kind;

ALTER TABLE projects DROP COLUMN extra_env;
ALTER TABLE projects DROP COLUMN verify_gated;
ALTER TABLE projects DROP COLUMN verify_command;

COMMIT;
