package reviewpolicy

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func fixture() (Policy, Packet, time.Time) {
	now := time.Date(2026, 10, 30, 22, 0, 0, 0, time.UTC)
	target := Target{Repository: "org/repo", RunID: "run-1", PullRequest: 7, HeadSHA: strings.Repeat("a", 40), PolicyRevision: "policy-1"}
	policy := Policy{Revision: "policy-1", MinimumConfidence: .9, MaxEvidenceAge: 15 * time.Minute, MaxCorrectionRounds: ptr(2), MaxReviewRounds: 2,
		RequiredChecks: []CheckID{{"checks", "test"}, {"acceptance", "scenario"}, {"external", "browser"}}}
	target.PolicySHA256, _ = PolicyDigest(policy)
	e := Evidence{Target: target, ObservedAt: now.Add(-time.Minute), URI: "s3://evidence/report"}
	packet := Packet{Target: target, AuthorJobID: "author-job", Risk: "low", CorrectionRounds: ptr(0), ReviewRounds: 1,
		Review: Review{Evidence: e, JobID: "review-job", Decision: "approve", Confidence: ptr(.95), Findings: []Finding{}}}
	for _, id := range policy.RequiredChecks {
		zero := 0
		packet.Checks = append(packet.Checks, Check{Evidence: e, CheckID: id, Status: "passed", ExitCode: &zero})
	}
	return policy, packet, now
}

