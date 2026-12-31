package reviewarchive

import (
	"strings"
	"testing"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

func TestProviderCheckReasons(t *testing.T) {
	now := time.Date(2026, 10, 30, 20, 0, 0, 0, time.UTC)
	rounds := 2
	head := strings.Repeat("a", 40)
	policy := reviewpolicy.Policy{Revision: "v1", RequiredChecks: []reviewpolicy.CheckID{{Phase: "checks", Name: "test"}, {Phase: "acceptance", Name: "scenario"}}, MinimumConfidence: .9, MaxEvidenceAge: time.Minute, MaxCorrectionRounds: &rounds, MaxReviewRounds: 2, RequiredGitHubChecks: []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}}
	for _, name := range []string{"pass", "missing", "duplicate", "wrong-app", "wrong-name", "wrong-head", "pending", "failed", "skipped", "neutral", "unknown", "missing-time", "zero-time", "future", "expired", "zero-id", "no-policy", "invalid-policy"} {
		t.Run(name, func(t *testing.T) {
			p := policy
			at := now.Add(-time.Second)
			run := gitprovider.CheckRun{ID: 1, Name: "test", AppID: 1, HeadSHA: head, Status: "completed", Conclusion: "success", CompletedAt: &at}
			switch name {
			case "wrong-app":
				run.AppID = 2
			case "wrong-name":
				run.Name = "Test"
			case "wrong-head":
				run.HeadSHA = strings.Repeat("b", 40)
			case "pending":
				run.Status = "queued"
			case "failed":
				run.Conclusion = "failure"
			case "skipped":
				run.Conclusion = "skipped"
			case "neutral":
				run.Conclusion = "neutral"
			case "unknown":
				run.Status = "unknown"
			case "missing-time":
				run.CompletedAt = nil
			case "zero-time":
				at = time.Time{}
			case "future":
				at = now.Add(time.Second)
			case "expired":
				at = now.Add(-time.Minute)
			case "zero-id":
				run.ID = 0
			case "no-policy":
				p.RequiredGitHubChecks = nil
			case "invalid-policy":
				p.Revision = ""
			}
			runs := []gitprovider.CheckRun{run}
			if name == "missing" {
				runs = nil
			}
			if name == "duplicate" {
				runs = append(runs, run)
			}
			reasons := checkRunReasons(p, head, runs, now)
			if (len(reasons) == 0) != (name == "pass") {
				t.Fatalf("%s: %v", name, reasons)
			}
		})
	}
}
