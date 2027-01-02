package orchestrator

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/review"
	"github.com/ibrahiem9/software-factory/internal/reviewpolicy"
	"github.com/ibrahiem9/software-factory/internal/safety"
)

// Bounds for externally supplied review feedback. They mirror the reviewer
// verdict limits so an external supervisor cannot wedge a worker with an
// unbounded feedback blob.
const (
	maxExternalReviewSummary  = 16 << 10
	maxExternalReviewFindings = 200
	maxExternalReviewField    = 16 << 10
	maxExternalReviewPath     = 1024
)

var (
	// ErrTaskNotInProgress means external review feedback arrived for a task
	// that is no longer in_progress (completed, blocked, cancelled, …).
	ErrTaskNotInProgress = errors.New("orchestrator: task is not in progress")
	// ErrCorrectionBudgetExhausted means the task already consumed its bounded
	// correction rounds (tasks.correction_rounds has reached 2).
	ErrCorrectionBudgetExhausted = errors.New("orchestrator: correction round budget exhausted")
)

// ExternalReviewFeedback is the body of POST
// /factory/tasks/{task}/review-feedback. Findings share the reviewer verdict's
// shape (internal/review.Finding) so a supervisor that already produces
// structured findings can post them unchanged; security and evidence are
// optional because the external supervisor is the authority, not a model.
type ExternalReviewFeedback struct {
	Summary  string           `json:"summary"`
	Findings []review.Finding `json:"findings,omitempty"`
}

// validateExternalReviewFeedback rejects empty, oversized or malformed
// feedback before it reaches the store (and therefore the worker prompt).
func validateExternalReviewFeedback(f ExternalReviewFeedback) error {
	if strings.TrimSpace(f.Summary) == "" || len(f.Summary) > maxExternalReviewSummary {
		return errors.New("summary is required and bounded")
	}
	if len(f.Findings) > maxExternalReviewFindings {
		return fmt.Errorf("too many findings (max %d)", maxExternalReviewFindings)
	}
	for i, finding := range f.Findings {
		switch finding.Severity {
		case "low", "medium", "high", "critical":
		default:
			return fmt.Errorf("finding %d has invalid severity %q", i, finding.Severity)
		}
		if strings.TrimSpace(finding.Body) == "" {
			return fmt.Errorf("finding %d requires a body", i)
		}
		if len(finding.Body) > maxExternalReviewField || len(finding.Evidence) > maxExternalReviewField || len(finding.Path) > maxExternalReviewPath {
			return fmt.Errorf("finding %d exceeds field limits", i)
		}
		if finding.Line != nil && *finding.Line <= 0 {
			return fmt.Errorf("finding %d has invalid line number", i)
		}
	}
	return nil
}

// formatExternalReviewFeedback renders the feedback text a correction worker
// reads from tasks.review_feedback. It matches the internal reviewer feedback
// layout so the worker sees one consistent format regardless of who rejected
// the change.
func formatExternalReviewFeedback(f ExternalReviewFeedback) string {
	findingsJSON, err := json.Marshal(f.Findings)
	if err != nil {
		return strings.TrimSpace(f.Summary)
	}
	return formatReviewFeedback(f.Summary, findingsJSON)
}

// ExternalReviewStore is the narrow persistence surface behind the external
// review-feedback route. *PGStore implements it.
type ExternalReviewStore interface {
	// EnqueueExternalReviewFix stores the feedback and enqueues one bounded
	// correction run. It returns the new job id and the correction round the
	// run belongs to, or ErrTaskNotFound, ErrTaskNotInProgress,
	// ErrCorrectionBudgetExhausted or a safety error.
	EnqueueExternalReviewFix(ctx context.Context, taskID uuid.UUID, actor string, feedback ExternalReviewFeedback) (jobID uuid.UUID, correctionRound int, err error)
}

// ExternalReviewHandler serves POST /factory/tasks/{task}/review-feedback.
// It lets an authenticated external supervisor — one that reviews pull
// requests outside the in-orchestrator review gate, on a project with
// review_enabled=false — hand its rejection findings back to the task so the
// worker gets a bounded correction round instead of the change being parked
// for a human.
type ExternalReviewHandler struct {
	Store ExternalReviewStore
	Token string
	Actor string
	Log   *slog.Logger
}

func (h ExternalReviewHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.Store == nil || h.Token == "" || strings.TrimSpace(h.Actor) == "" {
		http.Error(w, "external review feedback unavailable", http.StatusServiceUnavailable)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.Token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	taskID, err := uuid.Parse(r.PathValue("task"))
	if err != nil || taskID == uuid.Nil {
		http.Error(w, "invalid task ID", http.StatusBadRequest)
		return
	}
	var feedback ExternalReviewFeedback
	if err := reviewpolicy.DecodeJSON(http.MaxBytesReader(w, r.Body, reviewpolicy.MaxJSONBytes), &feedback); err != nil {
		http.Error(w, "invalid review feedback JSON", http.StatusBadRequest)
		return
	}
	if err := validateExternalReviewFeedback(feedback); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	jobID, round, err := h.Store.EnqueueExternalReviewFix(r.Context(), taskID, h.Actor, feedback)
	if err != nil {
		code, message := http.StatusServiceUnavailable, "external review feedback unavailable"
		switch {
		case errors.Is(err, ErrTaskNotFound):
			code, message = http.StatusNotFound, "task not found"
		case errors.Is(err, ErrTaskNotInProgress):
			code, message = http.StatusConflict, "task is not in progress"
		case errors.Is(err, ErrCorrectionBudgetExhausted):
			code, message = http.StatusConflict, "correction round budget exhausted"
		case errors.Is(err, safety.ErrStopped):
			code, message = http.StatusConflict, "fleet stopped"
		case errors.Is(err, safety.ErrEpoch):
			code, message = http.StatusConflict, "fleet safety epoch changed; retry"
		}
		if code == http.StatusServiceUnavailable && h.Log != nil {
			h.Log.Error("external review feedback failed", "task_id", taskID, "err", err)
		}
		http.Error(w, message, code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"enqueued":         true,
		"job_id":           jobID.String(),
		"correction_round": round,
	})
}
