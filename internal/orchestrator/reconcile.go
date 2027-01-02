package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/approvalchannel"
	"github.com/ibrahiem9/software-factory/internal/gitprovider"
	"github.com/ibrahiem9/software-factory/internal/metrics"
	"github.com/ibrahiem9/software-factory/internal/worker"
)

// taskStatusForResult maps a worker job's terminal result_code onto the task
// lifecycle status (master-plan §"Queue and workflow engine"). The bool is
// false when the result_code does not (yet) terminate the task — in particular
// infra_error below the attempt cap, which the dispatcher still owns.
func taskStatusForResult(resultCode string, attempt int) (status string, terminal bool) {
	switch resultCode {
	case worker.TaskCompleted:
		return "completed", true
	case worker.TaskAwaitingApproval:
		// The run finished green and pushed its branch, but the PR is gated for
		// human approval (B5). Park the task; the operator's Approve opens the PR.
		return taskStatusWaitingApproval, true
	case worker.TaskBlocked:
		return "blocked", true
	case worker.TaskHalted:
		// The worker's cooperative budget halt maps to the budget-halt task state.
		return "halted_budget", true
	case worker.TaskRateLimited:
		// Phase A has no auto-resume (decision table: "Slack interactive button
		// only"); a rate-limited run is parked as blocked for human action.
		return "blocked", true
	case worker.TaskInfraError:
		// The dispatcher gets worker.MaxJobAttempts-1 re-creates; only once
		// exhausted is the task terminally blocked.
		if attempt >= worker.MaxJobAttempts {
			return "blocked", true
		}
		return "", false
	default:
		return "", false
	}
}

// Reconciler advances task lifecycle states by reading the latest job per
// non-terminal task. It is the orchestrator's only writer of task terminal
// states; it never enqueues a next job (rev 21 — there is no next phase).
type Reconciler struct {
	Safety SafetyGate
	Store  Store
	Log    *slog.Logger
	Limit  int // max tasks reconciled per tick (default 100)
	// Notify posts a lifecycle message to the ApprovalChannel on each terminal
	// transition (the Slack/fake-Slack surface). Optional — nil disables
	// notifications. blocked/halted_budget posts are flagged as approval requests
	// so the fake-Slack TUI offers Resume/Cancel.
	Notify approvalchannel.Channel
	// Metrics records terminal transitions + reconcile passes. Optional (nil-safe).
	Metrics *metrics.Orchestrator
	// GlobalTaskBudgetUSD is the default per-task cost cap (AGENT_TASK_BUDGET_USD)
	// applied when a project sets no task_budget_usd override. 0 disables the
	// global default — only projects with an explicit override are then capped
	// (B5). The cap is enforced each reconcile pass via HaltOverBudgetTasks.
	GlobalTaskBudgetUSD float64
	// Provider opens the held PR when a verification passes and the project has no
	// PR-approval gate (H2) — the same gitprovider client the Interactor uses for
	// B5 approvals. Nil when no Git token is configured: a verify_passed that needs
	// a PR then logs a clear error and leaves the task parked rather than panicking
	// (projects with no verify gate are unaffected).
	Provider gitprovider.Provider
	// GlobalRequirePRApproval is the deployment default (AGENT_REQUIRE_PR_APPROVAL)
	// applied when a project sets no require_pr_approval override. After a
	// verification passes the reconciler resolves project ?? global to decide
	// whether to open the PR directly or chain to the B5 approval gate.
	GlobalRequirePRApproval bool
	// JobObserver optionally reads the Kubernetes Job condition for running
	// jobs. A failed/completed Job whose worker never recorded a result is
	// marked failed/infra_error so the normal reconcile and retry paths run
	// immediately instead of waiting for the two-hour lease expiry.
	JobObserver JobObserver
}

// enforceBudget halts every in_progress task that has reached its effective
// cost cap, then audits + notifies each. The halt itself drives the existing
// cooperative-halt → halted_budget → approval chain; this only records WHY and
// surfaces the spend so an unattended operator can see it (B5).
func (rc *Reconciler) enforceBudget(ctx context.Context) {
	halts, err := rc.Store.HaltOverBudgetTasks(ctx, rc.GlobalTaskBudgetUSD)
	if err != nil {
		rc.Log.Error("budget enforcement", "err", err)
		return
	}
	for _, h := range halts {
		rc.Log.Info("task halted on budget", "task_id", h.TaskID, "spend_usd", h.SpendUSD, "cap_usd", h.CapUSD)
		payload, _ := json.Marshal(map[string]any{"spend_usd": h.SpendUSD, "cap_usd": h.CapUSD})
		if err := rc.Store.AppendAudit(ctx, h.TaskID, "orchestrator", "budget_halt", payload); err != nil {
			rc.Log.Warn("audit budget_halt", "task_id", h.TaskID, "err", err)
		}
		rc.Metrics.BudgetHalt()
		if rc.Notify != nil {
			text := fmt.Sprintf("⏸ Task %s hit its cost cap ($%.2f spent ≥ $%.2f) — halting. Resume to raise/continue, or cancel.",
				h.TaskID, h.SpendUSD, h.CapUSD)
			if err := rc.Notify.Post(ctx, approvalchannel.Message{Text: text, TaskID: h.TaskID.String()}); err != nil {
				rc.Log.Warn("budget notify", "task_id", h.TaskID, "err", err)
			}
		}
	}
}

