package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/worker"
)

// taskStatusWaitingApproval is the task lifecycle state for a run that finished
// green with its branch pushed but its PR gated for human approval (B5). It is a
// parked, non-reconciled state (like blocked/halted_budget): the reconcile loop
// never selects it, and the operator's Approve/Reject decision moves it on. It
// is one of the tasks.status CHECK values shipped in 000001.
const taskStatusWaitingApproval = "waiting_on_approval"

// taskStatusAwaitingVerification is the parked state of a run that finished green
// with its branch pushed but its PR held behind an external-resource verification
// gate (H2). Like waiting_on_approval it is a parked, non-reconciled state: the
// task moves on only via the verify-Job result (Tier 2, auto) or the operator's
// Verify/Skip decision (Tier 1). It is one of the tasks.status CHECK values added
// in migration 000008.
const taskStatusAwaitingVerification = "awaiting_verification"

// The states in which a task's PR is held by the verify gate are in_progress
// (the verify Job is in flight, or the reconciler is auto-enqueuing it — Tier 2)
// and awaiting_verification (parked for a human Verify/Skip — Tier 1).
// ReadPendingPR / CompleteVerifiedTask / EnqueueVerifyJob act only on a task in
// one of these, so a stale callback for a task that already moved on is a no-op.

// Sentinel errors the HTTP layer maps to status codes.
var (
	// ErrProjectNotFound means no projects row matched the webhook's repo — the
	// repo isn't onboarded. The webhook is acknowledged (200) but ignored.
	ErrProjectNotFound = errors.New("orchestrator: project not found")

	// ErrTaskNotFound means no tasks row matched the id (e.g. a stale interactive
	// callback referencing a deleted task).
	ErrTaskNotFound = errors.New("orchestrator: task not found")

	// ErrPRApprovalConflict means a PR-gate approval opened the PR but the task
	// had already left waiting_on_approval (a concurrent reject/cancel/re-run), so
	// the completion couldn't be recorded. The PR open is audited regardless (B5).
	ErrPRApprovalConflict = errors.New("orchestrator: pr approved and opened, but the task had already moved on")

	// ErrVerifyConflict is the verify-gate analog of ErrPRApprovalConflict (H2):
	// the held PR was opened (or verification passed) but the task had already left
	// in_progress/awaiting_verification (a concurrent Skip, reject, or a second
	// reconcile pass), so the completion couldn't be recorded. The PR open is
	// audited regardless.
	ErrVerifyConflict = errors.New("orchestrator: verified and pr opened, but the task had already moved on")

	// ErrMergeConflict means the merge succeeded at the provider but the task had
	// already moved on, so the completion could not be recorded.
	ErrMergeConflict = errors.New("orchestrator: merged, but the task had already moved on")

	errSignatureMismatch = errors.New("orchestrator: webhook signature mismatch")
	errSignatureMissing  = errors.New("orchestrator: webhook signature missing")
)

// jobPhaseRun is the rev-21 constant phase (one job per task; master-plan §Job).
const jobPhaseRun = "run"

// IngestResult reports the outcome of a task-ingestion request.
type IngestResult struct {
	Created bool // false when an existing task was found and not re-run
	TaskID  uuid.UUID
	JobID   uuid.UUID // zero when Created is false
	Branch  string
}

// BudgetHalt records a task the cost cap just halted: its accumulated spend and
// the effective cap it crossed (project override or the global default). The
// reconcile loop audits + notifies from these (B5).
type BudgetHalt struct {
	TaskID   uuid.UUID
	SpendUSD float64
	CapUSD   float64
}

// ReconcileRow is the latest job for a non-terminal task, joined with the task
// status — the input to the reconcile decision (reconcile.go).
type ReconcileRow struct {
	TaskID     uuid.UUID
	TaskStatus string
	JobID      uuid.UUID
	JobStatus  string
	ResultCode string // "" when the job hasn't written a terminal result_code
	Attempt    int
	Namespace  string // Kubernetes namespace that owns the worker Job
	// VerifyGated is the project's verify_gated flag (H2): true → a human must
	// provision the resource + click Verify (Tier 1); NULL/false → the reconciler
	// auto-enqueues the verify Job (Tier 2). NULL when the project has no gate.
	VerifyGated sql.NullBool
	// RequirePRApproval is the project's require_pr_approval override (B5). The
	// reconciler resolves it against the global default (GlobalRequirePRApproval)
	// to decide, after a verification passes, whether to open the PR directly or
	// park for human approval. NULL → use the global default.
	RequirePRApproval sql.NullBool
	// Review settings from the project/task row (migration 000014). Zero values
	// (review disabled) preserve the pre-review lifecycle for existing tests and
	// projects.
	ReviewEnabled         bool
	AutoMerge             bool
	MinReviewConfidence   float64
	RequiredChecks        string
	AllowUnprotectedMerge bool
	ReviewRounds          int
	CorrectionRounds      int
}

