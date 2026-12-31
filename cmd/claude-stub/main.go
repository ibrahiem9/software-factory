// Command claude-stub mimics the `claude -p` CLI surface for smoke-profile
// runs. It does not call any LLM API; instead it replays a fixture JSONL to
// stdout with a small inter-line delay, so the worker's per-turn loop sees
// realistic event ordering. The worker shells this binary when
// RUNTIME_ADAPTER=stub.
//
// Fixture resolution (A11, #52 — one-shot model, master-plan.md rev 21):
//
//  1. If STUB_FIXTURE_FILE is set, replay that exact path. Used by tests that
//     replay arbitrary captures (the sanitized baseline, a rate-limit fixture).
//  2. Otherwise replay <STUB_FIXTURE_DIR>/run/<outcome>.jsonl, where <outcome>
//     is STUB_OUTCOME (default "happy"). When the worker passes --resume — the
//     deterministic wrapper's fix round — an outcome with a registered
//     continuation is swapped for it: needs_fix → fixed. That is how the single
//     self-correction loop is exercised without a per-phase fixture matrix.
//
// There is no STUB_PHASE: the harness runs one agent session per task, not a
// six-phase pipeline. See local-setup-plan.md §"Stub runtime adapter".
//
// Exit code: 0 normally, non-zero when the fixture's `result.is_error` is true
// (so the worker maps it to result_code=stub_error); 2 on a usage/IO error.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// resumeContinuation maps an outcome to the fixture served when the worker
// re-enters the session with --resume (the wrapper's fix round). Outcomes
// absent here replay their own fixture on resume.
var resumeContinuation = map[string]string{
	"needs_fix": "fixed",
}

func main() {
	// The `claude` arg surface the worker passes is: -p <prompt>, --resume <id>,
	// --output-format <fmt>, --allowedTools <list>, --verbose. Only --resume
	// affects the stub (it selects the fix-round continuation); the rest are
	// accepted arg-shape-only.
	path := resolveFixture(os.Args[1:])

	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "claude-stub: read fixture %s: %v\n", path, err)
		os.Exit(2)
	}

	delay := 50 * time.Millisecond
	if v := os.Getenv("STUB_LINE_DELAY_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil {
			delay = time.Duration(ms) * time.Millisecond
		}
	}

	out := bufio.NewWriter(os.Stdout)
	isError := false
	// Split on newlines rather than bufio.Scanner so there is no line-length
	// cap — the worker's claudestream.Scan has none, and a real system/init
	// line carries the full tool/MCP/skill inventory.
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if isErrorResult(line) {
			isError = true
		}
		out.Write(line)
		out.WriteByte('\n')
		out.Flush() // flush per line so the worker sees realistic ordering
		if delay > 0 {
			time.Sleep(delay)
		}
	}
	_ = out.Flush()

	if isError {
		os.Exit(1)
	}
}

// resolveFixture picks the fixture path from the environment and the invocation
// args. It reads env directly but is pure w.r.t. its args, so the --resume
// continuation logic is unit-testable.
func resolveFixture(args []string) string {
	if f := os.Getenv("STUB_FIXTURE_FILE"); f != "" {
		return f
	}
	dir := envOr("STUB_FIXTURE_DIR", "/etc/claude-stub/fixtures")
	outcome := envOr("STUB_OUTCOME", "happy")
	if hasResume(args) {
		if cont, ok := resumeContinuation[outcome]; ok {
			outcome = cont
		}
	}
	return filepath.Join(dir, "run", outcome+".jsonl")
}

// hasResume reports whether the worker passed --resume (either "--resume <id>"
// or "--resume=<id>"), i.e. this is a self-correction fix round.
func hasResume(args []string) bool {
	for _, a := range args {
		if a == "--resume" || strings.HasPrefix(a, "--resume=") {
			return true
		}
	}
	return false
}

// isErrorResult reports whether a line is a result event with is_error=true.
func isErrorResult(line []byte) bool {
	var probe struct {
		Type    string `json:"type"`
		IsError bool   `json:"is_error"`
	}
	if err := json.Unmarshal(line, &probe); err != nil {
		return false
	}
	return probe.Type == "result" && probe.IsError
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
