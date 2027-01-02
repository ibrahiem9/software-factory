//go:build integration

// Integration tests for the orchestrator PGStore against a real Postgres.
// Mirrors internal/worker/store_integration_test.go.
//
//	docker run --rm -d --name pgtest -p 5432:5432 -e POSTGRES_PASSWORD=pw postgres:16
//	PGTEST_DSN='postgres://postgres:pw@localhost:5432/postgres?sslmode=disable' \
//	    go test -tags=integration ./internal/orchestrator/...
package orchestrator_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	_ "github.com/lib/pq"

	mig "github.com/ibrahiem9/software-factory/internal/migrations"
	orch "github.com/ibrahiem9/software-factory/internal/orchestrator"
	"github.com/ibrahiem9/software-factory/internal/worker"
)

func setupSchema(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	dir, err := filepath.Abs(filepath.Join(filepath.Dir(here), "..", "..", "local", "migrations"))
	if err != nil {
		t.Fatalf("abs migrations dir: %v", err)
	}
	m, err := mig.New(dir, dsn)
	if err != nil {
		t.Fatalf("migrate.New: %v", err)
	}
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrate up: %v", err)
	}
	_, _ = m.Close()

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func seedProject(t *testing.T, db *sql.DB) orch.Project {
	t.Helper()
	id := uuid.New()
	repo := "org/repo-" + id.String()
	ns := "ns-" + id.String()[:8]
	if _, err := db.Exec(
		`INSERT INTO projects (id, repo_full_name, namespace, trigger_label) VALUES ($1,$2,$3,'agent-go')`,
		id, repo, ns); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return orch.Project{ID: id, RepoFullName: repo, Namespace: ns, TriggerLabel: "agent-go"}
}

func TestPGStore_Orchestrator(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	// ProjectByRepo round-trips; unknown repo is ErrProjectNotFound.
	got, err := store.ProjectByRepo(ctx, proj.RepoFullName)
	if err != nil || got.ID != proj.ID || got.Namespace != proj.Namespace {
		t.Fatalf("ProjectByRepo = (%+v, %v)", got, err)
	}
	if _, err := store.ProjectByRepo(ctx, "no/such"); !errors.Is(err, orch.ErrProjectNotFound) {
		t.Fatalf("ProjectByRepo unknown = %v, want ErrProjectNotFound", err)
	}

	issue := orch.IssueRef{Number: 101, Title: "Add a hello endpoint", Labels: []string{"agent-go"}}
	branch := orch.BranchName(issue)

	// New task → Created, with a queued task + queued job row. The runtime_type
	// is threaded through (config.RuntimeAdapter.JobRuntimeType()), not hardcoded.
	res, err := store.CreateTask(ctx, proj, issue, branch, "claude_code", false)
	if err != nil || !res.Created {
		t.Fatalf("CreateTask new = (%+v, %v)", res, err)
	}
	assertTaskStatus(t, db, res.TaskID, "queued")
	if n := countJobs(t, db, res.TaskID); n != 1 {
		t.Fatalf("jobs after create = %d, want 1", n)
	}
	var phase, jobStatus, runtimeType string
	if err := db.QueryRow(`SELECT phase, status, runtime_type FROM jobs WHERE id=$1`, res.JobID).
		Scan(&phase, &jobStatus, &runtimeType); err != nil {
		t.Fatalf("read job: %v", err)
	}
	if phase != "run" || jobStatus != "queued" || runtimeType != "claude_code" {
		t.Errorf("job = (phase %q, status %q, runtime_type %q), want (run, queued, claude_code)", phase, jobStatus, runtimeType)
	}

	// Redelivery without force → not created, same task, still 1 job.
	again, err := store.CreateTask(ctx, proj, issue, branch, "claude_code", false)
	if err != nil || again.Created || again.TaskID != res.TaskID {
		t.Fatalf("CreateTask redelivery = (%+v, %v)", again, err)
	}
	if n := countJobs(t, db, res.TaskID); n != 1 {
		t.Fatalf("jobs after redelivery = %d, want 1", n)
	}

	// Mark the task done, then force re-run → reset to queued + a 2nd job.
	if err := store.CompleteTask(ctx, res.TaskID, "completed"); err != nil {
		t.Fatalf("CompleteTask: %v", err)
	}
	forced, err := store.CreateTask(ctx, proj, issue, "ignored-on-force", "claude_code", true)
	if err != nil || !forced.Created || forced.TaskID != res.TaskID {
		t.Fatalf("CreateTask force = (%+v, %v)", forced, err)
	}
	if forced.Branch != branch {
		t.Errorf("force branch = %q, want preserved %q", forced.Branch, branch)
	}
	assertTaskStatus(t, db, res.TaskID, "queued")
	if n := countJobs(t, db, res.TaskID); n != 2 {
		t.Fatalf("jobs after force = %d, want 2", n)
	}

	// AppendAudit writes a row.
	if err := store.AppendAudit(ctx, res.TaskID, "orchestrator", "task_ingested", []byte(`{"k":"v"}`)); err != nil {
		t.Fatalf("AppendAudit: %v", err)
	}
	var audits int
	_ = db.QueryRow(`SELECT count(*) FROM audit_events WHERE task_id=$1`, res.TaskID).Scan(&audits)
	if audits != 1 {
		t.Errorf("audit_events = %d, want 1", audits)
	}
}

