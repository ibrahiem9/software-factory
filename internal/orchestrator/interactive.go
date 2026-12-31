package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/slacksig"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

// Decisions an operator can take on a pending approval (the fake-Slack TUI
// buttons; master-plan §"Recovery path"). These match the action_id values
// fake-Slack puts in the block_actions payload.
const (
	DecisionResume = "resume" // re-open the task and enqueue a fresh run
	DecisionDefer  = "defer"  // leave the task as-is; record the decision only
	DecisionCancel = "cancel" // terminally cancel the task
	// PR-gate decisions (B5): the operator's choices on a task parked at
	// waiting_on_approval. Approve opens the held PR; Reject cancels the task
	// (the pushed branch is left for inspection).
	DecisionApprove = "approve"
	DecisionReject  = "reject"
	// Verify-gate decisions (H2): the operator's choices on a task parked at
	// awaiting_verification. Verify enqueues the external-resource verify Job (the
	// reconciler then opens the PR on pass / blocks on fail); Skip opens the held
	// PR without running verification (an explicit human override); CancelVerify
	// abandons the gate (cancel the task, leave the branch, no PR). CancelVerify is
	// a distinct action_id from the recovery Cancel because the latter's CompleteTask
	// deliberately no-ops on awaiting_verification.
	DecisionVerify       = "verify"
	DecisionSkip         = "skip"
	DecisionCancelVerify = "cancel_verify"
)

// errPRProviderNotConfigured is returned when a PR-open path (B5 approval or H2
// verify) runs with no gitprovider configured (no GIT_TOKEN on the orchestrator).
var errPRProviderNotConfigured = errors.New("orchestrator: PR open not configured (no git provider — set GIT_TOKEN on the orchestrator)")

// openPendingPR opens the PR described by req via provider. Shared by the
// Interactor's B5 approval path, the Interactor's H2 Skip path, and the
// Reconciler's verify-passed path, so the nil-provider guard + the OpenPR call
// live in exactly one place; each caller reads the pending request (with its own
// state guard) and finalizes the task status. OpenPR is idempotent.
func openPendingPR(ctx context.Context, provider gitprovider.Provider, req worker.PendingPR) (gitprovider.PullRequest, error) {
	if provider == nil {
		return gitprovider.PullRequest{}, errPRProviderNotConfigured
	}
	if err := checkSafety(ctx); err != nil {
		return gitprovider.PullRequest{}, err
	}
	return provider.OpenPR(ctx, gitprovider.OpenPRRequest{
		Owner: req.Owner,
		Repo:  req.Repo,
		Title: req.Title,
		Body:  req.Body,
		Head:  req.Head,
		Base:  req.Base,
	})
}

// Interactor handles Slack interactive callbacks (POST /slack/interactive): it
// verifies the request signature, parses the block_actions payload, and applies
// the operator's decision to the task lifecycle. It mirrors Ingestor — the
// reusable core behind one HTTP handler.
type Interactor struct {
	Safety        SafetyGate
	Store         Store
	Log           *slog.Logger
	SigningSecret string // slacksig v0 secret value; empty disables verification (local)
	// Provider opens the held PR on a PR-gate approval (B5). It is the same
	// gitprovider client the poller uses (built from GIT_PROVIDER/GIT_BASE_URL/
	// GIT_TOKEN). Nil when no Git token is configured — an Approve then returns a
	// clear "not configured" error rather than a silent no-op; recovery
	// approvals (Resume/Defer/Cancel) never touch it.
	Provider gitprovider.Provider
	now      func() time.Time // injectable clock (signature freshness); defaults to time.Now
}

// blockActionsPayload is the subset of Slack's block_actions interactive
// payload we consume.
type blockActionsPayload struct {
	Type    string `json:"type"`
	Actions []struct {
		ActionID string `json:"action_id"`
		Value    string `json:"value"`
	} `json:"actions"`
	Metadata struct {
		TaskID string `json:"task_id"`
	} `json:"metadata"`
}

// InteractiveResult reports what an interactive callback did, for the HTTP ack
// and tests.
type InteractiveResult struct {
	TaskID   uuid.UUID
	Decision string
	Applied  bool   // false when the task wasn't in a state the decision could act on
	Message  string // human-facing ack text
}

func (in *Interactor) clock() time.Time {
	if in.now != nil {
		return in.now()
	}
	return time.Now()
}

