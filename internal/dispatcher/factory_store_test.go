package dispatcher_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	_ "github.com/lib/pq"

	disp "github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	"github.com/ibrahiem9/software-factory-public/internal/migrations"
)

// Every test has a disposable schema so global capacity assertions are not
// affected by jobs left by other store tests.
func factoryDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set")
	}
	base, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "dispatch_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = base.Exec(`CREATE SCHEMA ` + schema); err != nil {
		base.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = base.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); base.Close() })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	_, here, _, _ := runtime.Caller(0)
	m, err := migrations.New(filepath.Join(filepath.Dir(here), "..", "..", "local", "migrations"), u.String())
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	_, _ = m.Close()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
func factoryExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}
func factoryRun(t *testing.T, db *sql.DB, capacity int) (uuid.UUID, uuid.UUID) {
	t.Helper()
	project, run := uuid.New(), uuid.New()
	factoryExec(t, db, `INSERT INTO projects(id,repo_full_name,namespace,factory_project_key,max_concurrent_jobs,run_budget_usd,daily_budget_usd) VALUES($1,$2,$3,$4,$5,40,20)`, project, "test/"+project.String(), "test-"+project.String(), project.String(), capacity)
	factoryExec(t, db, `INSERT INTO factory_intakes(id,project_id,project_key,manifest_version,manifest_sha256,artifact_sha256,manifest_uri,artifact_uri,manifest_yaml,status) VALUES($1,$2,$3,1,'sha','sha','s3://manifest','s3://artifact','manifest','ready')`, run, project, project.String())
	factoryExec(t, db, `INSERT INTO factory_plans(run_id,digest,document,approved_digest) VALUES($1,'digest','{}','digest')`, run)
	return project, run
}
func factoryJob(t *testing.T, db *sql.DB, project, run uuid.UUID, number, depth int) (uuid.UUID, uuid.UUID) {
	t.Helper()
	task, job := uuid.New(), uuid.New()
	factoryExec(t, db, `INSERT INTO tasks(id,project_id,issue_number,branch_name,status) VALUES($1,$2,$3,$4,'queued')`, task, project, number, "feat/test")
	factoryExec(t, db, `INSERT INTO jobs(id,task_id,phase,status,runtime_type) VALUES($1,$2,'run','queued','stub')`, job, task)
	factoryExec(t, db, `INSERT INTO factory_plan_issues(run_id,stable_id,issue_number,task_id,estimate_cents,depth,state) VALUES($1,$2,$3,$4,100,$5,'scheduled')`, run, "issue-"+fmt.Sprint(number), number, task, depth)
	return task, job
}

func TestFactoryLeaseApprovalDependenciesAndRestart(t *testing.T) {
	db := factoryDB(t)
	ctx := context.Background()
	project, run := factoryRun(t, db, 2)
	// Dependent has a lower issue number but cannot overtake either ready root.
	_, dependent := factoryJob(t, db, project, run, 1, 1)
	_, root := factoryJob(t, db, project, run, 2, 0)
	_, independent := factoryJob(t, db, project, run, 3, 0)
	factoryExec(t, db, `INSERT INTO factory_plan_edges VALUES($1,'issue-1','issue-2')`, run)
	store := disp.NewPGStore(db)
	first, err := store.LeaseNextJob(ctx, "first", time.Hour)
	if err != nil || first == nil || first.JobID != root {
		t.Fatalf("first lease=%+v err=%v", first, err)
	}
	// A fresh Store represents controller restart; leased roots keep capacity.
	store = disp.NewPGStore(db)
	second, err := store.LeaseNextJob(ctx, "restart", time.Hour)
	if err != nil || second == nil || second.JobID != independent {
		t.Fatalf("second lease=%+v err=%v", second, err)
	}
	if next, err := store.LeaseNextJob(ctx, "third", time.Hour); err != nil || next != nil {
		t.Fatalf("capacity/dependency lease=%+v err=%v", next, err)
	}
	factoryExec(t, db, `UPDATE jobs SET status='succeeded' WHERE id=$1`, root)
	// PR completion alone does not release descendants.
	if next, err := store.LeaseNextJob(ctx, "third", time.Hour); err != nil || next != nil {
		t.Fatalf("unverified dependency lease=%+v err=%v", next, err)
	}
	factoryExec(t, db, `UPDATE factory_plan_issues SET state='blocked',evidence='failed checks' WHERE run_id=$1 AND stable_id='issue-2'`, run)
	if next, err := store.LeaseNextJob(ctx, "third", time.Hour); err != nil || next != nil {
		t.Fatalf("blocked dependency lease=%+v err=%v", next, err)
	}
	factoryExec(t, db, `UPDATE factory_plan_issues SET state='merged_verified',evidence='merge SHA and passing integration' WHERE run_id=$1 AND stable_id='issue-2'`, run)
	factoryExec(t, db, `UPDATE factory_plans SET approved_digest=NULL WHERE run_id=$1`, run)
	if next, err := store.LeaseNextJob(ctx, "third", time.Hour); err != nil || next != nil {
		t.Fatalf("unapproved lease=%+v err=%v", next, err)
	}
	factoryExec(t, db, `UPDATE factory_plans SET approved_digest=digest WHERE run_id=$1`, run)
	factoryExec(t, db, `UPDATE jobs SET runtime_type='claude_code' WHERE id=$1`, dependent)
	if next, err := store.LeaseNextJob(ctx, "third", time.Hour); err != nil || next != nil {
		t.Fatalf("autonomous runtime lease=%+v err=%v", next, err)
	}
	factoryExec(t, db, `UPDATE jobs SET runtime_type='stub' WHERE id=$1`, dependent)
	next, err := store.LeaseNextJob(ctx, "third", time.Hour)
	if err != nil || next == nil || next.JobID != dependent {
		t.Fatalf("verified descendant lease=%+v err=%v", next, err)
	}
	// Expired factory leases remain parked until active Job/PR reconciliation.
	factoryExec(t, db, `UPDATE jobs SET lease_expires_at=now()-interval '1 minute' WHERE id=$1`, dependent)
	if count, err := store.ReclaimExpiredLeases(ctx); err != nil || count != 0 {
		t.Fatalf("factory leases reclaimed=%d err=%v", count, err)
	}
}