func TestPGStore_ReconcilableLatestJob(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	issue := orch.IssueRef{Number: 202, Title: "Two jobs", Labels: []string{"agent-go"}}
	res, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "stub", false)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	// Move task to in_progress and add a newer terminal job — Reconcilable must
	// return the LATEST job (DISTINCT ON task, newest first).
	if err := store.MarkTaskInProgress(ctx, res.TaskID); err != nil {
		t.Fatalf("MarkTaskInProgress: %v", err)
	}
	newer := uuid.New()
	if _, err := db.Exec(
		`INSERT INTO jobs (id, task_id, phase, attempt, status, result_code, runtime_type, created_at)
		 VALUES ($1,$2,'run',2,'succeeded','completed','stub', now() + interval '1 second')`,
		newer, res.TaskID); err != nil {
		t.Fatalf("insert newer job: %v", err)
	}

	rows, err := store.Reconcilable(ctx, 100)
	if err != nil {
		t.Fatalf("Reconcilable: %v", err)
	}
	var found *orch.ReconcileRow
	for i := range rows {
		if rows[i].TaskID == res.TaskID {
			found = &rows[i]
		}
	}
	if found == nil {
		t.Fatalf("task %v not in reconcilable set", res.TaskID)
	}
	if found.JobID != newer || found.ResultCode != "completed" || found.Attempt != 2 {
		t.Errorf("reconcile row = %+v, want the newer completed job (attempt 2)", *found)
	}
	if found.TaskStatus != "in_progress" {
		t.Errorf("task status = %q, want in_progress", found.TaskStatus)
	}
}

