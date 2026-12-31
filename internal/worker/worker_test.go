// Subprocess-level tests for the worker event loop. They build the real
// claude-stub binary and drive worker.Run against it with an in-memory fake
// Store (fixtures > mocks, AGENTS.md): the loop, the claudestream wiring, and
// the SIGTERM path are all exercised end-to-end without a live Postgres.
// PGStore's SQL is covered separately in store_integration_test.go.
package worker_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/config"
	"github.com/ibrahiem9/software-factory/internal/worker"
)

// --- test scaffolding -------------------------------------------------------

func repoRootDir() string {
	_, here, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(here), "..", ".."))
}

func repoRoot(t *testing.T) string { t.Helper(); return repoRootDir() }

// stubPath is the claude-stub binary built once for the whole package by
// TestMain (a per-test t.TempDir() would be cleaned up before later tests run).
var stubPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "worker-stub")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	stubPath = filepath.Join(dir, "claude-stub")
	build := exec.Command("go", "build", "-o", stubPath, "./cmd/claude-stub")
	build.Dir = repoRootDir()
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build claude-stub: %v\n%s", err, out)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func buildStub(t *testing.T) string { t.Helper(); return stubPath }

type haltMode int

const (
	haltNever haltMode = iota
	haltAfterInsert
)

type fakeStore struct {
	mu          sync.Mutex
	sessions    []worker.SessionRecord
	ended       map[uuid.UUID]string
	usage       []worker.UsageRecord
	artifacts   []worker.ArtifactRecord
	artifactErr error                   // injected error for InsertArtifact
	finished    map[uuid.UUID][2]string // jobID -> {status, result_code}

	pendingPR    map[uuid.UUID][]byte // taskID -> persisted pending_pr payload (B5)
	pendingPRErr error                // injected error for SetPendingPR

	inserted atomic.Bool
	halt     haltMode
}

func newFakeStore(halt haltMode) *fakeStore {
	return &fakeStore{ended: map[uuid.UUID]string{}, finished: map[uuid.UUID][2]string{}, pendingPR: map[uuid.UUID][]byte{}, halt: halt}
}

func (f *fakeStore) InsertSession(_ context.Context, s worker.SessionRecord) error {
	f.mu.Lock()
	f.sessions = append(f.sessions, s)
	f.mu.Unlock()
	f.inserted.Store(true)
	return nil
}

func (f *fakeStore) EndSession(_ context.Context, id uuid.UUID, endReason string) error {
	f.mu.Lock()
	f.ended[id] = endReason
	f.mu.Unlock()
	return nil
}

func (f *fakeStore) UpsertSessionUsage(_ context.Context, rows []worker.UsageRecord) error {
	f.mu.Lock()
	f.usage = append(f.usage, rows...)
	f.mu.Unlock()
	return nil
}

func (f *fakeStore) InsertArtifact(_ context.Context, a worker.ArtifactRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.artifactErr != nil {
		return f.artifactErr
	}
	f.artifacts = append(f.artifacts, a)
	return nil
}

func (f *fakeStore) SetPendingPR(_ context.Context, taskID uuid.UUID, payload []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pendingPRErr != nil {
		return f.pendingPRErr
	}
	f.pendingPR[taskID] = payload
	return nil
}

func (f *fakeStore) FinishJob(_ context.Context, jobID uuid.UUID, status, resultCode string) error {
	f.mu.Lock()
	f.finished[jobID] = [2]string{status, resultCode}
	f.mu.Unlock()
	return nil
}

func (f *fakeStore) PollHalt(_ context.Context, _ uuid.UUID) (bool, error) {
	switch f.halt {
	case haltAfterInsert:
		return f.inserted.Load(), nil
	default:
		return false, nil
	}
}

