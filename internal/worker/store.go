package worker

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

// SessionRecord is the row inserted into `sessions` when the worker observes
// the system/init event (master-plan §"Per-turn event loop": capture
// claude_session_id immediately and write the sessions row).
type SessionRecord struct {
	ID                uuid.UUID
	JobID             uuid.UUID
	PreviousSessionID *uuid.UUID // null for the first session in a job
	ClaudeSessionID   string     // top-level session_id from system/init
}

// UsageRecord is one `session_usage` row — one per (session_id, model) pair,
// written at session end from result.modelUsage. Cost is CostUSD verbatim (no
// client-side rate table); see master-plan §"Cost tracking".
type UsageRecord struct {
	SessionID                uuid.UUID
	Model                    string
	Runtime                  string // claude_code | codex | summarizer
	InputTokens              int64
	OutputTokens             int64
	CacheCreationInputTokens int64
	CacheReadInputTokens     int64
	CostUSD                  float64
	ContextWindow            *int
	MaxOutputTokens          *int
	TurnBreakdownJSON        []byte  // jsonb: result.usage.iterations, may be nil
	Purpose                  *string // e.g. "summarization"; nil for the main loop
}

// ArtifactRecord is one `artifacts` row — the run artifact the side-effects
// step wrote to the BlobStore. kind is a free-text classifier ("run_artifact"
// for the Phase-A run summary); uri is the s3://… reference; sha256 + size
// describe the stored bytes.
type ArtifactRecord struct {
	TaskID    uuid.UUID
	Kind      string
	URI       string
	SizeBytes int64
	SHA256    string
}

// ReviewRecord is the durable verdict recorded by a kind='review' Job. The
// provider fields are the identity/state GitHub returned after submitting the
// review; nil means no review was submitted (for example a self-review
// escalation before posting).
type ReviewRecord struct {
	TaskID                uuid.UUID
	JobID                 uuid.UUID
	Repository            string
	PullRequest           int
	HeadSHA               string
	BaseSHA               string
	BaseRef               string
	Decision              string // approve | request_changes | human_review
	Risk                  string // low | security | production_uptime
	Confidence            float64
	Summary               string
	FindingsJSON          []byte
	ProviderReviewID      *int64
	ProviderReviewerID    *int64
	ProviderReviewerLogin string
	ProviderReviewState   string
}

// Store is the worker's Postgres surface. It is intentionally small and
// interface-shaped so the event loop in worker.go can be unit-tested with an
// in-memory fake (worker_test.go) and exercised against real Postgres behind
// the integration build tag (store_integration_test.go).
type Store interface {
	// InsertSession writes the sessions row at system/init.
	InsertSession(ctx context.Context, s SessionRecord) error
	// EndSession records ended_at + end_reason when the session finishes
	// (natural result, cooperative halt, or rate-limit short-circuit).
	EndSession(ctx context.Context, sessionID uuid.UUID, endReason string) error
	// UpsertSessionUsage writes the per-model usage rows, idempotent on the
	// (session_id, model) unique key so a retried session-end is safe.
	UpsertSessionUsage(ctx context.Context, rows []UsageRecord) error
	// PollHalt reads tasks.halt_requested for the cooperative-halt poll.
	PollHalt(ctx context.Context, taskID uuid.UUID) (bool, error)
	// InsertArtifact writes one artifacts row after the run-side-effects step
	// stores the run artifact.
	InsertArtifact(ctx context.Context, a ArtifactRecord) error
	// SetPendingPR persists the deferred OpenPR request (tasks.pending_pr) on the
	// gated green path, so the orchestrator can replay it verbatim when a human
	// approves (B5). payload is the JSON-marshaled PendingPR. This is the worker's
	// one write to a `tasks` column (it otherwise only reads tasks via PollHalt);
	// the orchestrator owns the column and clears it on approve/reject.
	SetPendingPR(ctx context.Context, taskID uuid.UUID, payload []byte) error
	// FinishJob writes the job's terminal row: status (succeeded|failed),
	// result_code (the TaskOutcome.State), and completed_at. The worker is
	// authoritative for its own outcome; the orchestrator's reconcile loop reads
	// this to drive the task lifecycle (master-plan rev 21 §"Queue and workflow
	// engine"). Idempotent — re-running the terminal write is safe.
	FinishJob(ctx context.Context, jobID uuid.UUID, status, resultCode string) error
}

