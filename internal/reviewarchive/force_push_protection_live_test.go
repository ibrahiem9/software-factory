package reviewarchive_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

type forcePushProtectionReaderFunc struct {
	snapshotFunc
	read func(context.Context, string, string) (gitprovider.ForcePushProtection, error)
}

func (f forcePushProtectionReaderFunc) ReadForcePushProtection(ctx context.Context, repo, ref string) (gitprovider.ForcePushProtection, error) {
	return f.read(ctx, repo, ref)
}

type noForcePushProtectionReader struct {
	gitprovider.PRSnapshotReader
	gitprovider.CheckRunReader
	gitprovider.PRReviewReader
	gitprovider.GitCommitReader
	gitprovider.BranchProtectionReader
	gitprovider.ReviewProtectionReader
	gitprovider.AdminProtectionReader
}

func TestLiveForcePushProtectionHTTP(t *testing.T) {
	for _, mode := range []string{"pass", "enabled", "unknown", "closed", "draft", "merged", "wrong-repository", "wrong-ref", "outage", "missing-reader", "no-review-rules", "no-check-rules", "base-not-allowed", "disallowed-moves-into-target", "retargeted", "head-moves", "base-moves", "ref-moves", "moves-into-target", "human-review", "request-changes", "archive-blocked", "policy-drift", "fleet-stop"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			basePolicy(s)
			s.Policy.AllowedBases = append(s.Policy.AllowedBases, reviewpolicy.BaseBranchRule{Repository: "org/repo", BaseRef: "release/1"})
			if mode == "no-review-rules" {
				s.Policy.RequiredGitHubReviewers = nil
			}
			if mode == "no-check-rules" {
				s.Policy.RequiredGitHubChecks = nil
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
				if mode == "disallowed-moves-into-target" && snapshotCalls == 1 {
					out.BaseRef = "forbidden"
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
				switch mode {
				case "closed":
					out.State = "closed"
				case "draft":
					out.Draft = true
				case "merged":
					out.Merged = true
				}
				return out, nil
			})
			s.Provider = forcePushProtectionReaderFunc{snapshotFunc: snapshot, read: func(ctx context.Context, repo, ref string) (gitprovider.ForcePushProtection, error) {
				protectionCalls++
				if snapshotCalls != 1 || repo != "org/repo" || (ref != "main" && ref != "release/1") {
					t.Errorf("wrong read: %d %s %s", snapshotCalls, repo, ref)
				}
				got, _ := snapshot.ReadForcePushProtection(ctx, repo, ref)
				switch mode {
				case "outage":
					return got, errors.New("provider unavailable")
				case "unknown":
					got.Enabled = nil
				case "enabled":
					enabled := true
					got.Enabled = &enabled
				case "wrong-repository":
					got.Repository = "other/repo"
				case "wrong-ref":
					got.BaseRef = "release/1"
				}
				return got, nil
			}}
			if mode == "missing-reader" {
				s.Provider = noForcePushProtectionReader{snapshot, snapshot, snapshot, snapshot, snapshot, snapshot, snapshot}
			}
			w := baseHTTP(s, run, id, "GET", "/live", nil)
			if mode == "outage" || mode == "missing-reader" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "provider_force_push_protection") {
					t.Fatalf("unavailable: %d %s", w.Code, w.Body)
				}
				return
			}
			out := decodeBaseLive(t, w)
			skipped := mode == "base-not-allowed" || mode == "disallowed-moves-into-target"
			if (skipped && protectionCalls != 0) || (!skipped && protectionCalls != 1) || snapshotCalls != 2 {
				t.Fatalf("reads: snapshot=%d protection=%d", snapshotCalls, protectionCalls)
			}
			gate := mode == "no-review-rules" || mode == "no-check-rules" || mode == "pass" || mode == "retargeted" || mode == "human-review" || mode == "request-changes" || mode == "archive-blocked" || mode == "policy-drift" || mode == "fleet-stop"
			want := "blocked"
			switch mode {
			case "pass", "fleet-stop":
				want = "evidence_passed"
			case "human-review":
				want = "human_review"
			case "request-changes":
				want = "changes_requested"
			}
			if out.ProviderForcePushProtectionPassed != gate || out.Preflight.Decision != want || (out.ProviderForcePushProtection == nil) != skipped {
				t.Fatalf("force-push protection result: %+v", out)
			}
			if !gate && !strings.Contains(strings.Join(out.Preflight.Reasons, " "), "force-push protection") {
				t.Fatalf("no reason: %+v", out.Preflight)
			}
			if mode == "enabled" || mode == "wrong-repository" || mode == "wrong-ref" {
				if !out.ProviderBranchProtectionPassed || !out.ProviderReviewProtectionPassed || !out.ProviderChecksPassed || !out.ProviderReviewsPassed || !out.ProviderMergeChecksPassed {
					t.Fatalf("independent gates changed: %+v", out)
				}
			}
			if (mode == "moves-into-target" || mode == "disallowed-moves-into-target") && (out.Snapshot.BaseRef != p.Target.BaseRef || out.IdentityMatches) {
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

func TestLiveReevaluatesAfterForcePushProtectionHTTP(t *testing.T) {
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
	s.Provider = forcePushProtectionReaderFunc{snapshotFunc: snapshot, read: func(ctx context.Context, repo, ref string) (gitprovider.ForcePushProtection, error) {
		time.Sleep(2100 * time.Millisecond)
		return snapshot.ReadForcePushProtection(ctx, repo, ref)
	}}
	out := decodeBaseLive(t, baseHTTP(s, run, id, "GET", "/live", nil))
	if !out.ProviderForcePushProtectionPassed || out.Record.Recorded.Decision != "evidence_passed" || out.Record.Current.Decision != "blocked" || out.ProviderChecksPassed || out.ProviderMergeChecksPassed || out.ProviderReviewsPassed || out.Preflight.Decision != "blocked" {
		t.Fatalf("expiry: %+v", out)
	}
}

func TestLiveForcePushProtectionProviderHTTP(t *testing.T) {
	for _, mode := range []string{"disabled", "enabled", "not-found", "missing", "null", "duplicate", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			basePolicy(s)
			p := boundPacket(s.Policy, run)
			id := uuid.New()
			if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 200 {
				t.Fatalf("submit: %d %s", w.Code, w.Body)
			}
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/org/repo/branches/main/protection" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				status, body := 200, `{"allow_force_pushes":{"enabled":false},"url":"https://private.invalid"}`
				switch mode {
				case "enabled":
					body = `{"allow_force_pushes":{"enabled":true}}`
				case "not-found":
					status, body = 404, `{"message":"private"}`
				case "missing":
					body = `{}`
				case "null":
					body = `{"allow_force_pushes":{"enabled":null}}`
				case "duplicate":
					body = `{"allow_force_pushes":{"enabled":false,"enabled":true}}`
				case "unavailable":
					status, body = 503, `{"message":"private"}`
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
			}))
			defer provider.Close()
			snapshot := snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
				return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: p.Target.BaseSHA, BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
			})
			s.Provider = forcePushProtectionReaderFunc{snapshotFunc: snapshot, read: gitprovider.NewGitHub(provider.URL, "read-secret", nil).ReadForcePushProtection}
			w := baseHTTP(s, run, id, "GET", "/live", nil)
			if strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "read-secret") {
				t.Fatalf("provider data leaked: %s", w.Body)
			}
			if mode == "null" || mode == "duplicate" || mode == "unavailable" {
				if w.Code != 503 {
					t.Fatalf("expected unavailable: %d %s", w.Code, w.Body)
				}
				return
			}
			out := decodeBaseLive(t, w)
			want := "blocked"
			if mode == "disabled" {
				want = "evidence_passed"
			}
			if out.ProviderForcePushProtectionPassed != (mode == "disabled") || out.Preflight.Decision != want {
				t.Fatalf("provider configuration gate: %+v", out)
			}
		})
	}
}
