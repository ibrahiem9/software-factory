package orchestrator_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	"github.com/ibrahiem9/software-factory/internal/review"
	"github.com/ibrahiem9/software-factory/internal/safety"
	"github.com/ibrahiem9/software-factory/internal/safetycontext"
)

// extRevDB creates an isolated schema, applies every migration into it and
// returns a handle scoped to that schema. It skips when PGTEST_DSN is unset:
// unlike store_integration_test.go it carries no build tag, because CI runs
// `go test ./...` with PGTEST_DSN but without `-tags=integration`.
func extRevDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("PGTEST_DSN")
	if dsn == "" {
		t.Skip("PGTEST_DSN not set")
	}
	root, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "extrev_" + uuid.NewString()[:8]
	if _, err := root.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = root.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		root.Close()
	})
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	isolated := dsn + sep + "search_path=" + schema
	_, here, _, _ := runtime.Caller(0)
	dir, err := filepath.Abs(filepath.Join(filepath.Dir(here), "..", "..", "local", "migrations"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := mig.New(dir, isolated)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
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

func extRevExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %s: %v", q, err)
	}
}

func extRevCount(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", q, err)
	}
	return n
}

func extRevProject(t *testing.T, db *sql.DB) orch.Project {
	t.Helper()
	id := uuid.New()
	repo := "org/extrev-" + id.String()
	ns := "ns-" + id.String()[:8]
	if _, err := db.Exec(
		`INSERT INTO projects (id, repo_full_name, namespace, trigger_label) VALUES ($1,$2,$3,'agent-go')`,
		id, repo, ns); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return orch.Project{ID: id, RepoFullName: repo, Namespace: ns, TriggerLabel: "agent-go"}
}

func extRevFeedback() orch.ExternalReviewFeedback {
	line := 42
	return orch.ExternalReviewFeedback{
		Summary: "Fix the nil dereference before merge",
		Findings: []review.Finding{
			{Severity: "high", Path: "internal/app/handler.go", Line: &line, Body: "nil pointer on empty input", Evidence: "panic: runtime error"},
			{Severity: "low", Body: "add a regression test for the empty path"},
		},
	}
}

// extRevGate is a minimal SafetyGate whose epoch is fixed at construction.
type extRevGate struct{ epoch int64 }

func (g extRevGate) CurrentEpoch(context.Context) (int64, error) { return g.epoch, nil }
func (g extRevGate) CheckEpoch(_ context.Context, epoch int64) error {
	if epoch != g.epoch {
		return safety.ErrEpoch
	}
	return nil
}

