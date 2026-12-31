-- B5: PR-open approval gate. The second half of the B5 guardrail (the per-task
-- cost cap, 000004, was the first): a human approval required BEFORE a PR is
-- opened, so an unsupervised/AFK run can do all of its work — run the agent,
-- pass checks, commit, push the branch — but stops short of the one externally
-- visible side effect (opening the PR) until a human approves.
--
-- Three additive, nullable changes:
--
-- 1. projects.require_pr_approval — the per-project gate toggle. Nullable so it
--    overrides the orchestrator's/dispatcher's global default
--    (AGENT_REQUIRE_PR_APPROVAL) only when set; NULL → use the global default
--    (or no gate when that is also unset). Mirrors projects.task_budget_usd
--    (000004): COALESCE(override, global).
--
-- 2. tasks.pending_pr — the OpenPRRequest the worker assembled but deferred. On
--    the gated green path the worker commits + pushes the branch (so the work is
--    safe on the remote), persists the exact PR request here, and parks the task
--    at 'waiting_on_approval' (already an allowed tasks.status since 000001)
--    instead of opening the PR. On approval the orchestrator replays this request
--    verbatim and opens the PR; on reject it is cleared. NULL = no PR pending.
--
-- 3. jobs.result_code += 'awaiting_approval' — the new worker terminal outcome:
--    the run succeeded and the branch is pushed, but the PR is gated. The
--    reconcile loop maps it to the 'waiting_on_approval' task status.

BEGIN;

ALTER TABLE projects ADD COLUMN require_pr_approval boolean;

ALTER TABLE tasks ADD COLUMN pending_pr jsonb;

-- Widen jobs.result_code to admit the gated outcome. Additive to the 000002 set.
ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_result_code_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_result_code_check
    CHECK (result_code IS NULL OR result_code IN (
        -- rev-21 terminal outcomes (the ones written in Phase A/B)
        'completed', 'blocked', 'halted', 'rate_limited', 'infra_error',
        'awaiting_approval',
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