// TaskReview is one durable reviewer verdict for an exact PR head/base pair.
type TaskReview struct {
	ID                    uuid.UUID
	TaskID                uuid.UUID
	JobID                 uuid.UUID
	Repository            string
	PullRequest           int
	HeadSHA               string
	BaseSHA               string
	BaseRef               string
	Decision              string
	Risk                  string
	Confidence            float64
	Summary               string
	FindingsJSON          []byte
	ProviderReviewID      sql.NullInt64
	ProviderReviewerID    sql.NullInt64
	ProviderReviewerLogin sql.NullString
	ProviderReviewState   sql.NullString
	CreatedAt             time.Time
}

// Store is the orchestrator's Postgres surface: project lookup, task+job
// ingestion, and the reconcile read/writes. Interface-shaped so the HTTP and
// reconcile logic unit-test against an in-memory fake and run against real
// Postgres behind the integration tag.
type Store interface {
	// ProjectByRepo resolves a projects row by repo_full_name, or
	// ErrProjectNotFound.
	ProjectByRepo(ctx context.Context, repoFullName string) (Project, error)

	// ListProjects returns every onboarded project — the set the polling
	// ingestor (B8b) sweeps for labeled issues each tick.
	ListProjects(ctx context.Context) ([]Project, error)

	// CreateTask ingests a task for (project, issue). When no task exists it
	// inserts the task (queued) and its single job (queued, phase 'run',
	// attempt 1, the given runtimeType) in one transaction. When a task already
	// exists: force=false returns Created=false (idempotent webhook redelivery);
	// force=true resets the task to queued and enqueues a fresh job (manual
	// re-run).
	CreateTask(ctx context.Context, p Project, issue IssueRef, branch, runtimeType string, force bool) (IngestResult, error)

	// Reconcilable returns, for each non-terminal task, its latest job joined
	// with the task status (DISTINCT ON task, newest job first), up to limit.
	Reconcilable(ctx context.Context, limit int) ([]ReconcileRow, error)

	// MarkTaskInProgress moves a queued task to in_progress and stamps
	// started_at. No-op (zero rows) if the task already advanced.
	MarkTaskInProgress(ctx context.Context, taskID uuid.UUID) error

	// CompleteTask writes a terminal task status (completed | blocked |
	// halted_budget | cancelled) and stamps completed_at. It is a no-op if the
	// task is already completed or cancelled, so a stale/duplicate interactive
	// "cancel" can't clobber a task that already finished (the reconciler only
	// ever calls this on non-terminal tasks, so the guard is invisible to it).
	CompleteTask(ctx context.Context, taskID uuid.UUID, status string) error

	// MarkJobFailed records a Kubernetes-observed terminal failure for a job
	// that never wrote its own result_code. The update is guarded by the live
	// fleet epoch and leaves unresolved dispatch intents untouched.
	MarkJobFailed(ctx context.Context, jobID uuid.UUID) (bool, error)

	// ReopenTask re-queues a terminal task and enqueues a fresh job (reusing the
	// task's stored branch and the latest job's runtime_type) — the "Resume
	// anyway" recovery path (master-plan §"Recovery path"). reopened is false
	// (and jobID zero) when the task is not in a resumable state (still queued or
	// in_progress), so a double-click can't double-run it.
	ReopenTask(ctx context.Context, taskID uuid.UUID) (jobID uuid.UUID, reopened bool, err error)

	// HaltOverBudgetTasks sets halt_requested on every in_progress task whose
	// accumulated session_usage cost has reached its effective cap — the
	// project's task_budget_usd override, else globalCapUSD. A globalCapUSD of 0
	// disables the global default (tasks under projects with no override are not
	// capped). Already-halted tasks are skipped (idempotent). It returns the
	// tasks it halted so the caller can audit + notify; the existing
	// cooperative-halt → halted_budget → approval chain does the rest (B5).
	HaltOverBudgetTasks(ctx context.Context, globalCapUSD float64) ([]BudgetHalt, error)

	// PendingPR reads the deferred OpenPR request a worker persisted when it
	// gated the PR for approval (B5), but ONLY when the task is in
	// waiting_on_approval with a non-null pending_pr — so a stale/duplicate
	// approval for a task that already moved on (or was never gated) is a no-op
	// (ok=false), not a spurious PR. ErrTaskNotFound if the task doesn't exist.
	PendingPR(ctx context.Context, taskID uuid.UUID) (req worker.PendingPR, ok bool, err error)

	// CompletePRApproval finalizes an approved PR gate: it marks the task
	// completed and clears pending_pr, guarded on the current status being
	// waiting_on_approval so a double-click (after the PR already opened) is a
	// no-op. Called after the orchestrator successfully opened the PR.
	CompletePRApproval(ctx context.Context, taskID uuid.UUID) error

	// RejectPRApproval rejects a gated PR: it cancels the task and clears
	// pending_pr (the pushed branch is left on the Git host for inspection),
	// guarded on waiting_on_approval. The reverse decision to CompletePRApproval.
	RejectPRApproval(ctx context.Context, taskID uuid.UUID) error

	// EnqueueVerifyJob enqueues an external-resource verification Job for a task
	// whose PR is held by the verify gate (H2): it sets the task in_progress
	// (preserving its pending_pr + started_at — the branch stays pushed) and
	// inserts a kind='verify' job reusing the latest job's runtime_type. It is the
	// shared mechanism behind the reconciler's Tier-2 auto-enqueue (task already
	// in_progress) and the operator's Tier-1 Verify decision (task parked at
	// awaiting_verification). enqueued is false (jobID zero) when the task is not in
	// a verify-gate state, so a double-click / duplicate pass can't double-enqueue.
	EnqueueVerifyJob(ctx context.Context, taskID uuid.UUID) (jobID uuid.UUID, enqueued bool, err error)

	// ReadPendingPR reads the deferred OpenPR request a worker persisted, for a
	// task whose PR is held by the verify gate (in_progress during the verify Job,
	// or awaiting_verification when parked — H2). Unlike PendingPR (guarded on
	// waiting_on_approval for the B5 approval path) this serves the verify path; ok
	// is false when the task isn't in a verify-gate state or has no pending_pr.
	ReadPendingPR(ctx context.Context, taskID uuid.UUID) (req worker.PendingPR, ok bool, err error)

	// CompleteVerifiedTask marks a verified task completed and clears pending_pr,
	// guarded on the task being in a verify-gate state (in_progress / awaiting_
	// verification). Called by the reconciler after a verify_passed with no PR
	// approval gate, and by the operator's Skip decision, once the PR is open.
	CompleteVerifiedTask(ctx context.Context, taskID uuid.UUID) error

	// CancelVerifyGate abandons a task parked at the verify gate: it cancels the
	// task and clears pending_pr, leaving the pushed branch on the Git host for
	// inspection. The verify-gate analog of RejectPRApproval (B5) — the escape
	// hatch for a Tier-1 task whose external resource can't be provisioned and
	// whose PR the operator does not want to open. Guarded on awaiting_verification
	// so a stale click can't clobber a task that already moved on.
	CancelVerifyGate(ctx context.Context, taskID uuid.UUID) error

	// AppendAudit writes an audit_events row (lifecycle transitions, ingestion).
	AppendAudit(ctx context.Context, taskID uuid.UUID, actor, action string, payload []byte) error

	// EnqueueReviewJob enqueues a fresh-context kind='review' Job after a run
	// completed and a PR exists. parentJobID identifies the completed run/verify
	// job so duplicate reconcile passes cannot enqueue two reviews for it.
	EnqueueReviewJob(ctx context.Context, taskID, parentJobID uuid.UUID) (jobID uuid.UUID, enqueued bool, err error)

	// EnqueueReviewFixJob turns a review_changes_requested verdict into a bounded
	// correction run, copying the reviewer feedback into tasks.review_feedback.
	// enqueued is false when no review/correction budget remains.
	EnqueueReviewFixJob(ctx context.Context, taskID, reviewJobID uuid.UUID) (jobID uuid.UUID, enqueued bool, err error)

	// ReadTaskReview reads the verdict recorded by one review Job.
	ReadTaskReview(ctx context.Context, taskID, reviewJobID uuid.UUID) (TaskReview, bool, error)

	// CompleteMergedTask records the merged commit and completes the task.
	CompleteMergedTask(ctx context.Context, taskID uuid.UUID, mergedSHA string) error
}