func TestEvaluate(t *testing.T) {
	security, notSecurity := true, false
	cases := []struct {
		name     string
		mutate   func(*Policy, *Packet, *time.Time)
		decision string
	}{
		{"complete evidence", func(*Policy, *Packet, *time.Time) {}, "evidence_passed"},
		{"missing correction count", func(_ *Policy, p *Packet, _ *time.Time) { p.CorrectionRounds = nil }, "blocked"},
		{"missing confidence", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Confidence = nil }, "blocked"},
		{"explicit zero confidence", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Confidence = ptr(0.0) }, "human_review"},
		{"missing policy correction cap", func(c *Policy, _ *Packet, _ *time.Time) { c.MaxCorrectionRounds = nil }, "blocked"},
		{"same revision changed threshold", func(c *Policy, _ *Packet, _ *time.Time) { c.MinimumConfidence = .8 }, "blocked"},
		{"same revision changed requirements", func(c *Policy, _ *Packet, _ *time.Time) { c.RequiredChecks = c.RequiredChecks[:2] }, "blocked"},
		{"control in identity", func(_ *Policy, p *Packet, _ *time.Time) { p.AuthorJobID += "\x00" }, "blocked"},
		{"format character in identity", func(_ *Policy, p *Packet, _ *time.Time) { p.AuthorJobID += "\u200b" }, "blocked"},
		{"repository missing owner", func(_ *Policy, p *Packet, _ *time.Time) { p.Target.Repository = "repo" }, "blocked"},
		{"missing acceptance", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks = append(p.Checks[:1], p.Checks[2:]...) }, "blocked"},
		{"unknown check state", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].Status = "pending" }, "blocked"},
		{"failed command labelled passed", func(_ *Policy, p *Packet, _ *time.Time) { n := 1; p.Checks[0].ExitCode = &n }, "blocked"},
		{"missing exit code", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].ExitCode = nil }, "blocked"},
		{"duplicate contradicts pass", func(_ *Policy, p *Packet, _ *time.Time) {
			c := p.Checks[0]
			c.Status = "failed"
			p.Checks = append(p.Checks, c)
		}, "blocked"},
		{"old commit", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].Target.HeadSHA = strings.Repeat("b", 40) }, "blocked"},
		{"different repository", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].Target.Repository = "other/repo" }, "blocked"},
		{"different run", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].Target.RunID = "run-2" }, "blocked"},
		{"different PR", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].Target.PullRequest++ }, "blocked"},
		{"old check policy", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].Target.PolicyRevision = "policy-0" }, "blocked"},
		{"changed configured policy", func(c *Policy, _ *Packet, _ *time.Time) { c.Revision = "policy-2" }, "blocked"},
		{"stale check", func(c *Policy, p *Packet, n *time.Time) { p.Checks[0].ObservedAt = n.Add(-c.MaxEvidenceAge) }, "blocked"},
		{"future check", func(_ *Policy, p *Packet, n *time.Time) { p.Checks[0].ObservedAt = n.Add(time.Second) }, "blocked"},
		{"missing object", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].URI = "" }, "blocked"},
		{"missing timestamp", func(_ *Policy, p *Packet, _ *time.Time) { p.Checks[0].ObservedAt = time.Time{} }, "blocked"},
		{"missing review", func(_ *Policy, p *Packet, _ *time.Time) { p.Review = Review{} }, "blocked"},
		{"missing findings", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Findings = nil }, "blocked"},
		{"stale review", func(c *Policy, p *Packet, n *time.Time) { p.Review.ObservedAt = n.Add(-c.MaxEvidenceAge) }, "blocked"},
		{"review wrong head", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Target.HeadSHA = strings.Repeat("b", 40) }, "blocked"},
		{"same author Job", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.JobID = p.AuthorJobID }, "blocked"},
		{"unknown verdict", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Decision = "maybe" }, "blocked"},
		{"request corrections", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Decision = "request_changes" }, "changes_requested"},
		{"last review rejected", func(c *Policy, p *Packet, _ *time.Time) {
			p.Review.Decision = "request_changes"
			p.ReviewRounds = c.MaxReviewRounds
		}, "blocked"},
		{"last correction rejected", func(c *Policy, p *Packet, _ *time.Time) {
			p.Review.Decision = "request_changes"
			p.CorrectionRounds = c.MaxCorrectionRounds
		}, "blocked"},
		{"final round approved", func(c *Policy, p *Packet, _ *time.Time) {
			p.ReviewRounds = c.MaxReviewRounds
			p.CorrectionRounds = c.MaxCorrectionRounds
		}, "evidence_passed"},
		{"low confidence", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Confidence = ptr(.89) }, "human_review"},
		{"threshold inclusive", func(c *Policy, p *Packet, _ *time.Time) { p.Review.Confidence = ptr(c.MinimumConfidence) }, "evidence_passed"},
		{"NaN confidence", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Confidence = ptr(math.NaN()) }, "blocked"},
		{"infinite confidence", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Confidence = ptr(math.Inf(1)) }, "blocked"},
		{"confidence above one", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Confidence = ptr(2.0) }, "blocked"},
		{"security risk", func(_ *Policy, p *Packet, _ *time.Time) { p.Risk = "security" }, "human_review"},
		{"production uptime", func(_ *Policy, p *Packet, _ *time.Time) { p.Risk = "production_uptime" }, "human_review"},
		{"risk absent", func(_ *Policy, p *Packet, _ *time.Time) { p.Risk = "" }, "blocked"},
		{"unknown risk", func(_ *Policy, p *Packet, _ *time.Time) { p.Risk = "safe-ish" }, "blocked"},
		{"critical finding", func(_ *Policy, p *Packet, _ *time.Time) {
			p.Review.Findings = []Finding{{Severity: "critical", Security: &notSecurity, Evidence: "diff:main.go:4"}}
		}, "human_review"},
		{"security finding", func(_ *Policy, p *Packet, _ *time.Time) {
			p.Review.Findings = []Finding{{Severity: "low", Security: &security, Evidence: "diff:main.go:4"}}
		}, "human_review"},
		{"unknown finding severity", func(_ *Policy, p *Packet, _ *time.Time) {
			p.Review.Findings = []Finding{{Severity: "unknown", Evidence: "diff:main.go:4"}}
		}, "blocked"},
		{"finding missing evidence", func(_ *Policy, p *Packet, _ *time.Time) { p.Review.Findings = []Finding{{Severity: "low"}} }, "blocked"},
		{"finding missing security classification", func(_ *Policy, p *Packet, _ *time.Time) {
			p.Review.Findings = []Finding{{Severity: "low", Evidence: "diff:main.go:4"}}
		}, "blocked"},
		{"low nonsecurity finding", func(_ *Policy, p *Packet, _ *time.Time) {
			p.Review.Findings = []Finding{{Severity: "low", Security: &notSecurity, Evidence: "diff:main.go:4"}}
		}, "evidence_passed"},
		{"third correction", func(_ *Policy, p *Packet, _ *time.Time) { p.CorrectionRounds = ptr(3) }, "blocked"},
		{"third review", func(_ *Policy, p *Packet, _ *time.Time) { p.ReviewRounds = 3 }, "blocked"},
		{"no review attempt", func(_ *Policy, p *Packet, _ *time.Time) { p.ReviewRounds = 0 }, "blocked"},
		{"negative correction", func(_ *Policy, p *Packet, _ *time.Time) { p.CorrectionRounds = ptr(-1) }, "blocked"},
		{"stricter correction budget", func(c *Policy, p *Packet, _ *time.Time) { c.MaxCorrectionRounds = ptr(0); p.CorrectionRounds = ptr(1) }, "blocked"},
		{"invalid SHA", func(_ *Policy, p *Packet, _ *time.Time) { p.Target.HeadSHA = "main" }, "blocked"},
		{"missing clock", func(_ *Policy, _ *Packet, n *time.Time) { *n = time.Time{} }, "blocked"},
		{"zero policy", func(c *Policy, _ *Packet, _ *time.Time) { *c = Policy{} }, "blocked"},
		{"policy removes acceptance", func(c *Policy, _ *Packet, _ *time.Time) { c.RequiredChecks = c.RequiredChecks[:1] }, "blocked"},
		{"duplicate policy requirement", func(c *Policy, _ *Packet, _ *time.Time) {
			c.RequiredChecks = append(c.RequiredChecks, c.RequiredChecks[0])
		}, "blocked"},
		{"unknown policy phase", func(c *Policy, _ *Packet, _ *time.Time) { c.RequiredChecks[0].Phase = "unknown" }, "blocked"},
		{"policy increases review cap", func(c *Policy, _ *Packet, _ *time.Time) { c.MaxReviewRounds = 3 }, "blocked"},
		{"policy increases correction cap", func(c *Policy, _ *Packet, _ *time.Time) { c.MaxCorrectionRounds = ptr(3) }, "blocked"},
		{"invalid policy confidence", func(c *Policy, _ *Packet, _ *time.Time) { c.MinimumConfidence = math.NaN() }, "blocked"},
		{"no evidence expiry", func(c *Policy, _ *Packet, _ *time.Time) { c.MaxEvidenceAge = 0 }, "blocked"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy, packet, now := fixture()
			tc.mutate(&policy, &packet, &now)
			got := Evaluate(policy, packet, now)
			if got.Decision != tc.decision || (got.Decision != "evidence_passed" && len(got.Reasons) == 0) {
				t.Fatalf("got %+v, want %s", got, tc.decision)
			}
			if got.Target != packet.Target || !got.EvaluatedAt.Equal(now) {
				t.Fatal("result lost evaluation identity")
			}
		})
	}
}