// runStub drives worker.Run against the stub for the given one-shot run outcome
// (happy | needs_fix | fixed | error), reading fixtures from
// local/fixtures/run (delay 0 unless overridden). Pass opts.ResumeClaudeID to
// make the worker add --resume, which selects the fix-round continuation.
func runStub(t *testing.T, store worker.Store, opts worker.Options, outcome string, lineDelayMS string) (worker.Outcome, error) {
	t.Helper()
	// Clear any STUB_FIXTURE_FILE a sibling test set so it can't override the
	// run/<outcome> path this helper relies on, regardless of test ordering.
	t.Setenv("STUB_FIXTURE_FILE", "")
	t.Setenv("STUB_FIXTURE_DIR", filepath.Join(repoRoot(t), "local", "fixtures"))
	t.Setenv("STUB_OUTCOME", outcome)
	t.Setenv("STUB_LINE_DELAY_MS", lineDelayMS)

	opts.Adapter = config.RuntimeAdapterStub
	opts.StubBin = buildStub(t)
	if opts.JobID == (uuid.UUID{}) {
		opts.JobID = uuid.New()
	}
	if opts.TaskID == (uuid.UUID{}) {
		opts.TaskID = uuid.New()
	}
	if opts.StopGrace == 0 {
		opts.StopGrace = time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return worker.Run(ctx, opts, store)
}

// --- tests ------------------------------------------------------------------

func TestRun_HappyPath(t *testing.T) {
	store := newFakeStore(haltNever)
	out, err := runStub(t, store, worker.Options{HaltPollInterval: time.Second}, "happy", "0")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(store.sessions) != 1 {
		t.Fatalf("InsertSession called %d times, want 1", len(store.sessions))
	}
	if got := store.sessions[0].ClaudeSessionID; got != "stub-run-0000000000000001" {
		t.Errorf("claude_session_id = %q, want stub-run-0000000000000001", got)
	}
	if out.EndReason != "end_turn" {
		t.Errorf("EndReason = %q, want end_turn", out.EndReason)
	}
	if er := store.ended[out.SessionID]; er != "end_turn" {
		t.Errorf("EndSession end_reason = %q, want end_turn", er)
	}
	if out.ResultCode != "" || out.Halted || out.RateLimited {
		t.Errorf("unexpected outcome flags: %+v", out)
	}

	if len(store.usage) != 1 {
		t.Fatalf("session_usage rows = %d, want 1", len(store.usage))
	}
	u := store.usage[0]
	if u.Model != "claude-stub" || u.Runtime != "claude_code" {
		t.Errorf("usage model/runtime = %q/%q", u.Model, u.Runtime)
	}
	if u.InputTokens != 100 || u.OutputTokens != 50 || u.CostUSD != 0.001 {
		t.Errorf("usage tokens/cost wrong: %+v", u)
	}
	if u.SessionID != out.SessionID {
		t.Errorf("usage session_id = %v, want %v", u.SessionID, out.SessionID)
	}
	if len(u.TurnBreakdownJSON) == 0 {
		t.Errorf("turn_breakdown_jsonb not populated from usage.iterations")
	}
}

// TestRun_BaselineFixture satisfies the acceptance criterion "integration test
// using baseline.jsonl via the stub binary": the sanitized captured baseline is
// replayed through claude-stub and driven by the loop.
func TestRun_BaselineFixture(t *testing.T) {
	// STUB_FIXTURE_FILE replays an arbitrary capture — here the sanitized baseline —
	// bypassing the run/<outcome>.jsonl convention.
	t.Setenv("STUB_FIXTURE_FILE", filepath.Join(repoRoot(t), "local", "fixtures", "claude-stream", "baseline.jsonl"))
	t.Setenv("STUB_LINE_DELAY_MS", "0")
	store := newFakeStore(haltNever)
	out, err := worker.Run(context.Background(), worker.Options{
		JobID: uuid.New(), TaskID: uuid.New(),
		Adapter: config.RuntimeAdapterStub, StubBin: buildStub(t),
		HaltPollInterval: time.Second, StopGrace: time.Second,
	}, store)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(store.sessions) != 1 || store.sessions[0].ClaudeSessionID != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("session not inserted from baseline: %+v", store.sessions)
	}
	if out.EndReason != "end_turn" {
		t.Errorf("EndReason = %q, want end_turn", out.EndReason)
	}
	// baseline result.modelUsage has two models (opus[1m] + internal Haiku).
	models := map[string]bool{}
	for _, u := range store.usage {
		models[u.Model] = true
	}
	for _, want := range []string{"claude-opus-4-7[1m]", "claude-haiku-4-5-20251001"} {
		if !models[want] {
			t.Errorf("session_usage missing model %q (got %v)", want, keysOf(models))
		}
	}
}

