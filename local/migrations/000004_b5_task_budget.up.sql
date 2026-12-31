-- B5: per-task cost cap. A per-project USD ceiling on a single task's spend,
-- nullable so it overrides the orchestrator's global default
-- (AGENT_TASK_BUDGET_USD) only when set; NULL → use the global default (or no
-- cap when that is also unset). The reconcile loop sums a running task's
-- session_usage.cost_usd and sets tasks.halt_requested once spend ≥ the
-- effective cap — reusing the existing cooperative-halt → halted_budget →
-- approval chain (no new lifecycle).
--
-- Distinct from the pre-existing projects.daily_budget_usd (000001, still
-- unused): that was a per-project DAILY aggregate; this is a per-TASK ceiling,
-- the runaway-task guard for unsupervised runs.

BEGIN;

ALTER TABLE projects ADD COLUMN task_budget_usd numeric(10, 2)
    CHECK (task_budget_usd IS NULL OR task_budget_usd >= 0);

COMMIT;
