package reviewarchive_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/reviewarchive"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	_ "github.com/lib/pq"
)

func ptr[T any](v T) *T { return &v }
func policy() reviewpolicy.Policy {
	return reviewpolicy.Policy{Revision: "operator-v1", RequiredChecks: []reviewpolicy.CheckID{{Phase: "checks", Name: "test"}, {Phase: "acceptance", Name: "scenario"}}, MinimumConfidence: .9, MaxEvidenceAge: 15 * time.Minute, MaxCorrectionRounds: ptr(2), MaxReviewRounds: 2}
}
func packet(p reviewpolicy.Policy, run uuid.UUID) reviewpolicy.Packet {
	digest, _ := reviewpolicy.PolicyDigest(p)
	target := reviewpolicy.Target{Repository: "org/repo", RunID: run.String(), PullRequest: 7, HeadSHA: strings.Repeat("a", 40), PolicyRevision: p.Revision, PolicySHA256: digest}
	e := reviewpolicy.Evidence{Target: target, ObservedAt: time.Now().UTC().Add(-time.Minute), URI: "s3://evidence/report"}
	result := reviewpolicy.Packet{Target: target, AuthorJobID: "author", Risk: "low", CorrectionRounds: ptr(0), ReviewRounds: 1,
		Review: reviewpolicy.Review{Evidence: e, JobID: "reviewer", Decision: "approve", Confidence: ptr(.95), Findings: []reviewpolicy.Finding{}}}
	for _, id := range p.RequiredChecks {
		result.Checks = append(result.Checks, reviewpolicy.Check{Evidence: e, CheckID: id, Status: "passed", ExitCode: ptr(0)})
	}
	return result
}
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
	schema := "review_" + uuid.NewString()[:8]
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
func service(t *testing.T) (*reviewarchive.Service, uuid.UUID) {
	t.Helper()
	db := database(t)
	run, project := uuid.New(), uuid.New()
	if _, err := db.Exec(`INSERT INTO projects(id,repo_full_name,namespace) VALUES($1,'org/repo','review-test')`, project); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO factory_intakes(id,project_id,project_key,manifest_version,manifest_sha256,artifact_sha256,manifest_uri,artifact_uri,manifest_yaml,status) VALUES($1,$2,'review-test',1,'manifest','artifact','s3://manifest','s3://artifact','operator-manifest','ready')`, run, project); err != nil {
		t.Fatal(err)
	}
	return &reviewarchive.Service{DB: db, Actor: "operator", Policy: policy()}, run
}
func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func assertCount(t *testing.T, db *sql.DB, query string, want int) {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Fatalf("count=%d want %d", n, want)
	}
}

func TestArchiveRoundTripReplayAndDrift(t *testing.T) {
	s, run := service(t)
	ctx := context.Background()
	id := uuid.New()
	p := packet(s.Policy, run)
	// Offset representation is part of the typed packet digest and must survive DB storage.
	p.Checks[0].ObservedAt = p.Checks[0].ObservedAt.In(time.FixedZone("offset", -5*3600))
	rec, err := s.Submit(ctx, run, id, p)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Recorded.Decision != "evidence_passed" || rec.Current.Decision != "evidence_passed" || rec.Actor != "operator" || rec.Provenance != "operator_attestation" {
		t.Fatalf("record: %+v", rec)
	}
	if !bytes.Equal(marshal(t, rec.Packet), marshal(t, p)) {
		t.Fatal("packet changed")
	}
	restarted := &reviewarchive.Service{DB: s.DB, Actor: s.Actor, Policy: s.Policy}
	replay, err := restarted.Submit(ctx, run, id, p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(marshal(t, rec.Recorded), marshal(t, replay.Recorded)) {
		t.Fatal("replay rewrote historical result")
	}
	assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 1)
	assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
	assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
	assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 1)
	p.Risk = "security"
	if _, err = s.Submit(ctx, run, id, p); !errors.Is(err, reviewarchive.ErrConflict) {
		t.Fatalf("changed packet: %v", err)
	}
	restarted.Policy.MinimumConfidence = .99
	drift, err := restarted.Get(ctx, run, id)
	if err != nil {
		t.Fatal(err)
	}
	if drift.Recorded.Decision != "evidence_passed" || drift.Current.Decision != "blocked" {
		t.Fatal("policy drift reused historical pass")
	}
	restarted.Policy = s.Policy
	restarted.Actor = "another-operator"
	if _, err = restarted.Submit(ctx, run, id, rec.Packet); !errors.Is(err, reviewarchive.ErrConflict) {
		t.Fatalf("actor replay: %v", err)
	}
	if _, err = s.Get(ctx, uuid.New(), id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-run read: %v", err)
	}
	for _, statement := range []string{`UPDATE factory_review_evidence SET actor='other'`, `DELETE FROM factory_review_evidence`, `TRUNCATE factory_review_evidence`} {
		if _, err = s.DB.Exec(statement); err == nil {
			t.Fatal("archive mutation allowed")
		}
	}
}

func TestArchiveExpiry(t *testing.T) {
	s, run := service(t)
	s.Policy.MaxEvidenceAge = 2 * time.Second
	p := packet(s.Policy, run)
	observed := time.Now().UTC().Add(-time.Second)
	p.Review.ObservedAt = observed
	for i := range p.Checks {
		p.Checks[i].ObservedAt = observed
	}
	id := uuid.New()
	rec, err := s.Submit(context.Background(), run, id, p)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Recorded.Decision != "evidence_passed" {
		t.Fatalf("initial: %+v", rec.Recorded)
	}
	time.Sleep(1100 * time.Millisecond)
	rec, err = s.Get(context.Background(), run, id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Recorded.Decision != "evidence_passed" || rec.Current.Decision != "blocked" {
		t.Fatal("expired evidence retained current pass")
	}
}

func TestArchiveConcurrentReplay(t *testing.T) {
	s, run := service(t)
	id := uuid.New()
	p := packet(s.Policy, run)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Submit(context.Background(), run, id, p); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 1)
	assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 1)
}

func TestArchiveFailuresAndAtomicAudit(t *testing.T) {
	s, run := service(t)
	ctx := context.Background()
	p := packet(s.Policy, run)
	cases := []struct {
		name   string
		mutate func(*reviewpolicy.Packet)
	}{
		{"run", func(p *reviewpolicy.Packet) { p.Target.RunID = uuid.NewString() }},
		{"repository", func(p *reviewpolicy.Packet) { p.Target.Repository = "other/repo" }},
		{"policy", func(p *reviewpolicy.Packet) { p.Target.PolicySHA256 = strings.Repeat("b", 64) }},
		{"head", func(p *reviewpolicy.Packet) { p.Target.HeadSHA = "short" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := p
			tc.mutate(&bad)
			if _, err := s.Submit(ctx, run, uuid.New(), bad); !errors.Is(err, reviewarchive.ErrInvalid) {
				t.Fatalf("got %v", err)
			}
		})
	}
	if _, err := s.DB.Exec(`ALTER TABLE audit_events ADD CONSTRAINT reject_review_audit CHECK (action <> 'factory_review_evidence_recorded')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Submit(ctx, run, uuid.New(), p); err == nil {
		t.Fatal("missing audit succeeded")
	}
	assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 0)
	if _, err := s.DB.Exec(`ALTER TABLE audit_events DROP CONSTRAINT reject_review_audit`); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	p.Checks = nil
	rec, err := s.Submit(ctx, run, id, p)
	if err != nil || rec.Recorded.Decision != "blocked" {
		t.Fatalf("blocked evidence not retained: %+v %v", rec, err)
	}
	if _, err = s.DB.Exec(`UPDATE fleet_safety SET stopped=true,status='stopping',epoch=epoch+1`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Submit(ctx, run, uuid.New(), p); !errors.Is(err, safety.ErrStopped) {
		t.Fatalf("stop ignored: %v", err)
	}
	if _, err = s.Get(ctx, run, id); err != nil {
		t.Fatalf("read during stop: %v", err)
	}
}