func TestRun_CooperativeHalt(t *testing.T) {
	store := newFakeStore(haltAfterInsert)
	// 200ms/line so the poller (10ms) fires after system/init inserts the
	// session but before the result line; the subprocess must get SIGTERM'd.
	out, err := runStub(t, store, worker.Options{HaltPollInterval: 10 * time.Millisecond}, "happy", "200")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !out.Halted {
		t.Fatalf("Outcome.Halted = false, want true")
	}
	if out.EndReason != "cooperative_halt" {
		t.Errorf("EndReason = %q, want cooperative_halt", out.EndReason)
	}
	if er := store.ended[out.SessionID]; er != "cooperative_halt" {
		t.Errorf("EndSession end_reason = %q, want cooperative_halt", er)
	}
	// The result line (~600ms in) never landed because the halt cut the run
	// short — so no usage rows. This proves the SIGTERM preempted the result
	// without a flaky wall-clock assertion (Run returning at all bounds it; the
	// runStub ctx has a 15s deadline).
	if len(store.usage) != 0 {
		t.Errorf("expected no session_usage after halt, got %d", len(store.usage))
	}
}

func TestRun_RateLimitShortCircuit(t *testing.T) {
	// A fixture whose first event is a rejected rate-limit → halt before work.
	fixture := filepath.Join(t.TempDir(), "rate-limited.jsonl")
	line := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1779264600,"rateLimitType":"five_hour","overageStatus":"rejected"},"uuid":"rl","session_id":"stub-rl-sess"}` + "\n"
	if err := os.WriteFile(fixture, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	store := newFakeStore(haltNever)
	t.Setenv("STUB_FIXTURE_FILE", fixture)
	t.Setenv("STUB_LINE_DELAY_MS", "0")
	out, err := worker.Run(context.Background(), worker.Options{
		JobID: uuid.New(), TaskID: uuid.New(),
		Adapter: config.RuntimeAdapterStub, StubBin: buildStub(t),
		HaltPollInterval: time.Second, StopGrace: time.Second,
	}, store)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !out.RateLimited || out.ResultCode != worker.ResultRateLimited {
		t.Errorf("outcome = %+v, want RateLimited + result_code=rate_limited", out)
	}
	if out.EndReason != "rate_limited" {
		t.Errorf("EndReason = %q, want rate_limited", out.EndReason)
	}
	if len(store.sessions) != 0 {
		t.Errorf("rate-limit short-circuit should insert no session, got %d", len(store.sessions))
	}
}

func TestRun_StubError(t *testing.T) {
	store := newFakeStore(haltNever)
	out, err := runStub(t, store, worker.Options{HaltPollInterval: time.Second}, "error", "0")
	if err != nil {
		t.Fatalf("Run (infra) err = %v, want nil (model failure is reported via ResultCode)", err)
	}
	if out.ResultCode != worker.ResultStubError {
		t.Errorf("ResultCode = %q, want stub_error", out.ResultCode)
	}
	if len(store.sessions) != 1 {
		t.Errorf("InsertSession called %d times, want 1", len(store.sessions))
	}
	if er := store.ended[out.SessionID]; er != "error" {
		t.Errorf("EndSession end_reason = %q, want error (from stop_reason)", er)
	}
	if len(store.usage) != 1 {
		t.Errorf("session_usage rows = %d, want 1 (cost recorded even on failure)", len(store.usage))
	}
}

// TestRun_NeedsFixThenResume exercises the self-correction fixture pair at the
// worker↔stub boundary: the first session (no --resume) replays needs_fix; the
// wrapper's fix round (Options.ResumeClaudeID set → worker adds --resume)
// replays the fixed continuation, on the same claude session. The deterministic
// wrapper that decides red/green and drives these two rounds lands in A12; here
// we prove the stub serves the right fixture for each round.
func TestRun_NeedsFixThenResume(t *testing.T) {
	const claudeSession = "stub-run-0000000000000002"

	// Round 1: first pass, no resume → needs_fix.jsonl.
	store1 := newFakeStore(haltNever)
	out1, err := runStub(t, store1, worker.Options{HaltPollInterval: time.Second}, "needs_fix", "0")
	if err != nil {
		t.Fatalf("round 1 Run: %v", err)
	}
	if out1.ClaudeSessionID != claudeSession {
		t.Errorf("round 1 claude_session_id = %q, want %q", out1.ClaudeSessionID, claudeSession)
	}
	if out1.EndReason != "end_turn" || out1.ResultCode != "" {
		t.Errorf("round 1 outcome = %+v, want clean end_turn", out1)
	}
	if len(store1.usage) != 1 || store1.usage[0].CostUSD != 0.001 {
		t.Errorf("round 1 usage = %+v, want one row cost 0.001 (needs_fix.jsonl)", store1.usage)
	}

	// Round 2: fix round with --resume → fixed.jsonl (same claude session,
	// cheaper because the prior context is cache-read).
	store2 := newFakeStore(haltNever)
	out2, err := runStub(t, store2, worker.Options{
		HaltPollInterval: time.Second,
		ResumeClaudeID:   claudeSession,
	}, "needs_fix", "0")
	if err != nil {
		t.Fatalf("round 2 Run: %v", err)
	}
	if out2.ClaudeSessionID != claudeSession {
		t.Errorf("round 2 claude_session_id = %q, want %q (same session resumed)", out2.ClaudeSessionID, claudeSession)
	}
	if out2.EndReason != "end_turn" || out2.ResultCode != "" {
		t.Errorf("round 2 outcome = %+v, want clean end_turn", out2)
	}
	if len(store2.usage) != 1 || store2.usage[0].CostUSD != 0.0009 {
		t.Errorf("round 2 usage = %+v, want one row cost 0.0009 (fixed.jsonl)", store2.usage)
	}
}

func TestRun_CodexLargePromptUsesStdin(t *testing.T) {
	const linuxMaxArgBytes = 128 << 10
	prompt := "review prompt start\n" +
		strings.Repeat("0123456789abcdef", (linuxMaxArgBytes/16)+256) +
		"review prompt end"
	if len(prompt) <= linuxMaxArgBytes {
		t.Fatalf("test prompt is %d bytes, want > %d", len(prompt), linuxMaxArgBytes)
	}

	dir := t.TempDir()
	argsPath := filepath.Join(dir, "worker-args")
	stdinPath := filepath.Join(dir, "worker-stdin")
	script := `#!/bin/sh