func TestPhaseSeparationAndDecisionPrecedence(t *testing.T) {
	policy, packet, now := fixture()
	policy.RequiredChecks[1].Name = policy.RequiredChecks[0].Name
	packet.Target.PolicySHA256, _ = PolicyDigest(policy)
	packet.Review.Target = packet.Target
	for i := range packet.Checks {
		packet.Checks[i].Target = packet.Target
	}
	packet.Checks = append(packet.Checks[:1], packet.Checks[2:]...)
	packet.Review.Confidence = ptr(.1)
	packet.Review.Decision = "approve"
	packet.Risk = "production_uptime"
	result := Evaluate(policy, packet, now)
	if result.Decision != "blocked" || len(result.Reasons) != 3 {
		t.Fatalf("an approval or human gate masked missing acceptance: %+v", result)
	}
}

func TestEvaluateDoesNotChangeEvidence(t *testing.T) {
	policy, packet, now := fixture()
	beforePolicy, beforePacket, _ := fixture()
	first := Evaluate(policy, packet, now)
	second := Evaluate(policy, packet, now)
	if !reflect.DeepEqual(first, second) || !reflect.DeepEqual(policy, beforePolicy) || !reflect.DeepEqual(packet, beforePacket) {
		t.Fatal("evaluation must be deterministic and leave trusted input unchanged")
	}
}

