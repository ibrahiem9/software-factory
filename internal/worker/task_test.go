// Tests for the deterministic self-correction wrapper (RunTask). They drive the
// real claude-stub through the full loop with an in-memory Store, a programmable
// CheckRunner, and a fake RunSideEffects — proving the red→--resume→green path,
// the round cap, and the terminal-state mapping without live Postgres/Gitea/MinIO
// (those are exercised in their own packages' integration tests).
package worker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/config"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

// fakeChecks reports failure for the first failRounds calls, then passes, and
// counts calls so a test can assert the checks were (or weren't) consulted.
type fakeChecks struct {
	failRounds int
	calls      int
	err        error
}

func (c *fakeChecks) RunChecks(_ context.Context) (worker.CheckResult, error) {
	c.calls++
	if c.err != nil {
		return worker.CheckResult{}, c.err
	}
	if c.calls <= c.failRounds {
		return worker.CheckResult{Passed: false, Output: fmt.Sprintf("check failed (call %d)", c.calls)}, nil
	}
	return worker.CheckResult{Passed: true}, nil
}

type fakeSideEffects struct {
	calls int
	last  worker.SideEffectInput
	res   worker.SideEffectResult
	err   error
}

func (f *fakeSideEffects) Apply(_ context.Context, in worker.SideEffectInput) (worker.SideEffectResult, error) {
	f.calls++
	f.last = in
	return f.res, f.err
}

