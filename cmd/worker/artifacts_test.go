package main

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRunArtifactKey(t *testing.T) {
	taskID := uuid.MustParse("018f0000-0000-7000-8000-000000000002")
	longestLabel := strings.Repeat("a", 63)
	cases := []struct {
		name      string
		namespace string
		want      string
		wantErr   bool
	}{
		{
			name:      "legacy without namespace",
			namespace: "",
			want:      "artifacts/018f0000-0000-7000-8000-000000000002/run.json",
		},
		{
			name:      "namespace scoped",
			namespace: "factory-room-bookings",
			want:      "artifacts/factory-room-bookings/018f0000-0000-7000-8000-000000000002/run.json",
		},
		{
			name:      "single character DNS label",
			namespace: "a",
			want:      "artifacts/a/018f0000-0000-7000-8000-000000000002/run.json",
		},
		{
			name:      "maximum length DNS label",
			namespace: longestLabel,
			want:      "artifacts/" + longestLabel + "/018f0000-0000-7000-8000-000000000002/run.json",
		},
		{name: "parent traversal", namespace: "../other", wantErr: true},
		{name: "slash", namespace: "factory/other", wantErr: true},
		{name: "dot", namespace: ".", wantErr: true},
		{name: "dot dot", namespace: "..", wantErr: true},
		{name: "uppercase", namespace: "Factory", wantErr: true},
		{name: "underscore", namespace: "factory_other", wantErr: true},
		{name: "leading hyphen", namespace: "-factory", wantErr: true},
		{name: "trailing hyphen", namespace: "factory-", wantErr: true},
		{name: "too long", namespace: strings.Repeat("a", 64), wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runArtifactKey(taskID, tc.namespace)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("runArtifactKey(%q) = %q, want error", tc.namespace, got)
				}
				if got != "" {
					t.Fatalf("runArtifactKey(%q) returned key %q with error", tc.namespace, got)
				}
				if !strings.Contains(err.Error(), "POD_NAMESPACE") {
					t.Fatalf("runArtifactKey(%q) error = %q, want POD_NAMESPACE context", tc.namespace, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("runArtifactKey(%q): %v", tc.namespace, err)
			}
			if got != tc.want {
				t.Fatalf("runArtifactKey(%q) = %q, want %q", tc.namespace, got, tc.want)
			}
		})
	}
}