func TestContentDigests(t *testing.T) {
	policy, packet, now := fixture()
	before := Evaluate(policy, packet, now)
	packet.Checks[0].URI = "s3://evidence/another-report"
	after := Evaluate(policy, packet, now)
	if before.Decision != "evidence_passed" || after.Decision != "evidence_passed" || len(before.PacketSHA256) != 64 || before.PacketSHA256 == after.PacketSHA256 || before.PolicySHA256 != after.PolicySHA256 {
		t.Fatalf("different evidence must have different packet identity: %+v %+v", before, after)
	}
	policy.RequiredChecks[0], policy.RequiredChecks[1] = policy.RequiredChecks[1], policy.RequiredChecks[0]
	reordered, err := PolicyDigest(policy)
	if err != nil || reordered != before.PolicySHA256 {
		t.Fatal("policy set order changed digest", err)
	}
	policy.MinimumConfidence = .8
	changed, err := PolicyDigest(policy)
	if err != nil || changed == reordered || Evaluate(policy, packet, now).Decision != "blocked" {
		t.Fatal("same-revision policy drift was accepted", err)
	}
}

func TestExplicitZeroCorrectionBudget(t *testing.T) {
	policy, packet, now := fixture()
	policy.MaxCorrectionRounds = ptr(0)
	packet.Target.PolicySHA256, _ = PolicyDigest(policy)
	packet.Review.Target = packet.Target
	for i := range packet.Checks {
		packet.Checks[i].Target = packet.Target
	}
	if got := Evaluate(policy, packet, now); got.Decision != "evidence_passed" {
		t.Fatal(got)
	}
	packet.Review.Decision = "request_changes"
	if got := Evaluate(policy, packet, now); got.Decision != "blocked" {
		t.Fatal(got)
	}
}

func TestAllowedBases(t *testing.T) {
	p, _, _ := fixture()
	legacy, err := PolicyDigest(p)
	if err != nil {
		t.Fatal(err)
	}
	if legacy != "ab7785e569141883c8eabfbf7f0b983b33f0177c167c20cc7e67c40cfa76c0f9" {
		t.Fatal("legacy policy digest changed")
	}
	p.AllowedBases = []BaseBranchRule{}
	empty, _ := PolicyDigest(p)
	if empty != legacy {
		t.Fatal("empty rules changed legacy digest")
	}
	if p.AllowsBase("org/repo", "main") {
		t.Fatal("absent rules allowed a base")
	}
	p.AllowedBases = []BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}, {Repository: "org/repo", BaseRef: "release/1"}}
	digest, err := PolicyDigest(p)
	if err != nil || digest == legacy {
		t.Fatalf("rules not bound: %v", err)
	}
	if !p.AllowsBase("org/repo", "main") || !p.AllowsBase("org/repo", "release/1") || p.AllowsBase("other/repo", "main") || p.AllowsBase("org/repo", "Main") || p.AllowsBase("org/repo", "release/2") {
		t.Fatal("base scope not exact")
	}
	before := append([]BaseBranchRule(nil), p.AllowedBases...)
	p.AllowedBases[0], p.AllowedBases[1] = p.AllowedBases[1], p.AllowedBases[0]
	reversed := append([]BaseBranchRule(nil), p.AllowedBases...)
	reordered, _ := PolicyDigest(p)
	if digest != reordered || !reflect.DeepEqual(p.AllowedBases, reversed) {
		t.Fatal("digest order or caller mutation")
	}
	p.AllowedBases = append(before, before[0])
	if _, err := PolicyDigest(p); err == nil || p.AllowsBase("org/repo", "main") {
		t.Fatal("duplicate rules accepted")
	}
	for _, ref := range []string{"", " main", "a b", "release/*", "refs/heads/../main", "a..b", "a@{b", "a\\b", "a?b", "a:b", "a[b", "a~b", "a^b", ".main", "main.lock", "a/.b", "a/b.lock", "a/", "/main", "a//b", "main.", "@", "-main", "ma\x7fin", "ma\u200bin"} {
		p.AllowedBases = []BaseBranchRule{{Repository: "org/repo", BaseRef: ref}}
		if _, err := PolicyDigest(p); err == nil {
			t.Errorf("invalid branch accepted: %q", ref)
		}
	}
	for _, repo := range []string{"org/*", "../repo", "org/..", "org/repo?x=y", "org/repo/extra", "org/%repo"} {
		p.AllowedBases = []BaseBranchRule{{Repository: repo, BaseRef: "main"}}
		if _, err := PolicyDigest(p); err == nil {
			t.Errorf("invalid repository accepted: %q", repo)
		}
	}
}