// ReconcileOnce performs a single reconcile pass and returns the number of task
// transitions written.
func (rc *Reconciler) ReconcileOnce(ctx context.Context) (int, error) {
	ctx, err := pinSafety(ctx, rc.Safety)
	if err != nil {
		return 0, err
	}
	limit := rc.Limit
	if limit <= 0 {
		limit = 100
	}
	// Enforce the per-task cost cap before mapping job outcomes: a task over
	// budget gets halt_requested set here, then the worker's cooperative halt
	// surfaces it as halted_budget on a later pass (B5).
	rc.enforceBudget(ctx)

	rows, err := rc.Store.Reconcilable(ctx, limit)
	if err != nil {
		return 0, err
	}
	var transitions int
	for _, row := range rows {
		if err := checkSafety(ctx); err != nil {
			return transitions, err
		}
		if rc.JobObserver != nil && row.Namespace != "" &&
			(row.JobStatus == "leased" || row.JobStatus == "running") {
			observed, err := rc.JobObserver.Observe(ctx, row.Namespace, row.JobID)
			if err != nil {
				rc.Log.Warn("observe worker job", "task_id", row.TaskID, "job_id", row.JobID, "err", err)
			} else if observed != ObservedJobActive {
				marked, err := rc.Store.MarkJobFailed(ctx, row.JobID)
				if err != nil {
					rc.Log.Error("mark observed worker job failed", "task_id", row.TaskID, "job_id", row.JobID, "err", err)
				} else if marked {
					rc.Log.Warn("observed terminal worker job without a recorded result",
						"task_id", row.TaskID, "job_id", row.JobID, "observed", string(observed))
					row.JobStatus = worker.JobFailed
					row.ResultCode = worker.TaskInfraError
				}
			}
		}
		switch row.JobStatus {
		case worker.JobSucceeded, worker.JobFailed:
			// Verification-gate transitions (H2) need side effects beyond a status
			// write — enqueue the verify Job, or open the held PR — so handle them
			// before the simple result→status mapping.
			if handled, err := rc.handleVerifyGate(ctx, row); err != nil {
				rc.Log.Error("verify-gate reconcile", "task_id", row.TaskID, "result_code", row.ResultCode, "err", err)
				continue
			} else if handled {
				transitions++
				continue
			}
			if handled, err := rc.handleReviewGate(ctx, row); err != nil {
				rc.Log.Error("review-gate reconcile", "task_id", row.TaskID, "result_code", row.ResultCode, "err", err)
				continue
			} else if handled {
				transitions++
				continue
			}
			status, terminal := taskStatusForResult(row.ResultCode, row.Attempt)
			if !terminal {
				continue // infra_error awaiting the dispatcher's retry decision
			}
			if err := rc.Store.CompleteTask(ctx, row.TaskID, status); err != nil {
				rc.Log.Error("complete task", "task_id", row.TaskID, "err", err)
				continue
			}
			payload, _ := json.Marshal(map[string]any{
				"job_id":      row.JobID.String(),
				"result_code": row.ResultCode,
				"task_status": status,
			})
			if err := rc.Store.AppendAudit(ctx, row.TaskID, "orchestrator", "task_"+status, payload); err != nil {
				rc.Log.Warn("audit append", "task_id", row.TaskID, "err", err)
			}
			rc.notifyTransition(ctx, row.TaskID.String(), status)
			rc.Metrics.Transition(status)
			transitions++
		default:
			// Job is queued/leased/running. Promote a still-queued task to
			// in_progress so its lifecycle reflects that work has started.
			if row.TaskStatus == "queued" {
				if err := rc.Store.MarkTaskInProgress(ctx, row.TaskID); err != nil {
					rc.Log.Error("mark in_progress", "task_id", row.TaskID, "err", err)
					continue
				}
				transitions++
			}
		}
	}
	rc.Metrics.ReconcilePass()
	return transitions, nil
}

