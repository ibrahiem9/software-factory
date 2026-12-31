package safety

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/migrations"
	_ "github.com/lib/pq"
)

func database(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set")
	}
	root, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "safety_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = root.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = root.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); root.Close() })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	isolated := dsn + sep + "search_path=" + schema
	dir, err := filepath.Abs("../../local/migrations")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrations.New(dir, isolated)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	_, _ = m.Close()
	db, err := sql.Open("postgres", isolated)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
func seed(t *testing.T, db *sql.DB) (Scope, uuid.UUID) {
	t.Helper()
	project, task, job := uuid.New(), uuid.New(), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO projects(id,repo_full_name,namespace)VALUES($1,'org/repo','factory-test')`, []any{project}},
		{`INSERT INTO tasks(id,project_id,issue_number,branch_name,status)VALUES($1,$2,1,'factory/issue-1','in_progress')`, []any{task, project}},
		{`INSERT INTO jobs(id,task_id,phase,runtime_type,status,safety_epoch)VALUES($1,$2,'run','stub','leased',1)`, []any{job, task}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	return Scope{JobID: job, Profile: "stub-smoke", Repo: "org/repo", Branch: "factory/issue-1", Namespace: "factory-test", Tool: "stub", Destination: "local", MaxDurationSeconds: 60}, task
}

type jobsFunc func(context.Context) ([]JobRef, error)

func (f jobsFunc) Terminate(ctx context.Context) ([]JobRef, error) { return f(ctx) }
func cleanJobs() JobControl {
	return jobsFunc(func(context.Context) ([]JobRef, error) { return []JobRef{}, nil })
}
func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func TestDurableStopRevokesGrantsAndRequiresConfirmedHumanRecovery(t *testing.T) {
	db := database(t)
	scope, task := seed(t, db)
	p := &PGStore{DB: db}
	ctx := context.Background()
	grant, err := p.IssueGrant(ctx, 1, scope)
	requireNoError(t, err)
	requireNoError(t, p.CheckGrant(ctx, grant.Token, scope))
	pending := true
	jobs := jobsFunc(func(context.Context) ([]JobRef, error) {
		if pending {
			return []JobRef{{Namespace: scope.Namespace, Name: "worker-" + scope.JobID.String(), Kind: "Pod"}}, nil
		}
		return nil, nil
	})
	controller := &Controller{Store: p, Jobs: jobs}
	s, err := controller.Stop(ctx, "operator", "test shutdown")
	requireNoError(t, err)
	if !s.Stopped || s.Epoch != 2 || s.Status != "stopping" || len(s.ActiveJobs) != 1 {
		t.Fatalf("unexpected stop: %+v", s)
	}
	if _, err = p.CurrentEpoch(ctx); !errors.Is(err, ErrStopped) {
		t.Fatalf("stop gate = %v", err)
	}
	if err = p.CheckGrant(ctx, grant.Token, scope); !errors.Is(err, ErrStopped) {
		t.Fatalf("stopped grant = %v", err)
	}
	var revoked bool
	requireNoError(t, db.QueryRow(`SELECT revoked_at IS NOT NULL FROM capability_grants WHERE id=$1`, grant.ID).Scan(&revoked))
	if !revoked {
		t.Fatal("grant not durably revoked")
	}
	var jobStatus, taskStatus string
	requireNoError(t, db.QueryRow(`SELECT status FROM jobs WHERE id=$1`, scope.JobID).Scan(&jobStatus))
	requireNoError(t, db.QueryRow(`SELECT status FROM tasks WHERE id=$1`, task).Scan(&taskStatus))
	if jobStatus != "cancelled" || taskStatus != "cancelled" {
		t.Fatalf("old work not quarantined: %s %s", jobStatus, taskStatus)
	}
	s, err = controller.Stop(ctx, "operator", "repeat")
	requireNoError(t, err)
	if s.Epoch != 2 {
		t.Fatal("repeat stop advanced epoch")
	}
	restarted := &Controller{Store: &PGStore{DB: db}, Jobs: jobs}
	if _, err = restarted.Resume(ctx, "human-recovery", "inspected"); !errors.Is(err, ErrRecovery) {
		t.Fatalf("resumed active fleet: %v", err)
	}
	pending = false
	s, err = restarted.Reconcile(ctx)
	requireNoError(t, err)
	if s.Status != "stopped_confirmed" {
		t.Fatalf("clean stop not confirmed: %+v", s)
	}
	s, err = restarted.Resume(ctx, "human-recovery", "inspected and safe")
	requireNoError(t, err)
	if s.Stopped || s.Epoch != 3 || s.Status != "running" {
		t.Fatalf("resume = %+v", s)
	}
	if err = p.CheckEpoch(ctx, 1); !errors.Is(err, ErrEpoch) {
		t.Fatalf("old epoch accepted: %v", err)
	}
	if err = p.CheckGrant(ctx, grant.Token, scope); !errors.Is(err, ErrDenied) {
		t.Fatalf("revoked grant accepted after resume: %v", err)
	}
	requireNoError(t, db.QueryRow(`SELECT status FROM jobs WHERE id=$1`, scope.JobID).Scan(&jobStatus))
	if jobStatus != "cancelled" {
		t.Fatal("resume requeued old Job")
	}
	var actors int
	requireNoError(t, db.QueryRow(`SELECT count(*) FROM fleet_safety_events WHERE actor='human-recovery' AND action='resume'`).Scan(&actors))
	if actors != 1 {
		t.Fatal("recovery audit missing")
	}
}
func TestScopedGrantExpiryCompletionAndDenyUnknownProfiles(t *testing.T) {
	db := database(t)
	scope, _ := seed(t, db)
	p := &PGStore{DB: db}
	ctx := context.Background()
	for _, change := range []func(*Scope){func(s *Scope) { s.Profile = "github-code" }, func(s *Scope) { s.Namespace = "other" }, func(s *Scope) { s.Branch = "main" }, func(s *Scope) { s.Destination = "https://external" }, func(s *Scope) { s.MaxCostCents = 1 }, func(s *Scope) { s.MaxDurationSeconds = 301 }, func(s *Scope) { s.Tool = "browser" }} {
		bad := scope
		change(&bad)
		if _, err := p.IssueGrant(ctx, 1, bad); !errors.Is(err, ErrDenied) {
			t.Fatalf("bad scope allowed: %+v %v", bad, err)
		}
	}
	g, err := p.IssueGrant(ctx, 1, scope)
	requireNoError(t, err)
	mismatch := scope
	mismatch.MaxDurationSeconds = 50
	if err = p.CheckGrant(ctx, g.Token, mismatch); !errors.Is(err, ErrDenied) {
		t.Fatalf("scope changed: %v", err)
	}
	_, err = db.Exec(`UPDATE capability_grants SET expires_at=now()-interval '1 second' WHERE id=$1`, g.ID)
	requireNoError(t, err)
	if err = p.CheckGrant(ctx, g.Token, scope); !errors.Is(err, ErrDenied) {
		t.Fatalf("expired token accepted: %v", err)
	}
	g, err = p.IssueGrant(ctx, 1, scope)
	requireNoError(t, err)
	requireNoError(t, p.CompleteGrant(ctx, g.Token, scope))
	var status, code string
	requireNoError(t, db.QueryRow(`SELECT status,result_code FROM jobs WHERE id=$1`, scope.JobID).Scan(&status, &code))
	if status != "succeeded" || code != "completed" {
		t.Fatalf("completion = %s/%s", status, code)
	}
	if err = p.CompleteGrant(ctx, g.Token, scope); !errors.Is(err, ErrDenied) {
		t.Fatalf("duplicate completion accepted: %v", err)
	}
}
func TestUncertainDispatchPreventsConfirmationAndInventoryRace(t *testing.T) {
	db := database(t)
	scope, _ := seed(t, db)
	p := &PGStore{DB: db}
	ctx := context.Background()
	id, err := p.BeginDispatch(ctx, 1, scope.JobID, scope.Namespace, "worker-"+scope.JobID.String())
	requireNoError(t, err)
	if _, err = p.BeginDispatch(ctx, 1, scope.JobID, scope.Namespace, "worker-"+scope.JobID.String()); err == nil {
		t.Fatal("duplicate in-flight create admitted")
	}
	_, err = p.Stop(ctx, "operator", "stop during Kubernetes request")
	requireNoError(t, err)
	// A create can return after the inventory started. Its ending must not make
	// that stale empty inventory sufficient to confirm a stop.
	c := &Controller{Store: p, Jobs: jobsFunc(func(context.Context) ([]JobRef, error) { return nil, p.EndDispatch(ctx, id) })}
	s, err := c.Reconcile(ctx)
	requireNoError(t, err)
	if s.Status != "stopping" {
		t.Fatalf("stale inventory confirmed stop: %+v", s)
	}
	c.Jobs = cleanJobs()
	s, err = c.Reconcile(ctx)
	requireNoError(t, err)
	if s.Status != "stopped_confirmed" {
		t.Fatalf("fresh inventory not confirmed: %+v", s)
	}
}
func TestAmbiguousDispatchRequiresOperatorAttestation(t *testing.T) {
	db := database(t)
	scope, _ := seed(t, db)
	p := &PGStore{DB: db}
	ctx := context.Background()
	id, err := p.BeginDispatch(ctx, 1, scope.JobID, scope.Namespace, "worker-"+scope.JobID.String())
	requireNoError(t, err)
	c := &Controller{Store: p, Jobs: cleanJobs()}
	s, err := c.Stop(ctx, "operator", "uncertain request")
	requireNoError(t, err)
	if len(s.DispatchIntents) != 1 || s.Status != "stopping" {
		t.Fatalf("lost create intent: %+v", s)
	}
	if _, err = c.Resume(ctx, "recovery", "safe"); !errors.Is(err, ErrRecovery) {
		t.Fatalf("resumed unresolved create: %v", err)
	}
	if err = p.ResolveDispatch(ctx, id, "recovery", "request was terminated"); !errors.Is(err, ErrRecovery) {
		t.Fatalf("too-early resolution: %v", err)
	}
	_, err = db.Exec(`UPDATE fleet_dispatch_intents SET created_at=now()-interval '1 minute' WHERE id=$1`, id)
	requireNoError(t, err)
	_, err = c.ResolveDispatch(ctx, id, "recovery", "provider request terminated; exact Job absent")
	requireNoError(t, err)
	s, err = c.Reconcile(ctx)
	requireNoError(t, err)
	if s.Status != "stopped_confirmed" {
		t.Fatal("attested cleanup not confirmed")
	}
}
func TestBrokerHTTPSeparateRecoveryCredentialsAndStrictScope(t *testing.T) {
	db := database(t)
	scope, _ := seed(t, db)
	p := &PGStore{DB: db}
	ctx := context.Background()
	g, err := p.IssueGrant(ctx, 1, scope)
	requireNoError(t, err)
	c := &Controller{Store: p, Jobs: cleanJobs()}
	h := Handler{Controller: c, StopToken: "stop", ResumeToken: "recover", Actor: "operator", RecoveryActor: "human"}
	call := func(method, path, token string, body []byte) int {
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	b, _ := json.Marshal(scope)
	if code := call("POST", "/capabilities/check", g.Token, b); code != 200 {
		t.Fatalf("broker auth: %d", code)
	}
	if code := call("POST", "/admin/stop", g.Token, []byte(`{"reason":"escape"}`)); code != 401 {
		t.Fatalf("worker stopped fleet: %d", code)
	}
	if code := call("POST", "/admin/stop", "stop", []byte(`{"reason":"stop","actor":"forged"}`)); code != 400 {
		t.Fatalf("caller forged actor: %d", code)
	}
	if code := call("POST", "/admin/stop", "stop", []byte(`{"reason":"stop"}`)); code != 200 {
		t.Fatalf("stop: %d", code)
	}
	if code := call("POST", "/capabilities/check", g.Token, b); code != 403 {
		t.Fatalf("stopped broker: %d", code)
	}
	if code := call("POST", "/admin/resume", "stop", []byte(`{"reason":"resume"}`)); code != 401 {
		t.Fatalf("stop credential resumed: %d", code)
	}
	if code := call("POST", "/admin/resume", "recover", []byte(`{"reason":"inspected"}`)); code != 200 {
		t.Fatalf("separate recovery failed: %d", code)
	}
	// Broker token authentication remains available with no operator tokens.
	h.StopToken = ""
	if code := call("POST", "/capabilities/check", g.Token, b); code != 403 {
		t.Fatalf("broker incorrectly uses operator token: %d", code)
	}
}
func TestConcurrentGrantIssuanceAndStopFailsClosed(t *testing.T) {
	db := database(t)
	scope, _ := seed(t, db)
	p := &PGStore{DB: db}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var granted []Grant
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, err := p.IssueGrant(ctx, 1, scope)
			if err == nil {
				mu.Lock()
				granted = append(granted, g)
				mu.Unlock()
			} else if !errors.Is(err, ErrStopped) && !errors.Is(err, ErrDenied) {
				t.Errorf("issue: %v", err)
			}
		}()
	}
	_, err := p.Stop(ctx, "operator", "race")
	requireNoError(t, err)
	wg.Wait()
	for _, g := range granted {
		if err = p.CheckGrant(ctx, g.Token, scope); !errors.Is(err, ErrStopped) {
			t.Fatalf("race token escaped stop: %v", err)
		}
	}
	db.Close()
	if _, err = p.CurrentEpoch(context.Background()); err == nil {
		t.Fatal("unavailable policy store allowed work")
	}
}
func TestStopSurvivesUnavailableCleanupAndControllerRestart(t *testing.T) {
	db := database(t)
	_, _ = seed(t, db)
	p := &PGStore{DB: db}
	c := &Controller{Store: p}
	s, err := c.Stop(context.Background(), "operator", "broker/API outage")
	requireNoError(t, err)
	if !s.Stopped || s.Status != "stopping" || len(s.Failures) == 0 {
		t.Fatalf("cleanup outage treated as confirmation: %+v", s)
	}
	restarted := &Controller{Store: &PGStore{DB: db}, Jobs: jobsFunc(func(context.Context) ([]JobRef, error) { return nil, errors.New("Kubernetes unreachable") })}
	s, err = restarted.Reconcile(context.Background())
	requireNoError(t, err)
	if s.Epoch != 2 || s.Status != "stopping" {
		t.Fatalf("restart cleared stop: %+v", s)
	}
	if _, err = restarted.Resume(context.Background(), "human", "attempt"); !errors.Is(err, ErrRecovery) {
		t.Fatalf("outage allowed recovery: %v", err)
	}
}

func TestCleanupFencePreventsStaleControllerDeletingRecoveredWork(t *testing.T) {
	db := database(t)
	p := &PGStore{DB: db}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := &Controller{Store: p, Jobs: cleanJobs()}
	s, err := c.Stop(ctx, "operator", "stop")
	requireNoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	c.Jobs = jobsFunc(func(context.Context) ([]JobRef, error) { close(entered); <-release; return nil, nil })
	cleanupDone := make(chan error, 1)
	go func() { _, err := c.Reconcile(ctx); cleanupDone <- err }()
	<-entered
	// Recovery must wait for destructive cleanup to finish, even when it has
	// previously observed stopped_confirmed from another controller instance.
	recovered := make(chan error, 1)
	go func() { _, err := p.resume(ctx, s.Epoch, "human", "inspected"); recovered <- err }()
	select {
	case err := <-recovered:
		close(release)
		t.Fatalf("recovery crossed live destructive cleanup: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	// Persisting another stop remains independent of the cleanup fence.
	_, err = p.Stop(ctx, "operator", "still stopped")
	requireNoError(t, err)
	close(release)
	requireNoError(t, <-cleanupDone)
	requireNoError(t, <-recovered)
	c.Jobs = jobsFunc(func(context.Context) ([]JobRef, error) {
		t.Error("stale cleanup touched recovered fleet")
		return nil, nil
	})
	s, err = c.Reconcile(ctx)
	requireNoError(t, err)
	if s.Stopped || s.Epoch != 3 {
		t.Fatalf("recovery state: %+v", s)
	}
}