func TestArchiveHTTPThroughOrchestrator(t *testing.T) {
	s, run := service(t)
	h := (&orchestrator.Server{FactoryReview: reviewarchive.Handler{Service: s, Token: "review-token"}}).Handler()
	id := uuid.New()
	path := fmt.Sprintf("/factory/runs/%s/review-evidence/%s", run, id)
	request := func(method, path, token string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	valid := marshal(t, packet(s.Policy, run))
	for _, token := range []string{"", "wrong"} {
		if w := request("POST", path, token, valid); w.Code != 401 {
			t.Fatalf("unauthorized: %d", w.Code)
		}
	}
	for _, body := range [][]byte{
		[]byte(`{"target":{},"target":{}}`), []byte(`{"Actor":"spoof"}`), []byte(`{"policy":{}}`), []byte(`{"Target":{}}`), append(append([]byte{}, valid...), []byte(` {}`)...), bytes.Repeat([]byte(" "), reviewpolicy.MaxJSONBytes+1),
	} {
		if w := request("POST", path, "review-token", body); w.Code != 400 {
			t.Fatalf("invalid JSON: %d %s", w.Code, w.Body.String())
		}
	}
	if w := request("POST", strings.Replace(path, id.String(), "bad", 1), "review-token", valid); w.Code != 400 {
		t.Fatalf("bad ID: %d", w.Code)
	}
	w := request("POST", path, "review-token", valid)
	if w.Code != 200 {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing no-store")
	}
	w = request("GET", path, "review-token", nil)
	if w.Code != 200 {
		t.Fatalf("get: %d %s", w.Code, w.Body.String())
	}
	var rec reviewarchive.Record
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Recorded.Decision != "evidence_passed" {
		t.Fatalf("decision: %+v", rec.Recorded)
	}
	if w = request("GET", strings.Replace(path, id.String(), uuid.NewString(), 1), "review-token", nil); w.Code != 404 {
		t.Fatalf("missing: %d", w.Code)
	}
	altered := packet(s.Policy, run)
	altered.Risk = "production_uptime"
	if w = request("POST", path, "review-token", marshal(t, altered)); w.Code != 409 {
		t.Fatalf("conflict: %d", w.Code)
	}
}

func TestLoadPolicyStrict(t *testing.T) {
	valid := marshal(t, policy())
	if _, err := reviewarchive.LoadPolicy(bytes.NewReader(valid)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{}`, `{"revision":"one","revision":"two"}`, `{"Revision":"bad"}`, string(valid) + ` {}`} {
		if _, err := reviewarchive.LoadPolicy(strings.NewReader(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestArchiveMigrationReversible(t *testing.T) {
	db := database(t)
	for _, file := range []string{"000013_review_evidence.down.sql", "000013_review_evidence.up.sql"} {
		raw, err := os.ReadFile(filepath.Join("../../local/migrations", file))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	assertCount(t, db, `SELECT count(*) FROM factory_review_evidence`, 0)
}

func TestArchiveWaitsForStopAndUsesPostLockClock(t *testing.T) {
	for _, stop := range []bool{true, false} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			s, run := service(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s.Policy.MaxEvidenceAge = 500 * time.Millisecond
			p := packet(s.Policy, run)
			observed := time.Now().UTC()
			p.Review.ObservedAt = observed
			for i := range p.Checks {
				p.Checks[i].ObservedAt = observed
			}
			blocker, err := s.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback()
			var pid int
			if err = blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if _, err = blocker.ExecContext(ctx, `SELECT epoch FROM fleet_safety FOR UPDATE`); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			var rec reviewarchive.Record
			go func() { var err error; rec, err = s.Submit(ctx, run, uuid.New(), p); done <- err }()
			deadline := time.Now().Add(2 * time.Second)
			for {
				var waiting bool
				if err = s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("submit did not reach stop lock")
				}
				time.Sleep(time.Millisecond)
			}
			if stop {
				if _, err = blocker.ExecContext(ctx, `UPDATE fleet_safety SET stopped=true,status='stopping',epoch=epoch+1`); err != nil {
					t.Fatal(err)
				}
			} else {
				time.Sleep(time.Until(observed.Add(s.Policy.MaxEvidenceAge + 50*time.Millisecond)))
			}
			if err = blocker.Commit(); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if stop {
				if !errors.Is(err, safety.ErrStopped) {
					t.Fatalf("write crossed stop: %v", err)
				}
				assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 0)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if rec.Recorded.Decision != "blocked" {
					t.Fatalf("pre-lock clock accepted expired evidence: %+v", rec.Recorded)
				}
			}
		})
	}
}