// handleVerifyGate maps the verification-gate result codes (H2) that need side
// effects beyond a status write. It returns handled=true when it acted on the
// row (the caller then skips the default result→status mapping). The flow:
//
//   - awaiting_verification (the agent run finished green + pushed its branch,
//     but a verify gate holds the PR): Tier 1 (verify_gated) → park the task +
//     notify for a human Verify/Skip; Tier 2 (!gated) → auto-enqueue the verify
//     Job, leaving the task in_progress so the result is observed next pass.
//   - verify_passed: open the held PR directly, or chain to the B5 PR-approval
//     gate when the project requires it.
//   - verify_failed: the verification ran and failed → blocked for human triage.
func (rc *Reconciler) handleVerifyGate(ctx context.Context, row ReconcileRow) (bool, error) {
	switch row.ResultCode {
	case worker.TaskAwaitingVerification:
		if row.VerifyGated.Valid && row.VerifyGated.Bool {
			// Tier 1: park for a human to provision the resource and click Verify.
			if err := rc.Store.CompleteTask(ctx, row.TaskID, taskStatusAwaitingVerification); err != nil {
				return false, err
			}
			rc.audit(ctx, row.TaskID, "task_"+taskStatusAwaitingVerification, map[string]any{
				"job_id": row.JobID.String(), "result_code": row.ResultCode, "task_status": taskStatusAwaitingVerification,
			})
			rc.notifyTransition(ctx, row.TaskID.String(), taskStatusAwaitingVerification)
			rc.Metrics.Transition(taskStatusAwaitingVerification)
			return true, nil
		}
		// Tier 2: the resource is always-on, so run the verify Job automatically.
		// The task stays in_progress; the verify Job becomes the latest job, so this
		// fires exactly once (the awaiting_verification row is no longer the latest).
		if err := checkSafety(ctx); err != nil {
			return false, err
		}
		jobID, enqueued, err := rc.Store.EnqueueVerifyJob(ctx, row.TaskID)
		if err != nil {
			return false, err
		}
		if !enqueued {
			rc.Log.Warn("verify auto-enqueue skipped (task not in a verify-gate state)", "task_id", row.TaskID)
			return true, nil
		}
		rc.audit(ctx, row.TaskID, "verify_auto_enqueued", map[string]any{"verify_job_id": jobID.String()})
		return true, nil

	case worker.TaskVerifyPassed:
		return true, rc.completeAfterVerify(ctx, row)

	case worker.TaskVerifyFailed:
		// The verification command ran and failed — block the task for human triage
		// (the pushed branch + pending_pr are left as-is; Resume re-runs from scratch).
		if err := rc.Store.CompleteTask(ctx, row.TaskID, "blocked"); err != nil {
			return false, err
		}
		rc.audit(ctx, row.TaskID, "task_blocked", map[string]any{
			"job_id": row.JobID.String(), "result_code": row.ResultCode, "task_status": "blocked",
		})
		rc.notifyTransition(ctx, row.TaskID.String(), "blocked")
		rc.Metrics.Transition("blocked")
		return true, nil

	default:
		return false, nil
	}
}