// Handle verifies + parses the raw request (headers + body) and applies the
// decision. It is the unit-testable core; the HTTP handler is a thin wrapper.
func (in *Interactor) Handle(ctx context.Context, header http.Header, body []byte) (InteractiveResult, error) {
	if err := slacksig.Verify(
		in.SigningSecret,
		header.Get(slacksig.HeaderTimestamp),
		header.Get(slacksig.HeaderSignature),
		body,
		in.clock(),
	); err != nil {
		return InteractiveResult{}, fmt.Errorf("%w: %v", errInteractiveUnauthorized, err)
	}

	vals, err := url.ParseQuery(string(body))
	if err != nil {
		return InteractiveResult{}, fmt.Errorf("%w: parse form: %v", errInteractiveBadRequest, err)
	}
	raw := vals.Get("payload")
	if raw == "" {
		return InteractiveResult{}, fmt.Errorf("%w: missing payload", errInteractiveBadRequest)
	}
	var payload blockActionsPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return InteractiveResult{}, fmt.Errorf("%w: decode payload: %v", errInteractiveBadRequest, err)
	}
	if len(payload.Actions) == 0 {
		return InteractiveResult{}, fmt.Errorf("%w: no actions", errInteractiveBadRequest)
	}

	decision := payload.Actions[0].ActionID
	taskIDStr := payload.Actions[0].Value
	if taskIDStr == "" {
		taskIDStr = payload.Metadata.TaskID
	}
	taskID, err := uuid.Parse(taskIDStr)
	if err != nil {
		return InteractiveResult{}, fmt.Errorf("%w: bad task id %q", errInteractiveBadRequest, taskIDStr)
	}

	ctx, err = pinSafety(ctx, in.Safety)
	if err != nil {
		return InteractiveResult{}, err
	}
	switch decision {
	case DecisionResume:
		return in.resume(ctx, taskID)
	case DecisionCancel:
		return in.cancel(ctx, taskID)
	case DecisionDefer:
		return in.defer_(ctx, taskID)
	case DecisionApprove:
		return in.approvePR(ctx, taskID)
	case DecisionReject:
		return in.rejectPR(ctx, taskID)
	case DecisionVerify:
		return in.verify(ctx, taskID)
	case DecisionSkip:
		return in.skipVerify(ctx, taskID)
	case DecisionCancelVerify:
		return in.cancelVerify(ctx, taskID)
	default:
		return InteractiveResult{}, fmt.Errorf("%w: unknown decision %q", errInteractiveBadRequest, decision)
	}
}

// approvePR opens the PR a worker held for approval (B5): it reads the persisted
// OpenPR request, opens the PR via the same Git provider the poller uses, then
// marks the task completed and clears the pending request. OpenPR is idempotent
// (an already-open PR for the head→base is found and returned), so a retry after
// a mid-flight failure does not create a duplicate.
func (in *Interactor) approvePR(ctx context.Context, taskID uuid.UUID) (InteractiveResult, error) {
	if in.Provider == nil {
		return InteractiveResult{}, errPRProviderNotConfigured
	}
	req, ok, err := in.Store.PendingPR(ctx, taskID)
	if err != nil {
		return InteractiveResult{}, fmt.Errorf("orchestrator: read pending pr: %w", err)
	}
	if !ok {
		// Not awaiting approval (already decided, or never gated) — benign no-op.
		in.audit(ctx, taskID, "approval_pr_open_noop", nil)
		return InteractiveResult{TaskID: taskID, Decision: DecisionApprove, Applied: false,
			Message: "Task is not awaiting PR approval; no change."}, nil
	}
	pr, err := openPendingPR(ctx, in.Provider, req)
	if err != nil {
		// Surface the failure so fake-Slack reverts the claim and the operator can
		// retry; the task stays parked with its pending_pr intact. OpenPR is
		// idempotent (an existing PR for the head→base is found), so the retry is
		// safe.
		return InteractiveResult{}, fmt.Errorf("orchestrator: open pr on approval: %w", err)
	}
	// The PR is open — record that first, so the open is on the audit trail even
	// if finalizing the task status then conflicts with a concurrent decision.
	in.audit(ctx, taskID, "approval_pr_open", map[string]any{"pr_number": pr.Number, "pr_url": pr.URL})
	if err := in.Store.CompletePRApproval(ctx, taskID); err != nil {
		if errors.Is(err, ErrPRApprovalConflict) {
			// The PR opened but the task had already moved on (concurrent
			// reject/cancel/re-run). Report honestly rather than claiming a clean
			// completion; the open is already audited above.
			return InteractiveResult{TaskID: taskID, Decision: DecisionApprove, Applied: false,
				Message: fmt.Sprintf("⚠️ PR #%d opened, but the task had already moved on — status unchanged. Reconcile manually.", pr.Number)}, nil
		}
		return InteractiveResult{}, fmt.Errorf("orchestrator: finalize pr approval: %w", err)
	}
	return InteractiveResult{TaskID: taskID, Decision: DecisionApprove, Applied: true,
		Message: fmt.Sprintf("✅ Approved — PR #%d opened: %s", pr.Number, pr.URL)}, nil
}

