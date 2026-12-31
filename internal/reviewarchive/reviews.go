package reviewarchive

import (
	"fmt"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

// reviewReasons authenticates only the provider account, commit and approval.
// Confidence, findings, risk and independent Job identity remain attestations.
func reviewReasons(policy reviewpolicy.Policy, head string, reviews []gitprovider.PRReview, now time.Time) []string {
	if _, err := reviewpolicy.PolicyDigest(policy); err != nil {
		return []string{"invalid active provider review policy"}
	}
	if len(policy.RequiredGitHubReviewers) == 0 {
		return []string{"no required GitHub reviewers configured"}
	}
	reasons := []string{}
	for _, user := range policy.RequiredGitHubReviewers {
		matches := []gitprovider.PRReview{}
		for _, review := range reviews {
			if review.UserID == user {
				matches = append(matches, review)
			}
		}
		// Do not guess whether an earlier approval, dismissal or rejection was
		// superseded. All history for this required account must be unambiguous.
		if len(matches) != 1 {
			reasons = append(reasons, fmt.Sprintf("GitHub reviewer %d: expected one provider review", user))
			continue
		}
		review := matches[0]
		if review.ID <= 0 || review.CommitSHA != head || review.State != "APPROVED" || review.SubmittedAt == nil || review.SubmittedAt.IsZero() || now.IsZero() || review.SubmittedAt.After(now) || now.Sub(*review.SubmittedAt) >= policy.MaxEvidenceAge {
			reasons = append(reasons, fmt.Sprintf("GitHub reviewer %d: missing, stale, mismatched or non-approved provider review", user))
		}
	}
	return reasons
}
