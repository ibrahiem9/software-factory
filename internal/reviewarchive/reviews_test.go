package reviewarchive

import (
	"strings"
	"testing"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

func TestProviderReviewReasons(t *testing.T) {
	now := time.Date(2026, 10, 30, 20, 0, 0, 0, time.UTC)
	rounds := 2
	head := strings.Repeat("a", 40)
	policy := reviewpolicy.Policy{Revision: "v1", RequiredChecks: []reviewpolicy.CheckID{{Phase: "checks", Name: "test"}, {Phase: "acceptance", Name: "scenario"}}, MinimumConfidence: .9, MaxEvidenceAge: time.Minute, MaxCorrectionRounds: &rounds, MaxReviewRounds: 2, RequiredGitHubReviewers: []int64{1}}
	for _, name := range []string{"pass", "missing", "duplicate", "old-history", "wrong-user", "wrong-head", "pending", "changes-requested", "dismissed", "commented", "unknown", "missing-time", "zero-time", "future", "expired", "zero-id", "no-policy", "invalid-policy", "missing-second-reviewer", "two-reviewers", "zero-clock"} {
		t.Run(name, func(t *testing.T) {
			p := policy
			clock := now
			at := now.Add(-time.Second)
			review := gitprovider.PRReview{ID: 1, UserID: 1, CommitSHA: head, State: "APPROVED", SubmittedAt: &at}
			switch name {
			case "wrong-user":
				review.UserID = 2
			case "wrong-head":
				review.CommitSHA = strings.Repeat("b", 40)
			case "pending":
				review.State = "PENDING"
			case "changes-requested":
				review.State = "CHANGES_REQUESTED"
			case "dismissed":
				review.State = "DISMISSED"
			case "commented":
				review.State = "COMMENTED"
			case "unknown":
				review.State = "approved"
			case "missing-time":
				review.SubmittedAt = nil
			case "zero-time":
				at = time.Time{}
			case "future":
				at = now.Add(time.Second)
			case "expired":
				at = now.Add(-time.Minute)
			case "zero-id":
				review.ID = 0
			case "no-policy":
				p.RequiredGitHubReviewers = nil
			case "invalid-policy":
				p.Revision = ""
			case "missing-second-reviewer", "two-reviewers":
				p.RequiredGitHubReviewers = []int64{1, 2}
			case "zero-clock":
				clock = time.Time{}
			}
			reviews := []gitprovider.PRReview{review}
			if name == "missing" {
				reviews = nil
			}
			if name == "duplicate" || name == "old-history" {
				other := review
				other.ID = 2
				if name == "old-history" {
					other.CommitSHA = strings.Repeat("b", 40)
					other.State = "CHANGES_REQUESTED"
				}
				reviews = append(reviews, other)
			}
			if name == "two-reviewers" {
				other := review
				other.ID = 2
				other.UserID = 2
				reviews = append(reviews, other)
			}
			reasons := reviewReasons(p, head, reviews, clock)
			if (len(reasons) == 0) != (name == "pass" || name == "two-reviewers") {
				t.Fatalf("%s: %v", name, reasons)
			}
		})
	}
}
