package reviewarchive_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/reviewarchive"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

func TestLiveInspectionHTTP(t *testing.T) {
	s, run := service(t)
	s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
	s.Policy.RequiredGitHubReviewers = []int64{11}
	s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
	id := uuid.New()
	p := boundPacket(s.Policy, run)
	if _, err := s.Submit(context.Background(), run, id, p); err != nil {
		t.Fatal(err)
	}
	calls := 0
	mode := "valid"
	changed := false
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodGet {
			t.Errorf("unexpected mutation: %s", r.Method)
		}
		if strings.HasSuffix(r.URL.Path, "/branches/main/protection") {
			_, _ = w.Write([]byte(`{"allow_force_pushes":{"enabled":false}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/protection/enforce_admins") {
			_ = json.NewEncoder(w).Encode(map[string]any{"enabled": true})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/protection/required_pull_request_reviews") {
			_ = json.NewEncoder(w).Encode(map[string]any{"required_approving_review_count": 1, "dismiss_stale_reviews": true, "require_last_push_approval": true, "require_code_owner_reviews": false, "bypass_pull_request_allowances": map[string]any{"users": []any{}, "teams": []any{}, "apps": []any{}}})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/protection/required_status_checks") {
			_ = json.NewEncoder(w).Encode(map[string]any{"strict": true, "checks": []any{map[string]any{"context": "test", "app_id": 1}}})
			return
		}
		if r.URL.Path == "/repos/org/repo/commits/"+p.Target.HeadSHA+"/check-runs" {
			if mode == "checks-outage" {
				w.WriteHeader(503)
				return
			}
			if mode == "head-during-check" || mode == "base-during-check" || mode == "post-check-outage" {
				changed = true
			}
			check := map[string]any{"id": 1, "name": "test", "head_sha": p.Target.HeadSHA, "app": map[string]any{"id": 1}, "status": "completed", "conclusion": "success", "completed_at": time.Now().UTC().Add(-time.Minute)}
			switch mode {
			case "failed-check":
				check["conclusion"] = "failure"
			case "pending-check":
				check["status"] = "in_progress"
				check["conclusion"] = nil
				check["completed_at"] = nil
			case "wrong-producer":
				check["app"] = map[string]any{"id": 2}
			case "expired-check":
				check["completed_at"] = time.Now().UTC().Add(-s.Policy.MaxEvidenceAge)
			}
			checks := []any{check}
			if mode == "missing-check" {
				checks = []any{}
			}
			if mode == "duplicate-check" {
				duplicate := map[string]any{}
				for k, v := range check {
					duplicate[k] = v
				}
				duplicate["id"] = 2
				checks = append(checks, duplicate)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(checks), "check_runs": checks})
			return
		}
		if r.URL.Path == "/repos/org/repo/commits/"+strings.Repeat("e", 40)+"/check-runs" {
			check := map[string]any{"id": 2, "name": "test", "head_sha": strings.Repeat("e", 40), "app": map[string]any{"id": 1}, "status": "completed", "conclusion": "success", "completed_at": time.Now().UTC().Add(-time.Minute)}
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "check_runs": []any{check}})
			return
		}
		if r.URL.Path == "/repos/org/repo/git/commits/"+strings.Repeat("e", 40) {
			if mode == "commit-outage" {
				w.WriteHeader(503)
				return
			}
			if strings.Contains(mode, "during-commit") {
				changed = true
			}
			parents := []map[string]string{{"sha": strings.Repeat("c", 40)}, {"sha": p.Target.HeadSHA}}
			switch mode {
			case "wrong-base-parent":
				parents[0]["sha"] = strings.Repeat("d", 40)
			case "wrong-head-parent":
				parents[1]["sha"] = strings.Repeat("b", 40)
			case "reversed-parents":
				parents[0], parents[1] = parents[1], parents[0]
			case "single-parent":
				parents = parents[:1]
			case "no-parents":
				parents = []map[string]string{}
			case "octopus-parents":
				parents = append(parents, map[string]string{"sha": strings.Repeat("d", 40)})
			}
			data := map[string]any{"sha": strings.Repeat("e", 40), "tree": map[string]string{"sha": strings.Repeat("f", 40)}, "parents": parents, "message": "private message must not appear"}
			if mode == "malformed-tree" {
				data["tree"] = map[string]string{"sha": "bad"}
			}
			if mode == "wrong-commit-sha" {
				data["sha"] = strings.Repeat("d", 40)
			}
			_ = json.NewEncoder(w).Encode(data)
			return
		}
		if r.URL.Path == "/repos/org/repo/pulls/7/reviews" {
			if mode == "reviews-outage" {
				w.WriteHeader(503)
				return
			}
			if strings.Contains(mode, "during-review") {
				changed = true
			}
			review := map[string]any{"id": 7, "user": map[string]any{"id": 11}, "commit_id": p.Target.HeadSHA, "state": "APPROVED", "submitted_at": time.Now().UTC().Add(-time.Minute)}
			switch mode {
			case "rejected-review":
				review["state"] = "CHANGES_REQUESTED"
			case "dismissed-review":
				review["state"] = "DISMISSED"
			case "wrong-reviewer":
				review["user"] = map[string]any{"id": 12}
			case "old-review":
				review["commit_id"] = strings.Repeat("b", 40)
			case "expired-review":
				review["submitted_at"] = time.Now().UTC().Add(-s.Policy.MaxEvidenceAge)
			}
			reviews := []any{review}
			if mode == "missing-review" {
				reviews = []any{}
			}
			if mode == "duplicate-review" {
				other := map[string]any{}
				for k, v := range review {
					other[k] = v
				}
				other["id"] = 8
				reviews = append(reviews, other)
			}
			_ = json.NewEncoder(w).Encode(reviews)
			return
		}
		if r.Method != "GET" || r.URL.Path != "/repos/org/repo/pulls/7" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if mode == "outage" || (mode == "post-check-outage" && changed) {
			w.WriteHeader(503)
			return
		}
		head := p.Target.HeadSHA
		if mode == "moved" || ((mode == "head-during-check" || mode == "head-during-review" || mode == "head-during-commit") && changed) {
			head = strings.Repeat("b", 40)
		}
		state := "open"
		if mode == "closed" {
			state = "closed"
		}
		base := "main"
		if mode == "retargeted" {
			base = "release"
		}
		baseSHA := strings.Repeat("c", 40)
		if (mode == "base-during-check" || mode == "base-during-review" || mode == "base-during-commit") && changed {
			baseSHA = strings.Repeat("d", 40)
		}
		data := map[string]any{"number": 7, "state": state, "draft": mode == "draft", "merged": mode == "closed", "head": map[string]string{"sha": head}, "base": map[string]any{"sha": baseSHA, "ref": base, "repo": map[string]string{"full_name": "org/repo"}}, "mergeable": true, "merge_commit_sha": strings.Repeat("e", 40)}
		switch mode {
		case "conflicting":
			data["mergeable"] = false
		case "unknown-mergeability":
			data["mergeable"] = nil
		case "omitted-mergeability":
			delete(data, "mergeable")
		case "missing-merge-sha":
			delete(data, "merge_commit_sha")
		case "null-merge-sha":
			data["merge_commit_sha"] = nil
		case "bad-merge-sha":
			data["merge_commit_sha"] = "short"
		case "merge-conflict-during-review":
			if changed {
				data["mergeable"] = false
			}
		case "merge-computed-during-review":
			if !changed {
				data["mergeable"] = nil
			}
		case "merge-sha-during-review", "merge-sha-during-commit":
			if changed {
				data["merge_commit_sha"] = strings.Repeat("f", 40)
			}
		}
		_ = json.NewEncoder(w).Encode(data)
	}))
	defer provider.Close()
	s.Provider = gitprovider.NewGitHub(provider.URL, "read-secret", provider.Client())
	srv := &orchestrator.Server{FactoryReview: reviewarchive.Handler{Service: s, Token: "operator"}}
	path := "/factory/runs/" + run.String() + "/review-evidence/" + id.String() + "/live"
	request := func(path, token string) *httptest.ResponseRecorder {
		changed = false
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}
	if w := request(path, "wrong"); w.Code != 401 || calls != 0 {
		t.Fatalf("unauthorized code=%d calls=%d", w.Code, calls)
	}
	if w := request(path+"-unknown", "operator"); w.Code != 404 || calls != 0 {
		t.Fatalf("unknown code=%d calls=%d", w.Code, calls)
	}
	for _, m := range []string{"valid", "wrong-base-parent", "wrong-head-parent", "reversed-parents", "single-parent", "no-parents", "octopus-parents", "commit-outage", "malformed-tree", "wrong-commit-sha", "head-during-commit", "base-during-commit", "merge-sha-during-commit", "conflicting", "unknown-mergeability", "omitted-mergeability", "missing-merge-sha", "null-merge-sha", "bad-merge-sha", "merge-conflict-during-review", "merge-computed-during-review", "merge-sha-during-review", "moved", "closed", "draft", "retargeted", "outage", "checks-outage", "post-check-outage", "failed-check", "pending-check", "wrong-producer", "expired-check", "missing-check", "duplicate-check", "head-during-check", "base-during-check", "reviews-outage", "rejected-review", "dismissed-review", "wrong-reviewer", "old-review", "expired-review", "missing-review", "duplicate-review", "head-during-review", "base-during-review"} {
		mode = m
		w := request(path, "operator")
		if m == "commit-outage" || m == "malformed-tree" || m == "wrong-commit-sha" || m == "bad-merge-sha" || m == "outage" || m == "checks-outage" || m == "post-check-outage" || m == "reviews-outage" {
			if w.Code != 503 {
				t.Fatalf("outage: %d", w.Code)
			}
			continue
		}
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", m, w.Code, w.Body)
		}
		var out reviewarchive.LiveInspection
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		want := "blocked"
		if m == "valid" {
			want = "evidence_passed"
		}
		identity := m != "moved" && m != "closed" && m != "draft" && m != "head-during-check" && m != "base-during-check" && m != "head-during-review" && m != "base-during-review" && m != "head-during-commit" && m != "base-during-commit"
		checksPass := m != "failed-check" && m != "pending-check" && m != "wrong-producer" && m != "expired-check" && m != "missing-check" && m != "duplicate-check"
		reviewsPass := m != "rejected-review" && m != "dismissed-review" && m != "wrong-reviewer" && m != "old-review" && m != "expired-review" && m != "missing-review" && m != "duplicate-review"
		mergePass := identity && m != "conflicting" && m != "unknown-mergeability" && m != "omitted-mergeability" && m != "missing-merge-sha" && m != "null-merge-sha" && !strings.Contains(m, "merge-")
		commitPass := mergePass && m != "wrong-base-parent" && m != "wrong-head-parent" && m != "reversed-parents" && m != "single-parent" && m != "no-parents" && m != "octopus-parents"
		if strings.Contains(w.Body.String(), "private message") {
			t.Fatal("unsanitized commit in response")
		}
		if out.ProviderMergeChecksPassed != commitPass || out.ProviderMergeCommitPassed != commitPass || out.ProviderMergeabilityPassed != mergePass || out.ProviderReviewsPassed != reviewsPass || out.ProviderChecksPassed != checksPass || out.Preflight.Decision != want || out.IdentityMatches != identity || out.BaseAllowed != (m != "retargeted") || out.Record.Recorded.Decision != "evidence_passed" {
			t.Fatalf("%s: %+v", m, out)
		}
	}
	// Missing rules and rules for another repository fail closed on a matching head.
	mode = "valid"
	for _, rules := range [][]reviewpolicy.BaseBranchRule{nil, {{Repository: "other/repo", BaseRef: "main"}}} {
		s.Policy.AllowedBases = rules
		w := request(path, "operator")
		var out reviewarchive.LiveInspection
		if w.Code != 200 {
			t.Fatalf("base policy: %d", w.Code)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if !out.IdentityMatches || out.BaseAllowed || out.Preflight.Decision != "blocked" || out.Record.Recorded.Decision != "evidence_passed" {
			t.Fatalf("base scope bypass: %+v", out)
		}
	}
	s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
	// A matching head cannot waive a stricter active policy.
	mode = "valid"
	s.Policy.MinimumConfidence = .99
	w := request(path, "operator")
	var drift reviewarchive.LiveInspection
	if w.Code != 200 {
		t.Fatalf("policy drift: %d", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &drift); err != nil {
		t.Fatal(err)
	}
	if !drift.IdentityMatches || drift.Preflight.Decision != "blocked" {
		t.Fatalf("waived drift: %+v", drift)
	}
	s.Policy.MinimumConfidence = .9
	// Matching base cannot waive human review or a request for changes.
	for _, decision := range []string{"human_review", "changes_requested"} {
		pp := boundPacket(s.Policy, run)
		if decision == "human_review" {
			pp.Risk = "security"
		} else {
			pp.Review.Decision = "request_changes"
		}
		submission := uuid.New()
		if _, err := s.Submit(context.Background(), run, submission, pp); err != nil {
			t.Fatal(err)
		}
		alternate := strings.Replace(path, id.String(), submission.String(), 1)
		w := request(alternate, "operator")
		var out reviewarchive.LiveInspection
		if w.Code != 200 {
			t.Fatalf("verdict: %d", w.Code)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if !out.ProviderMergeChecksPassed || !out.ProviderMergeCommitPassed || !out.ProviderMergeabilityPassed || !out.BaseAllowed || !out.IdentityMatches || out.Preflight.Decision != decision {
			t.Fatalf("waived verdict: %+v", out)
		}
	}
	// Read-only inspection is available during stop; it must not persist or schedule.
	if _, err := s.DB.Exec(`UPDATE fleet_safety SET stopped=true,status='stopping',epoch=epoch+1`); err != nil {
		t.Fatal(err)
	}
	mode = "valid"
	if w := request(path, "operator"); w.Code != 200 {
		t.Fatalf("stopped read: %d", w.Code)
	}
	s.Provider = nil
	if w := request(path, "operator"); w.Code != 503 {
		t.Fatalf("disabled: %d", w.Code)
	}
	assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 3)
	assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 3)
	assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
	assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
}

func (f snapshotFunc) ReadBranchProtection(ctx context.Context, repo, ref string) (gitprovider.BranchProtection, error) {
	return gitprovider.BranchProtection{Repository: repo, BaseRef: ref, Strict: true, Checks: []gitprovider.ProtectedCheck{{Name: "test", AppID: 1}}}, nil
}

func (f snapshotFunc) ReadGitCommit(ctx context.Context, repo, sha string) (gitprovider.GitCommit, error) {
	return gitprovider.GitCommit{SHA: sha, TreeSHA: strings.Repeat("f", 40), ParentSHAs: []string{strings.Repeat("c", 40), strings.Repeat("a", 40)}}, nil
}

func (f snapshotFunc) ReadCheckRuns(ctx context.Context, repo, head string) ([]gitprovider.CheckRun, error) {
	completed := time.Now().UTC()
	return []gitprovider.CheckRun{{ID: 1, Name: "test", HeadSHA: head, AppID: 1, Status: "completed", Conclusion: "success", CompletedAt: &completed}}, nil
}

func (f snapshotFunc) ReadPRReviews(ctx context.Context, repo string, n int) ([]gitprovider.PRReview, error) {
	at := time.Now().UTC()
	return []gitprovider.PRReview{{ID: 7, UserID: 11, CommitSHA: strings.Repeat("a", 40), State: "APPROVED", SubmittedAt: &at}}, nil
}

type snapshotFunc func(context.Context, string, int) (gitprovider.PRSnapshot, error)

func (f snapshotFunc) ReadPRSnapshot(ctx context.Context, repo string, n int) (gitprovider.PRSnapshot, error) {
	return f(ctx, repo, n)
}

func TestLiveInspectionReevaluatesAfterProvider(t *testing.T) {
	s, run := service(t)
	s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
	s.Policy.RequiredGitHubReviewers = []int64{11}
	s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
	s.Policy.MaxEvidenceAge = 2 * time.Second
	p := boundPacket(s.Policy, run)
	observed := time.Now().UTC()
	p.Review.ObservedAt = observed
	for i := range p.Checks {
		p.Checks[i].ObservedAt = observed
	}
	id := uuid.New()
	if _, err := s.Submit(context.Background(), run, id, p); err != nil {
		t.Fatal(err)
	}
	s.Provider = snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
		time.Sleep(2100 * time.Millisecond)
		return gitprovider.PRSnapshot{Repository: p.Target.Repository, Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: strings.Repeat("c", 40), BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
	})
	out, err := s.InspectLive(context.Background(), run, id)
	if err != nil {
		t.Fatal(err)
	}
	if !out.IdentityMatches || out.Preflight.Decision != "blocked" || out.Record.Recorded.Decision != "evidence_passed" {
		t.Fatalf("expiry reused pass: %+v", out)
	}
}

func TestLiveBasePolicyWithoutDrift(t *testing.T) {
	for _, scope := range []string{"absent", "other-repository", "allowed"} {
		t.Run(scope, func(t *testing.T) {
			s, run := service(t)
			s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
			s.Policy.RequiredGitHubReviewers = []int64{11}
			switch scope {
			case "other-repository":
				s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "other/repo", BaseRef: "main"}}
			case "allowed":
				s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
			}
			p := boundPacket(s.Policy, run)
			id := uuid.New()
			if _, err := s.Submit(context.Background(), run, id, p); err != nil {
				t.Fatal(err)
			}
			s.Provider = snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
				return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: strings.Repeat("c", 40), BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
			})
			out, err := s.InspectLive(context.Background(), run, id)
			if err != nil {
				t.Fatal(err)
			}
			want := "blocked"
			if scope == "allowed" {
				want = "evidence_passed"
			}
			if !out.IdentityMatches || out.BaseAllowed != (scope == "allowed") || out.Preflight.Decision != want || out.Record.Current.Decision != "evidence_passed" || out.Record.Recorded.Decision != "evidence_passed" {
				t.Fatalf("scope %s: %+v", scope, out)
			}
			if scope != "allowed" && len(out.Preflight.Reasons) != 6 {
				t.Fatalf("expected base and skipped protection failures: %+v", out.Preflight)
			}
		})
	}
}

type snapshotOnly snapshotFunc

func (f snapshotOnly) ReadPRSnapshot(ctx context.Context, repo string, n int) (gitprovider.PRSnapshot, error) {
	return f(ctx, repo, n)
}

func (f snapshotOnly) ReadGitCommit(ctx context.Context, repo, sha string) (gitprovider.GitCommit, error) {
	return snapshotFunc(f).ReadGitCommit(ctx, repo, sha)
}

func (f snapshotOnly) ReadAdminProtection(ctx context.Context, repo, ref string) (gitprovider.AdminProtection, error) {
	return snapshotFunc(f).ReadAdminProtection(ctx, repo, ref)
}

func TestLiveMissingCheckConfigurationOrReader(t *testing.T) {
	for _, mode := range []string{"no-rules", "no-rules-moving", "no-reader"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
			if mode == "no-reader" {
				s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
				s.Policy.RequiredGitHubReviewers = []int64{11}
			}
			p := boundPacket(s.Policy, run)
			id := uuid.New()
			if _, err := s.Submit(context.Background(), run, id, p); err != nil {
				t.Fatal(err)
			}
			calls := 0
			s.Provider = snapshotOnly(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
				calls++
				mergeability := "mergeable"
				if mode == "no-rules-moving" && calls == 1 {
					mergeability = "unknown"
				}
				return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: strings.Repeat("c", 40), BaseRef: "main", State: "open", Mergeability: mergeability, MergeCommitSHA: strings.Repeat("e", 40)}, nil
			})
			srv := &orchestrator.Server{FactoryReview: reviewarchive.Handler{Service: s, Token: "operator"}}
			req := httptest.NewRequest("GET", "/factory/runs/"+run.String()+"/review-evidence/"+id.String()+"/live", nil)
			req.Header.Set("Authorization", "Bearer operator")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			wantCalls := 2
			if mode == "no-reader" {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("calls: %d", calls)
			}
			if mode == "no-reader" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "provider_check_runs") {
					t.Fatalf("disabled reader: %d %s", w.Code, w.Body)
				}
				return
			}
			var out reviewarchive.LiveInspection
			if w.Code != 200 {
				t.Fatalf("no rules: %d %s", w.Code, w.Body)
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out.ProviderMergeCommitPassed != (mode != "no-rules-moving") || out.ProviderMergeabilityPassed != (mode != "no-rules-moving") || !out.IdentityMatches || !out.BaseAllowed || out.ProviderChecksPassed || len(out.ProviderChecks) != 0 || out.ProviderMergeChecksPassed || len(out.ProviderMergeChecks) != 0 || out.Preflight.Decision != "blocked" || out.Record.Current.Decision != "evidence_passed" {
				t.Fatalf("missing rule bypass: %+v", out)
			}
			reasons := strings.Join(out.Preflight.Reasons, "; ")
			if !strings.Contains(reasons, "no required GitHub check producers configured") || !strings.Contains(reasons, "test-merge: no required GitHub check producers configured") {
				t.Fatalf("missing check policy reasons: %v", out.Preflight.Reasons)
			}
		})
	}
}

// Keep the other readers available so this specifically exercises commit-reader absence.
type noCommitReader struct {
	gitprovider.PRSnapshotReader
	gitprovider.CheckRunReader
	gitprovider.PRReviewReader
}

type commitReaderFunc struct {
	snapshotFunc
	read func(context.Context, string, string) (gitprovider.GitCommit, error)
}

func (f commitReaderFunc) ReadGitCommit(ctx context.Context, repo, sha string) (gitprovider.GitCommit, error) {
	return f.read(ctx, repo, sha)
}

func TestLiveCommitReaderAndExpiry(t *testing.T) {
	for _, mode := range []string{"missing-reader", "expires-during-commit"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
			s.Policy.RequiredGitHubReviewers = []int64{11}
			s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
			s.Policy.MaxEvidenceAge = 2 * time.Second
			p := boundPacket(s.Policy, run)
			at := time.Now().UTC()
			p.Review.ObservedAt = at
			for i := range p.Checks {
				p.Checks[i].ObservedAt = at
			}
			id := uuid.New()
			if _, err := s.Submit(context.Background(), run, id, p); err != nil {
				t.Fatal(err)
			}
			snapshot := snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
				return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: strings.Repeat("c", 40), BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
			})
			if mode == "missing-reader" {
				s.Provider = noCommitReader{snapshot, snapshot, snapshot}
			} else {
				s.Provider = commitReaderFunc{snapshotFunc: snapshot, read: func(ctx context.Context, repo, sha string) (gitprovider.GitCommit, error) {
					time.Sleep(2100 * time.Millisecond)
					return snapshot.ReadGitCommit(ctx, repo, sha)
				}}
			}
			srv := &orchestrator.Server{FactoryReview: reviewarchive.Handler{Service: s, Token: "operator"}}
			req := httptest.NewRequest("GET", "/factory/runs/"+run.String()+"/review-evidence/"+id.String()+"/live", nil)
			req.Header.Set("Authorization", "Bearer operator")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if mode == "missing-reader" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "provider_merge_commit") {
					t.Fatalf("missing reader: %d %s", w.Code, w.Body)
				}
				return
			}
			var out reviewarchive.LiveInspection
			if w.Code != 200 {
				t.Fatalf("expiry: %d %s", w.Code, w.Body)
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if !out.ProviderMergeCommitPassed || out.Preflight.Decision != "blocked" || out.Record.Recorded.Decision != "evidence_passed" || out.ProviderChecksPassed || out.ProviderReviewsPassed {
				t.Fatalf("expiry waived: %+v", out)
			}
		})
	}
}

func (f snapshotFunc) ReadReviewProtection(ctx context.Context, repo, ref string) (gitprovider.ReviewProtection, error) {
	return gitprovider.ReviewProtection{Repository: repo, BaseRef: ref, RequiredApprovingReviewCount: 1, DismissStaleReviews: true, RequireLastPushApproval: true, BypassAllowances: &gitprovider.ReviewBypassAllowances{}}, nil
}

func (f snapshotFunc) ReadAdminProtection(ctx context.Context, repo, ref string) (gitprovider.AdminProtection, error) {
	return gitprovider.AdminProtection{Repository: repo, BaseRef: ref, Enabled: true}, nil
}

func (f snapshotFunc) ReadForcePushProtection(ctx context.Context, repo, ref string) (gitprovider.ForcePushProtection, error) {
	enabled := false
	return gitprovider.ForcePushProtection{Repository: repo, BaseRef: ref, Enabled: &enabled}, nil
}
func (f snapshotOnly) ReadForcePushProtection(ctx context.Context, repo, ref string) (gitprovider.ForcePushProtection, error) {
	return snapshotFunc(f).ReadForcePushProtection(ctx, repo, ref)
}