// PGStore is the database/sql + lib/pq implementation of Store.
type PGStore struct {
	db *sql.DB
}

var _ Store = (*PGStore)(nil)

// NewPGStore wraps an open *sql.DB (caller owns it).
func NewPGStore(db *sql.DB) *PGStore { return &PGStore{db: db} }

func (p *PGStore) ProjectByRepo(ctx context.Context, repoFullName string) (Project, error) {
	var proj Project
	var trigger sql.NullString
	err := p.db.QueryRowContext(ctx,
		`SELECT id, repo_full_name, namespace, trigger_label
		   FROM projects WHERE repo_full_name = $1 AND factory_project_key IS NULL`, repoFullName).
		Scan(&proj.ID, &proj.RepoFullName, &proj.Namespace, &trigger)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, ErrProjectNotFound
	}
	if err != nil {
		return Project{}, fmt.Errorf("orchestrator: project by repo: %w", err)
	}
	proj.TriggerLabel = trigger.String
	if proj.TriggerLabel == "" {
		proj.TriggerLabel = DefaultTriggerLabel
	}
	return proj, nil
}

func (p *PGStore) ListProjects(ctx context.Context) ([]Project, error) {
	rows, err := p.db.QueryContext(ctx,
		`SELECT id, repo_full_name, namespace, trigger_label FROM projects WHERE factory_project_key IS NULL ORDER BY repo_full_name`)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: list projects: %w", err)
	}
	defer rows.Close()

	var out []Project
	for rows.Next() {
		var proj Project
		var trigger sql.NullString
		if err := rows.Scan(&proj.ID, &proj.RepoFullName, &proj.Namespace, &trigger); err != nil {
			return nil, fmt.Errorf("orchestrator: scan project: %w", err)
		}
		proj.TriggerLabel = trigger.String
		if proj.TriggerLabel == "" {
			proj.TriggerLabel = DefaultTriggerLabel
		}
		out = append(out, proj)
	}
	return out, rows.Err()
}