// completeAfterVerify advances a task whose verification passed. With no PR
// approval gate it opens the held PR (from the worker's persisted pending_pr) via
// the shared opener and completes the task; with the gate on (project override ??
// global default) it parks at waiting_on_approval and chains to B5 — the operator
// Approves to open the PR. The PR open is idempotent, so a transient failure that
// leaves the task in_progress is retried safely next pass.
func (rc *Reconciler) completeAfterVerify(ctx context.Context, row ReconcileRow) error {
	requireApproval := rc.GlobalRequirePRApproval
	if row.RequirePRApproval.Valid {
		requireApproval = row.RequirePRApproval.Bool
	}
	if requireApproval {
		if err := rc.Store.CompleteTask(ctx, row.TaskID, taskStatusWaitingApproval); err != nil {
			return err
		}
		rc.audit(ctx, row.TaskID, "task_"+taskStatusWaitingApproval, map[string]any{
			"job_id": row.JobID.String(), "result_code": row.ResultCode, "task_status": taskStatusWaitingApproval,
		})
		rc.notifyTransition(ctx, row.TaskID.String(), taskStatusWaitingApproval)
		rc.Metrics.Transition(taskStatusWaitingApproval)
		return nil
	}

	req, ok, err := rc.Store.ReadPendingPR(ctx, row.TaskID)
	if err != nil {
		return err
	}
	if !ok {
		// Verification passed but no pending PR is recorded (already opened, or the
		// run never persisted one). Nothing to open — complete the task so it doesn't
		// re-reconcile forever, and note it.
		rc.Log.Warn("verify passed but no pending PR; completing without opening one", "task_id", row.TaskID)
		rc.audit(ctx, row.TaskID, "verify_pr_open_noop", nil)
		if err := rc.Store.CompleteVerifiedTask(ctx, row.TaskID); err != nil {
			if errors.Is(err, ErrVerifyConflict) {
				return nil // a concurrent Skip already completed it — benign
			}
			return err
		}
		rc.notifyTransition(ctx, row.TaskID.String(), "completed")
		rc.Metrics.Transition("completed")
		return nil
	}
	pr, err := openPendingPR(ctx, rc.Provider, req)
	if err != nil {
		// Leave the task in_progress with its pending_pr intact; the open is retried
		// next pass (OpenPR is idempotent). A nil provider surfaces here too.
		return fmt.Errorf("orchestrator: open pr after verify: %w", err)
	}
	rc.audit(ctx, row.TaskID, "verify_pr_open", map[string]any{"pr_number": pr.Number, "pr_url": pr.URL})
	if row.ReviewEnabled {
		jobID, enqueued, err := rc.Store.EnqueueReviewJob(ctx, row.TaskID, row.JobID)
		if err != nil {
			return err
		}
		if enqueued {
			rc.audit(ctx, row.TaskID, "review_enqueued", map[string]any{"review_job_id": jobID.String(), "parent_job_id": row.JobID.String()})
			return nil
		}
		// Review budget exhausted; fall through and complete the verified task.
	}
	if err := rc.Store.CompleteVerifiedTask(ctx, row.TaskID); err != nil {
		if errors.Is(err, ErrVerifyConflict) {
			// A concurrent Skip already opened the PR + completed the task. The PR
			// open above is idempotent and audited, so this is benign — don't fire a
			// duplicate "completed" notification.
			return nil
		}
		return err
	}
	rc.notifyTransition(ctx, row.TaskID.String(), "completed")
	rc.Metrics.Transition("completed")
	return nil
}

// audit writes a best-effort orchestrator audit_events row; a failure is logged,
// never fatal to reconciliation.
func (rc *Reconciler) audit(ctx context.Context, taskID uuid.UUID, action string, payload map[string]any) {
	var raw []byte
	if payload != nil {
		raw, _ = json.Marshal(payload)
	}
	if err := rc.Store.AppendAudit(ctx, taskID, "orchestrator", action, raw); err != nil {
		rc.Log.Warn("audit append", "task_id", taskID, "action", action, "err", err)
	}
}

// notifyTransition posts a lifecycle notification to the ApprovalChannel. It is
// best-effort: a failed post is logged, never fatal to reconciliation.
func (rc *Reconciler) notifyTransition(ctx context.Context, taskID, status string) {
	if rc.Notify == nil {
		return
	}
	var text string
	approval := false
	kind := ""
	switch status {
	case "completed":
		text = "✅ Task " + taskID + " completed — PR opened."
	case taskStatusWaitingApproval:
		// PR-gate approval (B5): a distinct decision shape from the recovery
		// approvals below — the operator Approves (open the PR) or Rejects, rather
		// than Resume/Defer/Cancel. The Kind drives which buttons the TUI shows.
		text = "🔍 Task " + taskID + " finished — branch pushed, PR held for approval. Approve to open the PR, or reject."
		approval = true
		kind = approvalchannel.KindPRGate
	case taskStatusAwaitingVerification:
		// Verify gate (H2): the run finished green, but the PR is held until an
		// external-resource verification step runs. The operator provisions the
		// resource and clicks Verify (run the check) or Skip (open the PR anyway).
		text = "🔬 Task " + taskID + " finished — branch pushed, PR held for live verification. Provision the resource, then Verify to run the check (or Skip to open the PR without it)."
		approval = true
		kind = approvalchannel.KindVerifyGate
	case "blocked":
		text = "⛔ Task " + taskID + " is blocked. Resume to retry, or cancel."
		approval = true
	case "halted_budget":
		text = "⏸ Task " + taskID + " halted on budget. Resume to continue, or cancel."
		approval = true
	default:
		text = "Task " + taskID + " → " + status
	}
	if err := rc.Notify.Post(ctx, approvalchannel.Message{
		Text:     text,
		TaskID:   taskID,
		Approval: approval,
		Kind:     kind,
	}); err != nil {
		rc.Log.Warn("approval-channel notify failed", "task_id", taskID, "status", status, "err", err)
	}
}

// Run reconciles every interval until ctx is cancelled.
func (rc *Reconciler) Run(ctx context.Context, interval time.Duration) error {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if n, err := rc.ReconcileOnce(ctx); err != nil {
				rc.Log.Error("reconcile pass", "err", err)
			} else if n > 0 {
				rc.Log.Info("reconcile pass", "transitions", n)
			}
		}
	}
}
