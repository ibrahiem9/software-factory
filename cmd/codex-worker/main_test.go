package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildShim(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "codex-worker")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build codex-worker: %v\n%s", err, out)
	}
	return bin
}

func writeFakeCodex(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "codex")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runShim(t *testing.T, shim, codexDir string, args ...string) ([]byte, []byte, error) {
	t.Helper()
	return runShimWithInput(t, shim, codexDir, "", nil, args...)
}

func runShimWithInput(t *testing.T, shim, codexDir, input string, extraEnv []string, args ...string) ([]byte, []byte, error) {
	t.Helper()
	home := t.TempDir()
	auth := filepath.Join(home, "auth.json")
	if err := os.WriteFile(auth, []byte(`{"token":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(shim, args...)
	cmd.Env = append(os.Environ(),
		"PATH="+codexDir+":"+os.Getenv("PATH"),
		"CODEX_HOME="+filepath.Join(home, "codex-home"),
		"CODEX_AUTH_FILE="+auth,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = strings.NewReader(input)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	return []byte(out.String()), []byte(errb.String()), err
}

func parseEvents(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("output line is not JSON: %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

func TestCodexWorkerTranslatesEvents(t *testing.T) {
	shim := buildShim(t)
	dir := writeFakeCodex(t, `cat >/dev/null
printf '%s\n' '{"type":"thread.started","thread_id":"thread-123"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"hello","phase":"final_answer"}}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":11,"cached_input_tokens":3,"cache_write_input_tokens":2,"output_tokens":7}}'
`)
	out, _, err := runShim(t, shim, dir, "-p", "do work", "--output-format", "stream-json", "--verbose")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	events := parseEvents(t, out)
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3: %s", len(events), out)
	}
	if events[0]["type"] != "system" || events[0]["session_id"] != "thread-123" {
		t.Fatalf("system event = %v", events[0])
	}
	if events[2]["type"] != "result" {
		t.Fatalf("result event = %v", events[2])
	}
	if events[2]["is_error"] != false || events[2]["stop_reason"] != "end_turn" {
		t.Fatalf("result payload = %v", events[2])
	}
	mu := events[2]["modelUsage"].(map[string]any)["codex"].(map[string]any)
	if mu["inputTokens"].(float64) != 11 || mu["outputTokens"].(float64) != 7 {
		t.Fatalf("usage not translated: %v", mu)
	}
}

func TestCodexWorkerReadsLargePromptFromStdin(t *testing.T) {
	const linuxMaxArgBytes = 128 << 10
	prompt := "review prompt start\n" +
		strings.Repeat("0123456789abcdef", (linuxMaxArgBytes/16)+256) +
		"review prompt end"
	if len(prompt) <= linuxMaxArgBytes {
		t.Fatalf("test prompt is %d bytes, want > %d", len(prompt), linuxMaxArgBytes)
	}

	shim := buildShim(t)
	capture := filepath.Join(t.TempDir(), "codex-prompt")
	dir := writeFakeCodex(t, `cat > "$PROMPT_CAPTURE"
printf '%s\n' '{"type":"thread.started","thread_id":"thread-large"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"large prompt received","phase":"final_answer"}}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":21,"cached_input_tokens":4,"cache_write_input_tokens":2,"output_tokens":9}}'
`)
	out, stderr, err := runShimWithInput(
		t, shim, dir, prompt, []string{"PROMPT_CAPTURE=" + capture},
		"-p", "-", "--output-format", "stream-json", "--verbose",
	)
	if err != nil {
		t.Fatalf("run: %v\nstderr: %s", err, stderr)
	}
	got, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != prompt {
		t.Fatalf("codex stdin is %d bytes, want exact %d-byte prompt", len(got), len(prompt))
	}
	events := parseEvents(t, out)
	if len(events) != 3 {
		t.Fatalf("got %d events, want 3: %s", len(events), out)
	}
	if events[0]["type"] != "system" || events[0]["session_id"] != "thread-large" {
		t.Fatalf("system event = %v", events[0])
	}
	if events[2]["type"] != "result" || events[2]["is_error"] != false {
		t.Fatalf("result event = %v", events[2])
	}
	mu := events[2]["modelUsage"].(map[string]any)["codex"].(map[string]any)
	if mu["inputTokens"].(float64) != 21 || mu["outputTokens"].(float64) != 9 {
		t.Fatalf("usage not translated: %v", mu)
	}
}

func TestCodexWorkerResumeAndRateLimit(t *testing.T) {
	shim := buildShim(t)
	dir := writeFakeCodex(t, `cat >/dev/null
if [ "$1" = "exec" ] && [ "$2" = "resume" ]; then
  printf '%s\n' '{"type":"thread.started","thread_id":"thread-123"}'
  printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"resumed","phase":"final_answer"}}'
  printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
else
  echo "ERROR: You've hit your usage limit" >&2
  exit 1
fi
`)
	// First call (no resume) hits the rate-limit stderr path.
	out, _, err := runShim(t, shim, dir, "-p", "first")
	if err != nil {
		t.Fatalf("rate-limit run: %v", err)
	}
	events := parseEvents(t, out)
	if len(events) != 2 || events[1]["type"] != "rate_limit_event" {
		t.Fatalf("rate limit events = %s", out)
	}
	// Resume call emits normal events.
	out, _, err = runShim(t, shim, dir, "-p", "fix", "--resume", "thread-123")
	if err != nil {
		t.Fatalf("resume run: %v", err)
	}
	events = parseEvents(t, out)
	found := false
	for _, ev := range events {
		if ev["type"] == "result" && ev["is_error"] == false {
			found = true
		}
	}
	if !found {
		t.Fatalf("resume result missing: %s", out)
	}
}
