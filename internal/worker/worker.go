// Package worker drives one phase invocation: it shells `claude`
// (RUNTIME_ADAPTER=claude), the `codex-worker` compatibility shim
// (=codex, which translates `codex exec --json`), or `claude-stub` (=stub),
// streams the resulting JSONL through internal/claudestream, and persists the
// per-turn-loop side effects — the sessions row at system/init, session_usage
// from result at session end — while honoring the 5-second cooperative-halt poll.
//
// Scope (objective A10, #27): the testable core + rate-limit short-circuit.
// Haiku rev-12 summarization and multi-session --resume chaining are deferred
// to the follow-up (A10.1); the Options.PreviousSessionID / ResumeClaudeID
// seams are present so that work slots in without reshaping this loop.
//
// See master-plan.md §"Per-turn event loop (worker harness)".
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/claudestream"
	"github.com/ibrahiem9/software-factory/internal/config"
)

// result_code values this loop can emit (subset of the jobs.result_code CHECK).
const (
	ResultRateLimited = "rate_limited"
	ResultStubError   = "stub_error"
	ResultInfraError  = "infra_error"
)

// end_reason values written to sessions.end_reason.
const (
	endCooperativeHalt = "cooperative_halt"
	endRateLimited     = "rate_limited"
)

const (
	defaultHaltPollInterval = 5 * time.Second
	defaultStopGrace        = 5 * time.Second
)

// errHalted / errRateLimited stop claudestream.Scan early without being treated
// as stream failures.
var (
	errHalted      = errors.New("worker: cooperative halt")
	errRateLimited = errors.New("worker: rate limited")
)

// Options configures one Run invocation (one Claude Code session).
type Options struct {
	JobID  uuid.UUID
	TaskID uuid.UUID
	// CheckAction revalidates the dispatch epoch before starting a model call.
	CheckAction func(context.Context) error

	Adapter config.RuntimeAdapter // claude | stub
	Prompt  string                // the -p prompt

	// WorkDir is the agent's working directory — the task checkout (the same dir
	// the checks run in). Empty inherits the process cwd. This MUST be set on the
	// claude path: the run prompt tells the agent the repo is in its cwd, so a
	// blank WorkDir would land it in the container WORKDIR (e.g. /go) instead of
	// the checkout, and its edits would never reach the files the checks read.
	WorkDir string

	// --resume chaining seams (used by A10.1; zero values in A10).
	PreviousSessionID *uuid.UUID
	ResumeClaudeID    string

	AllowedTools string // optional --allowedTools value

	// HaltPollInterval is the cooperative-halt cadence (default 5s). Tests
	// inject a short interval.
	HaltPollInterval time.Duration
	// StopGrace is the wait after SIGTERM before SIGKILL (default 5s).
	StopGrace time.Duration

	// Binary path overrides for tests. Empty → "claude" / "codex-worker" /
	// "claude-stub" on PATH.
	ClaudeBin string
	CodexBin  string
	StubBin   string
}

func (o *Options) applyDefaults() {
	if o.HaltPollInterval <= 0 {
		o.HaltPollInterval = defaultHaltPollInterval
	}
	if o.StopGrace <= 0 {
		o.StopGrace = defaultStopGrace
	}
}

// Outcome summarizes a finished session.
type Outcome struct {
	SessionID       uuid.UUID
	ClaudeSessionID string
	EndReason       string
	ResultCode      string // "" when the model end didn't map to a result_code
	Halted          bool
	RateLimited     bool
}

