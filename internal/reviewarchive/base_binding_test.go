package reviewarchive_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/reviewarchive"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

func setPacketBase(p *reviewpolicy.Packet, base string) {
	p.Target.BaseSHA = base
	p.Review.Target = p.Target
	for i := range p.Checks {
		p.Checks[i].Target = p.Target
	}
}
func boundPacket(policy reviewpolicy.Policy, run uuid.UUID) reviewpolicy.Packet {
	p := packet(policy, run)
	p.Target.BaseRef = "main"
	setPacketBase(&p, strings.Repeat("c", 40))
	return p
}
func basePolicy(s *reviewarchive.Service) {
	s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
	s.Policy.RequiredGitHubReviewers = []int64{11}
	s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
}
func baseProvider(base string, move bool) gitprovider.PRSnapshotReader {
	calls := 0
	snapshot := snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
		calls++
		observed := base
		if move && calls > 1 {
			observed = strings.Repeat("d", 40)
			if base == observed {
				observed = strings.Repeat("c", 40)
			}
		}
		return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: strings.Repeat("a", 40), BaseSHA: observed, BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
	})
	return commitReaderFunc{snapshotFunc: snapshot, read: func(context.Context, string, string) (gitprovider.GitCommit, error) {
		return gitprovider.GitCommit{SHA: strings.Repeat("e", 40), TreeSHA: strings.Repeat("f", 40), ParentSHAs: []string{base, strings.Repeat("a", 40)}}, nil
	}}
}
func baseHTTP(s *reviewarchive.Service, run, id uuid.UUID, method, suffix string, body []byte) *httptest.ResponseRecorder {
	h := (&orchestrator.Server{FactoryReview: reviewarchive.Handler{Service: s, Token: "operator"}}).Handler()
	req := httptest.NewRequest(method, "/factory/runs/"+run.String()+"/review-evidence/"+id.String()+suffix, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer operator")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}
func decodeBaseLive(t *testing.T, w *httptest.ResponseRecorder) reviewarchive.LiveInspection {
	t.Helper()
	if w.Code != 200 {
		t.Fatalf("live: %d %s", w.Code, w.Body)
	}
	var out reviewarchive.LiveInspection
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLiveArchivedBaseBindingHTTP(t *testing.T) {
	for _, mode := range []string{"bound", "legacy", "mismatch", "base-moves", "base-moves-to-target", "human-review", "request-changes", "check-base-mismatch", "review-base-mismatch", "fleet-stop"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			basePolicy(s)
			p := boundPacket(s.Policy, run)
			switch mode {
			case "legacy":
				p = packet(s.Policy, run)
			case "base-moves-to-target":
				setPacketBase(&p, strings.Repeat("d", 40))
			case "human-review":
				p.Risk = "security"
			case "request-changes":
				p.Review.Decision = "request_changes"
			case "check-base-mismatch":
				p.Checks[0].Target.BaseSHA = strings.Repeat("d", 40)
			case "review-base-mismatch":
				p.Review.Target.BaseSHA = strings.Repeat("d", 40)
			}
			id := uuid.New()
			if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 200 {
				t.Fatalf("submit: %d %s", w.Code, w.Body)
			}
			ordinary := baseHTTP(s, run, id, "GET", "", nil)
			if ordinary.Code != 200 {
				t.Fatalf("archive get: %d %s", ordinary.Code, ordinary.Body)
			}
			if mode == "legacy" && strings.Contains(ordinary.Body.String(), `"base_sha"`) {
				t.Fatal("legacy archive serialization changed")
			}
			base := strings.Repeat("c", 40)
			if mode == "mismatch" {
				base = strings.Repeat("d", 40)
			}
			s.Provider = baseProvider(base, (mode == "base-moves" || mode == "base-moves-to-target"))
			if mode == "fleet-stop" {
				if _, err := s.DB.Exec(`UPDATE fleet_safety SET stopped=true,status='stopping',epoch=epoch+1`); err != nil {
					t.Fatal(err)
				}
			}
			out := decodeBaseLive(t, baseHTTP(s, run, id, "GET", "/live", nil))
			matches := mode != "legacy" && mode != "mismatch" && mode != "base-moves" && mode != "base-moves-to-target"
			want := "evidence_passed"
			switch mode {
			case "legacy", "mismatch", "base-moves", "base-moves-to-target", "check-base-mismatch", "review-base-mismatch":
				want = "blocked"
			case "human-review":
				want = "human_review"
			case "request-changes":
				want = "changes_requested"
			}
			if out.EvidenceBaseMatches != matches || out.Preflight.Decision != want || out.Record.Packet.Target.BaseSHA != p.Target.BaseSHA {
				t.Fatalf("base binding: %+v", out)
			}
			if mode == "base-moves-to-target" && (out.Snapshot.BaseSHA != p.Target.BaseSHA || out.IdentityMatches) {
				t.Fatalf("fixture did not move into the recorded base: %+v", out)
			}
			if mode != "base-moves" && mode != "base-moves-to-target" && (!out.IdentityMatches || !out.BaseAllowed || !out.ProviderMergeCommitPassed || !out.ProviderMergeChecksPassed || !out.ProviderChecksPassed || !out.ProviderReviewsPassed) {
				t.Fatalf("independent gates changed: %+v", out)
			}
			if !matches && !strings.Contains(strings.Join(out.Preflight.Reasons, " "), "base") {
				t.Fatalf("missing base reason: %+v", out.Preflight)
			}
			if mode == "legacy" || mode == "mismatch" {
				if out.Record.Recorded.Decision != "evidence_passed" || out.Record.Current.Decision != "evidence_passed" {
					t.Fatalf("live gate rewrote historical/current archive verdict: %+v", out.Record)
				}
			}
			assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
		})
	}
}

func TestArchivedBaseAdvanceRequiresNewSubmissionHTTP(t *testing.T) {
	s, run := service(t)
	basePolicy(s)
	p := boundPacket(s.Policy, run)
	id := uuid.New()
	if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 200 {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	s.Provider = baseProvider(strings.Repeat("d", 40), false)
	old := decodeBaseLive(t, baseHTTP(s, run, id, "GET", "/live", nil))
	if old.EvidenceBaseMatches || !old.ProviderMergeChecksPassed || old.Preflight.Decision != "blocked" {
		t.Fatalf("advanced base reused evidence: %+v", old)
	}
	oldDigest := old.Record.Recorded.PacketSHA256
	setPacketBase(&p, strings.Repeat("d", 40))
	if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 409 {
		t.Fatalf("changed base replay: %d %s", w.Code, w.Body)
	}
	newID := uuid.New()
	if w := baseHTTP(s, run, newID, "POST", "", marshal(t, p)); w.Code != 200 {
		t.Fatalf("fresh submission: %d %s", w.Code, w.Body)
	}
	fresh := decodeBaseLive(t, baseHTTP(s, run, newID, "GET", "/live", nil))
	if !fresh.EvidenceBaseMatches || fresh.Preflight.Decision != "evidence_passed" || fresh.Record.Recorded.PacketSHA256 == oldDigest {
		t.Fatalf("new base not bound: %+v", fresh)
	}
	legacy := decodeBaseLive(t, baseHTTP(s, run, id, "GET", "/live", nil))
	if legacy.Record.Recorded.PacketSHA256 != oldDigest || legacy.Record.Packet.Target.BaseSHA != strings.Repeat("c", 40) || legacy.Preflight.Decision != "blocked" {
		t.Fatalf("old evidence mutated: %+v", legacy)
	}
	assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 2)
	assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 2)
	assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
	assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
}

func TestArchiveRejectsMalformedBaseHTTP(t *testing.T) {
	s, run := service(t)
	for _, base := range []string{"short", strings.Repeat("C", 40), strings.Repeat("0", 40), strings.Repeat("c", 64), strings.Repeat("z", 40)} {
		p := packet(s.Policy, run)
		setPacketBase(&p, base)
		if w := baseHTTP(s, run, uuid.New(), "POST", "", marshal(t, p)); w.Code != 400 {
			t.Fatalf("base %q: %d %s", base, w.Code, w.Body)
		}
	}
	assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 0)
	assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 0)
}
