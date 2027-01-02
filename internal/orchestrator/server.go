package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/metrics"
)

// maxWebhookBody caps a webhook/POST body (Gitea payloads are a few KB; this is
// generous headroom and a cheap DoS guard).
const maxWebhookBody = 1 << 20 // 1 MiB

// Ingestor turns a resolved (project, issue) into a task + its job, applying the
// trigger-label gate. It is the shared core behind both the webhook and the
// manual POST /tasks override.
type Ingestor struct {
	Safety SafetyGate
	Store  Store
	Log    *slog.Logger
	// RuntimeType is the jobs.runtime_type stamped on created jobs — the
	// configured worker runtime (config.RuntimeAdapter.JobRuntimeType()), so the
	// row reflects what will actually run. Defaults to "stub" when empty.
	RuntimeType string
}

// Ingest resolves the project for repoFullName, applies the trigger-label gate
// (skipped when force), and creates the task + job. A gated-out or
// already-present task is not an error — IngestResult.Created reports it.
func (in *Ingestor) Ingest(ctx context.Context, repoFullName string, issue IssueRef, force bool) (IngestResult, error) {
	ctx, err := pinSafety(ctx, in.Safety)
	if err != nil {
		return IngestResult{}, err
	}
	proj, err := in.Store.ProjectByRepo(ctx, repoFullName)
	if err != nil {
		return IngestResult{}, err
	}
	if !force && !issue.allowsTrigger(proj.TriggerLabel) {
		// Not agent work — auditable no-op (master-plan §"Why label-gated").
		return IngestResult{Created: false}, nil
	}

	runtimeType := in.RuntimeType
	if runtimeType == "" {
		runtimeType = "stub"
	}
	branch := BranchName(issue)
	if err := checkSafety(ctx); err != nil {
		return IngestResult{}, err
	}
	res, err := in.Store.CreateTask(ctx, proj, issue, branch, runtimeType, force)
	if err != nil {
		return IngestResult{}, err
	}
	if res.Created {
		payload, _ := json.Marshal(map[string]any{
			"issue_number": issue.Number,
			"branch":       res.Branch,
			"job_id":       res.JobID.String(),
			"force":        force,
		})
		if err := in.Store.AppendAudit(ctx, res.TaskID, "orchestrator", "task_ingested", payload); err != nil {
			// Audit is best-effort relative to ingestion; log and proceed.
			in.Log.Warn("audit append failed", "task_id", res.TaskID, "err", err)
		}
	}
	return res, nil
}

// Server is the orchestrator's HTTP surface: the Git-provider webhook receiver
// and the manual POST /tasks override.
type Server struct {
	FactoryReview   http.Handler
	SafetyAdmin     http.Handler
	Ingestor        *Ingestor
	FactoryPlanning http.Handler
	FactoryIntake   http.Handler // nil leaves the operator-only route unavailable
	// ExternalReview accepts review feedback from an external supervisor so a
	// rejected change gets a bounded correction round. Nil leaves the route
	// unavailable.
	ExternalReview http.Handler
	WebhookSecret  string // HMAC shared secret; empty disables validation (local only)
	// Interactor handles POST /slack/interactive (approval recovery). Nil leaves
	// the route returning 501 — the orchestrator runs without an approval surface.
	Interactor *Interactor
	Log        *slog.Logger
	// Metrics records webhook/ingestion outcomes. Optional — nil-safe, so tests
	// and the EMF (EKS) path leave it unset.
	Metrics *metrics.Orchestrator
}

