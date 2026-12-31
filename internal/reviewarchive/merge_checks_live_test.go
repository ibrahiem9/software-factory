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

func TestLiveTestMergeChecksHTTP(t *testing.T) {
	for _, mode := range []string{"pass", "missing", "failed", "pending", "skipped", "neutral", "wrong-app", "wrong-head", "duplicate", "expired", "future", "missing-time", "outage", "truncated", "head-moves", "base-moves", "merge-moves", "conflict-moves", "wrong-parents", "unknown-mergeability", "conflicting", "missing-merge-sha", "human-review", "request-changes", "archive-blocked", "policy-drift", "fleet-stop"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
			s.Policy.RequiredGitHubReviewers = []int64{11}
			s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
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
			rec, err := s.Submit(context.Background(), run, id, p)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "policy-drift" {
				s.Policy.MinimumConfidence = .99
			}
			if mode == "fleet-stop" {
				if _, err := s.DB.Exec(`UPDATE fleet_safety SET stopped=true,status='stopping',epoch=epoch+1`); err != nil {
					t.Fatal(err)
				}
			}
			mergeSHA, baseSHA := strings.Repeat("e", 40), strings.Repeat("c", 40)
			var paths []string
			mergeRead, commitRead := false, false
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				if r.Method != http.MethodGet {
					t.Errorf("provider mutation: %s", r.Method)
				}
				switch r.URL.Path {
				case "/repos/org/repo/branches/main/protection":
					_, _ = w.Write([]byte(`{"allow_force_pushes":{"enabled":false}}`))
				case "/repos/org/repo/branches/main/protection/enforce_admins":
					_ = json.NewEncoder(w).Encode(map[string]any{"enabled": true})
				case "/repos/org/repo/branches/main/protection/required_pull_request_reviews":
					_ = json.NewEncoder(w).Encode(map[string]any{"required_approving_review_count": 1, "dismiss_stale_reviews": true, "require_last_push_approval": true, "require_code_owner_reviews": false, "bypass_pull_request_allowances": map[string]any{"users": []any{}, "teams": []any{}, "apps": []any{}}})
				case "/repos/org/repo/branches/main/protection/required_status_checks":
					_ = json.NewEncoder(w).Encode(map[string]any{"strict": true, "checks": []any{map[string]any{"context": "test", "app_id": 1}}})
				case "/repos/org/repo/pulls/7":
					head, base, merge := p.Target.HeadSHA, baseSHA, mergeSHA
					mergeable := any(true)
					if mode == "unknown-mergeability" {
						mergeable = nil
					}
					if mode == "conflicting" {
						mergeable = false
					}
					if mode == "missing-merge-sha" {
						merge = ""
					}
					if mergeRead {
						switch mode {
						case "head-moves":
							head = strings.Repeat("b", 40)
						case "base-moves":
							base = strings.Repeat("d", 40)
						case "merge-moves":
							merge = strings.Repeat("f", 40)
						case "conflict-moves":
							mergeable = false
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"number": 7, "state": "open", "draft": false, "merged": false, "head": map[string]string{"sha": head}, "base": map[string]any{"sha": base, "ref": "main", "repo": map[string]string{"full_name": "org/repo"}}, "mergeable": mergeable, "merge_commit_sha": merge})
				case "/repos/org/repo/pulls/7/reviews":
					_ = json.NewEncoder(w).Encode([]any{map[string]any{"id": 7, "user": map[string]int{"id": 11}, "commit_id": p.Target.HeadSHA, "state": "APPROVED", "submitted_at": time.Now().UTC().Add(-time.Minute)}})
				case "/repos/org/repo/git/commits/" + mergeSHA:
					commitRead = true
					parents := []map[string]string{{"sha": baseSHA}, {"sha": p.Target.HeadSHA}}
					if mode == "wrong-parents" {
						parents[0], parents[1] = parents[1], parents[0]
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"sha": mergeSHA, "tree": map[string]string{"sha": strings.Repeat("f", 40)}, "parents": parents})
				case "/repos/org/repo/commits/" + p.Target.HeadSHA + "/check-runs", "/repos/org/repo/commits/" + mergeSHA + "/check-runs":
					sha := p.Target.HeadSHA
					isMerge := strings.Contains(r.URL.Path, mergeSHA)
					if isMerge {
						if !commitRead {
							t.Error("merge checks fetched before ancestry")
						}
						mergeRead = true
						sha = mergeSHA
						if mode == "outage" {
							w.WriteHeader(503)
							return
						}
					}
					check := map[string]any{"id": 1, "name": "test", "head_sha": sha, "app": map[string]int{"id": 1}, "status": "completed", "conclusion": "success", "completed_at": time.Now().UTC().Add(-time.Minute)}
					checks := []any{check}
					if isMerge {
						switch mode {
						case "missing":
							checks = []any{}
						case "failed":
							check["conclusion"] = "failure"
						case "pending":
							check["status"] = "in_progress"
							check["conclusion"] = nil
							check["completed_at"] = nil
						case "skipped", "neutral":
							check["conclusion"] = mode
						case "wrong-app":
							check["app"] = map[string]int{"id": 2}
						case "wrong-head":
							check["head_sha"] = p.Target.HeadSHA
						case "duplicate":
							other := map[string]any{}
							for k, v := range check {
								other[k] = v
							}
							other["id"] = 2
							checks = append(checks, other)
						case "expired":
							check["completed_at"] = time.Now().UTC().Add(-s.Policy.MaxEvidenceAge)
						case "future":
							check["completed_at"] = time.Now().UTC().Add(time.Hour)
						case "missing-time":
							check["completed_at"] = nil
						}
					}
					count := len(checks)
					if isMerge && mode == "truncated" {
						count++
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"total_count": count, "check_runs": checks})
				default:
					t.Errorf("unexpected provider path: %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer provider.Close()
			s.Provider = gitprovider.NewGitHub(provider.URL, "read-secret", provider.Client())
			srv := &orchestrator.Server{FactoryReview: reviewarchive.Handler{Service: s, Token: "operator"}}
			req := httptest.NewRequest("GET", "/factory/runs/"+run.String()+"/review-evidence/"+id.String()+"/live", nil)
			req.Header.Set("Authorization", "Bearer operator")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if mode == "outage" || mode == "wrong-head" || mode == "truncated" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "provider_merge_check_runs") {
					t.Fatalf("unavailable response: %d %s", w.Code, w.Body)
				}
				return
			}
			if w.Code != 200 {
				t.Fatalf("response: %d %s", w.Code, w.Body)
			}
			var out reviewarchive.LiveInspection
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			skipped := mode == "wrong-parents" || mode == "unknown-mergeability" || mode == "conflicting" || mode == "missing-merge-sha"
			if mergeRead == skipped {
				t.Fatalf("merge read=%v skipped=%v paths=%v", mergeRead, skipped, paths)
			}
			if paths[len(paths)-1] != "/repos/org/repo/pulls/7" {
				t.Fatalf("final provider read is not PR snapshot: %v", paths)
			}
			mergePassed := mode == "pass" || mode == "human-review" || mode == "request-changes" || mode == "archive-blocked" || mode == "policy-drift" || mode == "fleet-stop"
			want := "blocked"
			switch mode {
			case "pass", "fleet-stop":
				want = "evidence_passed"
			case "human-review":
				want = "human_review"
			case "request-changes":
				want = "changes_requested"
			}
			if !out.ProviderChecksPassed || !out.ProviderReviewsPassed || out.ProviderMergeChecksPassed != mergePassed || out.Preflight.Decision != want || out.Record.Recorded.Decision != rec.Recorded.Decision {
				t.Fatalf("merge checks bypass: %+v", out)
			}
			if skipped && len(out.ProviderMergeChecks) != 0 {
				t.Fatalf("checks returned for invalid merge: %+v", out)
			}
			if !skipped && len(out.ProviderMergeChecks) > 0 && out.ProviderMergeChecks[0].HeadSHA != mergeSHA {
				t.Fatalf("wrong merge identity: %+v", out.ProviderMergeChecks)
			}
			assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
		})
	}
}

