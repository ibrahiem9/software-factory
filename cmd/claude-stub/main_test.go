package main

import (
	"path/filepath"
	"testing"
)

func TestResolveFixture(t *testing.T) {
	// A non-default dir, so a passing assertion proves STUB_FIXTURE_DIR is
	// actually read rather than the production default being hardcoded.
	const dir = "/custom/fixture-root"
	run := func(name string) string { return filepath.Join(dir, "run", name) }

	tests := []struct {
		name    string
		file    string   // STUB_FIXTURE_FILE
		fixDir  string   // STUB_FIXTURE_DIR ("" → leave default)
		outcome string   // STUB_OUTCOME ("" → leave unset, default happy)
		args    []string // invocation args (after argv[0])
		want    string
	}{
		{
			name: "default outcome is happy",
			want: run("happy.jsonl"),
		},
		{
			name:    "explicit outcome",
			outcome: "error",
			want:    run("error.jsonl"),
		},
		{
			name:    "needs_fix without resume serves needs_fix",
			outcome: "needs_fix",
			args:    []string{"-p", "do the thing", "--output-format", "stream-json", "--verbose"},
			want:    run("needs_fix.jsonl"),
		},
		{
			name:    "needs_fix with --resume serves the fixed continuation",
			outcome: "needs_fix",
			args:    []string{"-p", "fix it", "--resume", "stub-run-0000000000000002", "--verbose"},
			want:    run("fixed.jsonl"),
		},
		{
			name:    "needs_fix with --resume=ID form serves fixed",
			outcome: "needs_fix",
			args:    []string{"-p", "fix it", "--resume=stub-run-0000000000000002"},
			want:    run("fixed.jsonl"),
		},
		{
			name:    "outcome without a continuation replays itself on resume",
			outcome: "happy",
			args:    []string{"--resume", "whatever"},
			want:    run("happy.jsonl"),
		},
		{
			// outcome+args that would otherwise resolve to run/fixed.jsonl, so
			// this proves FILE wins over both the dir/outcome path and the
			// --resume continuation swap.
			name:    "STUB_FIXTURE_FILE overrides everything",
			file:    "/tmp/baseline.jsonl",
			outcome: "needs_fix",
			args:    []string{"--resume", "x"},
			want:    "/tmp/baseline.jsonl",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Always set the keys so a leaked value from the environment can't
			// influence the assertion; "" clears them for this test.
			t.Setenv("STUB_FIXTURE_FILE", tc.file)
			t.Setenv("STUB_FIXTURE_DIR", orDefaultEnv(tc.fixDir, dir))
			t.Setenv("STUB_OUTCOME", orDefaultEnv(tc.outcome, "happy"))

			if got := resolveFixture(tc.args); got != tc.want {
				t.Errorf("resolveFixture(%v) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

func TestHasResume(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"-p", "x", "--output-format", "stream-json"}, false},
		{[]string{"--resume", "id"}, true},
		{[]string{"--resume=id"}, true},
		{[]string{"-p", "x", "--resume", "id", "--verbose"}, true},
		{[]string{"--resumed-typo", "id"}, false},
	}
	for _, tc := range tests {
		if got := hasResume(tc.args); got != tc.want {
			t.Errorf("hasResume(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func orDefaultEnv(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
