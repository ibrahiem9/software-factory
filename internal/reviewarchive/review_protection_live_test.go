package reviewarchive_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

type reviewProtectionReaderFunc struct {
	snapshotFunc
	read    func(context.Context, string, string) (gitprovider.ReviewProtection, error)
	reviews func(context.Context, string, int) ([]gitprovider.PRReview, error)
}

func (f reviewProtectionReaderFunc) ReadReviewProtection(ctx context.Context, repo, ref string) (gitprovider.ReviewProtection, error) {
	return f.read(ctx, repo, ref)
}
func (f reviewProtectionReaderFunc) ReadPRReviews(ctx context.Context, repo string, pr int) ([]gitprovider.PRReview, error) {
	if f.reviews != nil {
		return f.reviews(ctx, repo, pr)
	}
	return f.snapshotFunc.ReadPRReviews(ctx, repo, pr)
}

type noReviewProtectionReader struct {
	gitprovider.PRSnapshotReader
	gitprovider.CheckRunReader
	gitprovider.PRReviewReader
	gitprovider.GitCommitReader
	gitprovider.BranchProtectionReader
}

func TestLiveReviewProtectionHTTP(t *testing.T) {
	for _, mode := range []string{"pass", "bypass-user", "bypass-team", "bypass-app", "bypass-unknown", "count-two", "missing-approval", "absent", "no-stale-dismissal", "no-last-push", "code-owners", "count-uncovered", "count-negative", "count-oversized", "wrong-repository", "wrong-ref", "outage", "missing-reader", "no-review-rules", "base-not-allowed", "retargeted", "head-moves", "base-moves", "ref-moves", "moves-into-target", "human-review", "request-changes", "archive-blocked", "policy-drift", "fleet-stop"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			basePolicy(s)
			if mode == "count-two" {
				s.Policy.RequiredGitHubReviewers = []int64{11, 12}
			}
			s.Policy.AllowedBases = append(s.Policy.AllowedBases, reviewpolicy.BaseBranchRule{Repository: "org/repo", BaseRef: "release/1"})
			if mode == "no-review-rules" {
				s.Policy.RequiredGitHubReviewers = nil
			}
			if mode == "base-not-allowed" {
				s.Policy.AllowedBases = nil
			}
			p := boundPacket(s.Policy, run)
			switch mode {
			case "human-review":
				p.Risk = "security"
			case "request-changes":
				p.Review.Decision = "request_changes"
			case "archive-blocked":
				p.Checks[0].Status = "failed"
			}
			id := uuid.New()
			if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 200 {
				t.Fatalf("submit: %d %s", w.Code, w.Body)
			}
			if mode == "policy-drift" {
				s.Policy.MinimumConfidence = .99
			}
			if mode == "fleet-stop" {
				if _, err := s.DB.Exec(`UPDATE fleet_safety SET stopped=true,status='stopping',epoch=epoch+1`); err != nil {
					t.Fatal(err)
				}
			}
			snapshotCalls, protectionCalls := 0, 0
			snapshot := snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
				snapshotCalls++
				out := gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: p.Target.BaseSHA, BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}
				if mode == "retargeted" || (mode == "moves-into-target" && protectionCalls == 0) {
					out.BaseRef = "release/1"
				}
				if protectionCalls > 0 {
					switch mode {
					case "head-moves":
						out.HeadSHA = strings.Repeat("b", 40)
					case "base-moves":
						out.BaseSHA = strings.Repeat("d", 40)
					case "ref-moves":
						out.BaseRef = "release/1"
					}
				}
				return out, nil
			})
			s.Provider = reviewProtectionReaderFunc{snapshotFunc: snapshot, reviews: func(ctx context.Context, repo string, pr int) ([]gitprovider.PRReview, error) {
				got, err := snapshot.ReadPRReviews(ctx, repo, pr)
				if mode == "count-two" {
					other := got[0]
					other.UserID = 12
					other.ID = 8
					got = append(got, other)
				}
				if mode == "missing-approval" {
					got = nil
				}
				return got, err
			}, read: func(ctx context.Context, repo, ref string) (gitprovider.ReviewProtection, error) {
				protectionCalls++
				if snapshotCalls != 1 || repo != "org/repo" || (ref != "main" && ref != "release/1") {
					t.Errorf("wrong read: %d %s %s", snapshotCalls, repo, ref)
				}
				got, _ := snapshot.ReadReviewProtection(ctx, repo, ref)
				switch mode {
				case "bypass-user":
					got.BypassAllowances.Users = 1
				case "bypass-team":
					got.BypassAllowances.Teams = 1
				case "bypass-app":
					got.BypassAllowances.Apps = 1
				case "bypass-unknown":
					got.BypassAllowances = nil
				case "outage":
					return got, errors.New("provider unavailable")
				case "absent":
					got.RequiredApprovingReviewCount = 0
				case "no-stale-dismissal":
					got.DismissStaleReviews = false
				case "no-last-push":
					got.RequireLastPushApproval = false
				case "code-owners":
					got.RequireCodeOwnerReviews = true
				case "count-two":
					got.RequiredApprovingReviewCount = 2
				case "count-uncovered":
					got.RequiredApprovingReviewCount = 2
				case "count-negative":
					got.RequiredApprovingReviewCount = -1
				case "count-oversized":
					got.RequiredApprovingReviewCount = 7
				case "wrong-repository":
					got.Repository = "other/repo"
				case "wrong-ref":
					got.BaseRef = "release/1"
				}
				return got, nil
			}}
			if mode == "missing-reader" {
				s.Provider = noReviewProtectionReader{snapshot, snapshot, snapshot, snapshot, snapshot}
			}
			w := baseHTTP(s, run, id, "GET", "/live", nil)
			if mode == "outage" || mode == "missing-reader" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "provider_review_protection") {
					t.Fatalf("unavailable: %d %s", w.Code, w.Body)
				}
				return
			}
			out := decodeBaseLive(t, w)
			skipped := mode == "no-review-rules" || mode == "base-not-allowed"
			if (skipped && protectionCalls != 0) || (!skipped && protectionCalls != 1) || snapshotCalls != 2 {
				t.Fatalf("reads: snapshot=%d protection=%d", snapshotCalls, protectionCalls)
			}
			bypass := strings.HasPrefix(mode, "bypass-")
			gate := bypass || mode == "count-two" || mode == "missing-approval" || mode == "pass" || mode == "retargeted" || mode == "human-review" || mode == "request-changes" || mode == "archive-blocked" || mode == "policy-drift" || mode == "fleet-stop"
			want := "blocked"
			switch mode {
			case "pass", "count-two", "fleet-stop":
				want = "evidence_passed"
			case "human-review":
				want = "human_review"
			case "request-changes":
				want = "changes_requested"
			}
			if out.ProviderReviewProtectionPassed != gate || out.Preflight.Decision != want || (out.ProviderReviewProtection == nil) != skipped {
				t.Fatalf("review protection result: %+v", out)
			}
			bypassGate := !skipped && mode != "wrong-repository" && mode != "wrong-ref" && mode != "head-moves" && mode != "base-moves" && mode != "ref-moves" && mode != "moves-into-target" && !bypass
			if out.ProviderReviewBypassProtectionPassed != bypassGate {
				t.Fatalf("bypass gate: %+v", out)
			}
			if bypass && (!out.ProviderReviewProtectionPassed || !out.ProviderAdminProtectionPassed || !out.ProviderBranchProtectionPassed || !out.ProviderReviewsPassed || !out.ProviderChecksPassed || !out.ProviderMergeChecksPassed || !strings.Contains(strings.Join(out.Preflight.Reasons, " "), "bypass allowances")) {
				t.Fatalf("bypass should independently block: %+v", out)
			}
			if !gate && !strings.Contains(strings.Join(out.Preflight.Reasons, " "), "review protection") {
				t.Fatalf("no reason: %+v", out.Preflight)
			}
			if mode == "moves-into-target" && (out.Snapshot.BaseRef != p.Target.BaseRef || out.IdentityMatches) {
				t.Fatalf("fixture did not move into target: %+v", out)
			}
			if mode != "archive-blocked" && mode != "human-review" && mode != "request-changes" && out.Record.Recorded.Decision != "evidence_passed" {
				t.Fatalf("historical verdict: %+v", out.Record)
			}
			assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM capability_grants`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
		})
	}
}

func TestLiveReevaluatesAfterReviewProtectionHTTP(t *testing.T) {
	s, run := service(t)
	basePolicy(s)
	s.Policy.MaxEvidenceAge = 2 * time.Second
	p := boundPacket(s.Policy, run)
	now := time.Now().UTC()
	p.Review.ObservedAt = now
	for i := range p.Checks {
		p.Checks[i].ObservedAt = now
	}
	id := uuid.New()
	if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 200 {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	snapshot := snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
		return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: p.Target.BaseSHA, BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
	})
	s.Provider = reviewProtectionReaderFunc{snapshotFunc: snapshot, read: func(ctx context.Context, repo, ref string) (gitprovider.ReviewProtection, error) {
		time.Sleep(2100 * time.Millisecond)
		return snapshot.ReadReviewProtection(ctx, repo, ref)
	}}
	out := decodeBaseLive(t, baseHTTP(s, run, id, "GET", "/live", nil))
	if !out.ProviderReviewBypassProtectionPassed || !out.ProviderReviewProtectionPassed || out.Record.Recorded.Decision != "evidence_passed" || out.Record.Current.Decision != "blocked" || out.ProviderChecksPassed || out.ProviderMergeChecksPassed || out.ProviderReviewsPassed || out.Preflight.Decision != "blocked" {
		t.Fatalf("expiry: %+v", out)
	}
}