func TestPGStore_ReviewWorkflow(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)
	if _, err := db.Exec(`UPDATE projects SET review_enabled=true, auto_merge=true, required_checks='ci' WHERE id=$1`, proj.ID); err != nil {
		t.Fatal(err)
	}
	issue := orch.IssueRef{Number: 404, Title: "Review workflow", Labels: []string{"agent-go"}}
	res, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "codex", false)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := store.MarkTaskInProgress(ctx, res.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE jobs SET status='succeeded', result_code='completed' WHERE id=$1`, res.JobID); err != nil {
		t.Fatal(err)
	}

	reviewJob, enqueued, err := store.EnqueueReviewJob(ctx, res.TaskID, res.JobID)
	if err != nil || !enqueued {
		t.Fatalf("EnqueueReviewJob = (%v,%v,%v)", reviewJob, enqueued, err)
	}
	var kind string
	var rounds int
	if err := db.QueryRow(`SELECT kind FROM jobs WHERE id=$1`, reviewJob).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "review" {
		t.Fatalf("kind = %q, want review", kind)
	}
	if err := db.QueryRow(`SELECT review_rounds FROM tasks WHERE id=$1`, res.TaskID).Scan(&rounds); err != nil {
		t.Fatal(err)
	}
	if rounds != 1 {
		t.Fatalf("review_rounds = %d, want 1", rounds)
	}
	// Re-enqueueing the same parent is idempotent.
	if _, again, err := store.EnqueueReviewJob(ctx, res.TaskID, res.JobID); err != nil || again {
		t.Fatalf("duplicate EnqueueReviewJob = (%v,%v)", again, err)
	}

	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	base := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := db.Exec(`INSERT INTO task_reviews
		(id,task_id,job_id,repository,pull_request,head_sha,base_sha,base_ref,decision,risk,confidence,summary,findings)
		VALUES($1,$2,$3,'org/repo',96,$4,$5,'main','request_changes','low',0.9,'fix it','[]'::jsonb)`,
		uuid.New(), res.TaskID, reviewJob, head, base); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := store.ReadTaskReview(ctx, res.TaskID, reviewJob)
	if err != nil || !ok || rec.Decision != "request_changes" || rec.FindingsJSON == nil {
		t.Fatalf("ReadTaskReview = (%+v,%v,%v)", rec, ok, err)
	}
	fixJob, enqueued, err := store.EnqueueReviewFixJob(ctx, res.TaskID, reviewJob)
	if err != nil || !enqueued {
		t.Fatalf("EnqueueReviewFixJob = (%v,%v,%v)", fixJob, enqueued, err)
	}
	var fixKind, feedback string
	var corrections int
	if err := db.QueryRow(`SELECT kind FROM jobs WHERE id=$1`, fixJob).Scan(&fixKind); err != nil {
		t.Fatal(err)
	}
	if fixKind != "run" {
		t.Fatalf("fix job kind = %q, want run", fixKind)
	}
	if err := db.QueryRow(`SELECT correction_rounds, review_feedback->>'text' FROM tasks WHERE id=$1`, res.TaskID).Scan(&corrections, &feedback); err != nil {
		t.Fatal(err)
	}
	if corrections != 1 || !strings.Contains(feedback, "fix it") {
		t.Fatalf("corrections=%d feedback=%q", corrections, feedback)
	}

	if err := store.CompleteMergedTask(ctx, res.TaskID, base); err != nil {
		t.Fatalf("CompleteMergedTask: %v", err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM tasks WHERE id=$1`, res.TaskID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "completed" {
		t.Fatalf("task status = %q, want completed", status)
	}
}

func TestPGStore_ReopenTask(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	issue := orch.IssueRef{Number: 303, Title: "Reopen me", Labels: []string{"agent-go"}}
	res, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "claude_code", false)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// An in_progress task is NOT resumable — reopened=false, no extra job.
	if err := store.MarkTaskInProgress(ctx, res.TaskID); err != nil {
		t.Fatalf("MarkTaskInProgress: %v", err)
	}
	if jobID, reopened, err := store.ReopenTask(ctx, res.TaskID); err != nil || reopened || jobID != (uuid.UUID{}) {
		t.Fatalf("ReopenTask(in_progress) = (%v, %v, %v), want (zero, false, nil)", jobID, reopened, err)
	}
	if n := countJobs(t, db, res.TaskID); n != 1 {
		t.Fatalf("jobs after non-resumable reopen = %d, want 1", n)
	}

	// Block it, then resume → re-queued + a fresh job that reuses runtime_type.
	if err := store.CompleteTask(ctx, res.TaskID, "blocked"); err != nil {
		t.Fatalf("CompleteTask blocked: %v", err)
	}
	jobID, reopened, err := store.ReopenTask(ctx, res.TaskID)
	if err != nil || !reopened || jobID == (uuid.UUID{}) {
		t.Fatalf("ReopenTask(blocked) = (%v, %v, %v), want a new job, reopened, nil", jobID, reopened, err)
	}
	assertTaskStatus(t, db, res.TaskID, "queued")
	if n := countJobs(t, db, res.TaskID); n != 2 {
		t.Fatalf("jobs after reopen = %d, want 2", n)
	}
	var phase, jobStatus, runtimeType string
	if err := db.QueryRow(`SELECT phase, status, runtime_type FROM jobs WHERE id=$1`, jobID).
		Scan(&phase, &jobStatus, &runtimeType); err != nil {
		t.Fatalf("read reopened job: %v", err)
	}
	if phase != "run" || jobStatus != "queued" || runtimeType != "claude_code" {
		t.Errorf("reopened job = (%q, %q, %q), want (run, queued, claude_code)", phase, jobStatus, runtimeType)
	}

	// Unknown task → ErrTaskNotFound.
	if _, _, err := store.ReopenTask(ctx, uuid.New()); !errors.Is(err, orch.ErrTaskNotFound) {
		t.Fatalf("ReopenTask(unknown) = %v, want ErrTaskNotFound", err)
	}
}

