package config

import "testing"

func TestRuntimeAdapterCodexLoadsAndReportsRuntimeType(t *testing.T) {
	c, err := runLoad(t, map[string]string{"RUNTIME_ADAPTER": "codex"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.RuntimeAdapter != RuntimeAdapterCodex {
		t.Fatalf("RuntimeAdapter = %q, want %q", c.RuntimeAdapter, RuntimeAdapterCodex)
	}
	if got := c.RuntimeAdapter.JobRuntimeType(); got != "codex" {
		t.Fatalf("JobRuntimeType = %q, want codex", got)
	}
}