func TestGitHubCheckPolicy(t *testing.T) {
	p, packet, now := fixture()
	legacy, _ := PolicyDigest(p)
	p.RequiredGitHubChecks = []GitHubCheck{}
	empty, _ := PolicyDigest(p)
	if empty != legacy {
		t.Fatal("empty provider rules changed legacy digest")
	}
	p.RequiredGitHubChecks = []GitHubCheck{{Name: "test", AppID: 1}, {Name: "test", AppID: 2}, {Name: "accept", AppID: 1}}
	before := append([]GitHubCheck(nil), p.RequiredGitHubChecks...)
	d, err := PolicyDigest(p)
	if err != nil || d == legacy || !reflect.DeepEqual(before, p.RequiredGitHubChecks) {
		t.Fatalf("digest failed or mutated input: %v", err)
	}
	p.RequiredGitHubChecks[0], p.RequiredGitHubChecks[2] = p.RequiredGitHubChecks[2], p.RequiredGitHubChecks[0]
	reordered, _ := PolicyDigest(p)
	if d != reordered {
		t.Fatal("provider check order changed digest")
	}
	if Evaluate(p, packet, now).Decision != "blocked" {
		t.Fatal("provider policy drift accepted old packet")
	}
	for _, checks := range [][]GitHubCheck{{{Name: "test", AppID: 0}}, {{Name: "test", AppID: -1}}, {{Name: "", AppID: 1}}, {{Name: "test\x00", AppID: 1}}, {{Name: "test", AppID: 1}, {Name: "test", AppID: 1}}, make([]GitHubCheck, 101)} {
		p.RequiredGitHubChecks = checks
		if _, err := PolicyDigest(p); err == nil {
			t.Fatalf("invalid provider requirements accepted: %+v", checks)
		}
	}
}

func TestGitHubReviewerPolicy(t *testing.T) {
	p, packet, now := fixture()
	legacy, _ := PolicyDigest(p)
	p.RequiredGitHubReviewers = []int64{}
	empty, _ := PolicyDigest(p)
	if empty != legacy {
		t.Fatal("empty reviewers changed legacy digest")
	}
	p.RequiredGitHubReviewers = []int64{2, 1}
	before := append([]int64(nil), p.RequiredGitHubReviewers...)
	digest, err := PolicyDigest(p)
	if err != nil || digest == legacy || !reflect.DeepEqual(before, p.RequiredGitHubReviewers) {
		t.Fatalf("reviewer digest: %v", err)
	}
	p.RequiredGitHubReviewers = []int64{1, 2}
	reordered, _ := PolicyDigest(p)
	if digest != reordered {
		t.Fatal("reviewer set order changed digest")
	}
	if Evaluate(p, packet, now).Decision != "blocked" {
		t.Fatal("reviewer policy drift accepted")
	}
	for _, ids := range [][]int64{{0}, {-1}, {1, 1}, make([]int64, 101)} {
		p.RequiredGitHubReviewers = ids
		if _, err := PolicyDigest(p); err == nil {
			t.Fatalf("invalid reviewer policy accepted: %v", ids)
		}
	}
}