// Run executes one session end-to-end and returns its Outcome. A non-nil error
// is an infra failure (couldn't start the subprocess, a stream/DB error) — a
// model-level failure (result.is_error) is reported via Outcome.ResultCode, not
// an error.
func Run(ctx context.Context, opts Options, store Store) (Outcome, error) {
	opts.applyDefaults()
	var out Outcome

	cmd, err := buildCommand(ctx, opts)
	if err != nil {
		return out, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return out, fmt.Errorf("worker: stdout pipe: %w", err)
	}
	cmd.Stderr = os.Stderr // surface claude/stub diagnostics to the pod log
	if err := checkAction(ctx, opts.CheckAction); err != nil {
		return out, err
	}
	if err := cmd.Start(); err != nil {
		return out, fmt.Errorf("worker: start %s: %w", opts.Adapter, err)
	}
	// A detached tool may retain stdout after the model process dies. Closing
	// our read end on fleet cancellation prevents Scan/Copy from blocking the
	// worker's exit while Kubernetes completes whole-Job termination.
	pipeDone := make(chan struct{})
	defer close(pipeDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = stdout.Close()
		case <-pipeDone:
		}
	}()

	// SIGTERM-once, with a SIGKILL backstop StopGrace later.
	var termOnce sync.Once
	sigterm := func() {
		termOnce.Do(func() {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			time.AfterFunc(opts.StopGrace, func() { _ = cmd.Process.Kill() })
		})
	}

	// Cooperative-halt poller: flips an atomic bool and SIGTERMs the child once
	// tasks.halt_requested is true. Stopped when Run returns.
	var halted atomic.Bool
	pollCtx, stopPoll := context.WithCancel(ctx)
	defer stopPoll()
	go haltPoller(pollCtx, opts, store, &halted, sigterm)

	var (
		sessionID   uuid.UUID
		sessionOpen bool
		resultSeen  bool
		usageRows   []UsageRecord
		endReason   string
		rateLimited bool
	)
	usageRuntime := "claude_code"
	if opts.Adapter == config.RuntimeAdapterCodex {
		usageRuntime = "codex"
	}

	scanErr := claudestream.Scan(stdout, func(ev claudestream.Event) error {
		if halted.Load() && !resultSeen { // halt observed before a natural end
			out.Halted = true
			return errHalted
		}
		switch claudestream.EventType(ev.Type) {
		case claudestream.EventRateLimit:
			// Halt before doing any work if the bucket isn't open — cheaper
			// than discovering the limit mid-turn (master-plan).
			if status, ok := ev.RateLimitStatus(); ok && status != "allowed" {
				rateLimited = true
				out.RateLimited = true
				sigterm()
				return errRateLimited
			}
		case claudestream.EventSystem:
			if ev.Subtype == "init" && !sessionOpen {
				id, err := uuid.NewV7()
				if err != nil {
					return fmt.Errorf("worker: uuid: %w", err)
				}
				sessionID = id
				out.SessionID = id
				out.ClaudeSessionID = ev.SessionID()
				if err := store.InsertSession(ctx, SessionRecord{
					ID:                id,
					JobID:             opts.JobID,
					PreviousSessionID: opts.PreviousSessionID,
					ClaudeSessionID:   ev.SessionID(),
				}); err != nil {
					return err
				}
				sessionOpen = true
			}
		case claudestream.EventResult:
			resultSeen = true
			if mu, ok := ev.ModelUsage(); ok {
				usageRows = buildUsageRows(sessionID, ev, mu, usageRuntime)
			}
			endReason = ev.Result.StopReason
			if ev.Result.IsError {
				out.ResultCode = errorResultCode(opts.Adapter)
			}
		}
		return nil
	})

	// Drain any stdout the early-return paths (halt/rate-limit) left unread, so
	// cmd.Wait doesn't race the still-running child (the StdoutPipe contract is
	// "read to EOF before Wait"). The child has been SIGTERM'd, so this returns
	// once it exits.
	_, _ = io.Copy(io.Discard, stdout)

	// Reap the child. A SIGTERM (halt/rate-limit) or a non-zero exit (stub
	// is_error) shows up here as a non-nil error and is expected, not infra.
	_ = cmd.Wait()
	if err := context.Cause(ctx); err != nil {
		return out, err
	}

	// The poller may have SIGTERM'd the child after the last event. Treat it as
	// halted only if no natural result arrived first — a result that completed
	// before the halt raced in keeps its true stop_reason.
	if halted.Load() && !resultSeen {
		out.Halted = true
	}

	switch {
	case out.Halted:
		endReason = endCooperativeHalt
		out.ResultCode = "" // a cooperative halt has no model result_code
	case rateLimited:
		endReason = endRateLimited
		out.ResultCode = ResultRateLimited
	}
	out.EndReason = endReason

	// A result with no preceding system/init means we never opened a session,
	// so its cost can't be persisted — surface it rather than dropping silently.
	if resultSeen && !sessionOpen {
		return out, errors.New("worker: result event with no preceding system/init; session not opened")
	}

	if sessionOpen {
		if err := store.EndSession(ctx, sessionID, endReason); err != nil {
			return out, err
		}
		if err := store.UpsertSessionUsage(ctx, usageRows); err != nil {
			return out, err
		}
	}

	// A genuine stream/parse error (not one of our stop sentinels) is infra.
	if scanErr != nil && !errors.Is(scanErr, errHalted) && !errors.Is(scanErr, errRateLimited) {
		return out, fmt.Errorf("worker: stream: %w", scanErr)
	}
	return out, nil
}

