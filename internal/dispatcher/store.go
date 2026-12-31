// Package dispatcher is the long-lived job pump (a Deployment): it leases
// queued jobs from Postgres with SELECT ... FOR UPDATE SKIP LOCKED, creates one
// Kubernetes Job per leased job from the worker template, and performs the
// single infra-error re-create that is the only dispatcher-side retry (rev 21,
// master-plan §"Queue and workflow engine" + §"Self-correction loop").
//
// Boundary with the orchestrator: the dispatcher only ever touches `jobs` + the
// K8s API. Task lifecycle is the orchestrator's; the dispatcher never writes a
// `tasks` row.
package dispatcher

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/safety"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

// jobPhaseRun mirrors the rev-21 constant phase (one job per task).
const jobPhaseRun = "run"

// JobContext is everything the dispatcher needs to render and create one worker
// Job: the job/task identity plus the task branch and project routing.
type JobContext struct {
	SafetyEpoch  int64
	SmokeGrant   *safety.Grant
	BrokerURL    string
	JobID        uuid.UUID
	TaskID       uuid.UUID
	Attempt      int
	Branch       string
	IssueNumber  int
	RepoFullName string // "owner/name"
	Namespace    string
	// FactorySmoke pins the actual rendered worker to the controlled stub
	// adapter. The database runtime_type alone does not select worker behavior.
	FactorySmoke bool
	// WorkerImage and CheckCommands are the per-project toolchain overrides
	// (B8c, projects.worker_image / projects.check_commands). Empty means "use
	// the dispatcher's global default" — the Renderer applies the fallback.
	WorkerImage   string
	CheckCommands string
	// AcceptanceCommands is the per-project acceptance gate
	// (projects.acceptance_checks): a human-defined final check the agent can't
	// satisfy by editing its own tests, run after CheckCommands pass. Empty
	// means no acceptance gate.
	AcceptanceCommands string
	// RequirePRApproval is the per-project PR-open approval gate override
	// (projects.require_pr_approval, B5). Invalid (NULL) means "use the
	// dispatcher's global default" (AGENT_REQUIRE_PR_APPROVAL); the Renderer
	// resolves the effective value into the worker's REQUIRE_PR_APPROVAL env.
	RequirePRApproval sql.NullBool
	// Kind distinguishes a normal agent run ("run") from a verification Job
	// ("verify"); the Renderer maps it to the worker's JOB_MODE env. Empty is
	// treated as "run". The dispatcher itself stays kind-agnostic.
	Kind string
	// VerifyCommand is the per-project opaque verification command set
	// (projects.verify_command, ';'-separated like CheckCommands) the verify-Job
	// runs. The Renderer passes it through as VERIFY_COMMAND; the harness never
	// interprets it.
	VerifyCommand string
	// ExtraEnv is the per-project opaque JSON object of {KEY: VALUE} env vars
	// (projects.extra_env) the Renderer injects into the Job verbatim — e.g. a
	// human-provisioned resource endpoint. Empty/NULL means none. Stored raw; the
	// Renderer unmarshals it.
	ExtraEnv string
	// ReviewRound is the 1-based review attempt for a kind='review' Job.
	ReviewRound int
	// MinReviewConfidence is the project's explicit confidence floor for the
	// reviewer verdict (projects.min_review_confidence).
	MinReviewConfidence float64
}

// Store is the dispatcher's Postgres surface.
type Store interface {
	// LeaseNextJob atomically claims the oldest queued job (FOR UPDATE SKIP
	// LOCKED), marks it leased with the given owner + lease expiry, and returns
	// its context joined from task + project. Returns (nil, nil) when the queue
	// is empty.
	LeaseNextJob(ctx context.Context, owner string, leaseTTL time.Duration) (*JobContext, error)

	// MarkJobRunning advances a leased job to running once its K8s Job is
	// created.
	MarkJobRunning(ctx context.Context, jobID uuid.UUID) error

	// RequeueJob returns a leased job to queued (clears the lease) when its K8s
	// Job creation failed transiently, so the next pass retries it.
	RequeueJob(ctx context.Context, jobID uuid.UUID) error

	// ReclaimExpiredLeases fails any leased/running job whose lease expired
	// without a terminal result_code (a dead pod that never reported), marking
	// it infra_error so the retry pass or the orchestrator can act. Returns the
	// count reclaimed. Factory leases remain parked for operator reconciliation.
	ReclaimExpiredLeases(ctx context.Context) (int, error)

	// RetryableInfraJobs returns failed infra_error jobs below the attempt cap
	// whose task is still non-terminal and which have no newer job — the
	// candidates for the single infra re-create. Factory projects are excluded
	// until autonomous recovery is gated by F4.
	RetryableInfraJobs(ctx context.Context, maxAttempt, limit int) ([]JobContext, error)

	// CreateRetryJob enqueues a fresh job for the same task (attempt+1,
	// parent_job_id set, the given runtimeType), returning its id. This is the
	// dispatcher's only job-creating write.
	CreateRetryJob(ctx context.Context, parent JobContext, runtimeType string) (uuid.UUID, error)
}

