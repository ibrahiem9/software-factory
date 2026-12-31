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

type protectionReaderFunc struct {
	snapshotFunc
	read func(context.Context, string, string) (gitprovider.BranchProtection, error)
}

func (f protectionReaderFunc) ReadBranchProtection(ctx context.Context, repo, ref string) (gitprovider.BranchProtection, error) {
	return f.read(ctx, repo, ref)
}

// Do not embed snapshotFunc: that would inadvertently supply the missing reader.
type noProtectionReader struct {
	gitprovider.PRSnapshotReader
	gitprovider.CheckRunReader
	gitprovider.PRReviewReader
	gitprovider.GitCommitReader
	gitprovider.ReviewProtectionReader
}

func TestLiveBranchProtectionHTTP(t *testing.T) {
	for _, mode := range []string{"pass", "absent", "not-strict", "wrong-app", "any-app", "missing-check", "duplicate", "duplicate-unconfigured", "wrong-repository", "wrong-ref", "retargeted", "head-moves", "base-moves", "ref-moves", "ref-moves-into-target", "outage", "missing-reader", "no-check-rules", "base-not-allowed", "human-review", "request-changes", "archive-blocked", "policy-drift", "fleet-stop"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			basePolicy(s)
			if mode == "no-check-rules" {
				s.Policy.RequiredGitHubChecks = nil
			}
			if mode == "base-not-allowed" {
				s.Policy.AllowedBases = nil
			}
			// Both branch names are allowed so movement cannot be hidden by scope rejection.
			s.Policy.AllowedBases = append(s.Policy.AllowedBases, reviewpolicy.BaseBranchRule{Repository: "org/repo", BaseRef: "release/1"})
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
			protectionCalls, snapshotCalls := 0, 0
			snapshot := snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
				snapshotCalls++
				out := gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: p.Target.BaseSHA, BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}
				if mode == "retargeted" || (mode == "ref-moves-into-target" && protectionCalls == 0) {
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
			provider := protectionReaderFunc{snapshotFunc: snapshot, read: func(ctx context.Context, repo, ref string) (gitprovider.BranchProtection, error) {
				protectionCalls++
				if snapshotCalls != 1 {
					t.Errorf("protection not collected between PR snapshots: %d", snapshotCalls)
				}
				if repo != "org/repo" || (ref != "main" && ref != "release/1") {
					t.Errorf("wrong requested identity: %s %s", repo, ref)
				}
				got, _ := snapshot.ReadBranchProtection(ctx, repo, ref)
				switch mode {
				case "outage":
					return got, errors.New("provider unavailable")
				case "absent":
					got.Strict = false
					got.Checks = []gitprovider.ProtectedCheck{}
				case "not-strict":
					got.Strict = false
				case "wrong-app":
					got.Checks[0].AppID = 2
				case "any-app":
					got.Checks[0].AppID = 0
				case "missing-check":
					got.Checks = []gitprovider.ProtectedCheck{}
				case "duplicate":
					got.Checks = append(got.Checks, got.Checks[0])
				case "duplicate-unconfigured":
					got.Checks = append(got.Checks, gitprovider.ProtectedCheck{Name: "other", AppID: 2}, gitprovider.ProtectedCheck{Name: "other", AppID: 3})
				case "wrong-repository":
					got.Repository = "other/repo"
				case "wrong-ref":
					got.BaseRef = "release/1"
				}
				return got, nil
			}}
			s.Provider = provider
			if mode == "missing-reader" {
				s.Provider = noProtectionReader{snapshot, snapshot, snapshot, snapshot, snapshot}
			}
			w := baseHTTP(s, run, id, "GET", "/live", nil)
			if mode == "outage" || mode == "missing-reader" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "provider_branch_protection") {
					t.Fatalf("unavailable: %d %s", w.Code, w.Body)
				}
				return
			}
			out := decodeBaseLive(t, w)
			skipped := mode == "no-check-rules" || mode == "base-not-allowed"
			if protectionCalls != 1 && !skipped || skipped && protectionCalls != 0 || snapshotCalls != 2 {
				t.Fatalf("reads: protection=%d snapshot=%d", protectionCalls, snapshotCalls)
			}
			gate := mode == "pass" || mode == "retargeted" || mode == "human-review" || mode == "request-changes" || mode == "archive-blocked" || mode == "policy-drift" || mode == "fleet-stop"
			want := "blocked"
			switch mode {
			case "pass", "fleet-stop":
				want = "evidence_passed"
			case "human-review":
				want = "human_review"
			case "request-changes":
				want = "changes_requested"
			}
			if out.ProviderBranchProtectionPassed != gate || out.Preflight.Decision != want || (out.ProviderBranchProtection == nil) != skipped {
				t.Fatalf("protection result: %+v", out)
			}
			if !gate && !strings.Contains(strings.Join(out.Preflight.Reasons, " "), "protection") {
				t.Fatalf("no protection failure reason: %+v", out.Preflight)
			}
			moving := mode == "head-moves" || mode == "base-moves" || mode == "ref-moves" || mode == "ref-moves-into-target"
			if !moving && mode != "no-check-rules" && (!out.ProviderChecksPassed || !out.ProviderReviewsPassed || !out.ProviderMergeChecksPassed) {
				t.Fatalf("independent provider gates changed: %+v", out)
			}
			if mode == "ref-moves-into-target" && (out.Snapshot.BaseRef != p.Target.BaseRef || out.IdentityMatches) {
				t.Fatalf("fixture did not move into target: %+v", out)
			}
			if mode != "archive-blocked" && mode != "human-review" && mode != "request-changes" && out.Record.Recorded.Decision != "evidence_passed" {
				t.Fatalf("historical verdict changed: %+v", out.Record)
			}
			assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM capability_grants`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
		})
	}
}

func TestLiveReevaluatesAfterBranchProtectionHTTP(t *testing.T) {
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
	s.Provider = protectionReaderFunc{snapshotFunc: snapshot, read: func(ctx context.Context, repo, ref string) (gitprovider.BranchProtection, error) {
		time.Sleep(2100 * time.Millisecond)
		return snapshot.ReadBranchProtection(ctx, repo, ref)
	}}
	out := decodeBaseLive(t, baseHTTP(s, run, id, "GET", "/live", nil))
	if !out.ProviderBranchProtectionPassed || !out.ProviderMergeCommitPassed || out.ProviderChecksPassed || out.ProviderMergeChecksPassed || out.ProviderReviewsPassed || out.Record.Current.Decision != "blocked" || out.Record.Recorded.Decision != "evidence_passed" || out.Preflight.Decision != "blocked" {
		t.Fatalf("expired while reading protection: %+v", out)
	}
}

var _ gitprovider.PRSnapshotReader = protectionReaderFunc{}
