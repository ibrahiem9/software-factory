package reviewarchive

import (
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

// This checks classic required-check configuration only. It does not establish
// workflow trust, bypass restrictions, review protection or action authority.
func branchProtectionMatches(policy reviewpolicy.Policy, protection *gitprovider.BranchProtection, snapshot gitprovider.PRSnapshot) bool {
	if _, err := reviewpolicy.PolicyDigest(policy); err != nil {
		return false
	}
	if protection == nil || !protection.Strict || protection.Repository != snapshot.Repository || protection.BaseRef != snapshot.BaseRef || len(policy.RequiredGitHubChecks) == 0 {
		return false
	}
	checks := make(map[string]int64, len(protection.Checks))
	for _, check := range protection.Checks {
		if _, exists := checks[check.Name]; exists {
			return false
		}
		checks[check.Name] = check.AppID
	}
	for _, required := range policy.RequiredGitHubChecks {
		if required.AppID <= 0 || checks[required.Name] != required.AppID {
			return false
		}
	}
	return true
}

// This is configuration coverage, not proof of reviewer permission or of the
// latest pusher's identity. Code-owner satisfaction is not implemented.
func reviewProtectionMatches(policy reviewpolicy.Policy, protection *gitprovider.ReviewProtection, snapshot gitprovider.PRSnapshot) bool {
	if _, err := reviewpolicy.PolicyDigest(policy); err != nil {
		return false
	}
	return protection != nil && protection.Repository == snapshot.Repository && protection.BaseRef == snapshot.BaseRef &&
		protection.DismissStaleReviews && protection.RequireLastPushApproval && !protection.RequireCodeOwnerReviews &&
		protection.RequiredApprovingReviewCount >= 1 && protection.RequiredApprovingReviewCount <= 6 &&
		protection.RequiredApprovingReviewCount <= len(policy.RequiredGitHubReviewers)
}

// This observes classic administrator enforcement, not effective rulesets or
// all actor-specific bypass permissions, and grants no action authority.
func adminProtectionMatches(protection *gitprovider.AdminProtection, snapshot gitprovider.PRSnapshot) bool {
	return protection != nil && protection.Enabled && protection.Repository == snapshot.Repository && protection.BaseRef == snapshot.BaseRef
}

// Unknown allowances cannot prove the absence of review exemptions. This is
// classic configuration evidence only, not effective ruleset or actor authority.
func reviewBypassProtectionMatches(protection *gitprovider.ReviewProtection, snapshot gitprovider.PRSnapshot) bool {
	return protection != nil && protection.Repository == snapshot.Repository && protection.BaseRef == snapshot.BaseRef &&
		protection.BypassAllowances != nil && protection.BypassAllowances.Users == 0 &&
		protection.BypassAllowances.Teams == 0 && protection.BypassAllowances.Apps == 0
}

// Unknown or enabled force pushes cannot establish classic force-push protection.
// This point-in-time observation does not establish effective ruleset policy.
func forcePushProtectionMatches(protection *gitprovider.ForcePushProtection, snapshot gitprovider.PRSnapshot) bool {
	return protection != nil && protection.Enabled != nil && !*protection.Enabled && protection.Repository == snapshot.Repository && protection.BaseRef == snapshot.BaseRef
}
