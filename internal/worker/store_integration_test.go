//go:build integration

// Integration test for PGStore against a real Postgres. Mirrors the repo
// pattern in internal/migrations/migrations_integration_test.go.
//
// Requires an ephemeral Postgres reachable via PGTEST_DSN, e.g.:
//
//	docker run --rm -d --name pgtest -p 5432:5432 -e POSTGRES_PASSWORD=pw postgres:16
//	PGTEST_DSN='postgres://postgres:pw@localhost:5432/postgres?sslmode=disable' \
//	    go test -tags=integration ./internal/worker/...
package worker_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	_ "github.com/lib/pq"

	mig "github.com/ibrahiem9/software-factory-public/internal/migrations"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

func migrationsDir(t *testing.T) string {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	dir, err := filepath.Abs(filepath.Join(filepath.Dir(here), "..", "..", "local", "migrations"))
	if err != nil {
		t.Fatalf("abs migrations dir: %v", err)
	}
	return dir
}

// setupSchema applies the migrations (idempotent) and returns an open DB.
func setupSchema(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	m, err := mig.New(migrationsDir(t), dsn)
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

// seedJob inserts the project→task→job chain a session hangs off of, with
// unique ids so reruns against the same DB don't collide.
func seedJob(t *testing.T, db *sql.DB) (taskID, jobID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	projectID := uuid.New()
	taskID = uuid.New()
	jobID = uuid.New()
	repo := "org/repo-" + projectID.String()

	mustExec(t, db, ctx,
		`INSERT INTO projects (id, repo_full_name, namespace) VALUES ($1,$2,'ns')`,
		projectID, repo)
	mustExec(t, db, ctx,
		`INSERT INTO tasks (id, project_id, issue_number, branch_name, status)
		 VALUES ($1,$2,1,'feat/1-x','in_progress')`,
		taskID, projectID)
	mustExec(t, db, ctx,
		`INSERT INTO jobs (id, task_id, phase, status, runtime_type)
		 VALUES ($1,$2,'dev','running','stub')`,
		jobID, taskID)
	return taskID, jobID
}

func mustExec(t *testing.T, db *sql.DB, ctx context.Context, q string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func TestPGStore_RoundTrip(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	taskID, jobID := seedJob(t, db)
	store := worker.NewPGStore(db)

	// InsertSession.
	sessionID := uuid.New()
	if err := store.InsertSession(ctx, worker.SessionRecord{
		ID: sessionID, JobID: jobID, ClaudeSessionID: "claude-abc",
	}); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}
	var claudeID string
	if err := db.QueryRowContext(ctx,
		`SELECT claude_session_id FROM sessions WHERE id=$1`, sessionID).Scan(&claudeID); err != nil {
		t.Fatalf("read session: %v", err)
	}
	if claudeID != "claude-abc" {
		t.Errorf("claude_session_id = %q, want claude-abc", claudeID)
	}

	// PollHalt: false, then true after halt_requested is set.
	if halt, err := store.PollHalt(ctx, taskID); err != nil || halt {
		t.Fatalf("PollHalt before = (%v,%v), want (false,nil)", halt, err)
	}
	mustExec(t, db, ctx, `UPDATE tasks SET halt_requested=true WHERE id=$1`, taskID)
	if halt, err := store.PollHalt(ctx, taskID); err != nil || !halt {
		t.Fatalf("PollHalt after = (%v,%v), want (true,nil)", halt, err)
	}

	// UpsertSessionUsage: two models, then re-upsert one with a changed cost
	// (idempotent on the (session_id, model) unique key).
	cw, mo := 1_000_000, 64_000
	rows := []worker.UsageRecord{
		{SessionID: sessionID, Model: "claude-opus-4-7[1m]", Runtime: "claude_code",
			InputTokens: 6, OutputTokens: 6, CacheReadInputTokens: 18499,
			CostUSD: 0.113, ContextWindow: &cw, MaxOutputTokens: &mo,
			TurnBreakdownJSON: []byte(`[{"input_tokens":6,"output_tokens":6}]`)},
		{SessionID: sessionID, Model: "claude-haiku-4-5", Runtime: "claude_code",
			InputTokens: 444, OutputTokens: 13, CostUSD: 0.0005},
	}
	if err := store.UpsertSessionUsage(ctx, rows); err != nil {
		t.Fatalf("UpsertSessionUsage: %v", err)
	}
	if n := countUsage(t, db, sessionID); n != 2 {
		t.Fatalf("session_usage rows = %d, want 2", n)
	}
	rows[0].CostUSD = 0.999
	if err := store.UpsertSessionUsage(ctx, rows[:1]); err != nil {
		t.Fatalf("UpsertSessionUsage (re): %v", err)
	}
	if n := countUsage(t, db, sessionID); n != 2 {
		t.Errorf("after re-upsert rows = %d, want 2 (idempotent)", n)
	}
	var cost float64
	if err := db.QueryRowContext(ctx,
		`SELECT cost_usd FROM session_usage WHERE session_id=$1 AND model=$2`,
		sessionID, "claude-opus-4-7[1m]").Scan(&cost); err != nil {
		t.Fatalf("read cost: %v", err)
	}
	if cost < 0.998 || cost > 1.0 {
		t.Errorf("cost_usd = %v, want updated to ~0.999", cost)
	}

	// InsertArtifact: the run artifact row the side-effects step records.
	if err := store.InsertArtifact(ctx, worker.ArtifactRecord{
		TaskID: taskID, Kind: "run_artifact",
		URI:       "s3://bucket/artifacts/" + taskID.String() + "/run.json",
		SizeBytes: 128, SHA256: "abc123",
	}); err != nil {
		t.Fatalf("InsertArtifact: %v", err)
	}
	var artifactKind, artifactURI string
	var artifactSize int64
	if err := db.QueryRowContext(ctx,
		`SELECT kind, uri, size_bytes FROM artifacts WHERE task_id=$1`, taskID).
		Scan(&artifactKind, &artifactURI, &artifactSize); err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	if artifactKind != "run_artifact" || artifactSize != 128 {
		t.Errorf("artifact = (%q, size %d), want run_artifact/128", artifactKind, artifactSize)
	}

	// EndSession.
	if err := store.EndSession(ctx, sessionID, "end_turn"); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	var endReason string
	var endedAt sql.NullTime
	if err := db.QueryRowContext(ctx,
		`SELECT end_reason, ended_at FROM sessions WHERE id=$1`, sessionID).Scan(&endReason, &endedAt); err != nil {
		t.Fatalf("read ended session: %v", err)
	}
	if endReason != "end_turn" || !endedAt.Valid {
		t.Errorf("end_reason=%q ended_at.valid=%v, want end_turn + set", endReason, endedAt.Valid)
	}
}

func TestPGStore_FinishJob(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	_, jobID := seedJob(t, db)
	store := worker.NewPGStore(db)

	// The worker writes its own terminal job row (the rev-21 result_code set,
	// allowed by migration 000002). A completed run is a job success.
	if err := store.FinishJob(ctx, jobID, worker.JobStatusForState(worker.TaskCompleted), worker.TaskCompleted); err != nil {
		t.Fatalf("FinishJob: %v", err)
	}
	var status, rc string
	var completedAt sql.NullTime
	if err := db.QueryRowContext(ctx,
		`SELECT status, COALESCE(result_code,''), completed_at FROM jobs WHERE id=$1`, jobID).
		Scan(&status, &rc, &completedAt); err != nil {
		t.Fatalf("read job: %v", err)
	}
	if status != "succeeded" || rc != "completed" || !completedAt.Valid {
		t.Errorf("finished job = (%q, %q, completed_at.valid=%v), want (succeeded, completed, true)", status, rc, completedAt.Valid)
	}
}

func TestPGStore_RecordReviewAndFinishJob(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	taskID, jobID := seedJob(t, db)
	store := worker.NewPGStore(db)
	mustExec(t, db, ctx, `UPDATE jobs SET status='running' WHERE id=$1`, jobID)

	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	base := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	reviewID, reviewerID := int64(55), int64(222)
	err := store.RecordReviewAndFinishJob(ctx, worker.ReviewRecord{
		TaskID: taskID, JobID: jobID, Repository: "org/repo", PullRequest: 96,
		HeadSHA: head, BaseSHA: base, BaseRef: "main",
		Decision: "approve", Risk: "low", Confidence: 0.95,
		Summary: "Looks good.", FindingsJSON: []byte(`[]`),
		ProviderReviewID: &reviewID, ProviderReviewerID: &reviewerID,
		ProviderReviewerLogin: "reviewer[bot]", ProviderReviewState: "APPROVED",
	}, worker.JobStatusForState(worker.TaskReviewPassed), worker.TaskReviewPassed)
	if err != nil {
		t.Fatalf("RecordReviewAndFinishJob: %v", err)
	}
	var decision string
	var prNumber int
	if err := db.QueryRowContext(ctx,
		`SELECT decision FROM task_reviews WHERE task_id=$1 AND job_id=$2`, taskID, jobID).Scan(&decision); err != nil {
		t.Fatalf("read task_reviews: %v", err)
	}
	if decision != "approve" {
		t.Fatalf("stored decision = %q", decision)
	}
	if err := db.QueryRowContext(ctx, `SELECT pr_number FROM tasks WHERE id=$1`, taskID).Scan(&prNumber); err != nil {
		t.Fatalf("read pr_number: %v", err)
	}
	if prNumber != 96 {
		t.Fatalf("pr_number = %d, want 96", prNumber)
	}
	var status, result string
	if err := db.QueryRowContext(ctx, `SELECT status, COALESCE(result_code,'') FROM jobs WHERE id=$1`, jobID).Scan(&status, &result); err != nil {
		t.Fatal(err)
	}
	if status != "succeeded" || result != worker.TaskReviewPassed {
		t.Fatalf("job = (%q,%q), want (succeeded,%s)", status, result, worker.TaskReviewPassed)
	}

	mustExec(t, db, ctx, `UPDATE tasks SET review_feedback='{"text":"address finding one"}'::jsonb WHERE id=$1`, taskID)
	feedback, err := store.ReadReviewFeedback(ctx, taskID)
	if err != nil || feedback != "address finding one" {
		t.Fatalf("ReadReviewFeedback = (%q,%v)", feedback, err)
	}
}

// B5: SetPendingPR persists the gated OpenPR request to tasks.pending_pr, and
// the worker writes the awaiting_approval result_code (allowed by migration
// 000006) as a job success.
func TestPGStore_SetPendingPRAndAwaitingApproval(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	taskID, jobID := seedJob(t, db)
	store := worker.NewPGStore(db)

	payload := []byte(`{"owner":"octo","repo":"demo","title":"t","body":"b","head":"feat/1-x","base":"main"}`)
	if err := store.SetPendingPR(ctx, taskID, payload); err != nil {
		t.Fatalf("SetPendingPR: %v", err)
	}
	var stored []byte
	if err := db.QueryRowContext(ctx, `SELECT pending_pr FROM tasks WHERE id=$1`, taskID).Scan(&stored); err != nil {
		t.Fatalf("read pending_pr: %v", err)
	}
	if len(stored) == 0 {
		t.Fatal("pending_pr not persisted")
	}

	// The awaiting_approval terminal result_code is accepted by the widened CHECK.
	if err := store.FinishJob(ctx, jobID, worker.JobStatusForState(worker.TaskAwaitingApproval), worker.TaskAwaitingApproval); err != nil {
		t.Fatalf("FinishJob(awaiting_approval): %v", err)
	}
	var status, rc string
	if err := db.QueryRowContext(ctx,
		`SELECT status, COALESCE(result_code,'') FROM jobs WHERE id=$1`, jobID).Scan(&status, &rc); err != nil {
		t.Fatalf("read job: %v", err)
	}
	if status != "succeeded" || rc != "awaiting_approval" {
		t.Errorf("job = (%q, %q), want (succeeded, awaiting_approval)", status, rc)
	}
}

func TestPGStore_StaleWorkerCannotPublishOutcomeOrPendingPR(t *testing.T) {
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set; skipping integration test")
	}
	ctx := context.Background()
	db := setupSchema(t, dsn)
	taskID, jobID := seedJob(t, db)
	var epoch int64
	if err := db.QueryRowContext(ctx, `SELECT epoch FROM fleet_safety WHERE singleton=true`).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	stale := worker.NewPGStore(db, epoch+1)
	if err := stale.FinishJob(ctx, jobID, worker.JobSucceeded, worker.TaskCompleted); err == nil {
		t.Fatal("stale worker recorded completion")
	}
	if err := stale.SetPendingPR(ctx, taskID, []byte(`{"title":"stale"}`)); err == nil {
		t.Fatal("stale worker recorded a pending PR")
	}
	var status string
	var pending []byte
	if err := db.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id=$1`, jobID).Scan(&status); err != nil || status != "running" {
		t.Fatalf("stale worker changed Job: %s %v", status, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT pending_pr FROM tasks WHERE id=$1`, taskID).Scan(&pending); err != nil || len(pending) != 0 {
		t.Fatalf("stale worker changed pending PR: %s %v", pending, err)
	}
	// Quarantine also wins over an old compatibility caller without an epoch.
	mustExec(t, db, ctx, `UPDATE jobs SET status='cancelled' WHERE id=$1`, jobID)
	mustExec(t, db, ctx, `UPDATE tasks SET status='cancelled' WHERE id=$1`, taskID)
	unscoped := worker.NewPGStore(db)
	if err := unscoped.FinishJob(ctx, jobID, worker.JobSucceeded, worker.TaskCompleted); err == nil {
		t.Fatal("cancelled Job was overwritten")
	}
	if err := unscoped.SetPendingPR(ctx, taskID, []byte(`{"title":"cancelled"}`)); err == nil {
		t.Fatal("cancelled task was given a pending PR")
	}
}

func countUsage(t *testing.T, db *sql.DB, sessionID uuid.UUID) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM session_usage WHERE session_id=$1`, sessionID).Scan(&n); err != nil {
		t.Fatalf("count usage: %v", err)
	}
	return n
}
