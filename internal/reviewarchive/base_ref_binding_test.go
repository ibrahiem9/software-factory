package reviewarchive_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewarchive"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

func setPacketBaseRef(p *reviewpolicy.Packet, ref string) {
	p.Target.BaseRef = ref
	p.Review.Target = p.Target
	for i := range p.Checks {
		p.Checks[i].Target = p.Target
	}
}

func baseRefPolicy(s *reviewarchive.Service) {
	basePolicy(s)
	s.Policy.AllowedBases = append(s.Policy.AllowedBases, reviewpolicy.BaseBranchRule{Repository: "org/repo", BaseRef: "release/1"})
}

// Both bases intentionally share a commit: SHA binding alone cannot reject a retarget.
func baseRefProvider(before, after string) gitprovider.PRSnapshotReader {
	calls := 0
	return snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
		calls++
		ref := before
		if calls > 1 {
			ref = after
		}
		return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("c", 40), BaseRef: ref, State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
	})
}

func TestLiveArchivedBaseRefBindingHTTP(t *testing.T) {
	for _, mode := range []string{"bound", "missing", "missing-sha", "retargeted", "case-mismatch", "moves-away", "moves-into-target", "check-missing", "check-other", "review-missing", "review-other", "human-review", "request-changes", "fleet-stop"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			baseRefPolicy(s)
			p := boundPacket(s.Policy, run)
			switch mode {
			case "missing":
				setPacketBaseRef(&p, "")
			case "missing-sha":
				setPacketBase(&p, "")
			case "case-mismatch":
				setPacketBaseRef(&p, "Main")
			case "check-missing":
				p.Checks[0].Target.BaseRef = ""
			case "check-other":
				p.Checks[0].Target.BaseRef = "release/1"
			case "review-missing":
				p.Review.Target.BaseRef = ""
			case "review-other":
				p.Review.Target.BaseRef = "release/1"
			case "human-review":
				p.Risk = "security"
			case "request-changes":
				p.Review.Decision = "request_changes"
			}
			id := uuid.New()
			if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 200 {
				t.Fatalf("submit: %d %s", w.Code, w.Body)
			}
			ordinary := baseHTTP(s, run, id, "GET", "", nil)
			if ordinary.Code != 200 {
				t.Fatalf("archive: %d %s", ordinary.Code, ordinary.Body)
			}
			if mode == "missing" {
				var archived reviewarchive.Record
				if err := json.Unmarshal(ordinary.Body.Bytes(), &archived); err != nil {
					t.Fatal(err)
				}
				encoded, err := json.Marshal(archived.Packet)
				if err != nil || strings.Contains(string(encoded), `"base_ref"`) {
					t.Fatalf("SHA-only historical packet gained a base ref: %s, %v", encoded, err)
				}
			}
			before, after := "main", "main"
			switch mode {
			case "retargeted":
				before, after = "release/1", "release/1"
			case "moves-away":
				after = "release/1"
			case "moves-into-target":
				before = "release/1"
			}
			s.Provider = baseRefProvider(before, after)
			if mode == "fleet-stop" {
				if _, err := s.DB.Exec(`UPDATE fleet_safety SET stopped=true,status='stopping',epoch=epoch+1`); err != nil {
					t.Fatal(err)
				}
			}
			out := decodeBaseLive(t, baseHTTP(s, run, id, "GET", "/live", nil))
			matches := mode != "missing" && mode != "retargeted" && mode != "case-mismatch" && mode != "moves-away" && mode != "moves-into-target"
			want := "evidence_passed"
			switch mode {
			case "missing", "missing-sha", "retargeted", "case-mismatch", "moves-away", "moves-into-target", "check-missing", "check-other", "review-missing", "review-other":
				want = "blocked"
			case "human-review":
				want = "human_review"
			case "request-changes":
				want = "changes_requested"
			}
			if out.EvidenceBaseRefMatches != matches || out.Preflight.Decision != want || out.Record.Packet.Target.BaseRef != p.Target.BaseRef {
				t.Fatalf("base ref binding: %+v", out)
			}
			if mode == "moves-into-target" && (out.Snapshot.BaseRef != p.Target.BaseRef || out.IdentityMatches) {
				t.Fatalf("fixture did not move into target branch: %+v", out)
			}
			if before == after && ((out.EvidenceBaseMatches != (mode != "missing-sha")) || !out.IdentityMatches || !out.BaseAllowed || !out.ProviderMergeabilityPassed || !out.ProviderMergeCommitPassed || !out.ProviderMergeChecksPassed || !out.ProviderChecksPassed || !out.ProviderReviewsPassed) {
				t.Fatalf("independent passing gates changed: %+v", out)
			}
			if !matches && !strings.Contains(strings.Join(out.Preflight.Reasons, " "), "branch") {
				t.Fatalf("missing branch binding reason: %+v", out.Preflight)
			}
			if mode == "missing" || mode == "retargeted" || mode == "case-mismatch" {
				if out.Record.Recorded.Decision != "evidence_passed" || out.Record.Current.Decision != "evidence_passed" {
					t.Fatalf("live gate changed archive verdict: %+v", out.Record)
				}
			}
			assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM capability_grants`, 0)
		})
	}
}

func TestArchivedRetargetRequiresNewSubmissionHTTP(t *testing.T) {
	s, run := service(t)
	baseRefPolicy(s)
	p := boundPacket(s.Policy, run)
	id := uuid.New()
	if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 200 {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	s.Provider = baseRefProvider("release/1", "release/1")
	old := decodeBaseLive(t, baseHTTP(s, run, id, "GET", "/live", nil))
	if old.EvidenceBaseRefMatches || !old.EvidenceBaseMatches || !old.ProviderMergeChecksPassed || !old.BaseAllowed || old.Preflight.Decision != "blocked" {
		t.Fatalf("retarget reused evidence: %+v", old)
	}
	oldDigest := old.Record.Recorded.PacketSHA256
	setPacketBaseRef(&p, "release/1")
	if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 409 {
		t.Fatalf("changed branch replay: %d %s", w.Code, w.Body)
	}
	newID := uuid.New()
	if w := baseHTTP(s, run, newID, "POST", "", marshal(t, p)); w.Code != 200 {
		t.Fatalf("fresh submission: %d %s", w.Code, w.Body)
	}
	fresh := decodeBaseLive(t, baseHTTP(s, run, newID, "GET", "/live", nil))
	if !fresh.EvidenceBaseRefMatches || fresh.Preflight.Decision != "evidence_passed" || fresh.Record.Recorded.PacketSHA256 == oldDigest {
		t.Fatalf("new branch not bound: %+v", fresh)
	}
	ordinary := baseHTTP(s, run, id, "GET", "", nil)
	var archived reviewarchive.Record
	if ordinary.Code != 200 || json.Unmarshal(ordinary.Body.Bytes(), &archived) != nil {
		t.Fatalf("historical archive: %d %s", ordinary.Code, ordinary.Body)
	}
	if archived.Packet.Target.BaseRef != "main" || archived.Recorded.PacketSHA256 != oldDigest || archived.Recorded.Decision != "evidence_passed" || archived.Current.Decision != "evidence_passed" {
		t.Fatalf("old archive mutated: %+v", archived)
	}
	assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 2)
	assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 2)
	assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
	assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
}

func TestArchiveRejectsMalformedBaseRefHTTP(t *testing.T) {
	s, run := service(t)
	for _, ref := range []string{" main", "main ", "a..b", "a@{b", "a.lock", ".main", "a/", "/a", "a//b", "@", "-main", "a~b", "a^b", "a:b", "a?b", "a*b", "a[b", `a\b`, "main\n"} {
		p := boundPacket(s.Policy, run)
		setPacketBaseRef(&p, ref)
		if w := baseHTTP(s, run, uuid.New(), "POST", "", marshal(t, p)); w.Code != 400 {
			t.Fatalf("branch %q: %d %s", ref, w.Code, w.Body)
		}
	}
	assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 0)
	assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 0)
}
