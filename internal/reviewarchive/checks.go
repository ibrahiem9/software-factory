package reviewarchive

import (
	"fmt"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

// checkRunReasons evaluates only provider-returned check runs. It cannot turn
// operator-attested acceptance/reviewer evidence into authenticated evidence.
func checkRunReasons(policy reviewpolicy.Policy, head string, runs []gitprovider.CheckRun, now time.Time) []string {
	if _, err := reviewpolicy.PolicyDigest(policy); err != nil {
		return []string{"invalid active provider check policy"}
	}
	if len(policy.RequiredGitHubChecks) == 0 {
		return []string{"no required GitHub check producers configured"}
	}
	reasons := []string{}
	for _, required := range policy.RequiredGitHubChecks {
		matches := []gitprovider.CheckRun{}
		for _, run := range runs {
			if run.Name == required.Name && run.AppID == required.AppID {
				matches = append(matches, run)
			}
		}
		if len(matches) != 1 {
			reasons = append(reasons, fmt.Sprintf("GitHub check %s (app %d): expected one provider run", required.Name, required.AppID))
			continue
		}
		run := matches[0]
		if run.ID <= 0 || run.HeadSHA != head || run.Status != "completed" || run.Conclusion != "success" || run.CompletedAt == nil || run.CompletedAt.IsZero() || now.IsZero() || run.CompletedAt.After(now) || now.Sub(*run.CompletedAt) >= policy.MaxEvidenceAge {
			reasons = append(reasons, fmt.Sprintf("GitHub check %s (app %d): missing, stale, mismatched or unsuccessful provider run", required.Name, required.AppID))
		}
	}
	return reasons
}