func TestPGStore_CompleteTaskGuardsTerminal(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	issue := orch.IssueRef{Number: 404, Title: "Guard me", Labels: []string{"agent-go"}}
	res, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "stub", false)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// First terminal write lands.
	if err := store.CompleteTask(ctx, res.TaskID, "completed"); err != nil {
		t.Fatalf("CompleteTask completed: %v", err)
	}
	assertTaskStatus(t, db, res.TaskID, "completed")

	// A stale "cancel" must NOT clobber the completed task.
	if err := store.CompleteTask(ctx, res.TaskID, "cancelled"); err != nil {
		t.Fatalf("CompleteTask cancelled (stale): %v", err)
	}
	assertTaskStatus(t, db, res.TaskID, "completed")
}

// seedTaskWithSpend inserts an in_progress task + one job/session and a
// session_usage row of costUSD, returning the task id. Used by the budget test.
func seedTaskWithSpend(t *testing.T, db *sql.DB, projectID uuid.UUID, issueNum int, costUSD float64) uuid.UUID {
	t.Helper()
	taskID, jobID, sessID := uuid.New(), uuid.New(), uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status) VALUES ($1,$2,$3,$4,'in_progress')`,
		taskID, projectID, issueNum, "feat/x")
	mustExecO(t, db, `INSERT INTO jobs (id, task_id, phase, attempt, status, runtime_type) VALUES ($1,$2,'run',1,'running','claude_code')`,
		jobID, taskID)
	mustExecO(t, db, `INSERT INTO sessions (id, job_id) VALUES ($1,$2)`, sessID, jobID)
	mustExecO(t, db, `INSERT INTO session_usage (id, session_id, model, runtime, cost_usd) VALUES ($1,$2,'claude-opus-4','claude_code',$3)`,
		uuid.New(), sessID, costUSD)
	return taskID
}

func mustExecO(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func haltRequested(t *testing.T, db *sql.DB, taskID uuid.UUID) bool {
	t.Helper()
	var h bool
	if err := db.QueryRow(`SELECT halt_requested FROM tasks WHERE id=$1`, taskID).Scan(&h); err != nil {
		t.Fatalf("read halt_requested: %v", err)
	}
	return h
}

// B5: HaltOverBudgetTasks flips halt_requested on tasks at/over their effective
// cap (project override else global), leaves others alone, and respects a
// disabled global (0) for projects with no override.
func TestPGStore_HaltOverBudgetTasks(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)

	// Project A: no override (uses the global default of $5).
	projA := seedProject(t, db)
	over := seedTaskWithSpend(t, db, projA.ID, 1, 5.01)  // ≥ 5 → halt
	under := seedTaskWithSpend(t, db, projA.ID, 2, 4.99) // < 5 → keep

	// Project B: a tighter $1 override; a $2 task must halt under it even though
	// it's well below the $5 global.
	projB := seedProjectWithBudget(t, db, 1.00)
	overOverride := seedTaskWithSpend(t, db, projB.ID, 3, 2.00)

	halted, err := store.HaltOverBudgetTasks(ctx, 5.00)
	if err != nil {
		t.Fatalf("HaltOverBudgetTasks: %v", err)
	}
	gotIDs := map[uuid.UUID]orch.BudgetHalt{}
	for _, h := range halted {
		gotIDs[h.TaskID] = h
	}
	if _, ok := gotIDs[over]; !ok {
		t.Errorf("over-budget task (global cap) was not halted")
	}
	if _, ok := gotIDs[overOverride]; !ok {
		t.Errorf("task over the project's $1 override was not halted")
	}
	if _, ok := gotIDs[under]; ok {
		t.Errorf("under-budget task was halted")
	}
	if !haltRequested(t, db, over) || !haltRequested(t, db, overOverride) {
		t.Errorf("halt_requested not persisted for over-budget tasks")
	}
	if haltRequested(t, db, under) {
		t.Errorf("under-budget task should not be halt_requested")
	}
	if h := gotIDs[overOverride]; h.CapUSD != 1.00 {
		t.Errorf("override cap = %v, want 1.00", h.CapUSD)
	}

	// A second pass must not re-halt already-halted tasks (idempotent).
	halted2, err := store.HaltOverBudgetTasks(ctx, 5.00)
	if err != nil {
		t.Fatalf("HaltOverBudgetTasks 2: %v", err)
	}
	for _, h := range halted2 {
		if h.TaskID == over || h.TaskID == overOverride {
			t.Errorf("already-halted task re-reported: %s", h.TaskID)
		}
	}

	// With the global disabled (0) and no project override, an over-spend task
	// under project A is NOT halted.
	projC := seedProject(t, db)
	uncapped := seedTaskWithSpend(t, db, projC.ID, 4, 999.0)
	if _, err := store.HaltOverBudgetTasks(ctx, 0); err != nil {
		t.Fatalf("HaltOverBudgetTasks global=0: %v", err)
	}
	if haltRequested(t, db, uncapped) {
		t.Errorf("task under no cap (global 0, no override) should not be halted")
	}
}

// B5 fix: ReopenTask (Resume) must clear halt_requested, else the reopened
// job's worker re-halts immediately on the stale flag.
func TestPGStore_ReopenTaskClearsHaltRequested(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	taskID := seedTaskWithSpend(t, db, proj.ID, 9, 6.00)
	// Simulate the post-budget-halt terminal state the reconciler writes.
	mustExecO(t, db, `UPDATE tasks SET status='halted_budget', halt_requested=true WHERE id=$1`, taskID)

	jobID, reopened, err := store.ReopenTask(ctx, taskID)
	if err != nil || !reopened || jobID == (uuid.UUID{}) {
		t.Fatalf("ReopenTask = (%v,%v,%v), want a reopened job", jobID, reopened, err)
	}
	if haltRequested(t, db, taskID) {
		t.Errorf("halt_requested still true after Resume — the reopened run would re-halt immediately")
	}
}

// B5 fix: a force re-run (CreateTask force) must also clear halt_requested.
func TestPGStore_ForceRerunClearsHaltRequested(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	issue := orch.IssueRef{Number: 77, Title: "Re-run me", Labels: []string{"agent-go"}}
	res, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "stub", false)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	mustExecO(t, db, `UPDATE tasks SET halt_requested=true WHERE id=$1`, res.TaskID)

	if _, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "stub", true); err != nil {
		t.Fatalf("CreateTask force: %v", err)
	}
	if haltRequested(t, db, res.TaskID) {
		t.Errorf("halt_requested still true after force re-run")
	}
}

// B5 fix: a task whose job already finished (terminal) is NOT halted on budget,
// even if its spend is over cap — avoids a spurious halt/notification in the
// one-tick window before the reconciler maps it to a terminal task status.
func TestPGStore_HaltSkipsFinishedTasks(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	taskID, jobID, sessID := uuid.New(), uuid.New(), uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status) VALUES ($1,$2,$3,$4,'in_progress')`,
		taskID, proj.ID, 88, "feat/x")
	mustExecO(t, db, `INSERT INTO jobs (id, task_id, phase, attempt, status, result_code, runtime_type) VALUES ($1,$2,'run',1,'succeeded','completed','claude_code')`,
		jobID, taskID)
	mustExecO(t, db, `INSERT INTO sessions (id, job_id) VALUES ($1,$2)`, sessID, jobID)
	mustExecO(t, db, `INSERT INTO session_usage (id, session_id, model, runtime, cost_usd) VALUES ($1,$2,'claude-opus-4','claude_code',9.0)`,
		uuid.New(), sessID)

	halted, err := store.HaltOverBudgetTasks(ctx, 5.00)
	if err != nil {
		t.Fatalf("HaltOverBudgetTasks: %v", err)
	}
	for _, h := range halted {
		if h.TaskID == taskID {
			t.Errorf("a finished task was spuriously budget-halted")
		}
	}
	if haltRequested(t, db, taskID) {
		t.Errorf("finished task should not be halt_requested")
	}
}

