package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// CheckResult is the verdict of one deterministic-check pass. Passed gates the
// self-correction loop; Output is the combined failing-command output fed back
// into the fix-round prompt (empty when Passed).
type CheckResult struct {
	Passed bool
	Output string
}

// CheckRunner runs the project's required deterministic checks (build, lint,
// test, PR-prep) and reports whether they all passed. It is the wrapper's
// "always runs" guardrail (master-plan §"Self-correction loop", step 2). A
// non-nil error is a harness failure (couldn't exec at all), distinct from a
// check that ran and failed — that is CheckResult{Passed: false}.
type CheckRunner interface {
	RunChecks(ctx context.Context) (CheckResult, error)
}

// ExecCheckRunner runs a sequence of real commands in Dir, stopping at the
// first non-zero exit. This is the deterministic runner used by the full
// profile (RUNTIME_ADAPTER=claude); the project's own build/lint/test commands
// are configured into Commands (projects.init_script_path can stage the
// toolchain first). Label names the phase ("checks", "acceptance") in the
// failure output so the agent — and a human reading a blocked task — can tell
// which gate failed.
type ExecCheckRunner struct {
	CheckAction func(context.Context) error
	Dir         string
	Commands    [][]string // each entry is argv; e.g. {"go","test","./..."}
	Label       string     // phase name surfaced in failure output (default "checks")
}

var _ CheckRunner = (*ExecCheckRunner)(nil)

// RunChecks runs each command in order. The first failure returns
// Passed=false with a structured header (phase, command, exit code) plus that
// command's combined stdout+stderr; all-pass returns Passed=true. A command
// that cannot be started at all (binary missing) is a harness error, not a
// check failure.
func (e *ExecCheckRunner) RunChecks(ctx context.Context) (CheckResult, error) {
	label := e.Label
	if label == "" {
		label = "checks"
	}
	for _, argv := range e.Commands {
		if len(argv) == 0 {
			continue
		}
		if err := checkAction(ctx, e.CheckAction); err != nil {
			return CheckResult{}, err
		}
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		// Bound inherited stdout/stderr if a child detached from the group.
		// Kubernetes Job deletion remains the fleet-wide termination boundary.
		cmd.WaitDelay = time.Second
		cmd.Dir = e.Dir
		var buf bytes.Buffer
		cmd.Stdout = &buf
		cmd.Stderr = &buf
		err := cmd.Run()
		if err := context.Cause(ctx); err != nil {
			return CheckResult{}, err
		}
		if err == nil {
			continue
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// Ran and exited non-zero → a check failure, not a harness error.
			// A structured header lets the fix-round prompt (and a human) see the
			// phase, the exact command, and the exit code at a glance.
			out := fmt.Sprintf(
				"%s failed (exit %d)\n$ %s\n%s",
				label, exitErr.ExitCode(), strings.Join(argv, " "), buf.String(),
			)
			// Surface to the pod log so a `blocked` task is diagnosable without
			// re-running (the fix-prompt sees it too).
			fmt.Fprintf(os.Stderr, "worker: %s\n", out)
			return CheckResult{Passed: false, Output: out}, nil
		}
		return CheckResult{}, fmt.Errorf("worker: %s %q: %w", label, strings.Join(argv, " "), err)
	}
	return CheckResult{Passed: true}, nil
}

// CompositeCheckRunner runs a sequence of CheckRunners in order and returns the
// first one that fails (its CheckResult flows straight into the fix loop). All
// passing means the whole composite passes. This is how the project's own
// checks (CHECK_COMMANDS) and the human-defined acceptance gate
// (ACCEPTANCE_COMMANDS) are layered: the acceptance runner only effectively
// gates once the earlier project checks pass, since a project-check failure
// returns first.
type CompositeCheckRunner struct {
	Runners []CheckRunner
}

var _ CheckRunner = (*CompositeCheckRunner)(nil)

func (c *CompositeCheckRunner) RunChecks(ctx context.Context) (CheckResult, error) {
	for _, r := range c.Runners {
		res, err := r.RunChecks(ctx)
		if err != nil {
			return CheckResult{}, err
		}
		if !res.Passed {
			return res, nil
		}
	}
	return CheckResult{Passed: true}, nil
}

// FailThenPassCheckRunner is the smoke-profile check-runner stub: it reports
// failure for the first FailRounds calls, then passes. With FailRounds=1 it
// mirrors the needs_fix→fixed fixture pair (round 0 red → one --resume fix
// round → round 1 green), exercising the ≤2-round self-correction loop without
// real lint/test commands. Not safe for concurrent use (single-pod, serial).
type FailThenPassCheckRunner struct {
	FailRounds int
	calls      int
}

var _ CheckRunner = (*FailThenPassCheckRunner)(nil)

func (f *FailThenPassCheckRunner) RunChecks(_ context.Context) (CheckResult, error) {
	f.calls++
	if f.calls <= f.FailRounds {
		return CheckResult{
			Passed: false,
			Output: fmt.Sprintf("stub check failure (round %d of %d)", f.calls, f.FailRounds),
		}, nil
	}
	return CheckResult{Passed: true}, nil
}
