//go:build integration

// Integration tests for the dispatcher PGStore + leader election against a real
// Postgres. Mirrors internal/worker/store_integration_test.go.
//
//	docker run --rm -d --name pgtest -p 5432:5432 -e POSTGRES_PASSWORD=pw postgres:16
//	PGTEST_DSN='postgres://postgres:pw@localhost:5432/postgres?sslmode=disable' \
//	    go test -tags=integration ./internal/dispatcher/...
package dispatcher_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	_ "github.com/lib/pq"

	disp "github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	mig "github.com/ibrahiem9/software-factory-public/internal/migrations"
)

func setupSchema(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	dir, _ := filepath.Abs(filepath.Join(filepath.Dir(here), "..", "..", "local", "migrations"))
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

// seedTask creates a project + task and returns their ids and the namespace.
func seedTask(t *testing.T, db *sql.DB, taskStatus string) (taskID uuid.UUID, repo, ns string) {
	t.Helper()
	pid := uuid.New()
	taskID = uuid.New()
	repo = "org/repo-" + pid.String()
	ns = "ns-" + pid.String()[:8]
	mustExec(t, db, `INSERT INTO projects (id, repo_full_name, namespace) VALUES ($1,$2,$3)`, pid, repo, ns)
	mustExec(t, db,
		`INSERT INTO tasks (id, project_id, issue_number, branch_name, status) VALUES ($1,$2,$3,$4,$5)`,
		taskID, pid, 1, "feat/1-x", taskStatus)
	return taskID, repo, ns
}

// insertJob inserts a job with explicit status/result_code/attempt and an
// optional lease expiry offset.
func insertJob(t *testing.T, db *sql.DB, taskID uuid.UUID, status, resultCode string, attempt int, leaseOffset time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var rc any
	if resultCode != "" {
		rc = resultCode
	}
	var leaseExpr any
	if leaseOffset != 0 {
		leaseExpr = time.Now().Add(leaseOffset)
	}
	mustExec(t, db,
		`INSERT INTO jobs (id, task_id, phase, attempt, status, result_code, runtime_type, lease_expires_at)
		 VALUES ($1,$2,'run',$3,$4,$5,'stub',$6)`,
		id, taskID, attempt, status, rc, leaseExpr)
	return id
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func dsnOrSkip(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	return dsn
}

func TestLeaseNextJob_SkipLocked(t *testing.T) {
	dsn := dsnOrSkip(t)
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := disp.NewPGStore(db)

	// LeaseNextJob is a global FIFO; clear any queued jobs leftover from sibling
	// tests in the shared DB so this test can assert on its own two jobs.
	// (Integration packages are run serially — see the Makefile/PR notes — so no
	// concurrent insert races with this clear.)
	mustExec(t, db, `UPDATE jobs SET status='cancelled', lease_owner=NULL WHERE status='queued'`)

	taskID, repo, ns := seedTask(t, db, "queued")
	first := insertJob(t, db, taskID, "queued", "", 1, 0)
	time.Sleep(2 * time.Millisecond) // ensure distinct created_at ordering
	second := insertJob(t, db, taskID, "queued", "", 1, 0)

	// Hold a row lock on the oldest queued job in a separate tx; the lease must
	// SKIP LOCKED past it and claim the next one.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin lock tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT id FROM jobs WHERE id=$1 FOR UPDATE`, first); err != nil {
		t.Fatalf("lock first job: %v", err)
	}

	jc, err := store.LeaseNextJob(ctx, "owner-A", time.Hour)
	if err != nil {
		t.Fatalf("LeaseNextJob: %v", err)
	}
	if jc == nil || jc.JobID != second {
		t.Fatalf("leased = %v, want the un-locked second job %v", jc, second)
	}
	if jc.RepoFullName != repo || jc.Namespace != ns || jc.Branch != "feat/1-x" {
		t.Errorf("job context routing = %+v, want repo/ns/branch from the join", jc)
	}
	var status, owner string
	mustQuery(t, db, `SELECT status, lease_owner FROM jobs WHERE id=$1`, second).scan(t, &status, &owner)
	if status != "leased" || owner != "owner-A" {
		t.Errorf("leased job = (%q,%q), want (leased, owner-A)", status, owner)
	}

	_ = tx.Rollback() // release the lock; now the first should be leasable
	jc2, err := store.LeaseNextJob(ctx, "owner-A", time.Hour)
	if err != nil || jc2 == nil || jc2.JobID != first {
		t.Fatalf("second lease = (%v, %v), want first job %v", jc2, err, first)
	}
	if jc3, _ := store.LeaseNextJob(ctx, "owner-A", time.Hour); jc3 != nil {
		t.Errorf("third lease = %v, want nil (queue drained)", jc3)
	}
}

// B8c: a project's worker_image + check_commands are carried through the
// LeaseNextJob join into the JobContext (NULL → empty string).
func TestLeaseNextJob_PerProjectToolchain(t *testing.T) {
	dsn := dsnOrSkip(t)
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := disp.NewPGStore(db)

	mustExec(t, db, `UPDATE jobs SET status='cancelled', lease_owner=NULL WHERE status='queued'`)

	pid := uuid.New()
	taskID := uuid.New()
	repo := "org/py-" + pid.String()
	ns := "ns-" + pid.String()[:8]
	mustExec(t, db,
		`INSERT INTO projects (id, repo_full_name, namespace, worker_image, check_commands)
		 VALUES ($1,$2,$3,$4,$5)`,
		pid, repo, ns, "worker-full-py:local", "pip install -e . ; pytest -q")
	mustExec(t, db,
		`INSERT INTO tasks (id, project_id, issue_number, branch_name, status) VALUES ($1,$2,$3,$4,'queued')`,
		taskID, pid, 7, "feat/7-x")
	insertJob(t, db, taskID, "queued", "", 1, 0)

	jc, err := store.LeaseNextJob(ctx, "owner-py", time.Hour)
	if err != nil {
		t.Fatalf("LeaseNextJob: %v", err)
	}
	if jc == nil {
		t.Fatal("LeaseNextJob returned nil, want the queued job")
	}
	if jc.WorkerImage != "worker-full-py:local" {
		t.Errorf("WorkerImage = %q, want worker-full-py:local", jc.WorkerImage)
	}
	if jc.CheckCommands != "pip install -e . ; pytest -q" {
		t.Errorf("CheckCommands = %q, want the per-project pytest commands", jc.CheckCommands)
	}
}

// Verify-gate engine (PR-H1): a kind='verify' job leases with the project's
// verify_command + extra_env populated, and a retry of a verify job preserves
// kind='verify' (the default would silently turn it into a 'run').
func TestLeaseNextJob_VerifyKindAndExtraEnv(t *testing.T) {
	dsn := dsnOrSkip(t)
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := disp.NewPGStore(db)

	mustExec(t, db, `UPDATE jobs SET status='cancelled', lease_owner=NULL WHERE status='queued'`)

	pid := uuid.New()
	taskID := uuid.New()
	repo := "org/v-" + pid.String()
	ns := "ns-" + pid.String()[:8]
	mustExec(t, db,
		`INSERT INTO projects (id, repo_full_name, namespace, verify_command, verify_gated, extra_env)
		 VALUES ($1,$2,$3,$4,$5,$6)`,
		pid, repo, ns, "pytest -m live -q", true, `{"BROWSER_CDP_URL":"http://host.k3d.internal:9222"}`)
	mustExec(t, db,
		`INSERT INTO tasks (id, project_id, issue_number, branch_name, status) VALUES ($1,$2,$3,$4,'waiting_on_approval')`,
		taskID, pid, 9, "feat/9-x")
	verifyJob := uuid.New()
	mustExec(t, db,
		`INSERT INTO jobs (id, task_id, phase, attempt, status, runtime_type, kind)
		 VALUES ($1,$2,'run',1,'queued','stub','verify')`,
		verifyJob, taskID)

	jc, err := store.LeaseNextJob(ctx, "owner-v", time.Hour)
	if err != nil || jc == nil {
		t.Fatalf("LeaseNextJob = (%+v, %v)", jc, err)
	}
	if jc.Kind != "verify" {
		t.Errorf("Kind = %q, want verify", jc.Kind)
	}
	if jc.VerifyCommand != "pytest -m live -q" {
		t.Errorf("VerifyCommand = %q", jc.VerifyCommand)
	}
	// extra_env is opaque JSON; jsonb round-trips with canonical formatting
	// (whitespace differs), so compare the parsed map, not the raw text.
	var gotEnv map[string]string
	if err := json.Unmarshal([]byte(jc.ExtraEnv), &gotEnv); err != nil {
		t.Fatalf("ExtraEnv %q is not valid JSON: %v", jc.ExtraEnv, err)
	}
	if gotEnv["BROWSER_CDP_URL"] != "http://host.k3d.internal:9222" {
		t.Errorf("ExtraEnv parsed = %v, want BROWSER_CDP_URL set", gotEnv)
	}

	// A retry of this verify job stays kind='verify'.
	jc.JobID = verifyJob
	retryID, err := store.CreateRetryJob(ctx, *jc, "stub")
	if err != nil {
		t.Fatalf("CreateRetryJob: %v", err)
	}
	var kind string
	mustQuery(t, db, `SELECT kind FROM jobs WHERE id=$1`, retryID).scan(t, &kind)
	if kind != "verify" {
		t.Errorf("retried verify job kind = %q, want verify", kind)
	}
}

func TestReclaimExpiredLeases(t *testing.T) {
	dsn := dsnOrSkip(t)
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := disp.NewPGStore(db)

	taskID, _, _ := seedTask(t, db, "in_progress")
	expired := insertJob(t, db, taskID, "running", "", 1, -time.Minute) // lease in the past, no result
	live := insertJob(t, db, taskID, "running", "", 1, time.Hour)       // lease in the future

	n, err := store.ReclaimExpiredLeases(ctx)
	if err != nil {
		t.Fatalf("ReclaimExpiredLeases: %v", err)
	}
	if n < 1 {
		t.Fatalf("reclaimed = %d, want >= 1", n)
	}
	var s, rc string
	mustQuery(t, db, `SELECT status, COALESCE(result_code,'') FROM jobs WHERE id=$1`, expired).scan(t, &s, &rc)
	if s != "failed" || rc != "infra_error" {
		t.Errorf("expired job = (%q,%q), want (failed, infra_error)", s, rc)
	}
	mustQuery(t, db, `SELECT status FROM jobs WHERE id=$1`, live).scan(t, &s)
	if s != "running" {
		t.Errorf("live job status = %q, want running (untouched)", s)
	}
}

func TestRetryableInfraJobs_AndCreateRetry(t *testing.T) {
	dsn := dsnOrSkip(t)
	ctx := context.Background()
	db := setupSchema(t, dsn)
	store := disp.NewPGStore(db)

	taskID, _, _ := seedTask(t, db, "in_progress")
	failed := insertJob(t, db, taskID, "failed", "infra_error", 1, 0)

	cands, err := store.RetryableInfraJobs(ctx, 2, 50)
	if err != nil {
		t.Fatalf("RetryableInfraJobs: %v", err)
	}
	if len(cands) != 1 || cands[0].JobID != failed || cands[0].Attempt != 1 {
		t.Fatalf("candidates = %+v, want the attempt-1 infra_error job", cands)
	}

	retryID, err := store.CreateRetryJob(ctx, cands[0], "stub")
	if err != nil {
		t.Fatalf("CreateRetryJob: %v", err)
	}
	var attempt int
	var parent uuid.UUID
	mustQuery(t, db, `SELECT attempt, parent_job_id FROM jobs WHERE id=$1`, retryID).scan(t, &attempt, &parent)
	if attempt != 2 || parent != failed {
		t.Errorf("retry job = (attempt %d, parent %v), want (2, %v)", attempt, parent, failed)
	}

	// With a newer job present, the failed one is no longer a candidate.
	cands2, _ := store.RetryableInfraJobs(ctx, 2, 50)
	for _, c := range cands2 {
		if c.JobID == failed {
			t.Errorf("attempt-1 job still a retry candidate after a successor exists")
		}
	}

	// An attempt-2 infra_error with no successor is past the cap → not a candidate.
	taskID2, _, _ := seedTask(t, db, "in_progress")
	insertJob(t, db, taskID2, "failed", "infra_error", 2, 0)
	cands3, _ := store.RetryableInfraJobs(ctx, 2, 50)
	for _, c := range cands3 {
		if c.TaskID == taskID2 {
			t.Errorf("attempt-2 job should be past the retry cap (attempt < 2)")
		}
	}
}

func TestLeaderElection_MutualExclusion(t *testing.T) {
	dsn := dsnOrSkip(t)
	ctx := context.Background()
	db := setupSchema(t, dsn)

	a, err := disp.AcquireLeadership(ctx, db)
	if err != nil {
		t.Fatalf("acquire A: %v", err)
	}
	if a == nil {
		t.Fatalf("first acquire returned nil (lock unexpectedly held)")
	}
	// A second contender on the same DB must fail to acquire.
	b, err := disp.AcquireLeadership(ctx, db)
	if err != nil {
		t.Fatalf("acquire B: %v", err)
	}
	if b != nil {
		_ = b.Release(ctx)
		t.Fatalf("second acquire succeeded while A holds the lock")
	}
	// After A releases, the lock is acquirable again.
	if err := a.Release(ctx); err != nil {
		t.Fatalf("release A: %v", err)
	}
	c, err := disp.AcquireLeadership(ctx, db)
	if err != nil || c == nil {
		t.Fatalf("re-acquire after release = (%v, %v), want held", c, err)
	}
	_ = c.Release(ctx)
}

// --- tiny query helper ------------------------------------------------------

type rowScanner struct{ row *sql.Row }

func mustQuery(t *testing.T, db *sql.DB, q string, args ...any) rowScanner {
	t.Helper()
	return rowScanner{row: db.QueryRow(q, args...)}
}

func (r rowScanner) scan(t *testing.T, dest ...any) {
	t.Helper()
	if err := r.row.Scan(dest...); err != nil {
		t.Fatalf("scan: %v", err)
	}
}
