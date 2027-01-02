package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// EnqueueExternalReviewFix records externally supplied review feedback and
// enqueues one bounded correction run (kind='run'). It is the external
// supervisor's counterpart to EnqueueReviewFixJob: it does not require
// projects.review_enabled or a task_reviews row, because the rejection was
// produced outside the in-orchestrator review gate.
//
// The same guards as the internal correction path apply: the task must still
// be in_progress, and the shared correction budget (tasks.correction_rounds,
// at most 2) is enforced. The feedback write, the job insert and the audit
// event commit atomically with the fleet-safety lock held.
func (p *PGStore) EnqueueExternalReviewFix(ctx context.Context, taskID uuid.UUID, actor string, feedback ExternalReviewFeedback) (uuid.UUID, int, error) {
	feedbackJSON, err := json.Marshal(map[string]string{"text": formatExternalReviewFeedback(feedback)})
	if err != nil {
		return uuid.UUID{}, 0, err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: begin external review fix tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockSafety(ctx, tx); err != nil {
		return uuid.UUID{}, 0, err
	}

	var status string
	var correctionRounds int
	err = tx.QueryRowContext(ctx,
		`SELECT status, correction_rounds FROM tasks WHERE id = $1 FOR UPDATE`, taskID).
		Scan(&status, &correctionRounds)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: external review fix: %w", ErrTaskNotFound)
	}
	if err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: lock task for external review fix: %w", err)
	}
	if status != "in_progress" {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: external review fix: %w", ErrTaskNotInProgress)
	}
	if correctionRounds >= 2 {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: external review fix: %w", ErrCorrectionBudgetExhausted)
	}

	// Lineage and runtime follow the task's latest job, exactly like the
	// internal review-fix path: the correction runs on the same runtime the
	// task was already using.
	var parentJobID uuid.UUID
	var runtimeType string
	var rt sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT id, runtime_type FROM jobs WHERE task_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`,
		taskID).Scan(&parentJobID, &rt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: latest job for external review fix: %w", err)
	}
	if parentJobID == uuid.Nil {
		runtimeType = "stub"
	} else {
		runtimeType = rt.String
		if runtimeType == "" {
			runtimeType = "stub"
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE tasks SET correction_rounds = correction_rounds + 1, review_feedback = $2::jsonb,
		        started_at = COALESCE(started_at, now())
		  WHERE id = $1`, taskID, string(feedbackJSON)); err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: store external review feedback: %w", err)
	}
	jobID, err := uuid.NewV7()
	if err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: uuid: %w", err)
	}
	var parent any
	if parentJobID != uuid.Nil {
		parent = parentJobID
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO jobs (id, task_id, parent_job_id, phase, attempt, status, runtime_type, kind)
		 VALUES ($1, $2, $3, $4, 1, 'queued', $5, 'run')`,
		jobID, taskID, parent, jobPhaseRun, runtimeType); err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: insert external review fix job: %w", err)
	}
	round := correctionRounds + 1
	payload, err := json.Marshal(map[string]any{
		"job_id":           jobID.String(),
		"correction_round": round,
		"findings":         len(feedback.Findings),
		"source":           "external",
	})
	if err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: external review audit payload: %w", err)
	}
	auditID, err := uuid.NewV7()
	if err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: uuid: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_events (id, task_id, actor, action, payload_jsonb)
		 VALUES ($1, $2, $3, $4, $5)`,
		auditID, taskID, actor, "external_review_fix_enqueued", payload); err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: audit external review fix: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return uuid.UUID{}, 0, fmt.Errorf("orchestrator: commit external review fix: %w", err)
	}
	return jobID, round, nil
}