func (p *PGStore) CreateTask(ctx context.Context, proj Project, issue IssueRef, branch, runtimeType string, force bool) (IngestResult, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return IngestResult{}, fmt.Errorf("orchestrator: begin ingest tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSafety(ctx, tx); err != nil {
		return IngestResult{}, err
	}

	// Lock the existing task row (if any) so two concurrent deliveries for the
	// same issue can't both insert.
	var taskID uuid.UUID
	var status, existingBranch string
	err = tx.QueryRowContext(ctx,
		`SELECT id, status, branch_name FROM tasks
		  WHERE project_id = $1 AND issue_number = $2 FOR UPDATE`,
		proj.ID, issue.Number).Scan(&taskID, &status, &existingBranch)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// New task.
		taskID, err = uuid.NewV7()
		if err != nil {
			return IngestResult{}, fmt.Errorf("orchestrator: uuid: %w", err)
		}
		if _, err = tx.ExecContext(ctx,
			`INSERT INTO tasks (id, project_id, issue_number, branch_name, status, current_phase)
			 VALUES ($1, $2, $3, $4, 'queued', NULL)`,
			taskID, proj.ID, issue.Number, branch); err != nil {
			return IngestResult{}, fmt.Errorf("orchestrator: insert task: %w", err)
		}
	case err != nil:
		return IngestResult{}, fmt.Errorf("orchestrator: lock task: %w", err)
	default:
		// Existing task.
		if !force {
			if err := tx.Commit(); err != nil {
				return IngestResult{}, fmt.Errorf("orchestrator: commit (existing): %w", err)
			}
			return IngestResult{Created: false, TaskID: taskID, Branch: branch}, nil
		}
		// Force re-run: reset the task to queued and enqueue a new job. The
		// prior job(s) remain as immutable history, and the branch is preserved.
		// halt_requested is cleared: a re-run consumes any prior halt, else the
		// fresh job's worker would re-halt immediately on the stale flag (B5).
		if _, err = tx.ExecContext(ctx,
			`UPDATE tasks SET status = 'queued', started_at = NULL, completed_at = NULL,
			        halt_requested = false, pending_pr = NULL
			  WHERE id = $1`, taskID); err != nil {
			return IngestResult{}, fmt.Errorf("orchestrator: reset task: %w", err)
		}
		branch = existingBranch
	}

	jobID, err := uuid.NewV7()
	if err != nil {
		return IngestResult{}, fmt.Errorf("orchestrator: uuid: %w", err)
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO jobs (id, task_id, phase, attempt, status, runtime_type)
		 VALUES ($1, $2, $3, 1, 'queued', $4)`,
		jobID, taskID, jobPhaseRun, runtimeType); err != nil {
		return IngestResult{}, fmt.Errorf("orchestrator: insert job: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return IngestResult{}, fmt.Errorf("orchestrator: commit ingest: %w", err)
	}
	return IngestResult{Created: true, TaskID: taskID, JobID: jobID, Branch: branch}, nil
}

func (p *PGStore) Reconcilable(ctx context.Context, limit int) ([]ReconcileRow, error) {
	rows, err := p.db.QueryContext(ctx,
		`SELECT DISTINCT ON (t.id)
		        t.id, t.status, j.id, j.status, COALESCE(j.result_code, ''), j.attempt,
		        pr.namespace,
		        pr.verify_gated, pr.require_pr_approval,
		        COALESCE(pr.review_enabled, false), COALESCE(pr.auto_merge, false),
		        COALESCE(pr.min_review_confidence, 0.8), COALESCE(pr.required_checks, ''),
		        COALESCE(pr.allow_unprotected_merge, false), t.review_rounds, t.correction_rounds
		   FROM tasks t
		   JOIN jobs j ON j.task_id = t.id
		   JOIN projects pr ON pr.id = t.project_id
		  WHERE t.status IN ('queued', 'in_progress')
		  ORDER BY t.id, j.created_at DESC, j.id DESC
		  LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: reconcilable: %w", err)
	}
	defer rows.Close()

	var out []ReconcileRow
	for rows.Next() {
		var r ReconcileRow
		if err := rows.Scan(&r.TaskID, &r.TaskStatus, &r.JobID, &r.JobStatus, &r.ResultCode, &r.Attempt,
			&r.Namespace,
			&r.VerifyGated, &r.RequirePRApproval,
			&r.ReviewEnabled, &r.AutoMerge, &r.MinReviewConfidence, &r.RequiredChecks,
			&r.AllowUnprotectedMerge, &r.ReviewRounds, &r.CorrectionRounds); err != nil {
			return nil, fmt.Errorf("orchestrator: scan reconcilable: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (p *PGStore) MarkTaskInProgress(ctx context.Context, taskID uuid.UUID) error {
	_, err := p.db.ExecContext(ctx,
		`UPDATE tasks SET status = 'in_progress', started_at = COALESCE(started_at, now())
		  WHERE id = $1 AND status = 'queued'`, taskID)
	if err != nil {
		return fmt.Errorf("orchestrator: mark in_progress: %w", err)
	}
	return nil
}

func (p *PGStore) CompleteTask(ctx context.Context, taskID uuid.UUID, status string) error {
	// The status guard makes an interactive "cancel" idempotent and prevents it
	// from overwriting a task that already reached a terminal completed/cancelled
	// state (e.g. a stale Cancel button clicked after the task completed). It also
	// excludes waiting_on_approval: a task parked for PR approval (B5) moves only
	// via the Approve/Reject path (CompletePRApproval/RejectPRApproval), so a
	// stray recovery "cancel" can't half-cancel it and orphan its pending_pr.
	// awaiting_verification is excluded for the same reason (H2): a task parked at
	// the verify gate also carries a pending_pr and moves only via Verify/Skip or
	// the verify-Job result. (Setting status TO either parked state is unaffected —
	// those transition from in_progress, which is not in the guard set.)
	_, err := p.db.ExecContext(ctx,
		`UPDATE tasks SET status = $2, completed_at = now()
		  WHERE id = $1 AND status NOT IN ('completed', 'cancelled', 'waiting_on_approval', 'awaiting_verification')`,
		taskID, status)
	if err != nil {
		return fmt.Errorf("orchestrator: complete task: %w", err)
	}
	return nil
}

func (p *PGStore) MarkJobFailed(ctx context.Context, jobID uuid.UUID) (bool, error) {
	result, err := p.db.ExecContext(ctx,
		`UPDATE jobs SET status = 'failed', result_code = 'infra_error', completed_at = now()
		  WHERE id = $1 AND status IN ('leased', 'running') AND result_code IS NULL
		    AND NOT EXISTS (SELECT 1 FROM fleet_dispatch_intents intent
		                     WHERE intent.job_id = jobs.id AND intent.resolved_at IS NULL)
		    AND safety_epoch = (SELECT epoch FROM fleet_safety WHERE singleton=true AND NOT stopped)`,
		jobID)
	if err != nil {
		return false, fmt.Errorf("orchestrator: mark job failed: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("orchestrator: mark job failed: %w", err)
	}
	return n > 0, nil
}

// resumableStatuses are the task states "Resume anyway" may re-open. A task
// still queued or in_progress is already (about to be) running, so reopening it
// would risk a concurrent duplicate job.
var resumableStatuses = map[string]bool{
	"blocked":       true,
	"halted_budget": true,
	"cancelled":     true,
	"completed":     true,
}

func (p *PGStore) ReopenTask(ctx context.Context, taskID uuid.UUID) (uuid.UUID, bool, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: begin reopen tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSafety(ctx, tx); err != nil {
		return uuid.UUID{}, false, err
	}

	var status string
	err = tx.QueryRowContext(ctx,
		`SELECT status FROM tasks WHERE id = $1 FOR UPDATE`, taskID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: reopen: %w", ErrTaskNotFound)
	}
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: lock task: %w", err)
	}
	if !resumableStatuses[status] {
		return uuid.UUID{}, false, nil // not resumable — no-op
	}

	// Reuse the latest job's runtime_type so the re-run matches what ran before.
	runtimeType := "stub"
	var rt sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT runtime_type FROM jobs WHERE task_id = $1 ORDER BY created_at DESC LIMIT 1`,
		taskID).Scan(&rt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: latest runtime_type: %w", err)
	}
	if rt.Valid && rt.String != "" {
		runtimeType = rt.String
	}

	// Clear halt_requested on reopen: "Resume" must actually resume. A task
	// halted by the cost cap (or any halt) carries halt_requested=true; without
	// resetting it the reopened job's worker re-halts within one poll (B5).
	if _, err = tx.ExecContext(ctx,
		`UPDATE tasks SET status = 'queued', started_at = NULL, completed_at = NULL,
		        halt_requested = false, pending_pr = NULL
		  WHERE id = $1`, taskID); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: reset task: %w", err)
	}

	jobID, err := uuid.NewV7()
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: uuid: %w", err)
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO jobs (id, task_id, phase, attempt, status, runtime_type)
		 VALUES ($1, $2, $3, 1, 'queued', $4)`,
		jobID, taskID, jobPhaseRun, runtimeType); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: insert reopen job: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: commit reopen: %w", err)
	}
	return jobID, true, nil
}

