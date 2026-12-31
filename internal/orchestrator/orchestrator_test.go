package orchestrator_test

import (
	"testing"

	orch "github.com/ibrahiem9/software-factory-public/internal/orchestrator"
)

func TestBranchName(t *testing.T) {
	tests := []struct {
		name  string
		issue orch.IssueRef
		want  string
	}{
		{
			name:  "master-plan example: feat",
			issue: orch.IssueRef{Number: 42, Title: "Add rate limiting to login endpoint"},
			want:  "feat/42-add-rate-limiting-to-login-endpoint",
		},
		{
			name:  "master-plan example: fix via bug label",
			issue: orch.IssueRef{Number: 67, Title: "Reset password breaks SSO", Labels: []string{"bug"}},
			want:  "fix/67-reset-password-breaks-sso",
		},
		{
			name:  "fix label variants are case-insensitive",
			issue: orch.IssueRef{Number: 5, Title: "Crash", Labels: []string{"Regression"}},
			want:  "fix/5-crash",
		},
		{
			name:  "non-fix labels keep feat",
			issue: orch.IssueRef{Number: 9, Title: "Tidy logs", Labels: []string{"agent-go", "enhancement"}},
			want:  "feat/9-tidy-logs",
		},
		{
			name:  "title truncated to 40 chars before slugify",
			issue: orch.IssueRef{Number: 1, Title: "abcdefghij klmnopqrst uvwxyz0123456789 OVERFLOWZONE"},
			// first 40 chars: "abcdefghij klmnopqrst uvwxyz0123456789 O"
			want: "feat/1-abcdefghij-klmnopqrst-uvwxyz0123456789-o",
		},
		{
			name:  "runs of non-alphanumerics collapse and trim",
			issue: orch.IssueRef{Number: 3, Title: "  Foo!!! @@@ Bar -- "},
			want:  "feat/3-foo-bar",
		},
		{
			name:  "leading/trailing punctuation trimmed",
			issue: orch.IssueRef{Number: 8, Title: "...Hello..."},
			want:  "feat/8-hello",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := orch.BranchName(tc.issue); got != tc.want {
				t.Errorf("BranchName = %q, want %q", got, tc.want)
			}
		})
	}
}