// buildCommand assembles the claude/codex-worker/claude-stub invocation with
// the documented arg surface. The shims ignore the values but accept the flags.
func buildCommand(ctx context.Context, opts Options) (*exec.Cmd, error) {
	var bin string
	switch opts.Adapter {
	case config.RuntimeAdapterClaude:
		bin = orDefault(opts.ClaudeBin, "claude")
	case config.RuntimeAdapterCodex:
		bin = orDefault(opts.CodexBin, "codex-worker")
	case config.RuntimeAdapterStub:
		bin = orDefault(opts.StubBin, "claude-stub")
	default:
		return nil, fmt.Errorf("worker: unknown RUNTIME_ADAPTER %q", opts.Adapter)
	}
	promptArg := opts.Prompt
	if opts.Adapter == config.RuntimeAdapterCodex {
		// Review prompts can exceed Linux's per-argument limit (MAX_ARG_STRLEN).
		// The codex-worker shim reads "-p -" from stdin instead of argv.
		promptArg = "-"
	}
	args := []string{"-p", promptArg, "--output-format", "stream-json", "--verbose"}
	if opts.ResumeClaudeID != "" {
		args = append(args, "--resume", opts.ResumeClaudeID)
	}
	if opts.AllowedTools != "" {
		args = append(args, "--allowedTools", opts.AllowedTools)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	if opts.Adapter == config.RuntimeAdapterCodex {
		cmd.Stdin = strings.NewReader(opts.Prompt)
	}
	// Kill the process group on fleet cancellation, including tool processes
	// which may otherwise keep inherited stdout open after the model exits.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// Run the agent IN the checkout, so its edits land where the checks look.
	cmd.Dir = opts.WorkDir
	return cmd, nil
}

// buildUsageRows turns result.modelUsage into one row per model. The session's
// per-turn iterations breakdown is session-level (not per-model), so it is
// denormalized onto every row's turn_breakdown_jsonb.
func buildUsageRows(sessionID uuid.UUID, ev claudestream.Event, mu map[string]claudestream.ModelUsage, runtime string) []UsageRecord {
	var turn []byte
	if u, ok := ev.Usage(); ok && len(u.Iterations) > 0 {
		if b, err := json.Marshal(u.Iterations); err == nil {
			turn = b
		}
	}
	rows := make([]UsageRecord, 0, len(mu))
	for model, m := range mu {
		rows = append(rows, UsageRecord{
			SessionID:                sessionID,
			Model:                    model,
			Runtime:                  runtime,
			InputTokens:              int64(m.InputTokens),
			OutputTokens:             int64(m.OutputTokens),
			CacheCreationInputTokens: int64(m.CacheCreationInputTokens),
			CacheReadInputTokens:     int64(m.CacheReadInputTokens),
			CostUSD:                  m.CostUSD,
			// 0 means the field was absent → store NULL, not a real 0-capacity
			// window, so analytics can tell "unknown" from a genuine value.
			ContextWindow:     nilIfZero(m.ContextWindow),
			MaxOutputTokens:   nilIfZero(m.MaxOutputTokens),
			TurnBreakdownJSON: turn,
		})
	}
	return rows
}

func haltPoller(ctx context.Context, opts Options, store Store, halted *atomic.Bool, sigterm func()) {
	t := time.NewTicker(opts.HaltPollInterval)
	defer t.Stop()
	for {
		// Poll first, then wait — so detection is bounded by the interval from
		// t=0, not interval+startup (the acceptance "flips within 5s").
		if h, err := store.PollHalt(ctx, opts.TaskID); err == nil && h {
			halted.Store(true)
			sigterm()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func errorResultCode(adapter config.RuntimeAdapter) string {
	if adapter == config.RuntimeAdapterStub {
		return ResultStubError
	}
	return ResultInfraError
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func nilIfZero(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}
