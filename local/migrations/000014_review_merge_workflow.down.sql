BEGIN;

DROP TABLE IF EXISTS task_reviews;

ALTER TABLE tasks DROP COLUMN IF EXISTS merged_at;
ALTER TABLE tasks DROP COLUMN IF EXISTS merged_sha;
ALTER TABLE tasks DROP COLUMN IF EXISTS pr_number;
ALTER TABLE tasks DROP COLUMN IF EXISTS review_feedback;
ALTER TABLE tasks DROP COLUMN IF EXISTS correction_rounds;
ALTER TABLE tasks DROP COLUMN IF EXISTS review_rounds;

ALTER TABLE projects DROP COLUMN IF EXISTS allow_unprotected_merge;
ALTER TABLE projects DROP COLUMN IF EXISTS required_checks;
ALTER TABLE projects DROP COLUMN IF EXISTS min_review_confidence;
ALTER TABLE projects DROP COLUMN IF EXISTS auto_merge;
ALTER TABLE projects DROP COLUMN IF EXISTS review_enabled;

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_kind_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_kind_check
    CHECK (kind IN ('run', 'verify'));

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