func (p *PGStore) HaltOverBudgetTasks(ctx context.Context, globalCapUSD float64) ([]BudgetHalt, error) {
	// spend = per-task total of session_usage.cost_usd
	// (session_usage → sessions → jobs → task). Tasks with no usage rows never
	// appear (inner joins) — they have spent nothing, so they can't be over cap.
	// The effective cap is COALESCE(project override, global). NULLIF(global, 0)
	// makes a global of 0 behave as "no global default", so a task whose project
	// sets no override is left uncapped rather than halted at $0.
	rows, err := p.db.QueryContext(ctx,
		`WITH spend AS (
		     SELECT j.task_id, COALESCE(SUM(su.cost_usd), 0)::float8 AS total
		       FROM jobs j
		       JOIN sessions s ON s.job_id = j.id
		       JOIN session_usage su ON su.session_id = s.id
		      GROUP BY j.task_id
		 )
		 UPDATE tasks t
		    SET halt_requested = true
		   FROM projects p, spend sp
		  WHERE t.project_id = p.id
		    AND sp.task_id = t.id
		    AND t.status = 'in_progress'
		    AND t.halt_requested = false
		    AND COALESCE(p.task_budget_usd, NULLIF($1, 0)) IS NOT NULL
		    AND sp.total >= COALESCE(p.task_budget_usd, $1)
		    -- Only halt a task whose work is still in flight. A task that already
		    -- finished (job terminal) but isn't yet reconciled to a terminal task
		    -- status this tick must not get a spurious budget halt + notification.
		    AND EXISTS (
		        SELECT 1 FROM jobs j
		         WHERE j.task_id = t.id
		           AND j.status IN ('queued', 'leased', 'running')
		    )
		  RETURNING t.id, sp.total, COALESCE(p.task_budget_usd, $1)::float8`,
		globalCapUSD)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: halt over-budget tasks: %w", err)
	}
	defer rows.Close()

	var out []BudgetHalt
	for rows.Next() {
		var h BudgetHalt
		if err := rows.Scan(&h.TaskID, &h.SpendUSD, &h.CapUSD); err != nil {
			return nil, fmt.Errorf("orchestrator: scan budget halt: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (p *PGStore) PendingPR(ctx context.Context, taskID uuid.UUID) (worker.PendingPR, bool, error) {
	var raw []byte
	var status string
	err := p.db.QueryRowContext(ctx,
		`SELECT status, pending_pr FROM tasks WHERE id = $1`, taskID).Scan(&status, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return worker.PendingPR{}, false, fmt.Errorf("orchestrator: pending pr: %w", ErrTaskNotFound)
	}
	if err != nil {
		return worker.PendingPR{}, false, fmt.Errorf("orchestrator: pending pr: %w", err)
	}
	// Only a task actually parked awaiting approval with a stored request is
	// actionable; anything else (already moved on, never gated) is a benign no-op.
	if status != taskStatusWaitingApproval || len(raw) == 0 {
		return worker.PendingPR{}, false, nil
	}
	var req worker.PendingPR
	if err := json.Unmarshal(raw, &req); err != nil {
		return worker.PendingPR{}, false, fmt.Errorf("orchestrator: decode pending pr: %w", err)
	}
	return req, true, nil
}

func (p *PGStore) CompletePRApproval(ctx context.Context, taskID uuid.UUID) error {
	res, err := p.db.ExecContext(ctx,
		`UPDATE tasks SET status = 'completed', pending_pr = NULL, completed_at = now()
		  WHERE id = $1 AND status = $2`, taskID, taskStatusWaitingApproval)
	if err != nil {
		return fmt.Errorf("orchestrator: complete pr approval: %w", err)
	}
	// Zero rows means the task left waiting_on_approval between the PendingPR read
	// and now (a concurrent reject/cancel/re-run). The PR has already been opened,
	// so surface this as a conflict — the caller has audited the open and can tell
	// the operator the status wasn't changed, rather than silently reporting a
	// clean completion that didn't happen (B5).
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrPRApprovalConflict
	}
	return nil
}

func (p *PGStore) RejectPRApproval(ctx context.Context, taskID uuid.UUID) error {
	_, err := p.db.ExecContext(ctx,
		`UPDATE tasks SET status = 'cancelled', pending_pr = NULL, completed_at = now()
		  WHERE id = $1 AND status = $2`, taskID, taskStatusWaitingApproval)
	if err != nil {
		return fmt.Errorf("orchestrator: reject pr approval: %w", err)
	}
	return nil
}

func (p *PGStore) CancelVerifyGate(ctx context.Context, taskID uuid.UUID) error {
	// Mirrors RejectPRApproval, guarded on awaiting_verification: cancel the parked
	// task and clear pending_pr; the pushed branch is left on the Git host.
	_, err := p.db.ExecContext(ctx,
		`UPDATE tasks SET status = 'cancelled', pending_pr = NULL, completed_at = now()
		  WHERE id = $1 AND status = $2`, taskID, taskStatusAwaitingVerification)
	if err != nil {
		return fmt.Errorf("orchestrator: cancel verify gate: %w", err)
	}
	return nil
}

func (p *PGStore) EnqueueVerifyJob(ctx context.Context, taskID uuid.UUID) (uuid.UUID, bool, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: begin enqueue-verify tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSafety(ctx, tx); err != nil {
		return uuid.UUID{}, false, err
	}

	var status string
	err = tx.QueryRowContext(ctx,
		`SELECT status FROM tasks WHERE id = $1 FOR UPDATE`, taskID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: enqueue verify: %w", ErrTaskNotFound)
	}
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: lock task: %w", err)
	}
	if status != "in_progress" && status != taskStatusAwaitingVerification {
		return uuid.UUID{}, false, nil // not in a verify-gate state — no-op
	}

	// Reuse the latest job's runtime_type so the verify Job matches the project's
	// runtime, like ReopenTask. The verify worker only runs VERIFY_COMMAND, but
	// keeping it consistent avoids surprises.
	runtimeType := "stub"
	var rt sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT runtime_type FROM jobs WHERE task_id = $1 ORDER BY created_at DESC LIMIT 1`,
		taskID).Scan(&rt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: latest runtime_type: %w", err)
	}
	if rt.Valid && rt.String != "" {
		runtimeType = rt.String
	}

	// Keep the task in_progress so the reconciler observes the verify Job's result
	// next pass (Tier 1 transitions awaiting_verification → in_progress here). The
	// branch + pending_pr are deliberately PRESERVED — unlike ReopenTask, which
	// resets them: the verify gate opens that same held PR once verification passes.
	if _, err = tx.ExecContext(ctx,
		`UPDATE tasks SET status = 'in_progress', started_at = COALESCE(started_at, now())
		  WHERE id = $1`, taskID); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: set in_progress: %w", err)
	}

	jobID, err := uuid.NewV7()
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: uuid: %w", err)
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO jobs (id, task_id, phase, attempt, status, runtime_type, kind)
		 VALUES ($1, $2, $3, 1, 'queued', $4, 'verify')`,
		jobID, taskID, jobPhaseRun, runtimeType); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: insert verify job: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: commit enqueue-verify: %w", err)
	}
	return jobID, true, nil
}

