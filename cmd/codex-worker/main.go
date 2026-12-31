// Command codex-worker is a small compatibility shim between the factory
// worker's Claude-style stream contract and the subscription-authenticated
// Codex CLI. The worker invokes it with `-p <prompt> [--resume <id>]` or
// `-p - [--resume <id>]` to read a large prompt from stdin; the shim runs
// `codex exec --json` (or `codex exec resume`), translates Codex JSONL events
// into the worker's existing system/assistant/result event contract, and keeps
// Codex's auth/session state inside a tightly scoped CODEX_HOME.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const maxEventBytes = 8 << 20

type codexEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id"`
	Item     *struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Phase string `json:"phase"`
	} `json:"item"`
	Usage *codexUsage     `json:"usage"`
	Error json.RawMessage `json:"error"`
}

type codexUsage struct {
	InputTokens           int `json:"input_tokens"`
	CachedInputTokens     int `json:"cached_input_tokens"`
	CacheWriteInputTokens int `json:"cache_write_input_tokens"`
	OutputTokens          int `json:"output_tokens"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "codex-worker: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	fs := flag.NewFlagSet("codex-worker", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	prompt := fs.String("p", "", "prompt")
	_ = fs.String("output-format", "", "accepted for worker compatibility")
	_ = fs.Bool("verbose", false, "accepted for worker compatibility")
	resumeID := fs.String("resume", "", "Codex thread id to resume")
	_ = fs.String("allowedTools", "", "accepted for worker compatibility")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return fmt.Errorf("parse args: %w", err)
	}
	if *prompt == "-" {
		promptBytes, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("read prompt from stdin: %w", err)
		}
		*prompt = string(promptBytes)
	}
	if *prompt == "" {
		return errors.New("-p prompt is required")
	}

	home, model, err := prepareCodexHome()
	if err != nil {
		return err
	}

	// Catch cooperative halt / Job termination and take the Codex process group
	// down with us so an orphan cannot keep the worker's stdout pipe open.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	args := []string{"exec"}
	if *resumeID != "" {
		args = append(args, "resume", *resumeID)
	}
	args = append(args, "--json", "--skip-git-repo-check", "-")
	bin := os.Getenv("CODEX_BIN")
	if bin == "" {
		bin = "codex"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	cmd.Stdin = strings.NewReader(*prompt)
	var stderr bytes.Buffer
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", bin, err)
	}

	threadID := ""
	lastMessage := ""
	success := false
	usage := codexEvent{}.Usage
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 64*1024), maxEventBytes)
	for scan.Scan() {
		line := bytes.TrimSpace(scan.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev codexEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			fmt.Fprintf(os.Stderr, "codex-worker: ignoring non-JSON stdout: %.200s\n", line)
			continue
		}
		switch ev.Type {
		case "thread.started":
			if ev.ThreadID != "" {
				threadID = ev.ThreadID
				emitSystem(threadID, model)
			}
		case "item.completed":
			if ev.Item != nil && ev.Item.Type == "agent_message" && ev.Item.Text != "" {
				if ev.Item.Phase == "final_answer" || lastMessage == "" {
					lastMessage = ev.Item.Text
				}
				emitAssistant(threadID, model, ev.Item.Text)
			}
		case "turn.completed":
			success = true
			if ev.Usage != nil {
				u := *ev.Usage
				usage = &u
			}
		case "turn.failed":
			success = false
			if len(ev.Error) > 0 {
				fmt.Fprintf(os.Stderr, "codex-worker: turn failed: %s\n", ev.Error)
			}
		}
	}
	scanErr := scan.Err()
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		// Worker cancellation/cooperative halt owns the outcome; do not emit a
		// misleading completed result.
		return nil
	}
	if scanErr != nil {
		return fmt.Errorf("read codex stream: %w", scanErr)
	}

	lowerErr := strings.ToLower(stderr.String())
	if isRateLimit(lowerErr) {
		if threadID == "" {
			threadID = syntheticID()
			emitSystem(threadID, model)
		}
		emitRateLimit()
		return nil
	}
	if threadID == "" {
		threadID = syntheticID()
		emitSystem(threadID, model)
	}
	if waitErr != nil {
		success = false
		if lastMessage == "" {
			lastMessage = waitErr.Error()
		}
	}
	emitResult(threadID, model, lastMessage, success, usage)
	return nil
}

func prepareCodexHome() (string, string, error) {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		home = filepath.Join(userHome, ".codex")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", "", fmt.Errorf("create CODEX_HOME: %w", err)
	}

	authPath := filepath.Join(home, "auth.json")
	if src := os.Getenv("CODEX_AUTH_FILE"); src != "" {
		data, err := os.ReadFile(src)
		if err != nil {
			return "", "", fmt.Errorf("read CODEX_AUTH_FILE: %w", err)
		}
		if err := os.WriteFile(authPath, data, 0o600); err != nil {
			return "", "", fmt.Errorf("copy auth into CODEX_HOME: %w", err)
		}
	}
	if _, err := os.Stat(authPath); err != nil {
		if os.IsNotExist(err) {
			return "", "", errors.New("no Codex auth available (set CODEX_AUTH_FILE or provide CODEX_HOME/auth.json)")
		}
		return "", "", fmt.Errorf("stat Codex auth: %w", err)
	}

	model := strings.TrimSpace(os.Getenv("CODEX_MODEL"))
	var cfg strings.Builder
	if model != "" {
		fmt.Fprintf(&cfg, "model = %s\n", strconv.Quote(model))
	}
	// The Kubernetes worker pod is the execution sandbox. Codex's own Linux
	// bubblewrap sandbox cannot create user namespaces inside this container,
	// so disable the nested sandbox and keep the container boundary as the
	// isolation layer.
	cfg.WriteString("approval_policy = \"never\"\n")
	cfg.WriteString("sandbox_mode = \"danger-full-access\"\n")
	cfg.WriteString("web_search = \"disabled\"\n")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg.String()), 0o600); err != nil {
		return "", "", fmt.Errorf("write Codex config: %w", err)
	}
	if model == "" {
		model = "codex"
	}
	return home, model, nil
}

func isRateLimit(lowerStderr string) bool {
	return strings.Contains(lowerStderr, "usage limit") ||
		strings.Contains(lowerStderr, "rate limit") ||
		strings.Contains(lowerStderr, "too many requests")
}

func syntheticID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "codex-" + hex.EncodeToString(b[:])
}

func emitSystem(sessionID, model string) {
	cwd, _ := os.Getwd()
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"type":                "system",
		"subtype":             "init",
		"session_id":          sessionID,
		"cwd":                 cwd,
		"model":               model,
		"claude_code_version": "codex",
		"permissionMode":      "auto",
		"tools":               []string{"exec", "apply_patch", "read", "write"},
		"apiKeySource":        "subscription",
	})
}

func emitAssistant(sessionID, model, text string) {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"type":       "assistant",
		"session_id": sessionID,
		"message": map[string]any{
			"model": model,
			"role":  "assistant",
			"content": []map[string]any{{
				"type": "text",
				"text": text,
			}},
		},
	})
}

func emitRateLimit() {
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"type":       "rate_limit_event",
		"session_id": "",
		"rate_limit_info": map[string]any{
			"status":                "rate_limited",
			"resetsAt":              0,
			"rateLimitType":         "usage_limit",
			"overageStatus":         "rejected",
			"overageDisabledReason": "usage_limit",
			"isUsingOverage":        false,
		},
	})
}

func emitResult(sessionID, model, lastMessage string, success bool, usage *codexUsage) {
	in, cached, cwrite, out := 0, 0, 0, 0
	if usage != nil {
		in, cached, cwrite, out = usage.InputTokens, usage.CachedInputTokens, usage.CacheWriteInputTokens, usage.OutputTokens
	}
	subtype := "success"
	stopReason := "end_turn"
	if !success {
		subtype = "error"
		stopReason = "error"
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{
		"type":        "result",
		"subtype":     subtype,
		"is_error":    !success,
		"result":      lastMessage,
		"stop_reason": stopReason,
		"session_id":  sessionID,
		"usage": map[string]any{
			"input_tokens":                in,
			"output_tokens":               out,
			"cache_read_input_tokens":     cached,
			"cache_creation_input_tokens": cwrite,
		},
		"modelUsage": map[string]any{
			model: map[string]any{
				"inputTokens":              in,
				"outputTokens":             out,
				"cacheReadInputTokens":     cached,
				"cacheCreationInputTokens": cwrite,
				"costUSD":                  0,
			},
		},
	})
}
