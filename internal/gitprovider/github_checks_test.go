package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGitHubReadCheckRuns(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	run := func() map[string]any {
		return map[string]any{
			"id":           10,
			"name":         "gate",
			"head_sha":     sha,
			"status":       "completed",
			"conclusion":   "success",
			"completed_at": "2026-10-30T20:00:00Z",
			"app":          map[string]any{"id": 3},
		}
	}
	body := func() map[string]any {
		return map[string]any{"total_count": 1, "check_runs": []any{run()}}
	}
	runs := func(data map[string]any) []any { return data["check_runs"].([]any) }

	for _, name := range []string{
		"valid", "empty", "pending", "unknown", "wrong-head", "missing-head",
		"missing-app", "zero-app", "missing-name", "empty-name", "missing-count",
		"null-count", "count-string", "missing-runs", "null-runs", "count-mismatch",
		"negative-count", "over-limit", "duplicate", "zero-id", "bad-completed-time",
		"malformed", "oversize", "non200", "redirect", "next-link", "other-link",
	} {
		t.Run(name, func(t *testing.T) {
			data := body()
			raw := ""
			var link string
			status := http.StatusOK
			switch name {
			case "empty":
				data["total_count"] = 0
				data["check_runs"] = []any{}
			case "pending":
				delete(runs(data)[0].(map[string]any), "conclusion")
				delete(runs(data)[0].(map[string]any), "completed_at")
				data["check_runs"].([]any)[0].(map[string]any)["status"] = "queued"
			case "unknown":
				data["check_runs"].([]any)[0].(map[string]any)["status"] = "mystery"
				data["check_runs"].([]any)[0].(map[string]any)["conclusion"] = "inconclusive"
			case "wrong-head":
				data["check_runs"].([]any)[0].(map[string]any)["head_sha"] = strings.Repeat("b", 40)
			case "missing-head":
				delete(data["check_runs"].([]any)[0].(map[string]any), "head_sha")
			case "missing-app":
				delete(data["check_runs"].([]any)[0].(map[string]any), "app")
			case "zero-app":
				data["check_runs"].([]any)[0].(map[string]any)["app"] = map[string]any{"id": 0}
			case "missing-name":
				delete(data["check_runs"].([]any)[0].(map[string]any), "name")
			case "empty-name":
				data["check_runs"].([]any)[0].(map[string]any)["name"] = "  "
			case "missing-count":
				delete(data, "total_count")
			case "null-count":
				data["total_count"] = nil
			case "count-string":
				data["total_count"] = "1"
			case "missing-runs":
				delete(data, "check_runs")
			case "null-runs":
				data["check_runs"] = nil
			case "count-mismatch":
				data["total_count"] = 2
			case "negative-count":
				data["total_count"] = -1
				data["check_runs"] = []any{}
			case "over-limit":
				data["total_count"] = 101
				data["check_runs"] = []any{}
			case "duplicate":
				data["total_count"] = 2
				second := run()
				data["check_runs"] = []any{run(), second}
			case "zero-id":
				data["check_runs"].([]any)[0].(map[string]any)["id"] = 0
			case "bad-completed-time":
				data["check_runs"].([]any)[0].(map[string]any)["completed_at"] = "not-a-time"
			case "malformed":
				raw = `{"total_count":1,"check_runs":[`
			case "oversize":
				raw = strings.Repeat(" ", (1<<20)+1)
			case "non200":
				status = http.StatusForbidden
				raw = "sensitive response"
			case "redirect":
				status = http.StatusFound
				link = "/unexpected"
			case "next-link":
				link = `<https://api.github.com/repositories/1/commits/` + sha + `/check-runs?page=2>; rel="next"`
			case "other-link":
				link = `<https://api.github.com/repositories/1/commits/` + sha + `/check-runs?page=1>; rel="last"`
			}

			var calls int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				expected := "/repos/org/repo/commits/" + sha + "/check-runs?filter=all&per_page=100"
				if r.Method != http.MethodGet || r.URL.RequestURI() != expected {
					t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.RequestURI())
				}
				if r.Header.Get("Authorization") != "Bearer read-secret" ||
					r.Header.Get("Accept") != "application/vnd.github+json" ||
					r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
					t.Errorf("unexpected provider headers: %v", r.Header)
				}
				if link != "" {
					if strings.HasPrefix(link, "/") {
						w.Header().Set("Location", link)
					} else {
						w.Header().Set("Link", link)
					}
				}
				w.WriteHeader(status)
				if raw != "" {
					_, _ = w.Write([]byte(raw))
					return
				}
				_ = json.NewEncoder(w).Encode(data)
			}))
			defer server.Close()

			got, err := NewGitHub(server.URL, "read-secret", server.Client()).ReadCheckRuns(context.Background(), "org/repo", sha)
			ok := name == "valid" || name == "empty" || name == "pending" || name == "unknown" || name == "other-link"
			if (err == nil) != ok {
				t.Fatalf("runs=%+v error=%v", got, err)
			}
			if atomic.LoadInt32(&calls) != 1 {
				t.Fatalf("made %d provider requests", calls)
			}
			if err != nil && strings.Contains(err.Error(), "sensitive response") {
				t.Fatal("leaked response")
			}
			switch name {
			case "valid":
				if len(got) != 1 || got[0].ID != 10 || got[0].Name != "gate" || got[0].HeadSHA != sha ||
					got[0].AppID != 3 || got[0].Status != "completed" || got[0].Conclusion != "success" ||
					got[0].CompletedAt == nil {
					t.Fatalf("bad check run: %+v", got)
				}
			case "empty":
				if len(got) != 0 || got == nil {
					t.Fatalf("bad empty result: %#v", got)
				}
			case "pending":
				if len(got) != 1 || got[0].Status != "queued" || got[0].Conclusion != "" || got[0].CompletedAt != nil {
					t.Fatalf("bad pending evidence: %+v", got)
				}
			case "unknown":
				if len(got) != 1 || got[0].Status != "mystery" || got[0].Conclusion != "inconclusive" {
					t.Fatalf("did not preserve unknown evidence: %+v", got)
				}
			}
		})
	}
}

func TestReadCheckRunsRejectsUnsafeIdentityWithoutNetwork(t *testing.T) {
	var calls int32
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("unexpected provider request")
	})
	client := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport})
	sha := strings.Repeat("a", 40)
	for _, repo := range []string{"../repo", "org/..", "org/./repo", "org/repo?x=y", "org/repo/extra", "org/%2e%2e"} {
		if _, err := client.ReadCheckRuns(context.Background(), repo, sha); err == nil {
			t.Fatalf("accepted repository %q", repo)
		}
	}
	for _, bad := range []string{"", "short", strings.Repeat("A", 40), strings.Repeat("g", 40), sha + "a"} {
		if _, err := client.ReadCheckRuns(context.Background(), "org/repo", bad); err == nil {
			t.Fatalf("accepted SHA %q", bad)
		}
	}
	if calls != 0 {
		t.Fatalf("made %d network requests for invalid identities", calls)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadCheckRunsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewGitHub("http://unused.invalid", "", nil).ReadCheckRuns(ctx, "org/repo", strings.Repeat("a", 40))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context cancellation", err)
	}
}