: > "$CODEX_WORKER_ARGS"
for arg in "$@"; do
  printf '%s\n' "$arg" >> "$CODEX_WORKER_ARGS"
done
cat > "$CODEX_WORKER_STDIN"
printf '%s\n' '{"type":"system","subtype":"init","session_id":"codex-large-session","model":"codex","tools":[]}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn","session_id":"codex-large-session","usage":{"input_tokens":12,"output_tokens":3,"cache_read_input_tokens":2,"cache_creation_input_tokens":1},"modelUsage":{"codex":{"inputTokens":12,"outputTokens":3,"cacheReadInputTokens":2,"cacheCreationInputTokens":1,"costUSD":0.01}}}'
`
	codexWorkerPath := filepath.Join(dir, "codex-worker")
	if err := os.WriteFile(codexWorkerPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_WORKER_ARGS", argsPath)
	t.Setenv("CODEX_WORKER_STDIN", stdinPath)

	store := newFakeStore(haltNever)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := worker.Run(ctx, worker.Options{
		JobID:            uuid.New(),
		TaskID:           uuid.New(),
		Adapter:          config.RuntimeAdapterCodex,
		Prompt:           prompt,
		CodexBin:         codexWorkerPath,
		HaltPollInterval: time.Second,
		StopGrace:        time.Second,
	}, store)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	const wantArgs = "-p\n-\n--output-format\nstream-json\n--verbose\n"
	if string(args) != wantArgs {
		t.Fatalf("codex-worker args = %q, want %q", args, wantArgs)
	}
	stdin, err := os.ReadFile(stdinPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(stdin) != prompt {
		t.Fatalf("codex-worker stdin is %d bytes, want exact %d-byte prompt", len(stdin), len(prompt))
	}
	if out.ClaudeSessionID != "codex-large-session" || out.EndReason != "end_turn" {
		t.Fatalf("outcome = %+v, want codex-large-session/end_turn", out)
	}
	if len(store.sessions) != 1 || store.sessions[0].ClaudeSessionID != "codex-large-session" {
		t.Fatalf("sessions = %+v, want codex-large-session", store.sessions)
	}
	if len(store.usage) != 1 {
		t.Fatalf("usage rows = %d, want 1", len(store.usage))
	}
	if u := store.usage[0]; u.Runtime != "codex" || u.InputTokens != 12 || u.OutputTokens != 3 || u.CostUSD != 0.01 {
		t.Fatalf("usage = %+v, want codex runtime and translated tokens/cost", u)
	}
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
