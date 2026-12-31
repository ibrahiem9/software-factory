-- Reverse of 000002: restore the 000001 CHECK constraints (pre-rev-21 value sets).
--
-- The restored constraints are added NOT VALID: they re-enforce the narrow
-- pre-rev-21 rule for all NEW inserts/updates (the actual reversal semantics)
-- without failing on rev-21 rows that already exist (phase 'run', or a
-- 'completed'/'blocked'/'halted' result_code). A validating restore would be
-- impossible to apply once any rev-21 job had been written — which is the wrong
-- failure mode for a down migration, and would also wedge a full down-to-zero
-- rollback that is about to drop the jobs table in 000001 anyway. Re-applying
-- 000002.up drops and re-adds the widened (validated) constraints, so this
-- self-heals on the next up.

BEGIN;

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_phase_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_phase_check
    CHECK (phase IN ('planner', 'dev', 'test', 'docs', 'review', 'pr')) NOT VALID;

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        'plan_complete', 'needs_more_context',
        'dev_complete',
        'pass', 'fail_tests', 'fail_lint',
        'docs_complete', 'nothing_to_doc',
        'approved', 'request_changes', 'request_doc_changes',
        'request_replan', 'changes_rejected',
        'pr_opened',
        'block', 'infra_error', 'rate_limited', 'stub_error'
    )) NOT VALID;

COMMIT;
