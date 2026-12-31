package worker

import (
	"context"
	"encoding/json"
	"fmt"
)

// defaultMaxFixRounds is the rev-21 self-correction cap: after the primary run,
// at most 2 deterministic-feedback fix rounds (master-plan §"Self-correction
// loop"). It is a constant, not a per-phase/per-task matrix.
const defaultMaxFixRounds = 2

// MaxJobAttempts is the per-task job cap: the initial job plus the dispatcher's
// single infra-error re-create (master-plan §"Self-correction loop": the
// infra-error re-create is the only dispatcher retry). The orchestrator uses it
// to decide when an infra_error becomes a terminal block; the dispatcher uses
// it as the retry budget. Shared here so the two agree on the cap.
const MaxJobAttempts = 2

// Task terminal states — the only "routing" in rev 21 (master-plan
// §"Self-correction loop"). The orchestrator maps these to the task lifecycle.
const (
	TaskCompleted              = "completed"                // checks passed, PR opened
	TaskAwaitingApproval       = "awaiting_approval"        // checks passed, branch pushed, PR gated for human approval (B5)
	TaskAwaitingVerification   = "awaiting_verification"    // checks passed, branch pushed, gated for an external-resource verify step
	TaskBlocked                = "blocked"                  // fix rounds exhausted, or a hard run error
	TaskHalted                 = "halted"                   // cooperative budget halt
	TaskRateLimited            = "rate_limited"             // rate-limit short-circuit
	TaskInfraError             = "infra_error"              // clone/tooling failure (dispatcher may retry once)
	TaskVerifyPassed           = "verify_passed"            // verification-gate Job: VERIFY_COMMAND passed
	TaskVerifyFailed           = "verify_failed"            // verification-gate Job: VERIFY_COMMAND ran and failed
	TaskReviewPassed           = "review_passed"            // reviewer Job: low-risk approve verdict, eligible for merge policy
	TaskReviewChangesRequested = "review_changes_requested" // reviewer Job: request changes
	TaskReviewHumanReview      = "review_human_review"      // reviewer Job: low confidence, security or production risk
	TaskReviewFailed           = "review_failed"            // reviewer Job: malformed verdict, provider mismatch or review failure
)

// Job terminal status values (jobs.status). Only a completed run — PR opened —
// is a job success; every other terminal state is a job failure, with
// jobs.result_code (the TaskOutcome.State) carrying the nuance the orchestrator
// maps to the task lifecycle.
const (
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
)

// JobStatusForState maps a terminal TaskOutcome.State to its jobs.status value.
// A completed run, a run gated for PR approval, and a passed verification all
// ran cleanly — so they are job successes; every other terminal state
// (including a verify that ran and failed) is a job failure carrying the nuance
// in jobs.result_code.
func JobStatusForState(state string) string {
	switch state {
	case TaskCompleted, TaskAwaitingApproval, TaskAwaitingVerification, TaskVerifyPassed, TaskReviewPassed:
		return JobSucceeded
	default:
		return JobFailed
	}
}

// TaskOptions configures one whole task run: the primary session plus the
// deterministic wrapper around it.
type TaskOptions struct {
	// Run is the base per-session Options. Run.Prompt is the comprehensive run
	// prompt; the wrapper rewrites Prompt/ResumeClaudeID/PreviousSessionID on
	// each fix round.
	Run Options

	// MaxFixRounds caps the self-correction rounds (default 2).
	MaxFixRounds int

	// FixPrompt builds the --resume fix-round prompt from the failing check
	// output. Required when checks can fail.
	FixPrompt func(checkOutput string) string

	// SideEffect carries the commit/artifact/PR inputs applied on the green
	// path. Its TaskID is also used for the artifacts row.
	SideEffect SideEffectInput
}

// TaskDeps are the wrapper's collaborators.
type TaskDeps struct {
	Store       Store
	Checks      CheckRunner
	SideEffects RunSideEffects
}

// TaskOutcome summarizes a finished task run.
type TaskOutcome struct {
	State      string  // one of the Task* constants
	FixRounds  int     // number of completed fix rounds (0 = primary run sufficed)
	Session    Outcome // the last session's outcome
	SideEffect *SideEffectResult
}