// PGStore is the database/sql + lib/pq implementation of Store. The caller owns
// the *sql.DB (opened from DATABASE_URL in cmd/worker).
type PGStore struct {
	db    *sql.DB
	epoch *int64
}

// compile-time interface check.
var _ Store = (*PGStore)(nil)

// NewPGStore wraps an open *sql.DB.
func NewPGStore(db *sql.DB, epoch ...int64) *PGStore {
	p := &PGStore{db: db}
	if len(epoch) > 0 {
		p.epoch = &epoch[0]
	}
	return p
}

func (p *PGStore) InsertSession(ctx context.Context, s SessionRecord) error {
	var prev any // map a nil *uuid.UUID to SQL NULL
	if s.PreviousSessionID != nil {
		prev = *s.PreviousSessionID
	}
	_, err := p.db.ExecContext(ctx,
		`INSERT INTO sessions (id, job_id, previous_session_id, claude_session_id, started_at)
		 VALUES ($1, $2, $3, $4, now())`,
		s.ID, s.JobID, prev, nullIfEmpty(s.ClaudeSessionID))
	if err != nil {
		return fmt.Errorf("worker: insert session: %w", err)
	}
	return nil
}

func (p *PGStore) EndSession(ctx context.Context, sessionID uuid.UUID, endReason string) error {
	_, err := p.db.ExecContext(ctx,
		`UPDATE sessions SET ended_at = now(), end_reason = $2 WHERE id = $1`,
		sessionID, nullIfEmpty(endReason))
	if err != nil {
		return fmt.Errorf("worker: end session: %w", err)
	}
	return nil
}

func (p *PGStore) UpsertSessionUsage(ctx context.Context, rows []UsageRecord) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("worker: begin usage tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit

	for _, r := range rows {
		id, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("worker: uuid: %w", err)
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO session_usage
			   (id, session_id, model, runtime, input_tokens, output_tokens,
			    cache_creation_input_tokens, cache_read_input_tokens, cost_usd,
			    context_window, max_output_tokens, turn_breakdown_jsonb, purpose)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			 ON CONFLICT (session_id, model) DO UPDATE SET
			   runtime = EXCLUDED.runtime,
			   input_tokens = EXCLUDED.input_tokens,
			   output_tokens = EXCLUDED.output_tokens,
			   cache_creation_input_tokens = EXCLUDED.cache_creation_input_tokens,
			   cache_read_input_tokens = EXCLUDED.cache_read_input_tokens,
			   cost_usd = EXCLUDED.cost_usd,
			   context_window = EXCLUDED.context_window,
			   max_output_tokens = EXCLUDED.max_output_tokens,
			   turn_breakdown_jsonb = EXCLUDED.turn_breakdown_jsonb,
			   purpose = EXCLUDED.purpose`,
			id, r.SessionID, r.Model, r.Runtime, r.InputTokens, r.OutputTokens,
			r.CacheCreationInputTokens, r.CacheReadInputTokens, r.CostUSD,
			intPtrArg(r.ContextWindow), intPtrArg(r.MaxOutputTokens),
			jsonbArg(r.TurnBreakdownJSON), strPtrArg(r.Purpose))
		if err != nil {
			return fmt.Errorf("worker: upsert session_usage (model=%s): %w", r.Model, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("worker: commit usage tx: %w", err)
	}
	return nil
}

func (p *PGStore) InsertArtifact(ctx context.Context, a ArtifactRecord) error {
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("worker: uuid: %w", err)
	}
	_, err = p.db.ExecContext(ctx,
		`INSERT INTO artifacts (id, task_id, kind, uri, size_bytes, sha256)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		id, a.TaskID, a.Kind, a.URI, a.SizeBytes, a.SHA256)
	if err != nil {
		return fmt.Errorf("worker: insert artifact: %w", err)
	}
	return nil
}

