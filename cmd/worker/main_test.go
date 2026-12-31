package main

import (
	"reflect"
	"testing"
)

// TestParseCheckCommands covers the ';' separator that survives the env→YAML
// round-trip. Regression: a newline-separated value is folded to a single
// space-joined line by the YAML parser before the worker sees it, which merged
// the commands into one bogus "go build ./... go test ./..." invocation.
func TestParseCheckCommands(t *testing.T) {
	want := [][]string{{"go", "build", "./..."}, {"go", "test", "./..."}}
	cases := map[string]string{
		"semicolon":        "go build ./... ; go test ./...",
		"semicolon-tight":  "go build ./...;go test ./...",
		"newline":          "go build ./...\ngo test ./...",
		"mixed-and-blanks": "\ngo build ./... ;\n go test ./... ;",
	}
	for name, in := range cases {
		got := parseCheckCommands(in)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: parseCheckCommands(%q) = %v, want %v", name, in, got, want)
		}
	}
}

func TestDispatchEpochRequired(t *testing.T) {
	for _, raw := range []string{"", "-1", "wrong", "1.2"} {
		if _, err := dispatchEpoch(raw); err == nil {
			t.Errorf("accepted invalid or absent epoch %q", raw)
		}
	}
	if epoch, err := dispatchEpoch("7"); err != nil || epoch != 7 {
		t.Fatalf("valid dispatch epoch: %d %v", epoch, err)
	}
}