// rejectPR rejects a held PR (B5): the task is cancelled and the pending request
// cleared. The pushed branch is left on the Git host for inspection.
func (in *Interactor) rejectPR(ctx context.Context, taskID uuid.UUID) (InteractiveResult, error) {
	if err := in.Store.RejectPRApproval(ctx, taskID); err != nil {
		return InteractiveResult{}, fmt.Errorf("orchestrator: reject pr: %w", err)
	}
	in.audit(ctx, taskID, "approval_pr_reject", nil)
	return InteractiveResult{TaskID: taskID, Decision: DecisionReject, Applied: true,
		Message: "Rejected — task cancelled; the pushed branch was left for inspection."}, nil
}

// verify handles the operator's Verify decision on a task parked at the
// verification gate (H2, Tier 1): it enqueues the external-resource verify Job.
// The reconciler then observes the Job's result and opens the PR (pass) or
// blocks the task (fail). It does not open the PR itself.
func (in *Interactor) verify(ctx context.Context, taskID uuid.UUID) (InteractiveResult, error) {
	if err := checkSafety(ctx); err != nil {
		return InteractiveResult{}, err
	}
	jobID, enqueued, err := in.Store.EnqueueVerifyJob(ctx, taskID)
	if err != nil {
		return InteractiveResult{}, fmt.Errorf("orchestrator: enqueue verify: %w", err)
	}
	if !enqueued {
		// Not awaiting verification (already decided, or never gated) — benign no-op.
		in.audit(ctx, taskID, "verify_enqueue_noop", nil)
		return InteractiveResult{TaskID: taskID, Decision: DecisionVerify, Applied: false,
			Message: "Task is not awaiting verification; no change."}, nil
	}
	in.audit(ctx, taskID, "verify_enqueued", map[string]any{"verify_job_id": jobID.String()})
	return InteractiveResult{TaskID: taskID, Decision: DecisionVerify, Applied: true,
		Message: "🔬 Verification queued — running the live check now."}, nil
}

// skipVerify handles the operator's Skip decision (H2): the human opts out of the
// live verification and opens the held PR directly. This is an explicit override,
// so — for MVP simplicity — it bypasses the B5 PR-approval gate too (the operator
// is the approver by clicking Skip); a project wanting verification AND approval
// gets that only on the Verify path.
func (in *Interactor) skipVerify(ctx context.Context, taskID uuid.UUID) (InteractiveResult, error) {
	if in.Provider == nil {
		return InteractiveResult{}, errPRProviderNotConfigured
	}
	req, ok, err := in.Store.ReadPendingPR(ctx, taskID)
	if err != nil {
		return InteractiveResult{}, fmt.Errorf("orchestrator: read pending pr: %w", err)
	}
	if !ok {
		in.audit(ctx, taskID, "verify_skip_noop", nil)
		return InteractiveResult{TaskID: taskID, Decision: DecisionSkip, Applied: false,
			Message: "Task is not awaiting verification; no change."}, nil
	}
	pr, err := openPendingPR(ctx, in.Provider, req)
	if err != nil {
		// Surface so fake-Slack reverts the claim and the operator can retry; the
		// task stays parked with pending_pr intact. OpenPR is idempotent.
		return InteractiveResult{}, fmt.Errorf("orchestrator: open pr on skip: %w", err)
	}
	// The PR is open — record that first, so the open is on the audit trail even if
	// finalizing the task status then conflicts with a concurrent decision.
	in.audit(ctx, taskID, "verify_skip_pr_open", map[string]any{"pr_number": pr.Number, "pr_url": pr.URL})
	if err := in.Store.CompleteVerifiedTask(ctx, taskID); err != nil {
		if errors.Is(err, ErrVerifyConflict) {
			// The PR opened but the task had already moved on (a concurrent verify-Job
			// completion, reject, or re-run). Report honestly; the open is audited above.
			return InteractiveResult{TaskID: taskID, Decision: DecisionSkip, Applied: false,
				Message: fmt.Sprintf("⚠️ PR #%d opened, but the task had already moved on — status unchanged. Reconcile manually.", pr.Number)}, nil
		}
		return InteractiveResult{}, fmt.Errorf("orchestrator: complete after skip: %w", err)
	}
	return InteractiveResult{TaskID: taskID, Decision: DecisionSkip, Applied: true,
		Message: fmt.Sprintf("⏭ Skipped verification — PR #%d opened: %s", pr.Number, pr.URL)}, nil
}