// PGStore implements Store over database/sql + lib/pq.
type PGStore struct {
	db *sql.DB
	// GlobalMaxJobs caps factory dispatch across projects. Zero uses four;
	// legacy projects retain their existing dispatch behavior.
	GlobalMaxJobs int
}

var _ Store = (*PGStore)(nil)

// NewPGStore wraps an open *sql.DB (caller owns it).
func NewPGStore(db *sql.DB) *PGStore { return &PGStore{db: db} }

func (p *PGStore) LeaseNextJob(ctx context.Context, owner string, leaseTTL time.Duration) (*JobContext, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("dispatcher: begin lease tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Shared ordering: capacity, then fleet row. Stop commits its epoch before
	// attempting the capacity lock used by quarantine.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(88003)`); err != nil {
		return nil, err
	}
	var epoch int64
	var stopped bool
	if err := tx.QueryRowContext(ctx, `SELECT epoch, stopped FROM fleet_safety WHERE singleton=true FOR SHARE`).Scan(&epoch, &stopped); err != nil {
		return nil, err
	}
	if stopped {
		return nil, fmt.Errorf("dispatcher: fleet stopped")
	}

	globalMax := p.GlobalMaxJobs
	if globalMax <= 0 {
		globalMax = 4
	}

	var jc JobContext
	err = tx.QueryRowContext(ctx,
		`UPDATE jobs
		    SET status = 'leased', lease_owner = $1, safety_epoch=$4,
		        lease_expires_at = now() + make_interval(secs => $2)
		  WHERE id = (
		      SELECT j.id FROM jobs j
		       JOIN tasks t ON t.id=j.task_id
		       JOIN projects p ON p.id=t.project_id
		       WHERE j.status = 'queued'
		         AND (p.factory_project_key IS NULL OR (
		           j.runtime_type='stub'
		           AND t.status IN ('queued','in_progress','waiting_on_approval')
		           AND NOT t.halt_requested
		           AND (SELECT count(*) FROM jobs active WHERE active.status IN ('leased','running')) < $3
		           AND (SELECT count(*) FROM jobs active JOIN tasks at ON at.id=active.task_id
		                 WHERE at.project_id=p.id AND active.status IN ('leased','running')) < p.max_concurrent_jobs
		           AND NOT EXISTS (SELECT 1 FROM jobs active WHERE active.task_id=t.id AND active.status IN ('leased','running'))
		           AND EXISTS (
		             SELECT 1 FROM factory_plan_issues i
		             JOIN factory_plans plan ON plan.run_id=i.run_id
		             JOIN factory_intakes intake ON intake.id=i.run_id
		             WHERE i.task_id=t.id AND i.state='scheduled'
		               AND plan.approved_digest=plan.digest
		               AND NOT EXISTS (SELECT 1 FROM factory_intakes newer
		                 WHERE newer.project_id=p.id AND newer.manifest_version>intake.manifest_version)
		               AND COALESCE((
		                 SELECT sum(u.cost_usd) FROM session_usage u
		                 JOIN sessions s ON s.id=u.session_id
		                 JOIN jobs billed ON billed.id=s.job_id
		                 JOIN tasks billed_task ON billed_task.id=billed.task_id
		                 WHERE billed_task.project_id=p.id
		               ),0) < p.run_budget_usd
		               AND COALESCE((
		                 SELECT sum(u.cost_usd) FROM session_usage u
		                 JOIN sessions s ON s.id=u.session_id
		                 JOIN jobs billed ON billed.id=s.job_id
		                 JOIN tasks billed_task ON billed_task.id=billed.task_id
		                 WHERE billed_task.project_id=p.id
		                   AND u.created_at >= (date_trunc('day',now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC')
		               ),0) < p.daily_budget_usd
		               AND NOT EXISTS (
		                 SELECT 1 FROM factory_plan_edges edge
		                 JOIN factory_plan_issues predecessor
		                   ON predecessor.run_id=edge.run_id AND predecessor.stable_id=edge.prerequisite_id
		                 WHERE edge.run_id=i.run_id AND edge.issue_id=i.stable_id
		                   AND predecessor.state <> 'merged_verified'
		               )
		           )
		         ))
		       ORDER BY CASE WHEN p.factory_project_key IS NOT NULL THEN
		         (SELECT i.depth FROM factory_plan_issues i WHERE i.task_id=t.id) ELSE 0 END,
		         CASE WHEN p.factory_project_key IS NOT NULL THEN t.issue_number ELSE 0 END,
		         j.created_at, j.id
		       FOR UPDATE OF j SKIP LOCKED
		       LIMIT 1
		  )
		  RETURNING id, task_id, attempt, kind`,
		owner, leaseTTL.Seconds(), globalMax, epoch).Scan(&jc.JobID, &jc.TaskID, &jc.Attempt, &jc.Kind)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // empty queue
	}
	if err != nil {
		return nil, fmt.Errorf("dispatcher: lease job: %w", err)
	}

	// Join the task + project routing the K8s Job needs.
	var workerImage, checkCommands, acceptanceChecks, verifyCommand, extraEnv sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT t.branch_name, t.issue_number, pr.repo_full_name, pr.namespace,
		        pr.worker_image, pr.check_commands, pr.acceptance_checks,
		        pr.require_pr_approval, pr.verify_command, pr.extra_env,
		        pr.factory_project_key IS NOT NULL, t.review_rounds,
		        pr.min_review_confidence
		   FROM tasks t JOIN projects pr ON pr.id = t.project_id
		  WHERE t.id = $1`, jc.TaskID).
		Scan(&jc.Branch, &jc.IssueNumber, &jc.RepoFullName, &jc.Namespace,
			&workerImage, &checkCommands, &acceptanceChecks, &jc.RequirePRApproval,
			&verifyCommand, &extraEnv, &jc.FactorySmoke, &jc.ReviewRound,
			&jc.MinReviewConfidence)
	if err != nil {
		return nil, fmt.Errorf("dispatcher: load job context: %w", err)
	}
	jc.SafetyEpoch = epoch
	jc.WorkerImage = workerImage.String
	jc.CheckCommands = checkCommands.String
	jc.AcceptanceCommands = acceptanceChecks.String
	jc.VerifyCommand = verifyCommand.String
	jc.ExtraEnv = extraEnv.String

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("dispatcher: commit lease: %w", err)
	}
	return &jc, nil
}

func (p *PGStore) MarkJobRunning(ctx context.Context, jobID uuid.UUID) error {
	_, err := p.db.ExecContext(ctx,
		`UPDATE jobs SET status = 'running', started_at = COALESCE(started_at, now())
		  WHERE id = $1 AND status='leased'
 AND safety_epoch=(SELECT epoch FROM fleet_safety WHERE singleton=true AND NOT stopped)`, jobID)
	if err != nil {
		return fmt.Errorf("dispatcher: mark job running: %w", err)
	}
	return nil
}

func (p *PGStore) RequeueJob(ctx context.Context, jobID uuid.UUID) error {
	_, err := p.db.ExecContext(ctx,
		`UPDATE jobs SET status = 'queued', lease_owner = NULL, lease_expires_at = NULL
		  WHERE id = $1 AND status = 'leased'`, jobID)
	if err != nil {
		return fmt.Errorf("dispatcher: requeue job: %w", err)
	}
	return nil
}

func (p *PGStore) ReclaimExpiredLeases(ctx context.Context) (int, error) {
	res, err := p.db.ExecContext(ctx,
		`UPDATE jobs
		    SET status = 'failed', result_code = 'infra_error', completed_at = now()
		  WHERE status IN ('leased', 'running')
		    AND lease_expires_at IS NOT NULL
		    AND lease_expires_at < now()
		    AND result_code IS NULL
 AND NOT EXISTS (SELECT 1 FROM fleet_dispatch_intents intent WHERE intent.job_id=jobs.id AND intent.resolved_at IS NULL)
		    AND NOT EXISTS (SELECT 1 FROM tasks t JOIN projects p ON p.id=t.project_id
		                    WHERE t.id=jobs.task_id AND p.factory_project_key IS NOT NULL)`)
	if err != nil {
		return 0, fmt.Errorf("dispatcher: reclaim expired leases: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (p *PGStore) RetryableInfraJobs(ctx context.Context, maxAttempt, limit int) ([]JobContext, error) {
	// Factory infra failures require operator reconciliation of active Jobs and
	// PR side effects. Automatic retries remain disabled until F4 provides the
	// capability and stop boundaries needed for autonomous recovery.
	rows, err := p.db.QueryContext(ctx,
		`SELECT j.id, j.task_id, j.attempt, j.kind, t.branch_name, t.issue_number,
		        pr.repo_full_name, pr.namespace, pr.worker_image, pr.check_commands,
		        pr.acceptance_checks, pr.require_pr_approval, pr.verify_command, pr.extra_env
		   FROM jobs j
		   JOIN tasks t ON t.id = j.task_id
		   JOIN projects pr ON pr.id = t.project_id
		  WHERE j.status = 'failed'
		    AND j.result_code = 'infra_error'
		    AND j.attempt < $1
		    AND pr.factory_project_key IS NULL
 AND NOT EXISTS (SELECT 1 FROM fleet_dispatch_intents intent WHERE intent.job_id=j.id AND intent.resolved_at IS NULL)
		    AND (t.status IN ('queued', 'in_progress') OR (j.kind='verify' AND t.status='waiting_on_approval'))
		    AND NOT EXISTS (
		        SELECT 1 FROM jobs j2
		         WHERE j2.task_id = j.task_id AND j2.created_at > j.created_at
		    )
		  ORDER BY j.created_at
		  LIMIT $2`, maxAttempt, limit)
	if err != nil {
		return nil, fmt.Errorf("dispatcher: retryable infra jobs: %w", err)
	}
	defer rows.Close()

	var out []JobContext
	for rows.Next() {
		var jc JobContext
		var workerImage, checkCommands, acceptanceChecks, verifyCommand, extraEnv sql.NullString
		if err := rows.Scan(&jc.JobID, &jc.TaskID, &jc.Attempt, &jc.Kind, &jc.Branch,
			&jc.IssueNumber, &jc.RepoFullName, &jc.Namespace, &workerImage, &checkCommands,
			&acceptanceChecks, &jc.RequirePRApproval, &verifyCommand, &extraEnv); err != nil {
			return nil, fmt.Errorf("dispatcher: scan retryable: %w", err)
		}
		jc.WorkerImage = workerImage.String
		jc.CheckCommands = checkCommands.String
		jc.AcceptanceCommands = acceptanceChecks.String
		jc.VerifyCommand = verifyCommand.String
		jc.ExtraEnv = extraEnv.String
		out = append(out, jc)
	}
	return out, rows.Err()
}

func (p *PGStore) CreateRetryJob(ctx context.Context, parent JobContext, runtimeType string) (uuid.UUID, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("dispatcher: uuid: %w", err)
	}
	// Preserve the parent's kind so a retried verify job stays a verify job
	// (kind defaults to 'run', which would silently turn a retried verify into an
	// agent run).
	kind := parent.Kind
	if kind == "" {
		kind = "run"
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback()
	var stopped bool
	var epoch int64
	if err = tx.QueryRowContext(ctx, `SELECT stopped,epoch FROM fleet_safety WHERE singleton=true FOR SHARE`).Scan(&stopped, &epoch); err != nil {
		return uuid.Nil, err
	}
	if stopped || (parent.SafetyEpoch > 0 && parent.SafetyEpoch != epoch) {
		return uuid.Nil, fmt.Errorf("dispatcher: fleet stopped or stale retry epoch")
	}
	var active bool
	if err = tx.QueryRowContext(ctx, `SELECT status IN ('queued','in_progress') OR ($2='verify' AND status='waiting_on_approval') FROM tasks WHERE id=$1`, parent.TaskID, kind).Scan(&active); err != nil {
		return uuid.Nil, err
	}
	if !active {
		return uuid.Nil, fmt.Errorf("dispatcher: task no longer retryable")
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO jobs (id, task_id, parent_job_id, phase, attempt, status, runtime_type, kind)
		 VALUES ($1, $2, $3, $4, $5, 'queued', $6, $7)`,
		id, parent.TaskID, parent.JobID, jobPhaseRun, parent.Attempt+1, runtimeType, kind)
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("dispatcher: create retry job: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// maxJobAttempts is the dispatcher's infra-retry budget — the same constant the
// orchestrator uses to decide when an infra_error becomes terminal, so the two
// agree on the cap (single source of truth, owned by internal/worker).
const maxJobAttempts = worker.MaxJobAttempts
