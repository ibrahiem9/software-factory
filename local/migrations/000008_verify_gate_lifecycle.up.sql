-- Verification-gate lifecycle (PR-H2): the parked state a task sits in between
-- "agent work done, branch pushed" and "verify step run".
--
-- 1. tasks.status += 'awaiting_verification' — the task is parked waiting for the
--    verify step (Tier 1: a human provisions the resource + clicks Verify;
--    Tier 2: the reconciler auto-enqueues the verify job). Mirrors B5's
--    'waiting_on_approval': a parked, non-reconciled state.
--
-- 2. jobs.result_code += 'awaiting_verification' — the AGENT job's terminal
--    outcome when it pushed the branch + persisted pending_pr but a verify gate
--    is configured, so it deferred the PR. The reconciler maps it to the
--    awaiting_verification task status. (The verify JOB itself reports
--    verify_passed/verify_failed, added in 000007.)

BEGIN;

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS tasks_status_check;
ALTER TABLE tasks ADD CONSTRAINT tasks_status_check
    CHECK (status IN (
        'queued',
        'in_progress',
        'waiting_on_approval',
        'awaiting_verification',
        'blocked',
        'halted_budget',
        'completed',
        'cancelled'
    ));

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        'completed', 'blocked', 'halted', 'rate_limited', 'infra_error',
        'awaiting_approval', 'awaiting_verification',
        'verify_passed', 'verify_failed',
        'plan_complete', 'needs_more_context',
        'dev_complete',
        'pass', 'fail_tests', 'fail_lint',
        'docs_complete', 'nothing_to_doc',
        'approved', 'request_changes', 'request_doc_changes',
        'request_replan', 'changes_rejected',
        'pr_opened',
        'block', 'stub_error'
    ));

COMMIT;
