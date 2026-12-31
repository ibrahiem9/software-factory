-- rev-21 one-shot pivot: the job model is now one job per task with phase 'run'
-- and a collapsed terminal result_code (master-plan rev 21 §Job + §"Self-correction
-- loop"). The shipped 000001 CHECK constraints predate the pivot: jobs.phase only
-- allowed the six per-phase names and jobs.result_code only the per-phase codes, so
-- a rev-21 job could not be persisted. This migration widens both CHECKs.
--
-- The Phase-B per-phase values are KEPT (the multi-job model is a Phase-B reference,
-- master-plan §Job) — this is additive, not a replacement.

BEGIN;

-- jobs.phase: add the rev-21 constant 'run' alongside the per-phase names.
ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_phase_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_phase_check
    CHECK (phase IN ('run', 'planner', 'dev', 'test', 'docs', 'review', 'pr'));

-- jobs.result_code: add the rev-21 terminal outcomes the worker writes
-- (TaskOutcome.State in internal/worker/task.go) — 'completed', 'blocked',
-- 'halted'. ('rate_limited' and 'infra_error' already existed; 'block' and
-- 'stub_error' are kept as Phase-B reference.)
ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        -- rev-21 terminal outcomes (the only ones written in Phase A)
        'completed', 'blocked', 'halted', 'rate_limited', 'infra_error',
        -- Phase-B per-phase reference (master-plan §Job)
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