func runTaskStub(t *testing.T, store worker.Store, checks worker.CheckRunner, side worker.RunSideEffects, outcome string, maxRounds int) (worker.TaskOutcome, error) {
	t.Helper()
	t.Setenv("STUB_FIXTURE_FILE", "")
	t.Setenv("STUB_FIXTURE_DIR", repoRoot(t)+"/local/fixtures")
	t.Setenv("STUB_OUTCOME", outcome)
	t.Setenv("STUB_LINE_DELAY_MS", "0")

	taskID := uuid.New()
	topts := worker.TaskOptions{
		Run: worker.Options{
			JobID:            uuid.New(),
			TaskID:           taskID,
			Adapter:          config.RuntimeAdapterStub,
			StubBin:          buildStub(t),
			Prompt:           "run the task",
			HaltPollInterval: time.Second,
			StopGrace:        time.Second,
		},
		MaxFixRounds: maxRounds,
		FixPrompt:    func(out string) string { return "fix:\n" + out },
		SideEffect: worker.SideEffectInput{
			TaskID:      taskID,
			Branch:      "feat/x",
			BaseBranch:  "main",
			ArtifactKey: "artifacts/" + taskID.String() + "/run.json",
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return worker.RunTask(ctx, topts, worker.TaskDeps{Store: store, Checks: checks, SideEffects: side})
}

// Primary run is green on the first checks pass → PR opened, completed, no fix
// rounds, exactly one artifact row recorded from the side-effect result.
func TestRunTask_HappyCompletes(t *testing.T) {
	store := newFakeStore(haltNever)
	checks := &fakeChecks{failRounds: 0}
	side := &fakeSideEffects{res: worker.SideEffectResult{
		CommitSHA: "abc123", ArtifactURI: "s3://b/artifacts/x/run.json", ArtifactSize: 42,
		ArtifactSHA256: "deadbeef", PRNumber: 7, PRURL: "http://gitea/pr/7",
	}}

	out, err := runTaskStub(t, store, checks, side, "happy", 2)
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if out.State != worker.TaskCompleted {
		t.Errorf("State = %q, want completed", out.State)
	}
	if out.FixRounds != 0 {
		t.Errorf("FixRounds = %d, want 0", out.FixRounds)
	}
	if side.calls != 1 {
		t.Errorf("side effects Apply called %d times, want 1", side.calls)
	}
	if checks.calls != 1 {
		t.Errorf("checks called %d times, want 1", checks.calls)
	}
	if len(store.artifacts) != 1 {
		t.Fatalf("artifact rows = %d, want 1", len(store.artifacts))
	}
	if a := store.artifacts[0]; a.URI != "s3://b/artifacts/x/run.json" || a.Kind != "run_artifact" || a.SizeBytes != 42 || a.SHA256 != "deadbeef" {
		t.Errorf("artifact row = %+v, not mapped from side-effect result", a)
	}
	if out.SideEffect == nil || out.SideEffect.PRNumber != 7 {
		t.Errorf("SideEffect = %+v, want PR 7", out.SideEffect)
	}
}

// The PR opened (Apply succeeded) but the trailing best-effort artifact write
// fails. RunTask must still report State=completed (with a non-nil error) so the
// completed task is NOT re-run as a retryable infra_error against an open PR.
func TestRunTask_CompletedDespiteArtifactWriteFailure(t *testing.T) {
	store := newFakeStore(haltNever)
	store.artifactErr = errors.New("postgres blip")
	checks := &fakeChecks{failRounds: 0}
	side := &fakeSideEffects{res: worker.SideEffectResult{ArtifactURI: "s3://b/x", PRNumber: 7}}

	out, err := runTaskStub(t, store, checks, side, "happy", 2)
	if err == nil {
		t.Fatalf("RunTask err = nil, want the artifact-write error surfaced")
	}
	if out.State != worker.TaskCompleted {
		t.Errorf("State = %q, want completed (PR opened; artifact write is best-effort)", out.State)
	}
	if side.calls != 1 || out.SideEffect == nil || out.SideEffect.PRNumber != 7 {
		t.Errorf("expected the PR to have been opened once: side.calls=%d sideEffect=%+v", side.calls, out.SideEffect)
	}
}

// Red on round 0 → one --resume fix round → green. This is the needs_fix→fixed
// fixture pair driving the loop: the second session is the resumed (fixed)
// continuation, chained to the first.
func TestRunTask_FixRoundThenCompletes(t *testing.T) {
	store := newFakeStore(haltNever)
	checks := &fakeChecks{failRounds: 1}
	side := &fakeSideEffects{res: worker.SideEffectResult{ArtifactURI: "s3://b/x", PRNumber: 1}}

	out, err := runTaskStub(t, store, checks, side, "needs_fix", 2)
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if out.State != worker.TaskCompleted {
		t.Errorf("State = %q, want completed", out.State)
	}
	if out.FixRounds != 1 {
		t.Errorf("FixRounds = %d, want 1", out.FixRounds)
	}
	if checks.calls != 2 || side.calls != 1 {
		t.Errorf("checks=%d (want 2), side=%d (want 1)", checks.calls, side.calls)
	}
	// Two sessions: the primary (needs_fix) and the resumed fix round (fixed),
	// chained via previous_session_id, sharing the one claude session id.
	if len(store.sessions) != 2 {
		t.Fatalf("sessions inserted = %d, want 2", len(store.sessions))
	}
	if store.sessions[1].PreviousSessionID == nil || *store.sessions[1].PreviousSessionID != store.sessions[0].ID {
		t.Errorf("fix-round session not chained to primary: %+v", store.sessions[1])
	}
	const claudeSession = "stub-run-0000000000000002"
	for i, s := range store.sessions {
		if s.ClaudeSessionID != claudeSession {
			t.Errorf("session[%d] claude id = %q, want %q (same resumed session)", i, s.ClaudeSessionID, claudeSession)
		}
	}
	// Cost truth: round 0 = needs_fix (0.001), round 1 = fixed (0.0009).
	if len(store.usage) != 2 || store.usage[0].CostUSD != 0.001 || store.usage[1].CostUSD != 0.0009 {
		t.Errorf("usage = %+v, want needs_fix then fixed costs", store.usage)
	}
}

// Checks never pass → rounds exhausted → blocked, no PR, no artifact. The
// primary run plus MaxFixRounds fix rounds means checks run MaxFixRounds+1 times.
func TestRunTask_RoundsExhaustedBlocks(t *testing.T) {
	store := newFakeStore(haltNever)
	checks := &fakeChecks{failRounds: 99}
	side := &fakeSideEffects{}

	out, err := runTaskStub(t, store, checks, side, "happy", 2)
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if out.State != worker.TaskBlocked {
		t.Errorf("State = %q, want blocked", out.State)
	}
	if out.FixRounds != 2 {
		t.Errorf("FixRounds = %d, want 2 (the cap)", out.FixRounds)
	}
	if checks.calls != 3 {
		t.Errorf("checks called %d times, want 3 (primary + 2 fix rounds)", checks.calls)
	}
	if side.calls != 0 {
		t.Errorf("side effects called %d times, want 0 (never green)", side.calls)
	}
	if len(store.artifacts) != 0 {
		t.Errorf("artifact rows = %d, want 0", len(store.artifacts))
	}
}

// Verify-gate (PR-H1): a passed verification is a job success; a verification
// that ran and failed is a job failure (carrying the nuance in result_code).
func TestJobStatusForState_Verify(t *testing.T) {
	if got := worker.JobStatusForState(worker.TaskVerifyPassed); got != worker.JobSucceeded {
		t.Errorf("verify_passed → %q, want %q", got, worker.JobSucceeded)
	}
	if got := worker.JobStatusForState(worker.TaskVerifyFailed); got != worker.JobFailed {
		t.Errorf("verify_failed → %q, want %q", got, worker.JobFailed)
	}
}

// Gated green path (B5): checks pass but the project requires PR approval, so
// the side-effect step pushes the branch + writes the artifact but defers the
// PR. RunTask must park the task at awaiting_approval, persist the exact PR
// request to pending_pr, and still record the artifact — never opening a PR.
func TestRunTask_GatedAwaitsApproval(t *testing.T) {
	t.Setenv("STUB_FIXTURE_FILE", "")
	t.Setenv("STUB_FIXTURE_DIR", repoRoot(t)+"/local/fixtures")
	t.Setenv("STUB_OUTCOME", "happy")
	t.Setenv("STUB_LINE_DELAY_MS", "0")

	store := newFakeStore(haltNever)
	checks := &fakeChecks{failRounds: 0}
	// The gated side-effect impl returns Gated=true with no PR number.
	side := &fakeSideEffects{res: worker.SideEffectResult{
		CommitSHA: "abc123", Pushed: true, ArtifactURI: "s3://b/x", ArtifactSize: 10, Gated: true,
	}}

	taskID := uuid.New()
	topts := worker.TaskOptions{
		Run: worker.Options{
			JobID: uuid.New(), TaskID: taskID, Adapter: config.RuntimeAdapterStub,
			StubBin: buildStub(t), Prompt: "run", HaltPollInterval: time.Second, StopGrace: time.Second,
		},
		MaxFixRounds: 2,
		FixPrompt:    func(out string) string { return "fix:\n" + out },
		SideEffect: worker.SideEffectInput{
			TaskID: taskID, Owner: "octo", Repo: "demo", Branch: "feat/9-x", BaseBranch: "main",
			PRTitle: "agent-harness: resolve issue #9", PRBody: "Closes #9",
			GateBeforePR: true,
			ArtifactKey:  "artifacts/" + taskID.String() + "/run.json",
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := worker.RunTask(ctx, topts, worker.TaskDeps{Store: store, Checks: checks, SideEffects: side})
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if out.State != worker.TaskAwaitingApproval {
		t.Errorf("State = %q, want awaiting_approval", out.State)
	}
	if side.calls != 1 || !side.last.GateBeforePR {
		t.Errorf("Apply calls=%d, GateBeforePR=%v; want 1 call with the gate set", side.calls, side.last.GateBeforePR)
	}
	// The artifact is still recorded (the run produced one).
	if len(store.artifacts) != 1 {
		t.Fatalf("artifact rows = %d, want 1", len(store.artifacts))
	}
	// The exact PR request was persisted for the orchestrator to replay.
	raw, ok := store.pendingPR[taskID]
	if !ok {
		t.Fatalf("SetPendingPR not called for task %s", taskID)
	}
	var got worker.PendingPR
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode pending pr: %v", err)
	}
	want := worker.PendingPR{Owner: "octo", Repo: "demo", Title: "agent-harness: resolve issue #9", Body: "Closes #9", Head: "feat/9-x", Base: "main"}
	if got != want {
		t.Errorf("pending pr = %+v, want %+v", got, want)
	}
}

// A hard run error (error.jsonl → is_error) is blocked immediately — the checks
// and side effects are never consulted (it's the error branch, not red→fix).
func TestRunTask_HardErrorBlocks(t *testing.T) {
	store := newFakeStore(haltNever)
	checks := &fakeChecks{failRounds: 0}
	side := &fakeSideEffects{}

	out, err := runTaskStub(t, store, checks, side, "error", 2)
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if out.State != worker.TaskBlocked {
		t.Errorf("State = %q, want blocked", out.State)
	}
	if checks.calls != 0 || side.calls != 0 {
		t.Errorf("checks=%d side=%d, want both 0 (error short-circuits before checks)", checks.calls, side.calls)
	}
}
