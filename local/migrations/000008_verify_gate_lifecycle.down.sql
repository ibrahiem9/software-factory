-- Reverse 000008: re-narrow tasks.status and jobs.result_code to the pre-H2 sets
-- (without 'awaiting_verification'). Both restored CHECKs are added NOT VALID,
-- mirroring 000002/000006/000007.down: they re-enforce the narrower rule for new
-- inserts/updates without scanning existing rows, so the down does not fail on a
-- task/job already in the awaiting_verification state. Re-applying 000008.up drops
-- and re-adds the widened (validated) constraints, so this self-heals on the next up.

BEGIN;

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS tasks_status_check;
ALTER TABLE tasks ADD CONSTRAINT tasks_status_check
    CHECK (status IN (
        'queued',
        'in_progress',
        'waiting_on_approval',
        'blocked',
        'halted_budget',
        'completed',
        'cancelled'
    )) NOT VALID;

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        'completed', 'blocked', 'halted', 'rate_limited', 'infra_error',
        'awaiting_approval',
        'verify_passed', 'verify_failed',
        'plan_complete', 'needs_more_context',
        'dev_complete',
        'pass', 'fail_tests', 'fail_lint',
        'docs_complete', 'nothing_to_doc',
        'approved', 'request_changes', 'request_doc_changes',
        'request_replan', 'changes_rejected',
        'pr_opened',
        'block', 'stub_error'
    )) NOT VALID;

COMMIT;
