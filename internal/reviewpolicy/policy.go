// Package reviewpolicy evaluates trusted, revision-bound evidence. A passing
// result is a preflight verdict only: it grants no capability or merge authority.
package reviewpolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

type Target struct {
	Repository     string `json:"repository"`
	RunID          string `json:"run_id"`
	PullRequest    int    `json:"pull_request"`
	HeadSHA        string `json:"head_sha"`
	BaseSHA        string `json:"base_sha,omitempty"`
	BaseRef        string `json:"base_ref,omitempty"`
	PolicyRevision string `json:"policy_revision"`
	PolicySHA256   string `json:"policy_sha256"`
}

// Policy comes from operator-controlled configuration, never issue/reviewer text.
// Check names are qualified by phase, so build evidence cannot satisfy acceptance.
type Policy struct {
	RequiredGitHubReviewers []int64          `json:"required_github_reviewers,omitempty"`
	RequiredGitHubChecks    []GitHubCheck    `json:"required_github_checks,omitempty"`
	AllowedBases            []BaseBranchRule `json:"allowed_bases,omitempty"`
	Revision                string           `json:"revision"`
	RequiredChecks          []CheckID        `json:"required_checks"`
	MinimumConfidence       float64          `json:"minimum_confidence"`
	MaxEvidenceAge          time.Duration    `json:"max_evidence_age_ns"`
	MaxCorrectionRounds     *int             `json:"max_correction_rounds"`
	MaxReviewRounds         int              `json:"max_review_rounds"`
}

// GitHubCheck identifies an operator-trusted provider check producer.
type GitHubCheck struct {
	Name  string `json:"name"`
	AppID int64  `json:"app_id"`
}

// BaseBranchRule permits one exact repository/base pair; no globs or defaults.
type BaseBranchRule struct {
	Repository string `json:"repository"`
	BaseRef    string `json:"base_ref"`
}