func TestPGStore_ExternalReviewFeedback(t *testing.T) {
	ctx := context.Background()
	db := extRevDB(t)
	store := orch.NewPGStore(db)
	proj := extRevProject(t, db)

	issue := orch.IssueRef{Number: 501, Title: "External review feedback", Labels: []string{"agent-go"}}
	res, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "claude_code", false)
	if err != nil || !res.Created {
		t.Fatalf("CreateTask = (%+v, %v)", res, err)
	}
	feedback := extRevFeedback()

	// Unknown task.
	if _, _, err := store.EnqueueExternalReviewFix(ctx, uuid.New(), "supervisor", feedback); !errors.Is(err, orch.ErrTaskNotFound) {
		t.Fatalf("unknown task err = %v, want ErrTaskNotFound", err)
	}
	// Freshly queued task is not in_progress.
	if _, _, err := store.EnqueueExternalReviewFix(ctx, res.TaskID, "supervisor", feedback); !errors.Is(err, orch.ErrTaskNotInProgress) {
		t.Fatalf("queued task err = %v, want ErrTaskNotInProgress", err)
	}
	if n := extRevCount(t, db, `SELECT count(*) FROM jobs WHERE task_id=$1`, res.TaskID); n != 1 {
		t.Fatalf("jobs after rejected calls = %d, want 1", n)
	}

	if err := store.MarkTaskInProgress(ctx, res.TaskID); err != nil {
		t.Fatalf("MarkTaskInProgress: %v", err)
	}

	// Round 1: feedback is stored in the reviewer format, one queued run job is
	// inserted with lineage back to the task's latest job, and the audit row
	// records the external source.
	job1, round1, err := store.EnqueueExternalReviewFix(ctx, res.TaskID, "supervisor", feedback)
	if err != nil || round1 != 1 || job1 == uuid.Nil {
		t.Fatalf("round 1 = (%s, %d, %v), want job, 1, nil", job1, round1, err)
	}
	var rounds int
	var feedbackText string
	if err := db.QueryRow(`SELECT correction_rounds, review_feedback->>'text' FROM tasks WHERE id=$1`, res.TaskID).
		Scan(&rounds, &feedbackText); err != nil {
		t.Fatalf("read task feedback: %v", err)
	}
	if rounds != 1 {
		t.Errorf("correction_rounds = %d, want 1", rounds)
	}
	for _, want := range []string{
		"Fix the nil dereference before merge",
		"Findings:",
		"[high] internal/app/handler.go:42 — nil pointer on empty input (evidence: panic: runtime error)",
		"[low]  — add a regression test for the empty path",
	} {
		if !strings.Contains(feedbackText, want) {
			t.Errorf("review_feedback text missing %q:\n%s", want, feedbackText)
		}
	}
	var phase, jobStatus, kind, runtimeType string
	var attempt int
	var parentJobID uuid.NullUUID
	if err := db.QueryRow(`SELECT phase, status, kind, runtime_type, attempt, parent_job_id FROM jobs WHERE id=$1`, job1).
		Scan(&phase, &jobStatus, &kind, &runtimeType, &attempt, &parentJobID); err != nil {
		t.Fatalf("read correction job: %v", err)
	}
	if phase != "run" || jobStatus != "queued" || kind != "run" || attempt != 1 {
		t.Errorf("correction job = (phase %q, status %q, kind %q, attempt %d), want (run, queued, run, 1)",
			phase, jobStatus, kind, attempt)
	}
	if runtimeType != "claude_code" {
		t.Errorf("correction job runtime_type = %q, want inherited claude_code", runtimeType)
	}
	if !parentJobID.Valid || parentJobID.UUID != res.JobID {
		t.Errorf("correction job parent_job_id = %v, want %s", parentJobID, res.JobID)
	}
	var actor, action string
	var payload []byte
	if err := db.QueryRow(`SELECT actor, action, payload_jsonb FROM audit_events WHERE task_id=$1 AND action='external_review_fix_enqueued'`, res.TaskID).
		Scan(&actor, &action, &payload); err != nil {
		t.Fatalf("read audit event: %v", err)
	}
	if actor != "supervisor" || action != "external_review_fix_enqueued" {
		t.Errorf("audit = (actor %q, action %q)", actor, action)
	}
	var auditPayload map[string]any
	if err := json.Unmarshal(payload, &auditPayload); err != nil {
		t.Fatalf("decode audit payload: %v", err)
	}
	if auditPayload["job_id"] != job1.String() || auditPayload["correction_round"] != float64(1) ||
		auditPayload["findings"] != float64(2) || auditPayload["source"] != "external" {
		t.Errorf("audit payload = %v", auditPayload)
	}

	// Round 2: make job1 strictly newer than the ingest job and switch its
	// runtime, so the next correction must inherit both from the latest job.
	extRevExec(t, db, `UPDATE jobs SET created_at = now() + interval '1 second', runtime_type = 'codex' WHERE id=$1`, job1)
	job2, round2, err := store.EnqueueExternalReviewFix(ctx, res.TaskID, "supervisor", feedback)
	if err != nil || round2 != 2 || job2 == job1 {
		t.Fatalf("round 2 = (%s, %d, %v), want new job, 2, nil", job2, round2, err)
	}
	var parent2 uuid.NullUUID
	if err := db.QueryRow(`SELECT runtime_type, parent_job_id FROM jobs WHERE id=$1`, job2).
		Scan(&runtimeType, &parent2); err != nil {
		t.Fatalf("read round 2 job: %v", err)
	}
	if runtimeType != "codex" || !parent2.Valid || parent2.UUID != job1 {
		t.Errorf("round 2 job = (runtime %q, parent %v), want (codex, %s)", runtimeType, parent2, job1)
	}
	if n := extRevCount(t, db, `SELECT correction_rounds FROM tasks WHERE id=$1`, res.TaskID); n != 2 {
		t.Errorf("correction_rounds after round 2 = %d, want 2", n)
	}

	// Round 3: the shared budget is exhausted; no job, feedback or audit row is
	// written.
	if _, _, err := store.EnqueueExternalReviewFix(ctx, res.TaskID, "supervisor", feedback); !errors.Is(err, orch.ErrCorrectionBudgetExhausted) {
		t.Fatalf("round 3 err = %v, want ErrCorrectionBudgetExhausted", err)
	}
	if n := extRevCount(t, db, `SELECT count(*) FROM jobs WHERE task_id=$1`, res.TaskID); n != 3 {
		t.Errorf("jobs after exhausted budget = %d, want 3", n)
	}
	if n := extRevCount(t, db, `SELECT count(*) FROM audit_events WHERE task_id=$1 AND action='external_review_fix_enqueued'`, res.TaskID); n != 2 {
		t.Errorf("audit rows after exhausted budget = %d, want 2", n)
	}

	// Fleet stop and stale epochs block the write when the caller carries a
	// pinned safety context, exactly like the internal correction path.
	res2, err := store.CreateTask(ctx, proj, orch.IssueRef{Number: 502, Title: "Safety gate", Labels: []string{"agent-go"}},
		"branch-502", "stub", false)
	if err != nil || !res2.Created {
		t.Fatalf("CreateTask safety task = (%+v, %v)", res2, err)
	}
	if err := store.MarkTaskInProgress(ctx, res2.TaskID); err != nil {
		t.Fatalf("MarkTaskInProgress safety task: %v", err)
	}
	pinned, err := safetycontext.Pin(ctx, extRevGate{epoch: 1})
	if err != nil {
		t.Fatalf("pin safety: %v", err)
	}
	extRevExec(t, db, `UPDATE fleet_safety SET stopped=true, status='stopped_confirmed'`)
	if _, _, err := store.EnqueueExternalReviewFix(pinned, res2.TaskID, "supervisor", feedback); !errors.Is(err, safety.ErrStopped) {
		t.Fatalf("stopped fleet err = %v, want ErrStopped", err)
	}
	extRevExec(t, db, `UPDATE fleet_safety SET stopped=false, status='running', epoch=2`)
	if _, _, err := store.EnqueueExternalReviewFix(pinned, res2.TaskID, "supervisor", feedback); !errors.Is(err, safety.ErrEpoch) {
		t.Fatalf("stale epoch err = %v, want ErrEpoch", err)
	}
	if n := extRevCount(t, db, `SELECT count(*) FROM jobs WHERE task_id=$1`, res2.TaskID); n != 1 {
		t.Errorf("jobs after safety rejections = %d, want 1", n)
	}
	fresh, err := safetycontext.Pin(ctx, extRevGate{epoch: 2})
	if err != nil {
		t.Fatalf("pin fresh safety: %v", err)
	}
	jobS, roundS, err := store.EnqueueExternalReviewFix(fresh, res2.TaskID, "supervisor", feedback)
	if err != nil || roundS != 1 {
		t.Fatalf("fresh epoch = (%s, %d, %v), want job, 1, nil", jobS, roundS, err)
	}
	if rt := ""; db.QueryRow(`SELECT runtime_type FROM jobs WHERE id=$1`, jobS).Scan(&rt) != nil || rt != "stub" {
		t.Errorf("safety task correction runtime = %q, want stub", rt)
	}
}