func TestFactoryConcurrentLeasesRespectProjectAndGlobalCapacity(t *testing.T) {
	db := factoryDB(t)
	for projectIndex := 0; projectIndex < 3; projectIndex++ {
		project, run := factoryRun(t, db, 2)
		for issue := 1; issue <= 4; issue++ {
			factoryJob(t, db, project, run, issue, 0)
		}
	}
	var wg sync.WaitGroup
	results := make(chan *disp.JobContext, 12)
	failures := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			job, err := disp.NewPGStore(db).LeaseNextJob(context.Background(), "concurrent", time.Hour)
			if err != nil {
				failures <- err
			}
			if job != nil {
				results <- job
			}
		}()
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	count := 0
	for range results {
		count++
	}
	if count != 4 {
		t.Fatalf("leased=%d want global cap 4", count)
	}
	rows, err := db.Query(`SELECT t.project_id,count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.status='leased' GROUP BY t.project_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var project uuid.UUID
		var active int
		if err := rows.Scan(&project, &active); err != nil {
			t.Fatal(err)
		}
		if active > 2 {
			t.Fatalf("project %s active=%d", project, active)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestFactoryLeaseRechecksSpendAndManifestVersion(t *testing.T) {
	db := factoryDB(t)
	ctx := context.Background()
	project, run := factoryRun(t, db, 2)
	_, billed := factoryJob(t, db, project, run, 1, 0)
	_, candidate := factoryJob(t, db, project, run, 2, 0)
	factoryExec(t, db, `UPDATE jobs SET status='succeeded' WHERE id=$1`, billed)
	session, usage := uuid.New(), uuid.New()
	factoryExec(t, db, `INSERT INTO sessions(id,job_id) VALUES($1,$2)`, session, billed)
	factoryExec(t, db, `INSERT INTO session_usage(id,session_id,model,runtime,cost_usd) VALUES($1,$2,'stub','codex',20)`, usage, session)
	// A revision can remove the old issue-plan link, but cannot erase costs
	// already charged to the project before that revision.
	factoryExec(t, db, `DELETE FROM factory_plan_issues WHERE run_id=$1 AND issue_number=1`, run)
	store := disp.NewPGStore(db)
	if next, err := store.LeaseNextJob(ctx, "budget", time.Hour); err != nil || next != nil {
		t.Fatalf("daily cap lease=%+v err=%v", next, err)
	}
	factoryExec(t, db, `UPDATE projects SET daily_budget_usd=100,run_budget_usd=20 WHERE id=$1`, project)
	if next, err := store.LeaseNextJob(ctx, "budget", time.Hour); err != nil || next != nil {
		t.Fatalf("run cap lease=%+v err=%v", next, err)
	}
	factoryExec(t, db, `UPDATE projects SET run_budget_usd=40 WHERE id=$1`, project)
	newer := uuid.New()
	factoryExec(t, db, `INSERT INTO factory_intakes(id,project_id,project_key,manifest_version,manifest_sha256,artifact_sha256,manifest_uri,artifact_uri,manifest_yaml) VALUES($1,$2,$3,2,'newsha','sha','s3://manifest','s3://artifact','next manifest')`, newer, project, project.String())
	if next, err := store.LeaseNextJob(ctx, "version", time.Hour); err != nil || next != nil {
		t.Fatalf("stale manifest lease=%+v err=%v", next, err)
	}
	factoryExec(t, db, `DELETE FROM factory_intakes WHERE id=$1`, newer)
	next, err := store.LeaseNextJob(ctx, "budget", time.Hour)
	if err != nil || next == nil || next.JobID != candidate {
		t.Fatalf("below budget lease=%+v err=%v", next, err)
	}
}

func TestFactoryInfraFailureRequiresOperatorReconciliation(t *testing.T) {
	db := factoryDB(t)
	project, run := factoryRun(t, db, 2)
	_, factoryFailed := factoryJob(t, db, project, run, 1, 0)
	factoryExec(t, db, `UPDATE jobs SET status='failed',result_code='infra_error',completed_at=now() WHERE id=$1`, factoryFailed)
	legacy, legacyRun := factoryRun(t, db, 2)
	factoryExec(t, db, `UPDATE projects SET factory_project_key=NULL WHERE id=$1`, legacy)
	_, legacyFailed := factoryJob(t, db, legacy, legacyRun, 1, 0)
	factoryExec(t, db, `UPDATE jobs SET status='failed',result_code='infra_error',completed_at=now() WHERE id=$1`, legacyFailed)
	candidates, err := disp.NewPGStore(db).RetryableInfraJobs(context.Background(), 2, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].JobID != legacyFailed {
		t.Fatalf("retry candidates=%+v; want only legacy failure %s", candidates, legacyFailed)
	}
}