var repositoryName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// validBaseRef accepts short branch names using Git ref constraints.
func validBaseRef(ref string) bool {
	if !validToken(ref) || ref == "@" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, `~^:?*[\`) || strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.HasSuffix(ref, ".") {
		return false
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// AllowsBase is a live inspection constraint, never merge authorization.
func (p Policy) AllowsBase(repository, base string) bool {
	if p.validate() != nil {
		return false
	}
	for _, rule := range p.AllowedBases {
		if rule.Repository == repository && rule.BaseRef == base {
			return true
		}
	}
	return false
}

type CheckID struct {
	Phase string `json:"phase"` // checks, acceptance, external
	Name  string `json:"name"`
}

type Evidence struct {
	Target     Target    `json:"target"`
	ObservedAt time.Time `json:"observed_at"`
	URI        string    `json:"uri"`
}

type Check struct {
	Evidence
	CheckID
	Status   string `json:"status"` // passed is the only passing status
	ExitCode *int   `json:"exit_code"`
}

type Finding struct {
	Severity string `json:"severity"` // low, medium, high, critical
	Security *bool  `json:"security"`
	Evidence string `json:"evidence"`
}

type Review struct {
	Evidence
	JobID      string    `json:"job_id"`
	Decision   string    `json:"decision"` // approve, request_changes
	Confidence *float64  `json:"confidence"`
	Findings   []Finding `json:"findings"`
}

type Packet struct {
	Target           Target  `json:"target"`
	AuthorJobID      string  `json:"author_job_id"`
	Risk             string  `json:"risk"` // low, security, production_uptime
	CorrectionRounds *int    `json:"correction_rounds"`
	ReviewRounds     int     `json:"review_rounds"`
	Checks           []Check `json:"checks"`
	Review           Review  `json:"review"`
}

type Result struct {
	Target       Target    `json:"target"`
	EvaluatedAt  time.Time `json:"evaluated_at"`
	PacketSHA256 string    `json:"packet_sha256,omitempty"`
	PolicySHA256 string    `json:"policy_sha256,omitempty"`
	Decision     string    `json:"decision"` // evidence_passed, blocked, human_review, changes_requested
	Reasons      []string  `json:"reasons"`
}

func validSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && s == strings.ToLower(s)
}

func validID(s string) bool {
	return strings.TrimSpace(s) != "" && s == strings.TrimSpace(s) && !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}

func validToken(s string) bool { return validID(s) && !strings.ContainsFunc(s, unicode.IsSpace) }

func validRepository(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if !validID(part) || strings.ContainsFunc(part, unicode.IsSpace) || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (p Policy) validate() error {
	if !validID(p.Revision) || math.IsNaN(p.MinimumConfidence) || p.MinimumConfidence <= 0 || p.MinimumConfidence > 1 || p.MaxEvidenceAge <= 0 || p.MaxCorrectionRounds == nil || *p.MaxCorrectionRounds < 0 || *p.MaxCorrectionRounds > 2 || p.MaxReviewRounds < 1 || p.MaxReviewRounds > 2 {
		return fmt.Errorf("invalid policy limits or revision")
	}
	if len(p.RequiredGitHubReviewers) > 100 {
		return fmt.Errorf("too many required GitHub reviewers")
	}
	reviewers := map[int64]bool{}
	for _, id := range p.RequiredGitHubReviewers {
		if id <= 0 || reviewers[id] {
			return fmt.Errorf("invalid or duplicate required GitHub reviewer")
		}
		reviewers[id] = true
	}
	if len(p.RequiredGitHubChecks) > 100 {
		return fmt.Errorf("too many required GitHub checks")
	}
	githubChecks := map[GitHubCheck]bool{}
	for _, check := range p.RequiredGitHubChecks {
		if !validID(check.Name) || check.AppID <= 0 || githubChecks[check] {
			return fmt.Errorf("invalid or duplicate required GitHub check")
		}
		githubChecks[check] = true
	}
	bases := map[BaseBranchRule]bool{}
	for _, rule := range p.AllowedBases {
		if !repositoryName.MatchString(rule.Repository) || !validRepository(rule.Repository) || !validBaseRef(rule.BaseRef) || bases[rule] {
			return fmt.Errorf("invalid or duplicate allowed base")
		}
		bases[rule] = true
	}
	seen := map[CheckID]bool{}
	phases := map[string]bool{}
	for _, id := range p.RequiredChecks {
		if !validID(id.Name) || (id.Phase != "checks" && id.Phase != "acceptance" && id.Phase != "external") || seen[id] {
			return fmt.Errorf("invalid or duplicate required check")
		}
		seen[id], phases[id.Phase] = true, true
	}
	if !phases["checks"] || !phases["acceptance"] {
		return fmt.Errorf("repository and acceptance checks are required")
	}
	return nil
}

// PolicyDigest binds the policy content as well as its operator revision.
// Required checks form a set: sorting a copy preserves caller-owned policy.
func PolicyDigest(policy Policy) (string, error) {
	if err := policy.validate(); err != nil {
		return "", err
	}
	policy.RequiredChecks = append([]CheckID(nil), policy.RequiredChecks...)
	sort.Slice(policy.RequiredChecks, func(i, j int) bool {
		a, b := policy.RequiredChecks[i], policy.RequiredChecks[j]
		if a.Phase != b.Phase {
			return a.Phase < b.Phase
		}
		return a.Name < b.Name
	})
	policy.AllowedBases = append([]BaseBranchRule(nil), policy.AllowedBases...)
	sort.Slice(policy.AllowedBases, func(i, j int) bool {
		a, b := policy.AllowedBases[i], policy.AllowedBases[j]
		if a.Repository != b.Repository {
			return a.Repository < b.Repository
		}
		return a.BaseRef < b.BaseRef
	})
	policy.RequiredGitHubChecks = append([]GitHubCheck(nil), policy.RequiredGitHubChecks...)
	sort.Slice(policy.RequiredGitHubChecks, func(i, j int) bool {
		a, b := policy.RequiredGitHubChecks[i], policy.RequiredGitHubChecks[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.AppID < b.AppID
	})
	policy.RequiredGitHubReviewers = append([]int64(nil), policy.RequiredGitHubReviewers...)
	sort.Slice(policy.RequiredGitHubReviewers, func(i, j int) bool { return policy.RequiredGitHubReviewers[i] < policy.RequiredGitHubReviewers[j] })
	return digestJSON(policy)
}

func digestJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

// ValidateTarget checks identity and policy content binding, without resolving
// provider state or authenticating the supplied identity.
func ValidateTarget(target Target, policy Policy) error {
	digest, err := PolicyDigest(policy)
	if err != nil {
		return err
	}
	if !validRepository(target.Repository) || !validToken(target.RunID) || target.PullRequest <= 0 || !validSHA(target.HeadSHA) || target.PolicyRevision != policy.Revision || target.PolicySHA256 != digest {
		return fmt.Errorf("invalid target or policy binding")
	}
	// Historical packets omit the base. Preserve their serialization and offline
	// evaluation; live inspection separately requires an exact provider match.
	if target.BaseSHA != "" && (len(target.BaseSHA) != 40 || !validSHA(target.BaseSHA) || target.BaseSHA == strings.Repeat("0", 40)) {
		return fmt.Errorf("invalid target base SHA")
	}
	if target.BaseRef != "" && !validBaseRef(target.BaseRef) {
		return fmt.Errorf("invalid target base ref")
	}
	return nil
}

// Evaluate uses an explicit trusted clock for reproducible expiry decisions.
// Evidence producers must authenticate provenance before calling this function;
// JSON supplied by an author or model is not verified evidence.
func Evaluate(policy Policy, packet Packet, now time.Time) Result {
	result := Result{Target: packet.Target, EvaluatedAt: now, Decision: "blocked", Reasons: []string{}}
	policyDigest, err := PolicyDigest(policy)
	if err != nil {
		result.Reasons = append(result.Reasons, err.Error())
		return result
	}
	result.PolicySHA256 = policyDigest
	result.PacketSHA256, err = digestJSON(packet)
	if err != nil {
		result.Reasons = append(result.Reasons, "packet cannot be represented as JSON")
		return result
	}
	target := packet.Target
	if ValidateTarget(target, policy) != nil || now.IsZero() {
		result.Reasons = append(result.Reasons, "invalid target, policy binding or evaluation time")
		return result
	}
	if packet.CorrectionRounds == nil || *packet.CorrectionRounds < 0 || *packet.CorrectionRounds > *policy.MaxCorrectionRounds || packet.ReviewRounds < 1 || packet.ReviewRounds > policy.MaxReviewRounds {
		result.Reasons = append(result.Reasons, "correction or review round limit exceeded")
	}
	if !validToken(packet.AuthorJobID) || !validToken(packet.Review.JobID) || packet.AuthorJobID == packet.Review.JobID {
		result.Reasons = append(result.Reasons, "independent author and reviewer Jobs are required")
	}
	validEvidence := func(e Evidence) bool {
		return e.Target == target && validID(e.URI) && !e.ObservedAt.IsZero() && !e.ObservedAt.After(now) && now.Sub(e.ObservedAt) < policy.MaxEvidenceAge
	}
	checks := map[CheckID][]Check{}
	for _, c := range packet.Checks {
		checks[c.CheckID] = append(checks[c.CheckID], c)
	}
	for _, id := range policy.RequiredChecks {
		matches := checks[id]
		if len(matches) != 1 {
			result.Reasons = append(result.Reasons, fmt.Sprintf("%s/%s: expected one evidence record", id.Phase, id.Name))
			continue
		}
		c := matches[0]
		if !validEvidence(c.Evidence) || c.Status != "passed" || c.ExitCode == nil || *c.ExitCode != 0 {
			result.Reasons = append(result.Reasons, fmt.Sprintf("%s/%s: missing, stale, mismatched or failing evidence", id.Phase, id.Name))
		}
	}
	review := packet.Review
	if !validEvidence(review.Evidence) || review.Confidence == nil || math.IsNaN(*review.Confidence) || math.IsInf(*review.Confidence, 0) || *review.Confidence < 0 || *review.Confidence > 1 || (review.Decision != "approve" && review.Decision != "request_changes") {
		result.Reasons = append(result.Reasons, "missing, stale, mismatched or invalid reviewer evidence")
	}
	if review.Findings == nil {
		result.Reasons = append(result.Reasons, "review findings must be an explicit list")
	}
	if review.Decision == "request_changes" && (packet.ReviewRounds >= policy.MaxReviewRounds || (packet.CorrectionRounds != nil && *packet.CorrectionRounds >= *policy.MaxCorrectionRounds)) {
		result.Reasons = append(result.Reasons, "reviewer requested changes with no correction or review rounds remaining")
	}
	human := []string{}
	switch packet.Risk {
	case "low":
	case "security", "production_uptime":
		human = append(human, "security or production uptime changes require human review")
	default:
		result.Reasons = append(result.Reasons, "missing or unknown risk classification")
	}
	if review.Confidence != nil && *review.Confidence < policy.MinimumConfidence {
		human = append(human, "reviewer confidence below policy threshold")
	}
	for _, finding := range review.Findings {
		if !validID(finding.Evidence) {
			result.Reasons = append(result.Reasons, "finding is missing evidence")
		}
		switch finding.Severity {
		case "low", "medium":
		case "high", "critical":
			human = append(human, "high severity reviewer finding requires human review")
		default:
			result.Reasons = append(result.Reasons, "unknown finding severity")
		}
		if finding.Security == nil {
			result.Reasons = append(result.Reasons, "finding is missing security classification")
		} else if *finding.Security {
			human = append(human, "security finding requires human review")
		}
	}
	// Keep all reasons, but missing/invalid evidence takes precedence over a
	// reviewer recommendation. Human review cannot waive an evidence failure.
	blocked := len(result.Reasons) > 0
	result.Reasons = append(result.Reasons, human...)
	if blocked {
		return result
	}
	if len(human) > 0 {
		result.Decision = "human_review"
	} else if review.Decision == "request_changes" {
		result.Decision = "changes_requested"
		result.Reasons = append(result.Reasons, "reviewer requested changes")
	} else {
		result.Decision = "evidence_passed"
	}
	return result
}
