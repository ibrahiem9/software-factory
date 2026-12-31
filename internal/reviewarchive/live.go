package reviewarchive

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

// LiveInspection combines fresh offline preflight with a provider identity read.
// Neither matching identity nor a passing preflight authorizes an action.
type LiveInspection struct {
	ProviderForcePushProtection          *gitprovider.ForcePushProtection `json:"provider_force_push_protection"`
	ProviderForcePushProtectionPassed    bool                             `json:"provider_force_push_protection_passed"`
	ProviderReviewBypassProtectionPassed bool                             `json:"provider_review_bypass_protection_passed"`
	ProviderAdminProtection              *gitprovider.AdminProtection     `json:"provider_admin_protection"`
	ProviderAdminProtectionPassed        bool                             `json:"provider_admin_protection_passed"`
	ProviderReviewProtection             *gitprovider.ReviewProtection    `json:"provider_review_protection"`
	ProviderReviewProtectionPassed       bool                             `json:"provider_review_protection_passed"`
	ProviderBranchProtection             *gitprovider.BranchProtection    `json:"provider_branch_protection"`
	ProviderBranchProtectionPassed       bool                             `json:"provider_branch_protection_passed"`
	EvidenceBaseRefMatches               bool                             `json:"evidence_base_ref_matches"`
	EvidenceBaseMatches                  bool                             `json:"evidence_base_matches"`
	ProviderMergeChecks                  []gitprovider.CheckRun           `json:"provider_merge_check_runs"`
	ProviderMergeChecksPassed            bool                             `json:"provider_merge_checks_passed"`
	ProviderMergeCommit                  *gitprovider.GitCommit           `json:"provider_merge_commit"`
	ProviderMergeCommitPassed            bool                             `json:"provider_merge_commit_passed"`
	ProviderMergeabilityPassed           bool                             `json:"provider_mergeability_passed"`
	ProviderReviews                      []gitprovider.PRReview           `json:"provider_reviews"`
	ProviderReviewsPassed                bool                             `json:"provider_reviews_passed"`
	Record                               Record                           `json:"record"`
	Snapshot                             gitprovider.PRSnapshot           `json:"provider_snapshot"`
	ObservedAt                           time.Time                        `json:"observed_at"`
	ProviderChecks                       []gitprovider.CheckRun           `json:"provider_check_runs"`
	ProviderChecksPassed                 bool                             `json:"provider_checks_passed"`
	BaseAllowed                          bool                             `json:"base_allowed"`
	IdentityMatches                      bool                             `json:"identity_matches"`
	Preflight                            reviewpolicy.Result              `json:"preflight"`
}