func (p *PGStore) ReadPendingPR(ctx context.Context, taskID uuid.UUID) (worker.PendingPR, bool, error) {
	var raw []byte
	var status string
	err := p.db.QueryRowContext(ctx,
		`SELECT status, pending_pr FROM tasks WHERE id = $1`, taskID).Scan(&status, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return worker.PendingPR{}, false, fmt.Errorf("orchestrator: read pending pr: %w", ErrTaskNotFound)
	}
	if err != nil {
		return worker.PendingPR{}, false, fmt.Errorf("orchestrator: read pending pr: %w", err)
	}
	// Only a task whose PR is held by the verify gate is actionable here; anything
	// else (already moved on, never gated) is a benign no-op.
	if (status != "in_progress" && status != taskStatusAwaitingVerification) || len(raw) == 0 {
		return worker.PendingPR{}, false, nil
	}
	var req worker.PendingPR
	if err := json.Unmarshal(raw, &req); err != nil {
		return worker.PendingPR{}, false, fmt.Errorf("orchestrator: decode pending pr: %w", err)
	}
	return req, true, nil
}

func (p *PGStore) CompleteVerifiedTask(ctx context.Context, taskID uuid.UUID) error {
	res, err := p.db.ExecContext(ctx,
		`UPDATE tasks SET status = 'completed', pending_pr = NULL, completed_at = now()
		  WHERE id = $1 AND status IN ('in_progress', 'awaiting_verification')`, taskID)
	if err != nil {
		return fmt.Errorf("orchestrator: complete verified task: %w", err)
	}
	// Zero rows means the task left in_progress/awaiting_verification between the
	// pending-PR read and now (a concurrent Skip, or the reconciler and an operator
	// Skip racing on verify_passed). The PR has already been opened, so surface a
	// conflict — the caller has audited the open and can report honestly rather than
	// claiming a clean completion that didn't happen. Mirrors ErrPRApprovalConflict.
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrVerifyConflict
	}
	return nil
}