// Handler returns the mux wiring the endpoints. /metrics exposes the Prometheus
// registry on the same port the kube-prometheus-stack `full` profile scrapes
// via the orchestrator ServiceMonitor.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	if s.SafetyAdmin != nil {
		mux.Handle("POST /admin/stop", s.SafetyAdmin)
		mux.Handle("GET /admin/stop", s.SafetyAdmin)
		mux.Handle("POST /admin/resume", s.SafetyAdmin)
		mux.Handle("POST /admin/dispatch-intents/{id}/resolve", s.SafetyAdmin)
		mux.Handle("POST /admin/pod-terminations/{id}/resolve", s.SafetyAdmin)
		mux.Handle("POST /capabilities/check", s.SafetyAdmin)
		mux.Handle("POST /capabilities/complete", s.SafetyAdmin)
	}
	mux.HandleFunc("POST /git/webhook", s.handleWebhook)
	mux.HandleFunc("POST /tasks", s.handleManualTask)
	if s.FactoryIntake != nil {
		mux.Handle("POST /factory/intakes", s.FactoryIntake)
	}
	if s.ExternalReview != nil {
		mux.Handle("POST /factory/tasks/{task}/review-feedback", s.ExternalReview)
	}
	if s.FactoryReview != nil {
		mux.Handle("POST /factory/runs/{run}/review-evidence/{submission}", s.FactoryReview)
		mux.Handle("GET /factory/runs/{run}/review-evidence/{submission}", s.FactoryReview)
		mux.Handle("GET /factory/runs/{run}/review-evidence/{submission}/{inspection}", s.FactoryReview)
	}
	if s.FactoryPlanning != nil {
		mux.Handle("GET /factory/runs/{run}/plan", s.FactoryPlanning)
		mux.Handle("POST /factory/runs/{run}/{action}", s.FactoryPlanning)
		mux.Handle("POST /factory/runs/{run}/issues/{issue}/{action}", s.FactoryPlanning)
	}
	mux.HandleFunc("POST /slack/interactive", s.handleInteractive)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.Handle("GET /metrics", metrics.Handler())
	return mux
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	if err := VerifySignature(r.Header, body, s.WebhookSecret); err != nil {
		s.Log.Warn("webhook signature rejected", "err", err)
		s.Metrics.Webhook("rejected")
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	evt, err := ParseWebhook(body)
	if err != nil {
		s.Metrics.Webhook("rejected")
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	// Only label events trigger ingestion; acknowledge everything else so the
	// provider doesn't retry.
	if !evt.LabelAction {
		s.Metrics.Webhook("ignored")
		s.writeJSON(w, http.StatusOK, map[string]any{"ignored": "not a label event"})
		return
	}

	res, err := s.Ingestor.Ingest(r.Context(), evt.RepoFullName, evt.Issue, false)
	if errors.Is(err, ErrProjectNotFound) {
		// Repo not onboarded — acknowledge so Gitea stops retrying.
		s.Metrics.Webhook("ignored")
		s.writeJSON(w, http.StatusOK, map[string]any{"ignored": "project not found"})
		return
	}
	if err != nil {
		s.Log.Error("webhook ingest failed", "repo", evt.RepoFullName, "err", err)
		s.Metrics.Webhook("error")
		http.Error(w, "ingest failed", http.StatusInternalServerError)
		return
	}
	s.Metrics.Webhook("ingested")
	if res.Created {
		s.Metrics.TaskIngested()
	}
	s.respondIngest(w, res)
}

// manualTaskRequest is the POST /tasks body. For a brand-new task Title (and
// optionally Labels) is required to derive the branch; for a re-run of an
// existing task only RepoFullName + IssueNumber + Force are needed (the stored
// branch is reused).
type manualTaskRequest struct {
	RepoFullName string   `json:"repo"`
	IssueNumber  int      `json:"issue_number"`
	Title        string   `json:"title"`
	Body         string   `json:"body"`
	Labels       []string `json:"labels"`
	Force        bool     `json:"force"`
}

func (s *Server) handleManualTask(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	var req manualTaskRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.RepoFullName == "" || req.IssueNumber <= 0 {
		http.Error(w, "repo and issue_number are required", http.StatusBadRequest)
		return
	}
	// The manual override bypasses the label gate (force semantics): an operator
	// asking for a run is the trigger.
	res, err := s.Ingestor.Ingest(r.Context(), req.RepoFullName, IssueRef{
		Number: req.IssueNumber,
		Title:  req.Title,
		Body:   req.Body,
		Labels: req.Labels,
	}, true)
	if errors.Is(err, ErrProjectNotFound) {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}
	if err != nil {
		s.Log.Error("manual ingest failed", "repo", req.RepoFullName, "err", err)
		http.Error(w, "ingest failed", http.StatusInternalServerError)
		return
	}
	s.respondIngest(w, res)
}

func (s *Server) respondIngest(w http.ResponseWriter, res IngestResult) {
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, map[string]any{
		"created": res.Created,
		"task_id": nonZeroID(res.TaskID),
		"job_id":  nonZeroID(res.JobID),
		"branch":  res.Branch,
	})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// nonZeroID renders a UUID as a string, or "" for the zero value, so JSON
// responses omit absent ids cleanly.
func nonZeroID(id uuid.UUID) string {
	if id == (uuid.UUID{}) {
		return ""
	}
	return id.String()
}
