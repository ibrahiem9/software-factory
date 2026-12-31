package planning

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"gopkg.in/yaml.v3"

	"github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/migrations"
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
	schema := "plan_" + uuid.NewString()[:8]
	if _, err = root.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = root.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); root.Close() })
	sep := "?"
	for _, c := range dsn {
		if c == '?' {
			sep = "&"
			break
		}
	}
	isolated := dsn + sep + "search_path=" + schema
	dir, err := filepath.Abs("../../local/migrations")
	if err != nil {
		t.Fatal(err)
	}
	mig, err := migrations.New(dir, isolated)
	if err != nil {
		t.Fatal(err)
	}
	if err = mig.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	_, _ = mig.Close()
	db, err := sql.Open("postgres", isolated)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

type remoteIssues struct {
	mu      sync.Mutex
	items   map[string]gitprovider.Issue
	lost    bool
	creates int
}

func (r *remoteIssues) EnsureIssue(_ context.Context, owner, repo, id, title, body string) (gitprovider.Issue, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i, ok := r.items[id]; ok {
		return i, nil
	}
	r.creates++
	i := gitprovider.Issue{Number: r.creates, Title: title, Body: body + "\n\n<!-- factory-issue:" + id + " -->"}
	r.items[id] = i
	if r.lost {
		r.lost = false
		return gitprovider.Issue{}, errors.New("response lost after create")
	}
	return i, nil
}
func (r *remoteIssues) FindIssue(_ context.Context, owner, repo, id, title, body string) (gitprovider.Issue, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i, ok := r.items[id]
	return i, ok, nil
}

