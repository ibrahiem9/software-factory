-- R1/R2/R3: automated reviewer jobs and policy-gated autonomous merge.
--
-- The worker run still creates the PR first. The orchestrator then enqueues a
-- fresh-context kind='review' Job. Its structured verdict is recorded in
-- task_reviews; a passing verdict can be merged only after a deterministic
-- recheck of the exact SHA, required checks, independent provider approval and
-- fleet stop epoch.

BEGIN;

ALTER TABLE projects ADD COLUMN review_enabled boolean NOT NULL DEFAULT false;
ALTER TABLE projects ADD COLUMN auto_merge boolean NOT NULL DEFAULT false;
ALTER TABLE projects ADD COLUMN min_review_confidence numeric(4,3) NOT NULL DEFAULT 0.800
    CHECK (min_review_confidence > 0 AND min_review_confidence <= 1);
ALTER TABLE projects ADD COLUMN required_checks text NOT NULL DEFAULT '';
-- Explicit operator override for repositories where GitHub's branch-protection
-- API is unavailable (for example a private repository on a free plan). Default
-- false keeps the normal autonomous-merge gate strict.
ALTER TABLE projects ADD COLUMN allow_unprotected_merge boolean NOT NULL DEFAULT false;

ALTER TABLE tasks ADD COLUMN review_rounds integer NOT NULL DEFAULT 0
    CHECK (review_rounds >= 0 AND review_rounds <= 2);
ALTER TABLE tasks ADD COLUMN correction_rounds integer NOT NULL DEFAULT 0
    CHECK (correction_rounds >= 0 AND correction_rounds <= 2);
ALTER TABLE tasks ADD COLUMN review_feedback jsonb;
ALTER TABLE tasks ADD COLUMN pr_number integer CHECK (pr_number IS NULL OR pr_number > 0);
ALTER TABLE tasks ADD COLUMN merged_sha text
    CHECK (merged_sha IS NULL OR merged_sha ~ '^[0-9a-f]{40}$');
ALTER TABLE tasks ADD COLUMN merged_at timestamptz;

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_kind_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_kind_check
    CHECK (kind IN ('run', 'verify', 'review'));

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        'completed', 'blocked', 'halted', 'rate_limited', 'infra_error',
        'awaiting_approval', 'awaiting_verification',
        'verify_passed', 'verify_failed',
        'review_passed', 'review_changes_requested', 'review_human_review', 'review_failed',
        'plan_complete', 'needs_more_context',
        'dev_complete',
        'pass', 'fail_tests', 'fail_lint',
        'docs_complete', 'nothing_to_doc',
        'approved', 'request_changes', 'request_doc_changes',
        'request_replan', 'changes_rejected',
        'pr_opened',
        'block', 'stub_error'
    ));

CREATE TABLE task_reviews (
    id                        uuid PRIMARY KEY,
    task_id                   uuid NOT NULL REFERENCES tasks(id) ON DELETE RESTRICT,
    job_id                    uuid NOT NULL UNIQUE REFERENCES jobs(id) ON DELETE RESTRICT,
    repository                text NOT NULL CHECK (repository ~ '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$'),
    pull_request              integer NOT NULL CHECK (pull_request > 0),
    head_sha                  text NOT NULL CHECK (head_sha ~ '^[0-9a-f]{40}$'),
    base_sha                  text NOT NULL CHECK (base_sha ~ '^[0-9a-f]{40}$'),
    base_ref                  text NOT NULL CHECK (length(trim(base_ref)) > 0),
    decision                  text NOT NULL CHECK (decision IN ('approve', 'request_changes', 'human_review')),
    risk                      text NOT NULL CHECK (risk IN ('low', 'security', 'production_uptime')),
    confidence                numeric(4,3) NOT NULL CHECK (confidence >= 0 AND confidence <= 1),
    summary                   text NOT NULL CHECK (length(trim(summary)) > 0),
    findings                  jsonb NOT NULL CHECK (jsonb_typeof(findings) = 'array'),
    provider_review_id        bigint,
    provider_reviewer_id      bigint,
    provider_reviewer_login   text,
    provider_review_state     text,
    created_at                timestamptz NOT NULL DEFAULT now(),
    updated_at                timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER task_reviews_set_updated_at BEFORE UPDATE ON task_reviews
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
CREATE INDEX task_reviews_task ON task_reviews(task_id, created_at);

COMMIT;
