package worker_test

import (
	"context"
	"strings"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

func TestExecCheckRunner_AllPass(t *testing.T) {
	r := &worker.ExecCheckRunner{Commands: [][]string{{"true"}, {"true"}}}
	res, err := r.RunChecks(context.Background())
	if err != nil {
		t.Fatalf("RunChecks: %v", err)
	}
	if !res.Passed {
		t.Errorf("Passed = false, want true (got output %q)", res.Output)
	}
}

func TestExecCheckRunner_StopsAtFirstFailure(t *testing.T) {
	r := &worker.ExecCheckRunner{Commands: [][]string{
		{"true"},
		{"sh", "-c", "echo BOOM >&2; exit 3"},
		{"sh", "-c", "echo SHOULD_NOT_RUN"},
	}}
	res, err := r.RunChecks(context.Background())
	if err != nil {
		t.Fatalf("RunChecks: %v", err)
	}
	if res.Passed {
		t.Fatal("Passed = true, want false")
	}
	if !strings.Contains(res.Output, "BOOM") {
		t.Errorf("Output %q missing the failing command's output", res.Output)
	}
	if strings.Contains(res.Output, "SHOULD_NOT_RUN") {
		t.Errorf("Output %q includes a command after the failure — should have stopped", res.Output)
	}
}

// A binary that can't be started at all is a harness error, not a check failure.
func TestExecCheckRunner_MissingBinaryIsError(t *testing.T) {
	r := &worker.ExecCheckRunner{Commands: [][]string{{"definitely-not-a-real-binary-xyzzy"}}}
	_, err := r.RunChecks(context.Background())
	if err == nil {
		t.Fatal("RunChecks err = nil, want an error for a missing binary")
	}
}

// The failure output carries a structured header: the phase label, the exact
// command, and the exit code — what the fix-round prompt (and a human) need.
func TestExecCheckRunner_FailureOutputIsStructured(t *testing.T) {
	r := &worker.ExecCheckRunner{
		Label:    "acceptance",
		Commands: [][]string{{"sh", "-c", "exit 7"}},
	}
	res, err := r.RunChecks(context.Background())
	if err != nil {
		t.Fatalf("RunChecks: %v", err)
	}
	if res.Passed {
		t.Fatal("Passed = true, want false")
	}
	for _, want := range []string{"acceptance failed", "exit 7", "$ sh -c exit 7"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("Output %q missing %q", res.Output, want)
		}
	}
}

func TestCompositeCheckRunner_AllPass(t *testing.T) {
	c := &worker.CompositeCheckRunner{Runners: []worker.CheckRunner{
		&worker.ExecCheckRunner{Label: "checks", Commands: [][]string{{"true"}}},
		&worker.ExecCheckRunner{Label: "acceptance", Commands: [][]string{{"true"}}},
	}}
	res, err := c.RunChecks(context.Background())
	if err != nil {
		t.Fatalf("RunChecks: %v", err)
	}
	if !res.Passed {
		t.Errorf("Passed = false, want true (output %q)", res.Output)
	}
}

// The acceptance gate only bites once the project checks pass: a project-check
// failure returns first, and the later acceptance runner is never reached.
func TestCompositeCheckRunner_ReturnsFirstFailure(t *testing.T) {
	c := &worker.CompositeCheckRunner{Runners: []worker.CheckRunner{
		&worker.ExecCheckRunner{Label: "checks", Commands: [][]string{{"sh", "-c", "echo UNIT_FAIL >&2; exit 1"}}},
		&worker.ExecCheckRunner{Label: "acceptance", Commands: [][]string{{"sh", "-c", "echo ACCEPT_RAN >&2; exit 1"}}},
	}}
	res, _ := c.RunChecks(context.Background())
	if res.Passed {
		t.Fatal("Passed = true, want false")
	}
	if !strings.Contains(res.Output, "checks failed") || !strings.Contains(res.Output, "UNIT_FAIL") {
		t.Errorf("Output %q should be the first (checks) failure", res.Output)
	}
	if strings.Contains(res.Output, "ACCEPT_RAN") {
		t.Errorf("acceptance runner ran before checks passed; output %q", res.Output)
	}
}

// Acceptance failure surfaces once the project checks pass.
func TestCompositeCheckRunner_AcceptanceGate(t *testing.T) {
	c := &worker.CompositeCheckRunner{Runners: []worker.CheckRunner{
		&worker.ExecCheckRunner{Label: "checks", Commands: [][]string{{"true"}}},
		&worker.ExecCheckRunner{Label: "acceptance", Commands: [][]string{{"sh", "-c", "echo NO_REAL_LISTINGS >&2; exit 1"}}},
	}}
	res, _ := c.RunChecks(context.Background())
	if res.Passed {
		t.Fatal("Passed = true, want false")
	}
	if !strings.Contains(res.Output, "acceptance failed") || !strings.Contains(res.Output, "NO_REAL_LISTINGS") {
		t.Errorf("Output %q should be the acceptance failure", res.Output)
	}
}

func TestFailThenPassCheckRunner(t *testing.T) {
	r := &worker.FailThenPassCheckRunner{FailRounds: 1}
	if res, _ := r.RunChecks(context.Background()); res.Passed {
		t.Error("call 1: Passed = true, want false")
	}
	if res, _ := r.RunChecks(context.Background()); !res.Passed {
		t.Error("call 2: Passed = false, want true")
	}
	if res, _ := r.RunChecks(context.Background()); !res.Passed {
		t.Error("call 3: Passed = false, want true (stays passing)")
	}
}