func (r *remoteIssues) GetIssue(_ context.Context, owner, repo string, number int) (gitprovider.Issue, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, i := range r.items {
		if i.Number == number {
			return i, nil
		}
	}
	return gitprovider.Issue{}, errors.New("not found")
}
func seed(t *testing.T, db *sql.DB) (*Service, uuid.UUID, Plan) {
	t.Helper()
	p, m := fixture()
	m.ProjectKey = "f3-" + uuid.NewString()[:8]
	m.Repo = "acme/" + m.ProjectKey
	m.Namespace = "factory-" + m.ProjectKey
	m.PlanApprover = "operator1"
	m.Version = 1
	m.MaxConcurrentJobs = 2
	pid, rid := uuid.New(), uuid.New()
	raw, _ := yaml.Marshal(m)
	exec(t, db, `INSERT INTO projects(id,repo_full_name,namespace,factory_project_key,run_budget_usd,daily_budget_usd,max_concurrent_jobs) VALUES($1,$2,$3,$4,40,20,2)`, pid, m.Repo, m.Namespace, m.ProjectKey)
	exec(t, db, `INSERT INTO factory_intakes(id,project_id,project_key,manifest_version,manifest_sha256,artifact_sha256,manifest_uri,artifact_uri,manifest_yaml,status,repo_ready,namespace_ready) VALUES($1,$2,$3,1,'manifest',$4,'s3://test/manifest','s3://test/artifact',$5,'ready',true,true)`, rid, pid, m.ProjectKey, m.ArtifactSHA256, string(raw))
	return &Service{DB: db, Issues: &remoteIssues{items: map[string]gitprovider.Issue{}}, Actor: m.PlanApprover}, rid, p
}
func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}
func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
func must(t *testing.T, r Record, e error) Record {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func propose(t *testing.T, s *Service, id uuid.UUID, p Plan) Record {
	t.Helper()
	r, e := s.Propose(context.Background(), id, p)
	return must(t, r, e)
}
func approve(t *testing.T, s *Service, id uuid.UUID, d string) Record {
	t.Helper()
	r, e := s.Approve(context.Background(), id, d)
	return must(t, r, e)
}
func publish(t *testing.T, s *Service, id uuid.UUID, d string) Record {
	t.Helper()
	r, e := s.Publish(context.Background(), id, d)
	return must(t, r, e)
}
func schedule(t *testing.T, s *Service, id uuid.UUID, d string) Record {
	t.Helper()
	r, e := s.ScheduleSmoke(context.Background(), id, d)
	return must(t, r, e)
}

func TestPlanReplayRestartApproval(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	ctx := context.Background()
	rec := propose(t, s, id, p)
	replay := propose(t, s, id, p)
	if replay.Digest != rec.Digest {
		t.Fatal("replay digest changed")
	}
	if _, e := s.ScheduleSmoke(ctx, id, rec.Digest); !errors.Is(e, ErrApproval) {
		t.Fatal(e)
	}
	if _, e := s.Approve(ctx, id, "stale"); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	other := *s
	other.Actor = "someone-else"
	if _, e := other.Approve(ctx, id, rec.Digest); !errors.Is(e, ErrApproval) {
		t.Fatal(e)
	}
	approve(t, s, id, rec.Digest)
	approve(t, s, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM audit_events WHERE action='factory_plan_approved'`); n != 1 {
		t.Fatal(n)
	}
	remote := s.Issues.(*remoteIssues)
	remote.lost = true
	if _, e := s.Publish(ctx, id, rec.Digest); e == nil {
		t.Fatal("expected lost response")
	}
	restarted := &Service{DB: db, Issues: remote, Actor: s.Actor}
	publish(t, restarted, id, rec.Digest)
	publish(t, restarted, id, rec.Digest)
	if remote.creates != 2 {
		t.Fatalf("duplicate remote issues: %d", remote.creates)
	}
	schedule(t, restarted, id, rec.Digest)
	schedule(t, restarted, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 1 {
		t.Fatalf("dependent scheduled or duplicate job: %d", n)
	}
	// New scope retires queued work and requires approval again.
	p.Issues[0].Deliverable = "Changed UI scope"
	revised := propose(t, s, id, p)
	if revised.Digest == rec.Digest || revised.Approved {
		t.Fatal("revision retained approval")
	}
	if _, e := s.ScheduleSmoke(ctx, id, rec.Digest); !errors.Is(e, ErrApproval) {
		t.Fatal(e)
	}
	if n := count(t, db, `SELECT count(*) FROM jobs WHERE status='cancelled'`); n != 1 {
		t.Fatal(n)
	}
	if _, e := s.Approve(ctx, id, rec.Digest); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	approve(t, s, id, revised.Digest)
	publish(t, s, id, revised.Digest)
	schedule(t, s, id, revised.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 2 {
		t.Fatal(n)
	}
}

func TestControlledConcurrentDependencySmoke(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	ctx := context.Background()
	// Two independent predecessors and one dependent: the third stays parked.
	independent := p.Issues[1]
	independent.ID = "schema"
	independent.Title = "Schema"
	p.Issues = append(p.Issues, independent)
	p.Issues[0].Prerequisites = []string{"api", "schema"}
	rec := propose(t, s, id, p)
	approve(t, s, id, rec.Digest)
	publish(t, s, id, rec.Digest)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for n := 0; n < 4; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, e := s.ScheduleSmoke(ctx, id, rec.Digest); errs <- e }()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 2 {
		t.Fatal(n)
	}
	ds := dispatcher.NewPGStore(db)
	a, e := ds.LeaseNextJob(ctx, "smoke-a", time.Hour)
	if e != nil || a == nil {
		t.Fatalf("lease a: %v %v", a, e)
	}
	b, e := ds.LeaseNextJob(ctx, "smoke-b", time.Hour)
	if e != nil || b == nil || b.JobID == a.JobID {
		t.Fatalf("lease b: %v %v", b, e)
	}
	if c, e := ds.LeaseNextJob(ctx, "smoke-c", time.Hour); e != nil || c != nil {
		t.Fatalf("descendant leased: %v %v", c, e)
	}
	// Controlled executor barrier proves overlap, rather than serial completion.
	entered := make(chan uuid.UUID, 2)
	release := make(chan struct{})
	finished := make(chan error, 2)
	for _, j := range []*dispatcher.JobContext{a, b} {
		go func(j *dispatcher.JobContext) {
			entered <- j.JobID
			<-release
			_, e := db.Exec(`UPDATE jobs SET status='succeeded',result_code='completed' WHERE id=$1`, j.JobID)
			finished <- e
		}(j)
	}
	<-entered
	<-entered
	if n := count(t, db, `SELECT count(*) FROM jobs WHERE status='leased'`); n != 2 {
		t.Fatal(n)
	}
	p.Issues[0].Deliverable = "active scope change"
	if _, e := s.Propose(ctx, id, p); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	close(release)
	for n := 0; n < 2; n++ {
		if e := <-finished; e != nil {
			t.Fatal(e)
		}
	}
	// Worker completion alone does not unlock a descendant.
	schedule(t, s, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 2 {
		t.Fatal(n)
	}
	if _, e := s.Outcome(ctx, id, rec.Digest, "api", "merged_verified", "PR #1 at revision abc", true, false); !errors.Is(e, ErrInvalid) {
		t.Fatal(e)
	}
	_, e = s.Outcome(ctx, id, rec.Digest, "api", "merged_verified", "PR #1 merged at abc; integration suite passed", true, true)
	if e != nil {
		t.Fatal(e)
	}
	_, e = s.Outcome(ctx, id, rec.Digest, "schema", "blocked", "schema validation failed", false, false)
	if e != nil {
		t.Fatal(e)
	}
	schedule(t, s, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 2 {
		t.Fatal(n)
	}
	result, e := s.Get(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	for _, i := range result.Issues {
		if i.ID == "ui" && !strings.Contains(i.Evidence, "blocked dependency") {
			t.Fatalf("missing blocked reason: %+v", i)
		}
	}
	blob, _ := json.Marshal(result)
	t.Logf("controlled smoke evidence: %s", blob)
}

func TestDependencyUnlockAndBudget(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	ctx := context.Background()
	rec := propose(t, s, id, p)
	approve(t, s, id, rec.Digest)
	publish(t, s, id, rec.Digest)
	schedule(t, s, id, rec.Digest)
	exec(t, db, `UPDATE jobs SET status='succeeded',result_code='completed'`)
	_, e := s.Outcome(ctx, id, rec.Digest, "api", "merged_verified", "PR merged abc; integration passed abc", true, true)
	if e != nil {
		t.Fatal(e)
	}
	// Limit current manifest budget to the root reservation so the child waits.
	var raw string
	if e = db.QueryRow(`SELECT manifest_yaml FROM factory_intakes WHERE id=$1`, id).Scan(&raw); e != nil {
		t.Fatal(e)
	}
	var m map[string]any
	if e = yaml.Unmarshal([]byte(raw), &m); e != nil {
		t.Fatal(e)
	}
	m["daily_budget_usd"] = 4
	limited, _ := yaml.Marshal(m)
	exec(t, db, `UPDATE factory_intakes SET manifest_yaml=$2 WHERE id=$1`, id, string(limited))
	schedule(t, s, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 1 {
		t.Fatalf("budget bypassed: %d", n)
	}
	exec(t, db, `UPDATE factory_intakes SET manifest_yaml=$2 WHERE id=$1`, id, raw)
	schedule(t, s, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 2 {
		t.Fatalf("verified predecessor did not unlock: %d", n)
	}
	schedule(t, s, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 2 {
		t.Fatal(n)
	}
}

func TestRevisionRestorationAndRemoteDrift(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	ctx := context.Background()
	original := propose(t, s, id, p)
	approve(t, s, id, original.Digest)
	publish(t, s, id, original.Digest)
	schedule(t, s, id, original.Digest)
	p.Issues[0].Deliverable = "Scope B"
	middle := propose(t, s, id, p)
	p, _ = fixture()
	restored := propose(t, s, id, p)
	if restored.Digest == original.Digest || restored.Revision == original.Revision || restored.Revision == middle.Revision || restored.Approved {
		t.Fatal("restored scope retained old approval identity")
	}
	approve(t, s, id, restored.Digest)
	publish(t, s, id, restored.Digest)
	schedule(t, s, id, restored.Digest)
	if n := count(t, db, `SELECT count(*) FROM tasks`); n != 2 {
		t.Fatalf("restored revision reused old task: %d", n)
	}
	remote := s.Issues.(*remoteIssues)
	remote.mu.Lock()
	for key, i := range remote.items {
		i.Body += "unapproved change"
		remote.items[key] = i
	}
	remote.mu.Unlock()
	if _, e := s.ScheduleSmoke(ctx, id, restored.Digest); !errors.Is(e, ErrApproval) {
		t.Fatal(e)
	}
	current, e := s.Get(ctx, id)
	if e != nil || current.Approved {
		t.Fatalf("drift approval: %+v %v", current, e)
	}
	if j, e := dispatcher.NewPGStore(db).LeaseNextJob(ctx, "drift", time.Hour); e != nil || j != nil {
		t.Fatalf("drift dispatched: %v %v", j, e)
	}
}

func TestOutstandingReservationsSurviveUTCDateChange(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	// Roots cost $12 each, only one fits the $20 daily budget.
	p.Issues[0].Prerequisites = nil
	for n := range p.Issues {
		p.Issues[n].EstimateCents = 1200
	}
	rec := propose(t, s, id, p)
	approve(t, s, id, rec.Digest)
	publish(t, s, id, rec.Digest)
	schedule(t, s, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 1 {
		t.Fatal(n)
	}
	exec(t, db, `UPDATE tasks SET created_at=now()-interval '2 days'`)
	schedule(t, s, id, rec.Digest)
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 1 {
		t.Fatalf("midnight discarded outstanding reservation: %d", n)
	}
	var evidence string
	if e := db.QueryRow(`SELECT evidence FROM factory_plan_issues WHERE state='waiting'`).Scan(&evidence); e != nil {
		t.Fatal(e)
	}
	if evidence != "waiting for run or daily budget capacity" {
		t.Fatal(evidence)
	}
}

func TestF3MigrationRoundTrip(t *testing.T) {
	db := database(t)
	down, e := os.ReadFile("../../local/migrations/000010_factory_plans.down.sql")
	if e != nil {
		t.Fatal(e)
	}
	exec(t, db, string(down))
	up, e := os.ReadFile("../../local/migrations/000010_factory_plans.up.sql")
	if e != nil {
		t.Fatal(e)
	}
	exec(t, db, string(up))
	s, id, p := seed(t, db)
	rec := propose(t, s, id, p)
	approve(t, s, id, rec.Digest)
}

func TestAmbiguousPublicationNeverRepeatsCreate(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	ctx := context.Background()
	rec := propose(t, s, id, p)
	approve(t, s, id, rec.Digest)
	// Simulate restart after the intent commit while the remote create is still
	// in flight and absent from issue listings. No publisher may POST again.
	exec(t, db, `UPDATE factory_plan_issues SET publication_started=true WHERE run_id=$1 AND stable_id='api'`, id)
	for n := 0; n < 3; n++ {
		restarted := &Service{DB: db, Issues: s.Issues, Actor: s.Actor}
		if _, e := restarted.Publish(ctx, id, rec.Digest); !errors.Is(e, ErrConflict) {
			t.Fatalf("ambiguous publication retried: %v", e)
		}
	}
	remote := s.Issues.(*remoteIssues)
	if remote.creates != 0 {
		t.Fatalf("duplicate in-flight POST: %d", remote.creates)
	}
	var root Issue
	for _, i := range rec.Plan.Issues {
		if i.ID == "api" {
			root = i
		}
	}
	// The original in-flight request becomes visible; a fresh process recovers
	// it and publishes only the remaining issue.
	stable := StableID(id.String(), rec.Digest, root.ID)
	if _, e := remote.EnsureIssue(ctx, "acme", "repo", stable, root.Title, Body(root, "s3://test/artifact")); e != nil {
		t.Fatal(e)
	}
	publish(t, s, id, rec.Digest)
	if remote.creates != 2 {
		t.Fatalf("recovered publication duplicated issue: %d", remote.creates)
	}
}
