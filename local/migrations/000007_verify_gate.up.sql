-- Generic external-resource verification gate (engine half — PR-H1).
--
-- Some verification steps can't run inside the cluster: they need a resource the
-- one-shot, datacenter-IP worker can't self-provide (e.g. a browser on a
-- residential connection reached over an SSH tunnel). This adds a GENERIC,
-- project-opaque way to run such a step as its own deterministic Job. The
-- harness never interprets the command or the env — it only runs them — so the
-- platform stays free of any browser/scraping/project specifics.
--
-- Four additive, nullable/defaulted changes:
--
-- 1. projects.verify_command — an opaque command set (';'-separated, like
--    check_commands) the verify-Job runs against the project's checked-out
--    branch. NULL means "no verification gate".
--
-- 2. projects.verify_gated — whether the verify step waits for a human to
--    provision the resource (Tier 1) or runs automatically because the resource
--    is always available (Tier 2). NULL/false → auto. (Consumed by the gate
--    lifecycle in the next objective; harmless here.)
--
-- 3. projects.extra_env — an opaque JSON object of {KEY: VALUE} env vars the
--    dispatcher injects into the project's Jobs verbatim. This is how a
--    human-provisioned endpoint (e.g. a CDP URL) reaches the verify-Job without
--    the harness knowing what it is. NULL → none.
--
-- 4. jobs.kind — distinguishes the normal agent run ('run') from a
--    verification Job ('verify'). The dispatcher stays kind-agnostic; the worker
--    branches on the JOB_MODE env the Renderer derives from this. Defaulted to
--    'run' so every existing/already-enqueued job is unaffected.
--
-- Plus: jobs.result_code += 'verify_passed' / 'verify_failed', the verify-Job's
-- terminal outcomes (additive to the 000006 set).

BEGIN;

ALTER TABLE projects ADD COLUMN verify_command text;
ALTER TABLE projects ADD COLUMN verify_gated boolean;
ALTER TABLE projects ADD COLUMN extra_env jsonb;

ALTER TABLE jobs ADD COLUMN kind text NOT NULL DEFAULT 'run'
    CHECK (kind IN ('run', 'verify'));

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        -- rev-21 + B5 terminal outcomes
        'completed', 'blocked', 'halted', 'rate_limited', 'infra_error',
        'awaiting_approval',
        -- verification-gate outcomes (this migration)
        'verify_passed', 'verify_failed',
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