// cancelVerify handles the operator's Cancel decision on a task parked at the
// verify gate (H2): the external resource can't be provisioned (or the operator
// no longer wants the PR), so the task is cancelled and its held PR abandoned.
// The pushed branch is left on the Git host for inspection. This is the verify-
// gate analog of rejectPR — without it, a parked Tier-1 task had only Verify/Skip
// and no way to abandon without opening the PR.
func (in *Interactor) cancelVerify(ctx context.Context, taskID uuid.UUID) (InteractiveResult, error) {
	if err := in.Store.CancelVerifyGate(ctx, taskID); err != nil {
		return InteractiveResult{}, fmt.Errorf("orchestrator: cancel verify gate: %w", err)
	}
	in.audit(ctx, taskID, "verify_cancel", nil)
	return InteractiveResult{TaskID: taskID, Decision: DecisionCancelVerify, Applied: true,
		Message: "Cancelled — verification abandoned; the pushed branch was left for inspection, no PR opened."}, nil
}

func (in *Interactor) resume(ctx context.Context, taskID uuid.UUID) (InteractiveResult, error) {
	if err := checkSafety(ctx); err != nil {
		return InteractiveResult{}, err
	}
	jobID, reopened, err := in.Store.ReopenTask(ctx, taskID)
	if err != nil {
		return InteractiveResult{}, fmt.Errorf("orchestrator: reopen task: %w", err)
	}
	res := InteractiveResult{TaskID: taskID, Decision: DecisionResume, Applied: reopened}
	if !reopened {
		res.Message = "Task is not in a resumable state; no change."
		in.audit(ctx, taskID, "approval_resume_noop", map[string]any{"reopened": false})
		return res, nil
	}
	res.Message = "Task re-opened — a fresh run is queued."
	in.audit(ctx, taskID, "approval_resume", map[string]any{"job_id": jobID.String()})
	return res, nil
}

func (in *Interactor) cancel(ctx context.Context, taskID uuid.UUID) (InteractiveResult, error) {
	if err := in.Store.CompleteTask(ctx, taskID, "cancelled"); err != nil {
		return InteractiveResult{}, fmt.Errorf("orchestrator: cancel task: %w", err)
	}
	in.audit(ctx, taskID, "approval_cancel", nil)
	return InteractiveResult{TaskID: taskID, Decision: DecisionCancel, Applied: true, Message: "Task cancelled."}, nil
}

func (in *Interactor) defer_(ctx context.Context, taskID uuid.UUID) (InteractiveResult, error) {
	// Defer is advisory: record the decision, leave the task where it is so the
	// operator can revisit it. Phase A has no "deferred" lifecycle state.
	in.audit(ctx, taskID, "approval_defer", nil)
	return InteractiveResult{TaskID: taskID, Decision: DecisionDefer, Applied: true, Message: "Decision deferred — task unchanged."}, nil
}

func (in *Interactor) audit(ctx context.Context, taskID uuid.UUID, action string, payload map[string]any) {
	var raw []byte
	if payload != nil {
		raw, _ = json.Marshal(payload)
	}
	if err := in.Store.AppendAudit(ctx, taskID, "operator", action, raw); err != nil {
		in.Log.Warn("audit append failed", "task_id", taskID, "action", action, "err", err)
	}
}

// Sentinel errors the HTTP layer maps to status codes.
var (
	errInteractiveUnauthorized = errors.New("orchestrator: interactive signature rejected")
	errInteractiveBadRequest   = errors.New("orchestrator: interactive bad request")
)

// handleInteractive is the HTTP wrapper for the interactive callback.
func (s *Server) handleInteractive(w http.ResponseWriter, r *http.Request) {
	if s.Interactor == nil {
		http.Error(w, "interactive not configured", http.StatusNotImplemented)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	res, err := s.Interactor.Handle(r.Context(), r.Header, body)
	switch {
	case errors.Is(err, errInteractiveUnauthorized):
		s.Log.Warn("interactive signature rejected", "err", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	case errors.Is(err, errInteractiveBadRequest):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, ErrTaskNotFound):
		// A stale callback for a task that no longer exists. Ack with 200 so the
		// sender (Slack/fake-Slack) stops retrying a dead interaction, mirroring
		// the webhook's "acknowledge non-actionable events" behavior.
		s.Log.Warn("interactive for unknown task", "err", err)
		s.writeJSON(w, http.StatusOK, map[string]any{"text": "This task no longer exists; nothing to do."})
		return
	case err != nil:
		s.Log.Error("interactive handler failed", "err", err)
		http.Error(w, "interactive failed", http.StatusInternalServerError)
		return
	}
	// Slack expects 200; the JSON body replaces the source message in a real
	// client. fake-Slack ignores it beyond the status code.
	s.writeJSON(w, http.StatusOK, map[string]any{
		"text":             res.Message,
		"replace_original": true,
	})
}