func TestExternalReviewFeedbackHTTP(t *testing.T) {
	ctx := context.Background()
	db := extRevDB(t)
	store := orch.NewPGStore(db)
	proj := extRevProject(t, db)

	issue := orch.IssueRef{Number: 601, Title: "HTTP review feedback", Labels: []string{"agent-go"}}
	res, err := store.CreateTask(ctx, proj, issue, orch.BranchName(issue), "claude_code", false)
	if err != nil || !res.Created {
		t.Fatalf("CreateTask = (%+v, %v)", res, err)
	}
	if err := store.MarkTaskInProgress(ctx, res.TaskID); err != nil {
		t.Fatalf("MarkTaskInProgress: %v", err)
	}

	h := (&orch.Server{ExternalReview: orch.ExternalReviewHandler{
		Store: store, Token: "review-secret", Actor: "supervisor",
	}}).Handler()
	post := func(taskID, body, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/factory/tasks/"+taskID+"/review-feedback", strings.NewReader(body))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	body := `{"summary":"fix the bug","findings":[{"severity":"high","body":"nil pointer","path":"main.go","line":3}]}`

	// Missing auth is rejected before touching the store.
	if w := post(res.TaskID.String(), body, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", w.Code)
	}
	if n := extRevCount(t, db, `SELECT count(*) FROM jobs WHERE task_id=$1`, res.TaskID); n != 1 {
		t.Fatalf("jobs after unauthorized call = %d, want 1", n)
	}

	for round := 1; round <= 2; round++ {
		w := post(res.TaskID.String(), body, "Bearer review-secret")
		if w.Code != http.StatusAccepted {
			t.Fatalf("round %d status = %d, want 202: %s", round, w.Code, w.Body.String())
		}
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		var out struct {
			Enqueued        bool   `json:"enqueued"`
			JobID           string `json:"job_id"`
			CorrectionRound int    `json:"correction_round"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode response: %v (%s)", err, w.Body.String())
		}
		if !out.Enqueued || out.CorrectionRound != round {
			t.Errorf("round %d response = %+v", round, out)
		}
		if _, err := uuid.Parse(out.JobID); err != nil {
			t.Errorf("round %d job_id %q is not a UUID: %v", round, out.JobID, err)
		}
	}
	if w := post(res.TaskID.String(), body, "Bearer review-secret"); w.Code != http.StatusConflict {
		t.Fatalf("exhausted status = %d, want 409: %s", w.Code, w.Body.String())
	}
	if w := post(uuid.NewString(), body, "Bearer review-secret"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown task status = %d, want 404: %s", w.Code, w.Body.String())
	}
}