func (p *PGStore) SetPendingPR(ctx context.Context, taskID uuid.UUID, payload []byte) error {
	result, err := p.db.ExecContext(ctx,
		`UPDATE tasks SET pending_pr = $2 WHERE id = $1 AND status <> 'cancelled'
		 AND ($3::bigint IS NULL OR EXISTS
		   (SELECT 1 FROM fleet_safety WHERE singleton=true AND NOT stopped AND epoch=$3))`,
		taskID, jsonbArg(payload), p.epoch)
	if err != nil {
		return fmt.Errorf("worker: set pending pr: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("worker: pending PR denied for stale or cancelled task %s", taskID)
	}
	return nil
}

func (p *PGStore) FinishJob(ctx context.Context, jobID uuid.UUID, status, resultCode string) error {
	result, err := p.db.ExecContext(ctx,
		`UPDATE jobs SET status = $2, result_code = $3, completed_at = now()
		 WHERE id = $1 AND status <> 'cancelled'
		 AND ($4::bigint IS NULL OR EXISTS
		   (SELECT 1 FROM fleet_safety WHERE singleton=true AND NOT stopped AND epoch=$4))`,
		jobID, status, nullIfEmpty(resultCode), p.epoch)
	if err != nil {
		return fmt.Errorf("worker: finish job: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("worker: finish denied for stale or cancelled job %s", jobID)
	}
	return nil
}

// RecordReviewAndFinishJob stores the structured verdict, pins tasks.pr_number
// and finishes the review job in one transaction. The same fleet epoch guard as
// FinishJob prevents a stopped/restarted fleet from accepting a stale verdict.
func (p *PGStore) RecordReviewAndFinishJob(ctx context.Context, rec ReviewRecord, status, resultCode string) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("worker: begin review tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("worker: uuid: %w", err)
	}
	if len(rec.FindingsJSON) == 0 {
		rec.FindingsJSON = []byte(`[]`)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO task_reviews
		   (id, task_id, job_id, repository, pull_request, head_sha, base_sha, base_ref,
		    decision, risk, confidence, summary, findings,
		    provider_review_id, provider_reviewer_id, provider_reviewer_login, provider_review_state)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb,$14,$15,$16,$17)`,
		id, rec.TaskID, rec.JobID, rec.Repository, rec.PullRequest, rec.HeadSHA, rec.BaseSHA, rec.BaseRef,
		rec.Decision, rec.Risk, rec.Confidence, rec.Summary, string(rec.FindingsJSON),
		rec.ProviderReviewID, rec.ProviderReviewerID, nullIfEmpty(rec.ProviderReviewerLogin), nullIfEmpty(rec.ProviderReviewState)); err != nil {
		return fmt.Errorf("worker: insert task review: %w", err)
	}
	prRes, err := tx.ExecContext(ctx,
		`UPDATE tasks SET pr_number = $2
		  WHERE id = $1 AND (pr_number IS NULL OR pr_number = $2)`,
		rec.TaskID, rec.PullRequest)
	if err != nil {
		return fmt.Errorf("worker: pin task PR number: %w", err)
	}
	if n, err := prRes.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("worker: task PR number conflict for task %s", rec.TaskID)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status = $2, result_code = $3, completed_at = now()
		  WHERE id = $1 AND status <> 'cancelled'
		  AND ($4::bigint IS NULL OR EXISTS
		    (SELECT 1 FROM fleet_safety WHERE singleton=true AND NOT stopped AND epoch=$4))`,
		rec.JobID, status, nullIfEmpty(resultCode), p.epoch)
	if err != nil {
		return fmt.Errorf("worker: finish review job: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("worker: review finish denied for stale or cancelled job %s", rec.JobID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("worker: commit review tx: %w", err)
	}
	return nil
}

// ReadReviewFeedback returns the serialized reviewer feedback for a correction
// run. It is empty for the primary run.
func (p *PGStore) ReadReviewFeedback(ctx context.Context, taskID uuid.UUID) (string, error) {
	var feedback string
	err := p.db.QueryRowContext(ctx,
		`SELECT COALESCE(review_feedback->>'text', '') FROM tasks WHERE id = $1`, taskID).Scan(&feedback)
	if err != nil {
		return "", fmt.Errorf("worker: read review feedback: %w", err)
	}
	return feedback, nil
}

func (p *PGStore) PollHalt(ctx context.Context, taskID uuid.UUID) (bool, error) {
	var halt bool
	err := p.db.QueryRowContext(ctx,
		`SELECT halt_requested FROM tasks WHERE id = $1`, taskID).Scan(&halt)
	if err != nil {
		return false, fmt.Errorf("worker: poll halt: %w", err)
	}
	return halt, nil
}

// --- arg helpers: map Go zero/nil values to SQL NULL ------------------------

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func intPtrArg(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func strPtrArg(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func jsonbArg(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}