// RunTask is the deterministic wrapper (rev 21, master-plan §"Self-correction
// loop"): run the agent, run the required checks, and on red feed the failures
// back into the same session via --resume — capped at MaxFixRounds. All-green
// applies the run side-effects (commit + artifact + PR) and the task is
// completed; exhausted rounds or a hard run error leaves it blocked. A non-nil
// error is an infra failure (couldn't run the session, a check couldn't exec, a
// DB/blob/PR error) — a check that ran-and-failed is not an error.
func RunTask(ctx context.Context, topts TaskOptions, deps TaskDeps) (TaskOutcome, error) {
	if topts.MaxFixRounds <= 0 {
		topts.MaxFixRounds = defaultMaxFixRounds
	}
	runOpts := topts.Run

	var tout TaskOutcome
	for round := 0; ; round++ {
		out, err := Run(ctx, runOpts, deps.Store)
		if err != nil {
			return tout, err
		}
		tout.Session = out
		tout.FixRounds = round

		// Session-level terminal states short-circuit the wrapper: a halt or
		// rate-limit never reaches the checks, and a hard run error is blocked
		// without a fix round (master-plan: the error branch, not the red→fix
		// branch).
		switch {
		case out.Halted:
			tout.State = TaskHalted
			return tout, nil
		case out.RateLimited:
			tout.State = TaskRateLimited
			return tout, nil
		case out.ResultCode != "":
			// A result-event is_error — ResultStubError on the stub path,
			// ResultInfraError on the claude path — is the agent declaring it
			// can't proceed, which is blocked (human triage), not transient
			// infra. Genuine infra (subprocess start, stream, clone/push)
			// surfaces as a Go error from Run/Apply, not a result_code, so
			// TaskInfraError is reserved for that path (A13's retry decision).
			tout.State = TaskBlocked
			return tout, nil
		}

		// Session ended cleanly → run the deterministic checks.
		if err := checkAction(ctx, runOpts.CheckAction); err != nil {
			return tout, err
		}
		checks, err := deps.Checks.RunChecks(ctx)
		if err != nil {
			return tout, fmt.Errorf("worker: run checks: %w", err)
		}

		if checks.Passed {
			if err := checkAction(ctx, runOpts.CheckAction); err != nil {
				return tout, err
			}
			res, err := deps.SideEffects.Apply(ctx, topts.SideEffect)
			tout.SideEffect = &res // partial progress is reported even on error
			if err != nil {
				return tout, fmt.Errorf("worker: side effects: %w", err)
			}
			// Record the terminal state BEFORE the best-effort bookkeeping below
			// (pending-PR persist + artifact write) so a failure there still
			// surfaces as an error but does NOT void the outcome: cmd/worker honors
			// a terminal tout.State, so a finished run is never re-run as a
			// retryable infra_error against work that is already pushed (and a PR
			// that may already be open or awaiting approval).
			if topts.SideEffect.GateBeforePR {
				// Gated: the branch is pushed but the PR is held. Persist the exact
				// PR request and park the task. A verify gate runs first (the PR is
				// held until an external-resource verify step passes); otherwise the
				// PR is held for human approval (B5). The orchestrator opens the PR
				// from the persisted request once the relevant gate clears.
				if topts.SideEffect.VerifyBeforePR {
					tout.State = TaskAwaitingVerification
				} else {
					tout.State = TaskAwaitingApproval
				}
				pending, mErr := json.Marshal(PendingPR{
					Owner: topts.SideEffect.Owner,
					Repo:  topts.SideEffect.Repo,
					Title: topts.SideEffect.PRTitle,
					Body:  topts.SideEffect.PRBody,
					Head:  topts.SideEffect.Branch,
					Base:  topts.SideEffect.BaseBranch,
				})
				if mErr != nil {
					return tout, fmt.Errorf("worker: marshal pending pr: %w", mErr)
				}
				if err := deps.Store.SetPendingPR(ctx, topts.SideEffect.TaskID, pending); err != nil {
					return tout, err
				}
			} else {
				// The PR is open — the task is materially complete.
				tout.State = TaskCompleted
			}
			if err := deps.Store.InsertArtifact(ctx, ArtifactRecord{
				TaskID:    topts.SideEffect.TaskID,
				Kind:      "run_artifact",
				URI:       res.ArtifactURI,
				SizeBytes: res.ArtifactSize,
				SHA256:    res.ArtifactSHA256,
			}); err != nil {
				return tout, err
			}
			return tout, nil
		}

		// Red. If the cap is reached, stop — human triage.
		if round >= topts.MaxFixRounds {
			tout.State = TaskBlocked
			return tout, nil
		}

		// Re-enter the same Claude session with a focused fix prompt. Each
		// resume is its own sessions row, chained to the prior one.
		if topts.FixPrompt == nil {
			return tout, fmt.Errorf("worker: checks failed with rounds remaining but FixPrompt is nil")
		}
		prev := out.SessionID
		runOpts.ResumeClaudeID = out.ClaudeSessionID
		runOpts.PreviousSessionID = &prev
		runOpts.Prompt = topts.FixPrompt(checks.Output)
	}
}