func (p *PGStore) AppendAudit(ctx context.Context, taskID uuid.UUID, actor, action string, payload []byte) error {
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("orchestrator: uuid: %w", err)
	}
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	_, err = p.db.ExecContext(ctx,
		`INSERT INTO audit_events (id, task_id, actor, action, payload_jsonb)
		 VALUES ($1, $2, $3, $4, $5)`,
		id, taskID, actor, action, payload)
	if err != nil {
		return fmt.Errorf("orchestrator: append audit: %w", err)
	}
	return nil
}

func (p *PGStore) EnqueueReviewJob(ctx context.Context, taskID, parentJobID uuid.UUID) (uuid.UUID, bool, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: begin enqueue-review tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSafety(ctx, tx); err != nil {
		return uuid.UUID{}, false, err
	}

	var status string
	var reviewEnabled bool
	var rounds int
	err = tx.QueryRowContext(ctx,
		`SELECT t.status, COALESCE(p.review_enabled, false), t.review_rounds
		   FROM tasks t JOIN projects p ON p.id = t.project_id
		  WHERE t.id = $1 FOR UPDATE OF t`, taskID).Scan(&status, &reviewEnabled, &rounds)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: enqueue review: %w", ErrTaskNotFound)
	}
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: lock task for review: %w", err)
	}
	if !reviewEnabled || status != "in_progress" || rounds >= 2 {
		return uuid.UUID{}, false, nil
	}

	if parentJobID != uuid.Nil {
		var latest uuid.UUID
		err = tx.QueryRowContext(ctx,
			`SELECT id FROM jobs WHERE task_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`,
			taskID).Scan(&latest)
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.UUID{}, false, nil
		}
		if err != nil {
			return uuid.UUID{}, false, fmt.Errorf("orchestrator: latest job for review: %w", err)
		}
		if latest != parentJobID {
			return uuid.UUID{}, false, nil
		}
		var already bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM jobs WHERE task_id=$1 AND kind='review' AND parent_job_id=$2)`,
			taskID, parentJobID).Scan(&already); err != nil {
			return uuid.UUID{}, false, fmt.Errorf("orchestrator: check existing review job: %w", err)
		}
		if already {
			return uuid.UUID{}, false, nil
		}
	}

	runtimeType := "stub"
	var rt sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT runtime_type FROM jobs WHERE task_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`,
		taskID).Scan(&rt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: latest runtime_type for review: %w", err)
	}
	if rt.Valid && rt.String != "" {
		runtimeType = rt.String
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET review_rounds = review_rounds + 1, pending_pr = NULL,
		        status = 'in_progress', started_at = COALESCE(started_at, now())
		  WHERE id = $1`, taskID); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: advance review round: %w", err)
	}
	jobID, err := uuid.NewV7()
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: uuid: %w", err)
	}
	var parent any
	if parentJobID != uuid.Nil {
		parent = parentJobID
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO jobs (id, task_id, parent_job_id, phase, attempt, status, runtime_type, kind)
		 VALUES ($1, $2, $3, $4, 1, 'queued', $5, 'review')`,
		jobID, taskID, parent, jobPhaseRun, runtimeType); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: insert review job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: commit enqueue review: %w", err)
	}
	return jobID, true, nil
}