// Expiry must be evaluated after the last network collection, including a slow
// test-merge check read. Its timestamp cannot preserve an earlier pass.
type slowMergeChecks struct {
	snapshotFunc
	head string
}

func (f slowMergeChecks) ReadCheckRuns(ctx context.Context, repo, sha string) ([]gitprovider.CheckRun, error) {
	at := time.Now().UTC()
	if sha != f.head {
		time.Sleep(2100 * time.Millisecond)
	}
	return []gitprovider.CheckRun{{ID: 1, Name: "test", HeadSHA: sha, AppID: 1, Status: "completed", Conclusion: "success", CompletedAt: &at}}, nil
}

func TestLiveReevaluatesAfterTestMergeChecks(t *testing.T) {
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
	s.Provider = slowMergeChecks{snapshotFunc: func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
		return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: strings.Repeat("c", 40), BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
	}, head: p.Target.HeadSHA}
	srv := &orchestrator.Server{FactoryReview: reviewarchive.Handler{Service: s, Token: "operator"}}
	req := httptest.NewRequest("GET", "/factory/runs/"+run.String()+"/review-evidence/"+id.String()+"/live", nil)
	req.Header.Set("Authorization", "Bearer operator")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("response: %d %s", w.Code, w.Body)
	}
	var out reviewarchive.LiveInspection
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.ProviderMergeCommitPassed || out.ProviderMergeChecksPassed || out.ProviderChecksPassed || out.ProviderReviewsPassed || out.Record.Current.Decision != "blocked" || out.Record.Recorded.Decision != "evidence_passed" || out.Preflight.Decision != "blocked" {
		t.Fatalf("merge check I/O preserved expired evidence: %+v", out)
	}
}