func (s *Service) InspectLive(ctx context.Context, run, id uuid.UUID) (LiveInspection, error) {
	if s.Provider == nil {
		return LiveInspection{}, fmt.Errorf("live PR reader disabled")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rec, err := s.Get(ctx, run, id)
	if err != nil {
		return LiveInspection{}, err
	}
	target := rec.Packet.Target
	snapshot, err := s.Provider.ReadPRSnapshot(ctx, target.Repository, target.PullRequest)
	if err != nil {
		return LiveInspection{}, err
	}
	runs := []gitprovider.CheckRun{}
	if len(s.Policy.RequiredGitHubChecks) > 0 {
		reader, ok := s.Provider.(gitprovider.CheckRunReader)
		if !ok {
			return LiveInspection{}, fmt.Errorf("provider check reader disabled")
		}
		runs, err = reader.ReadCheckRuns(ctx, target.Repository, target.HeadSHA)
		if err != nil {
			return LiveInspection{}, err
		}
	}
	reviews := []gitprovider.PRReview{}
	if len(s.Policy.RequiredGitHubReviewers) > 0 {
		reader, ok := s.Provider.(gitprovider.PRReviewReader)
		if !ok {
			return LiveInspection{}, fmt.Errorf("provider review reader disabled")
		}
		reviews, err = reader.ReadPRReviews(ctx, target.Repository, target.PullRequest)
		if err != nil {
			return LiveInspection{}, err
		}
	}
	var mergeCommit *gitprovider.GitCommit
	mergeRuns := []gitprovider.CheckRun{}
	if providerMergeable(snapshot) {
		reader, ok := s.Provider.(gitprovider.GitCommitReader)
		if !ok {
			return LiveInspection{}, fmt.Errorf("provider git commit reader disabled")
		}
		commit, err := reader.ReadGitCommit(ctx, target.Repository, snapshot.MergeCommitSHA)
		if err != nil {
			return LiveInspection{}, err
		}
		mergeCommit = &commit
		// Query only the exact test merge whose ordered parents were inspected.
		// Head checks cannot establish that the base/head combination passed.
		if mergeCommitMatches(mergeCommit, snapshot) && len(s.Policy.RequiredGitHubChecks) > 0 {
			reader, ok := s.Provider.(gitprovider.CheckRunReader)
			if !ok {
				return LiveInspection{}, fmt.Errorf("provider check reader disabled")
			}
			mergeRuns, err = reader.ReadCheckRuns(ctx, target.Repository, snapshot.MergeCommitSHA)
			if err != nil {
				return LiveInspection{}, err
			}
		}
	}
	var protection *gitprovider.BranchProtection
	if len(s.Policy.RequiredGitHubChecks) > 0 && s.Policy.AllowsBase(snapshot.Repository, snapshot.BaseRef) {
		reader, ok := s.Provider.(gitprovider.BranchProtectionReader)
		if !ok {
			return LiveInspection{}, fmt.Errorf("provider branch protection reader disabled")
		}
		observed, err := reader.ReadBranchProtection(ctx, target.Repository, snapshot.BaseRef)
		if err != nil {
			return LiveInspection{}, err
		}
		protection = &observed
	}
	var reviewProtection *gitprovider.ReviewProtection
	if len(s.Policy.RequiredGitHubReviewers) > 0 && s.Policy.AllowsBase(snapshot.Repository, snapshot.BaseRef) {
		reader, ok := s.Provider.(gitprovider.ReviewProtectionReader)
		if !ok {
			return LiveInspection{}, fmt.Errorf("provider review protection reader disabled")
		}
		observed, err := reader.ReadReviewProtection(ctx, target.Repository, snapshot.BaseRef)
		if err != nil {
			return LiveInspection{}, err
		}
		reviewProtection = &observed
	}
	var adminProtection *gitprovider.AdminProtection
	if s.Policy.AllowsBase(snapshot.Repository, snapshot.BaseRef) {
		reader, ok := s.Provider.(gitprovider.AdminProtectionReader)
		if !ok {
			return LiveInspection{}, fmt.Errorf("provider admin protection reader disabled")
		}
		observed, err := reader.ReadAdminProtection(ctx, target.Repository, snapshot.BaseRef)
		if err != nil {
			return LiveInspection{}, err
		}
		adminProtection = &observed
	}
	var forcePushProtection *gitprovider.ForcePushProtection
	if s.Policy.AllowsBase(snapshot.Repository, snapshot.BaseRef) {
		reader, ok := s.Provider.(gitprovider.ForcePushProtectionReader)
		if !ok {
			return LiveInspection{}, fmt.Errorf("provider force-push protection reader disabled")
		}
		observed, err := reader.ReadForcePushProtection(ctx, target.Repository, snapshot.BaseRef)
		if err != nil {
			return LiveInspection{}, err
		}
		forcePushProtection = &observed
	}
	// Always reread, including when evidence requirements are absent. No network
	// read is atomic; a computed test-merge result may change independently of head.
	after, readErr := s.Provider.ReadPRSnapshot(ctx, target.Repository, target.PullRequest)
	if readErr != nil {
		return LiveInspection{}, readErr
	}
	stable := after == snapshot
	identityStable := samePRIdentity(after, snapshot)
	snapshot = after
	// Re-read after network I/O: evidence may expire while the provider is slow.
	rec, err = s.Get(ctx, run, id)
	if err != nil {
		return LiveInspection{}, err
	}
	out := LiveInspection{Record: rec, Snapshot: snapshot, ObservedAt: rec.Current.EvaluatedAt, Preflight: rec.Current}
	out.IdentityMatches = identityStable && snapshot.Repository == target.Repository && snapshot.Number == target.PullRequest && snapshot.HeadSHA == target.HeadSHA && snapshot.State == "open" && !snapshot.Draft && !snapshot.Merged
	if !out.IdentityMatches {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider PR identity changed or is not the recorded open, non-draft head")
	}
	out.EvidenceBaseMatches = identityStable && validMergeSHA(target.BaseSHA) && target.BaseSHA == snapshot.BaseSHA
	if !out.EvidenceBaseMatches {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "archived evidence is missing the provider base commit or does not match its stable observed SHA")
	}
	out.EvidenceBaseRefMatches = identityStable && target.BaseRef != "" && target.BaseRef == snapshot.BaseRef
	if !out.EvidenceBaseRefMatches {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "archived evidence is missing the provider base branch or does not match its stable observed ref")
	}
	out.BaseAllowed = s.Policy.AllowsBase(snapshot.Repository, snapshot.BaseRef)
	if !out.BaseAllowed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider PR base is not allowed by the active repository/base policy")
	}
	out.ProviderBranchProtection = protection
	out.ProviderBranchProtectionPassed = identityStable && out.IdentityMatches && out.BaseAllowed && branchProtectionMatches(s.Policy, protection, snapshot)
	if !out.ProviderBranchProtectionPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider base branch requires stable strict check protection bound to every configured check producer")
	}
	out.ProviderReviewProtection = reviewProtection
	out.ProviderReviewBypassProtectionPassed = identityStable && out.IdentityMatches && out.BaseAllowed && reviewBypassProtectionMatches(reviewProtection, snapshot)
	if !out.ProviderReviewBypassProtectionPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider base branch requires stable explicit empty classic review bypass allowances for users, teams and apps")
	}
	out.ProviderReviewProtectionPassed = identityStable && out.IdentityMatches && out.BaseAllowed && reviewProtectionMatches(s.Policy, reviewProtection, snapshot)
	if !out.ProviderReviewProtectionPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider base branch requires stable review protection with stale dismissal, last-push approval and a supported approval count; code-owner requirements need separate verification")
	}
	out.ProviderForcePushProtection = forcePushProtection
	out.ProviderForcePushProtectionPassed = identityStable && out.IdentityMatches && out.BaseAllowed && forcePushProtectionMatches(forcePushProtection, snapshot)
	if !out.ProviderForcePushProtectionPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider base branch requires stable classic force-push protection with explicit disabled force pushes")
	}
	out.ProviderAdminProtection = adminProtection
	out.ProviderAdminProtectionPassed = identityStable && out.IdentityMatches && out.BaseAllowed && adminProtectionMatches(adminProtection, snapshot)
	if !out.ProviderAdminProtectionPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider base branch requires stable classic admin protection enforcement")
	}
	out.ProviderMergeabilityPassed = stable && out.IdentityMatches && providerMergeable(snapshot)
	if !out.ProviderMergeabilityPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider PR mergeability is unknown, conflicting, missing a valid test-merge commit or changed during inspection")
	}
	out.ProviderMergeCommit = mergeCommit
	out.ProviderMergeCommitPassed = out.ProviderMergeabilityPassed && mergeCommitMatches(mergeCommit, snapshot)
	if !out.ProviderMergeCommitPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider test-merge commit does not bind the observed base and recorded PR head as its ordered parents")
	}
	out.ProviderChecks = runs
	reasons := checkRunReasons(s.Policy, target.HeadSHA, runs, out.ObservedAt)
	out.ProviderChecksPassed = len(reasons) == 0
	if !out.ProviderChecksPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), reasons...)
	}
	out.ProviderMergeChecks = mergeRuns
	mergeReasons := checkRunReasons(s.Policy, snapshot.MergeCommitSHA, mergeRuns, out.ObservedAt)
	out.ProviderMergeChecksPassed = out.ProviderMergeCommitPassed && len(mergeReasons) == 0
	if !out.ProviderMergeChecksPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), "provider test-merge checks require stable inspected ancestry and successful configured runs at the exact test-merge SHA")
		for _, reason := range mergeReasons {
			out.Preflight.Reasons = append(out.Preflight.Reasons, "test-merge: "+reason)
		}
	}
	out.ProviderReviews = reviews
	reasons = reviewReasons(s.Policy, target.HeadSHA, reviews, out.ObservedAt)
	out.ProviderReviewsPassed = len(reasons) == 0
	if !out.ProviderReviewsPassed {
		out.Preflight.Decision = "blocked"
		out.Preflight.Reasons = append(append([]string(nil), out.Preflight.Reasons...), reasons...)
	}
	return out, nil
}