func (p *PGStore) EnqueueReviewFixJob(ctx context.Context, taskID, reviewJobID uuid.UUID) (uuid.UUID, bool, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: begin enqueue-review-fix tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSafety(ctx, tx); err != nil {
		return uuid.UUID{}, false, err
	}
	var status string
	var reviewEnabled bool
	var reviewRounds, correctionRounds int
	err = tx.QueryRowContext(ctx,
		`SELECT t.status, COALESCE(p.review_enabled, false), t.review_rounds, t.correction_rounds
		   FROM tasks t JOIN projects p ON p.id = t.project_id
		  WHERE t.id = $1 FOR UPDATE OF t`, taskID).Scan(&status, &reviewEnabled, &reviewRounds, &correctionRounds)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: enqueue review fix: %w", ErrTaskNotFound)
	}
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: lock task for review fix: %w", err)
	}
	if !reviewEnabled || status != "in_progress" || reviewRounds >= 2 || correctionRounds >= 2 {
		return uuid.UUID{}, false, nil
	}
	var decision, summary string
	var findings []byte
	err = tx.QueryRowContext(ctx,
		`SELECT decision, summary, findings FROM task_reviews
		  WHERE task_id = $1 AND job_id = $2`, taskID, reviewJobID).Scan(&decision, &summary, &findings)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, nil
	}
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: read review for fix: %w", err)
	}
	if decision != "request_changes" {
		return uuid.UUID{}, false, nil
	}
	feedback := formatReviewFeedback(summary, findings)
	feedbackJSON, err := json.Marshal(map[string]string{"text": feedback})
	if err != nil {
		return uuid.UUID{}, false, err
	}
	runtimeType := "stub"
	var rt sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT runtime_type FROM jobs WHERE task_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`,
		taskID).Scan(&rt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: latest runtime_type for fix: %w", err)
	}
	if rt.Valid && rt.String != "" {
		runtimeType = rt.String
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET correction_rounds = correction_rounds + 1, review_feedback = $2::jsonb,
		        started_at = COALESCE(started_at, now())
		  WHERE id = $1`, taskID, string(feedbackJSON)); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: store review feedback: %w", err)
	}
	jobID, err := uuid.NewV7()
	if err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: uuid: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO jobs (id, task_id, parent_job_id, phase, attempt, status, runtime_type, kind)
		 VALUES ($1, $2, $3, $4, 1, 'queued', $5, 'run')`,
		jobID, taskID, reviewJobID, jobPhaseRun, runtimeType); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: insert review fix job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return uuid.UUID{}, false, fmt.Errorf("orchestrator: commit review fix: %w", err)
	}
	return jobID, true, nil
}

func (p *PGStore) ReadTaskReview(ctx context.Context, taskID, reviewJobID uuid.UUID) (TaskReview, bool, error) {
	var r TaskReview
	err := p.db.QueryRowContext(ctx,
		`SELECT id, task_id, job_id, repository, pull_request, head_sha, base_sha, base_ref,
		        decision, risk, confidence, summary, findings,
		        provider_review_id, provider_reviewer_id, provider_reviewer_login, provider_review_state,
		        created_at
		   FROM task_reviews WHERE task_id = $1 AND job_id = $2`,
		taskID, reviewJobID).Scan(&r.ID, &r.TaskID, &r.JobID, &r.Repository, &r.PullRequest,
		&r.HeadSHA, &r.BaseSHA, &r.BaseRef, &r.Decision, &r.Risk, &r.Confidence, &r.Summary, &r.FindingsJSON,
		&r.ProviderReviewID, &r.ProviderReviewerID, &r.ProviderReviewerLogin, &r.ProviderReviewState, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskReview{}, false, nil
	}
	if err != nil {
		return TaskReview{}, false, fmt.Errorf("orchestrator: read task review: %w", err)
	}
	return r, true, nil
}

func (p *PGStore) CompleteMergedTask(ctx context.Context, taskID uuid.UUID, mergedSHA string) error {
	res, err := p.db.ExecContext(ctx,
		`UPDATE tasks SET status = 'completed', merged_sha = $2, merged_at = COALESCE(merged_at, now()),
		        completed_at = COALESCE(completed_at, now())
		  WHERE id = $1 AND status NOT IN ('completed', 'cancelled')`, taskID, mergedSHA)
	if err != nil {
		return fmt.Errorf("orchestrator: complete merged task: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var status string
		var sha sql.NullString
		err := p.db.QueryRowContext(ctx, `SELECT status, merged_sha FROM tasks WHERE id=$1`, taskID).Scan(&status, &sha)
		if err == nil && status == "completed" && sha.Valid && sha.String == mergedSHA {
			return nil
		}
		return ErrMergeConflict
	}
	return nil
}