func seedProjectWithBudget(t *testing.T, db *sql.DB, budget float64) orch.Project {
	t.Helper()
	p := seedProject(t, db)
	mustExecO(t, db, `UPDATE projects SET task_budget_usd=$2 WHERE id=$1`, p.ID, budget)
	return p
}

// B5 PR gate: PendingPR reads a parked task's persisted request only when it is
// waiting_on_approval; CompletePRApproval completes + clears it; RejectPRApproval
// cancels + clears it; both guard on the waiting_on_approval state.
func TestPGStore_PRApprovalGate(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	// A task parked at waiting_on_approval with a persisted pending_pr (what the
	// worker's SetPendingPR writes).
	want := worker.PendingPR{Owner: "octo", Repo: "demo", Title: "agent-harness: resolve issue #7", Body: "Closes #7", Head: "feat/7-x", Base: "main"}
	raw, _ := json.Marshal(want)
	approveID := uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status, pending_pr)
	                  VALUES ($1,$2,$3,$4,'waiting_on_approval',$5)`,
		approveID, proj.ID, 7, want.Head, raw)

	// PendingPR returns the exact request.
	got, ok, err := store.PendingPR(ctx, approveID)
	if err != nil || !ok {
		t.Fatalf("PendingPR = (%+v, %v, %v), want ok", got, ok, err)
	}
	if got != want {
		t.Errorf("PendingPR = %+v, want %+v", got, want)
	}

	// CompletePRApproval → completed + pending_pr cleared.
	if err := store.CompletePRApproval(ctx, approveID); err != nil {
		t.Fatalf("CompletePRApproval: %v", err)
	}
	assertTaskStatus(t, db, approveID, "completed")
	if _, ok, _ := store.PendingPR(ctx, approveID); ok {
		t.Error("pending_pr still present after completion")
	}

	// A second approval (now completed, not waiting) matches 0 rows → conflict,
	// and must not change the already-completed task.
	if err := store.CompletePRApproval(ctx, approveID); !errors.Is(err, orch.ErrPRApprovalConflict) {
		t.Fatalf("CompletePRApproval (stale) = %v, want ErrPRApprovalConflict", err)
	}
	assertTaskStatus(t, db, approveID, "completed")

	// Reject path on a separate parked task → cancelled + cleared.
	rejectID := uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status, pending_pr)
	                  VALUES ($1,$2,$3,$4,'waiting_on_approval',$5)`,
		rejectID, proj.ID, 8, "feat/8-y", raw)
	if err := store.RejectPRApproval(ctx, rejectID); err != nil {
		t.Fatalf("RejectPRApproval: %v", err)
	}
	assertTaskStatus(t, db, rejectID, "cancelled")
	if _, ok, _ := store.PendingPR(ctx, rejectID); ok {
		t.Error("pending_pr still present after rejection")
	}

	// A task that is not waiting_on_approval has no actionable pending PR.
	other := uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status) VALUES ($1,$2,$3,'feat/x','in_progress')`,
		other, proj.ID, 9)
	if _, ok, _ := store.PendingPR(ctx, other); ok {
		t.Error("in_progress task reported an actionable pending PR")
	}
	// Unknown task → ErrTaskNotFound.
	if _, _, err := store.PendingPR(ctx, uuid.New()); !errors.Is(err, orch.ErrTaskNotFound) {
		t.Errorf("PendingPR(unknown) = %v, want ErrTaskNotFound", err)
	}
}

// H2 verify gate: EnqueueVerifyJob enqueues a kind='verify' job and keeps the
// task in_progress preserving pending_pr; ReadPendingPR reads it while gated;
// CompleteVerifiedTask completes + clears it. Exercised from both gate states.
func TestPGStore_VerifyGate(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)

	want := worker.PendingPR{Owner: "octo", Repo: "demo", Title: "t", Body: "b", Head: "feat/9-x", Base: "main"}
	raw, _ := json.Marshal(want)

	// (1) Tier-1 Verify: a task parked at awaiting_verification with a pending_pr.
	parkedID := uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status, pending_pr, started_at)
	                  VALUES ($1,$2,$3,$4,'awaiting_verification',$5, now())`,
		parkedID, proj.ID, 9, want.Head, raw)
	// A prior agent job exists so EnqueueVerifyJob can reuse its runtime_type.
	mustExecO(t, db, `INSERT INTO jobs (id, task_id, phase, attempt, status, runtime_type, kind)
	                  VALUES ($1,$2,'run',1,'succeeded','claude_code','run')`, uuid.New(), parkedID)

	verifyJobID, enqueued, err := store.EnqueueVerifyJob(ctx, parkedID)
	if err != nil || !enqueued {
		t.Fatalf("EnqueueVerifyJob = (%v, %v, %v), want enqueued", verifyJobID, enqueued, err)
	}
	assertTaskStatus(t, db, parkedID, "in_progress") // moved off the park, ready to observe verify
	var kind, jstatus, rtype string
	if err := db.QueryRow(`SELECT kind, status, runtime_type FROM jobs WHERE id=$1`, verifyJobID).Scan(&kind, &jstatus, &rtype); err != nil {
		t.Fatalf("read verify job: %v", err)
	}
	if kind != "verify" || jstatus != "queued" || rtype != "claude_code" {
		t.Errorf("verify job = (kind=%q,status=%q,runtime=%q), want (verify,queued,claude_code)", kind, jstatus, rtype)
	}
	// pending_pr is preserved (unlike ReopenTask, which clears it).
	got, ok, err := store.ReadPendingPR(ctx, parkedID)
	if err != nil || !ok || got != want {
		t.Fatalf("ReadPendingPR after enqueue = (%+v, %v, %v), want the preserved request", got, ok, err)
	}

	// CompleteVerifiedTask (verify passed, no approval gate) → completed + cleared.
	if err := store.CompleteVerifiedTask(ctx, parkedID); err != nil {
		t.Fatalf("CompleteVerifiedTask: %v", err)
	}
	assertTaskStatus(t, db, parkedID, "completed")
	if _, ok, _ := store.ReadPendingPR(ctx, parkedID); ok {
		t.Error("pending_pr still readable after completion")
	}

	// CompleteVerifiedTask again (the task already left the gate state) → 0 rows →
	// ErrVerifyConflict, so a Skip racing the verify-Job's own completion is reported
	// honestly instead of as a clean completion.
	if err := store.CompleteVerifiedTask(ctx, parkedID); !errors.Is(err, orch.ErrVerifyConflict) {
		t.Errorf("CompleteVerifiedTask on already-completed task = %v, want ErrVerifyConflict", err)
	}

	// (2) Idempotency: EnqueueVerifyJob on a task no longer in a gate state is a
	// no-op (enqueued=false) — a double-click can't double-run.
	if _, enq, err := store.EnqueueVerifyJob(ctx, parkedID); err != nil || enq {
		t.Errorf("EnqueueVerifyJob on completed task = (%v, %v), want (false, nil)", enq, err)
	}

	// (3) ReadPendingPR ignores a task that isn't gated (e.g. queued).
	queuedID := uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status, pending_pr)
	                  VALUES ($1,$2,$3,'feat/x','queued',$4)`, queuedID, proj.ID, 10, raw)
	if _, ok, _ := store.ReadPendingPR(ctx, queuedID); ok {
		t.Error("queued task reported an actionable pending PR")
	}

	// (4) Tier-2 auto: EnqueueVerifyJob works directly from in_progress too.
	autoID := uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status, pending_pr, started_at)
	                  VALUES ($1,$2,$3,'feat/11-z','in_progress',$4, now())`, autoID, proj.ID, 11, raw)
	if _, enq, err := store.EnqueueVerifyJob(ctx, autoID); err != nil || !enq {
		t.Fatalf("EnqueueVerifyJob from in_progress = (%v, %v), want enqueued", enq, err)
	}
	assertTaskStatus(t, db, autoID, "in_progress")

	// (5) CancelVerifyGate abandons a parked task: cancelled + pending_pr cleared,
	// guarded on awaiting_verification so it can't clobber a task that moved on.
	cancelID := uuid.New()
	mustExecO(t, db, `INSERT INTO tasks (id, project_id, issue_number, branch_name, status, pending_pr, started_at)
	                  VALUES ($1,$2,$3,'feat/12-c','awaiting_verification',$4, now())`, cancelID, proj.ID, 12, raw)
	if err := store.CancelVerifyGate(ctx, cancelID); err != nil {
		t.Fatalf("CancelVerifyGate: %v", err)
	}
	assertTaskStatus(t, db, cancelID, "cancelled")
	if _, ok, _ := store.ReadPendingPR(ctx, cancelID); ok {
		t.Error("pending_pr still readable after cancel")
	}
	// Guarded: cancelling an in_progress (non-parked) task is a no-op.
	if err := store.CancelVerifyGate(ctx, autoID); err != nil {
		t.Fatalf("CancelVerifyGate(in_progress): %v", err)
	}
	assertTaskStatus(t, db, autoID, "in_progress") // unchanged

	// Unknown task → ErrTaskNotFound from both methods.
	if _, _, err := store.EnqueueVerifyJob(ctx, uuid.New()); !errors.Is(err, orch.ErrTaskNotFound) {
		t.Errorf("EnqueueVerifyJob(unknown) = %v, want ErrTaskNotFound", err)
	}
	if _, _, err := store.ReadPendingPR(ctx, uuid.New()); !errors.Is(err, orch.ErrTaskNotFound) {
		t.Errorf("ReadPendingPR(unknown) = %v, want ErrTaskNotFound", err)
	}
}

