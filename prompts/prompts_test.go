package prompts

import (
	"strings"
	"testing"
)

func TestRenderRunIncludesTaskContext(t *testing.T) {
	out := RenderRun(RunData{
		IssueNumber:  7,
		RepoFullName: "agent-org/demo-repo",
		Branch:       "agent/issue-7",
		BaseBranch:   "main",
		IssueTitle:   "Add a Greet function",
		IssueBody:    "It should return \"hello, <name>\".",
	})
	for _, want := range []string{
		"agent-org/demo-repo",
		"Issue #7: Add a Greet function",
		"return \"hello, <name>\"",
		"agent/issue-7",
		"main",
		"do not commit", // the harness-owns-the-PR boundary must survive rendering
	} {
		if !strings.Contains(out, want) {
			t.Errorf("run prompt missing %q\n---\n%s", want, out)
		}
	}
}

func TestRenderRunNoBodyFallback(t *testing.T) {
	out := RenderRun(RunData{IssueNumber: 1, RepoFullName: "o/r", Branch: "b", BaseBranch: "main"})
	if !strings.Contains(out, "no description") {
		t.Errorf("expected the no-body fallback clause, got:\n%s", out)
	}
}

func TestRenderFixEmbedsCheckOutput(t *testing.T) {
	out := RenderFix("FAIL\tgithub.com/x/y\tbuild failed")
	if !strings.Contains(out, "build failed") {
		t.Errorf("fix prompt missing the check output, got:\n%s", out)
	}
}

func TestRenderReviewRequiresDocumentationVerification(t *testing.T) {
	out := RenderReview(ReviewData{
		RepoFullName: "agent-org/demo-repo",
		IssueNumber:  7,
		IssueTitle:   "Document the data source",
		PullRequest:  8,
		Branch:       "agent/issue-7",
		BaseBranch:   "main",
		HeadSHA:      "abc123",
		BaseSHA:      "def456",
		VerdictPath:  "/tmp/verdict.json",
		ReviewRound:  1,
	})
	for _, want := range []string{
		"agent-org/demo-repo",
		"/tmp/verdict.json",
		"relative links resolve in",
		"cited external URLs, facts and dates match their",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("review prompt missing %q\n---\n%s", want, out)
		}
	}
}