// Keep PR identity separate from the independent, possibly pending merge result.
func samePRIdentity(a, b gitprovider.PRSnapshot) bool {
	a.Mergeability, b.Mergeability = "", ""
	a.MergeCommitSHA, b.MergeCommitSHA = "", ""
	return a == b
}

func providerMergeable(snapshot gitprovider.PRSnapshot) bool {
	return snapshot.Mergeability == "mergeable" && validMergeSHA(snapshot.MergeCommitSHA)
}

// GitHub's test merge must join base (first parent) and PR head (second).
// This establishes ancestry only; it does not prove the tree was tested.
func mergeCommitMatches(commit *gitprovider.GitCommit, snapshot gitprovider.PRSnapshot) bool {
	return commit != nil && commit.SHA == snapshot.MergeCommitSHA && validMergeSHA(commit.SHA) &&
		validMergeSHA(commit.TreeSHA) && validMergeSHA(snapshot.BaseSHA) && validMergeSHA(snapshot.HeadSHA) &&
		snapshot.BaseSHA != snapshot.HeadSHA && len(commit.ParentSHAs) == 2 &&
		commit.ParentSHAs[0] == snapshot.BaseSHA && commit.ParentSHAs[1] == snapshot.HeadSHA
}

func validMergeSHA(sha string) bool {
	_, err := hex.DecodeString(sha)
	return len(sha) == 40 && sha == strings.ToLower(sha) && sha != strings.Repeat("0", 40) && err == nil
}