func TestPGStore_MarkJobFailed(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := orch.NewPGStore(db)
	proj := seedProject(t, db)
	issue := orch.IssueRef{Number: 202, Title: "Observe a failed worker"}
	res, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "codex", false)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := db.Exec(`UPDATE jobs
		SET status='running', safety_epoch=(SELECT epoch FROM fleet_safety WHERE singleton=true)
		WHERE id=$1`, res.JobID); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	changed, err := store.MarkJobFailed(ctx, res.JobID)
	if err != nil || !changed {
		t.Fatalf("MarkJobFailed = (%v, %v), want (true, nil)", changed, err)
	}
	var status, resultCode string
	var completedAt sql.NullTime
	if err := db.QueryRow(`SELECT status, result_code, completed_at FROM jobs WHERE id=$1`, res.JobID).
		Scan(&status, &resultCode, &completedAt); err != nil {
		t.Fatalf("read failed job: %v", err)
	}
	if status != "failed" || resultCode != worker.TaskInfraError || !completedAt.Valid {
		t.Errorf("job = (%q, %q, %v), want (failed, infra_error, completed)", status, resultCode, completedAt)
	}
	if changed, err = store.MarkJobFailed(ctx, res.JobID); err != nil || changed {
		t.Errorf("second MarkJobFailed = (%v, %v), want (false, nil)", changed, err)
	}
	if changed, err = store.MarkJobFailed(ctx, uuid.New()); err != nil || changed {
		t.Errorf("unknown MarkJobFailed = (%v, %v), want (false, nil)", changed, err)
	}
	// A stopped fleet never accepts a job-failure write from the observer.
	res2, err := store.CreateTask(ctx, proj, orch.IssueRef{Number: 203, Title: "Stopped fleet"},
		"feat/stopped-fleet", "codex", false)
	if err != nil {
		t.Fatalf("CreateTask stopped: %v", err)
	}
	if _, err := db.Exec(`UPDATE jobs
		SET status='running', safety_epoch=(SELECT epoch FROM fleet_safety WHERE singleton=true)
		WHERE id=$1`, res2.JobID); err != nil {
		t.Fatalf("mark stopped job running: %v", err)
	}
	if _, err := db.Exec(`UPDATE fleet_safety SET stopped=true, status='stopping' WHERE singleton=true`); err != nil {
		t.Fatalf("stop fleet: %v", err)
	}
	if changed, err = store.MarkJobFailed(ctx, res2.JobID); err != nil || changed {
		t.Errorf("MarkJobFailed while stopped = (%v, %v), want (false, nil)", changed, err)
	}
	if _, err := db.Exec(`UPDATE fleet_safety SET stopped=false, status='running' WHERE singleton=true`); err != nil {
		t.Fatalf("resume fleet: %v", err)
	}
}

func assertTaskStatus(t *testing.T, db *sql.DB, taskID uuid.UUID, want string) {
	t.Helper()
	var got string
	if err := db.QueryRow(`SELECT status FROM tasks WHERE id=$1`, taskID).Scan(&got); err != nil {
		t.Fatalf("read task status: %v", err)
	}
	if got != want {
		t.Errorf("task status = %q, want %q", got, want)
	}
}

func countJobs(t *testing.T, db *sql.DB, taskID uuid.UUID) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=$1`, taskID).Scan(&n); err != nil {
		t.Fatalf("count jobs: %v", err)
	}
	return n
}
