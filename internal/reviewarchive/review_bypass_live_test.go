package reviewarchive_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory/internal/gitprovider"
)

// Exercise provider decoding through the actual authenticated orchestrator mux.
func TestLiveReviewBypassProviderHTTP(t *testing.T) {
	for _, mode := range []string{"empty", "user", "team", "app", "missing", "null", "partial", "null-list", "unknown-category", "duplicate", "not-found", "outage"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			basePolicy(s)
			p := boundPacket(s.Policy, run)
			id := uuid.New()
			if w := baseHTTP(s, run, id, "POST", "", marshal(t, p)); w.Code != 200 {
				t.Fatalf("submit: %d %s", w.Code, w.Body)
			}
			calls := 0
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodGet || r.URL.Path != "/repos/org/repo/branches/main/protection/required_pull_request_reviews" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				allowance := `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":[]}`
				switch mode {
				case "user":
					allowance = `,"bypass_pull_request_allowances":{"users":[{"login":"private-actor"}],"teams":[],"apps":[]}`
				case "team":
					allowance = `,"bypass_pull_request_allowances":{"users":[],"teams":[{"slug":"private-actor"}],"apps":[]}`
				case "app":
					allowance = `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":[{"slug":"private-actor"}]}`
				case "missing":
					allowance = ""
				case "null":
					allowance = `,"bypass_pull_request_allowances":null`
				case "partial":
					allowance = `,"bypass_pull_request_allowances":{"users":[],"teams":[]}`
				case "null-list":
					allowance = `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":null}`
				case "unknown-category":
					allowance = `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":[],"future_actors":[]}`
				case "duplicate":
					allowance = `,"bypass_pull_request_allowances":{"users":[{}],"users":[],"teams":[],"apps":[]}`
				case "not-found":
					w.WriteHeader(404)
					return
				case "outage":
					w.WriteHeader(503)
					_, _ = w.Write([]byte(`{"message":"private-actor"}`))
					return
				}
				_, _ = w.Write([]byte(`{"required_approving_review_count":1,"dismiss_stale_reviews":true,"require_last_push_approval":true,"require_code_owner_reviews":false` + allowance + `}`))
			}))
			defer provider.Close()
			snapshot := snapshotFunc(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
				return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: p.Target.BaseSHA, BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
			})
			s.Provider = reviewProtectionReaderFunc{snapshotFunc: snapshot, read: gitprovider.NewGitHub(provider.URL, "read-secret", nil).ReadReviewProtection}
			w := baseHTTP(s, run, id, "GET", "/live", nil)
			wantCalls := 1
			if mode == "outage" {
				// A 503 is transient, so the idempotent-read retry policy
				// re-attempts until its attempt budget is exhausted.
				wantCalls = gitprovider.DefaultGitHubRetryAttempts
			}
			if calls != wantCalls {
				t.Fatalf("provider reads: %d, want %d", calls, wantCalls)
			}
			if strings.Contains(w.Body.String(), "private-actor") || strings.Contains(w.Body.String(), "read-secret") {
				t.Fatalf("private provider data leaked: %s", w.Body)
			}
			if mode == "partial" || mode == "null-list" || mode == "unknown-category" || mode == "duplicate" || mode == "outage" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "provider_review_bypass_protection_passed") {
					t.Fatalf("unavailable: %d %s", w.Code, w.Body)
				}
				return
			}
			out := decodeBaseLive(t, w)
			want := "blocked"
			if mode == "empty" {
				want = "evidence_passed"
			}
			if out.ProviderReviewBypassProtectionPassed != (mode == "empty") || out.Preflight.Decision != want || out.Record.Recorded.Decision != "evidence_passed" {
				t.Fatalf("bypass gate: %+v", out)
			}
			if mode != "not-found" && !out.ProviderReviewProtectionPassed {
				t.Fatalf("review configuration gate changed: %+v", out)
			}
			assertCount(t, s.DB, `SELECT count(*) FROM factory_review_evidence`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM audit_events WHERE action='factory_review_evidence_recorded'`, 1)
			assertCount(t, s.DB, `SELECT count(*) FROM capability_grants`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM tasks`, 0)
			assertCount(t, s.DB, `SELECT count(*) FROM jobs`, 0)
		})
	}
}
