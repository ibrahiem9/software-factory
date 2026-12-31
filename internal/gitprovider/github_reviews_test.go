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
	"time"
)

const (
	reviewTestSHA        = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reviewTestSubmitted  = "2026-10-30T20:00:00Z"
	reviewTestPrivateURL = "https://api.github.com/repos/org/repo/pulls/7/reviews/11"
)

func githubReviewTestFixture() map[string]any {
	return map[string]any{
		"id":           11,
		"commit_id":    reviewTestSHA,
		"state":        "APPROVED",
		"submitted_at": reviewTestSubmitted,
		"body":         "private review body",
		"url":          reviewTestPrivateURL,
		"html_url":     "https://github.com/org/repo/pull/7#pullrequestreview-11",
		"_links":       map[string]any{"html": map[string]string{"href": "https://github.com/org/repo/pull/7"}},
		"user": map[string]any{
			"id":    22,
			"login": "private-reviewer",
		},
	}
}

func githubReviewTestPage(n int) []any {
	reviews := make([]any, n)
	for i := range reviews {
		reviews[i] = map[string]any{
			"id":           i + 1,
			"commit_id":    reviewTestSHA,
			"state":        "APPROVED",
			"submitted_at": reviewTestSubmitted,
			"user":         map[string]any{"id": i + 1000},
		}
	}
	return reviews
}

func TestGitHubReadPRReviews(t *testing.T) {
	wantSubmitted, err := time.Parse(time.RFC3339, reviewTestSubmitted)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"valid", "empty", "pending-omitted", "pending-with-commit", "unknown-state",
		"missing-submitted", "null-submitted", "missing-commit", "blank-commit",
		"short-commit", "uppercase-commit", "nonhex-commit", "pending-bad-commit",
		"missing-state", "blank-state", "null-state", "missing-id", "null-id",
		"zero-id", "negative-id", "duplicate-id", "missing-user", "null-user",
		"zero-user", "negative-user", "string-user-id", "bad-time", "malformed",
		"null-document", "object-document", "string-document", "null-member",
		"oversize", "non200", "redirect", "next-link", "other-link",
		"max-page", "over-page",
	} {
		t.Run(name, func(t *testing.T) {
			data := []any{githubReviewTestFixture()}
			raw := ""
			var link string
			status := http.StatusOK
			switch name {
			case "empty":
				data = []any{}
			case "pending-omitted":
				review := data[0].(map[string]any)
				review["state"] = "PENDING"
				delete(review, "commit_id")
				delete(review, "submitted_at")
			case "pending-with-commit":
				review := data[0].(map[string]any)
				review["state"] = "PENDING"
				delete(review, "submitted_at")
			case "unknown-state":
				data[0].(map[string]any)["state"] = "mystery"
			case "missing-submitted":
				delete(data[0].(map[string]any), "submitted_at")
			case "null-submitted":
				data[0].(map[string]any)["submitted_at"] = nil
			case "missing-commit":
				delete(data[0].(map[string]any), "commit_id")
			case "blank-commit":
				data[0].(map[string]any)["commit_id"] = ""
			case "short-commit":
				data[0].(map[string]any)["commit_id"] = "short"
			case "uppercase-commit":
				data[0].(map[string]any)["commit_id"] = strings.Repeat("A", 40)
			case "nonhex-commit":
				data[0].(map[string]any)["commit_id"] = strings.Repeat("g", 40)
			case "pending-bad-commit":
				data[0].(map[string]any)["state"] = "PENDING"
				data[0].(map[string]any)["commit_id"] = "short"
			case "missing-state":
				delete(data[0].(map[string]any), "state")
			case "blank-state":
				data[0].(map[string]any)["state"] = "  "
			case "null-state":
				data[0].(map[string]any)["state"] = nil
			case "missing-id":
				delete(data[0].(map[string]any), "id")
			case "null-id":
				data[0].(map[string]any)["id"] = nil
			case "zero-id":
				data[0].(map[string]any)["id"] = 0
			case "negative-id":
				data[0].(map[string]any)["id"] = -1
			case "duplicate-id":
				data = append(data, githubReviewTestFixture())
			case "missing-user":
				delete(data[0].(map[string]any), "user")
			case "null-user":
				data[0].(map[string]any)["user"] = nil
			case "zero-user":
				data[0].(map[string]any)["user"] = map[string]any{"id": 0}
			case "negative-user":
				data[0].(map[string]any)["user"] = map[string]any{"id": -1}
			case "string-user-id":
				data[0].(map[string]any)["user"] = map[string]any{"id": "22"}
			case "bad-time":
				data[0].(map[string]any)["submitted_at"] = "not-a-time"
			case "malformed":
				raw = `[{"id":`
			case "null-document":
				raw = "null"
			case "object-document":
				raw = "{}"
			case "string-document":
				raw = `"reviews"`
			case "null-member":
				raw = "[null]"
			case "oversize":
				raw = strings.Repeat(" ", (1<<20)+1)
			case "non200":
				status = http.StatusForbidden
				raw = "sensitive response"
			case "redirect":
				status = http.StatusFound
				link = "/unexpected"
			case "next-link":
				link = `<https://api.github.com/repos/org/repo/pulls/7/reviews?per_page=100&page=2>; rel="next"`
			case "other-link":
				link = `<https://api.github.com/repos/org/repo/pulls/7/reviews?per_page=100&page=1>; rel="last"`
			case "max-page":
				data = githubReviewTestPage(100)
			case "over-page":
				data = githubReviewTestPage(101)
			}

			var calls int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/repos/org/repo/pulls/7/reviews?per_page=100" {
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

			got, err := NewGitHub(server.URL, "read-secret", server.Client()).ReadPRReviews(context.Background(), "org/repo", 7)
			ok := name == "valid" || name == "empty" || name == "pending-omitted" ||
				name == "pending-with-commit" || name == "unknown-state" ||
				name == "missing-submitted" || name == "null-submitted" ||
				name == "other-link" || name == "max-page"
			if (err == nil) != ok {
				t.Fatalf("reviews=%+v error=%v", got, err)
			}
			if atomic.LoadInt32(&calls) != 1 {
				t.Fatalf("made %d provider requests", calls)
			}
			if err != nil && strings.Contains(err.Error(), "sensitive response") {
				t.Fatal("leaked response")
			}
			switch name {
			case "valid":
				if len(got) != 1 || got[0].ID != 11 || got[0].UserID != 22 ||
					got[0].CommitSHA != reviewTestSHA || got[0].State != "APPROVED" ||
					got[0].SubmittedAt == nil || !got[0].SubmittedAt.Equal(wantSubmitted) {
					t.Fatalf("bad review: %+v", got)
				}
				encoded, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				for _, private := range []string{"private review body", "private-reviewer", reviewTestPrivateURL, "html_url", "_links"} {
					if strings.Contains(string(encoded), private) {
						t.Fatalf("exposed unselected provider data: %s", private)
					}
				}
			case "empty":
				if got == nil || len(got) != 0 {
					t.Fatalf("bad empty page: %#v", got)
				}
			case "pending-omitted":
				if len(got) != 1 || got[0].ID != 11 || got[0].UserID != 22 ||
					got[0].CommitSHA != "" || got[0].State != "PENDING" || got[0].SubmittedAt != nil {
					t.Fatalf("bad pending review: %+v", got)
				}
			case "pending-with-commit":
				if len(got) != 1 || got[0].CommitSHA != reviewTestSHA ||
					got[0].State != "PENDING" || got[0].SubmittedAt != nil {
					t.Fatalf("bad pending review: %+v", got)
				}
			case "unknown-state":
				if len(got) != 1 || got[0].State != "mystery" {
					t.Fatalf("did not preserve unknown state: %+v", got)
				}
			case "missing-submitted", "null-submitted":
				if len(got) != 1 || got[0].SubmittedAt != nil {
					t.Fatalf("did not preserve missing time: %+v", got)
				}
			case "max-page":
				if len(got) != 100 {
					t.Fatalf("got %d reviews, want 100", len(got))
				}
			}
		})
	}
}

type reviewRoundTripFunc func(*http.Request) (*http.Response, error)

func (f reviewRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadPRReviewsRejectsUnsafeIdentityWithoutNetwork(t *testing.T) {
	var calls int32
	transport := reviewRoundTripFunc(func(*http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("unexpected provider request")
	})
	client := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport})
	for _, repository := range []string{
		"", "org", "../repo", "org/..", "./repo", "org/.", "org/./repo",
		"org/repo/extra", "org/repo?x=y", "org/repo#fragment", "org//repo", "org/%2e%2e",
	} {
		if _, err := client.ReadPRReviews(context.Background(), repository, 7); err == nil {
			t.Fatalf("accepted repository %q", repository)
		}
	}
	for _, number := range []int{0, -1} {
		if _, err := client.ReadPRReviews(context.Background(), "org/repo", number); err == nil {
			t.Fatalf("accepted PR number %d", number)
		}
	}
	if calls != 0 {
		t.Fatalf("made %d network requests for invalid identities", calls)
	}
}

func TestReadPRReviewsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := NewGitHub("http://unused.invalid", "", nil).ReadPRReviews(ctx, "org/repo", 7)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context cancellation", err)
	}
}

func TestPRReviewNextPageLinkVariants(t *testing.T) {
	for _, value := range []string{
		`<https://api.github.com/page2>; rel="next"`,
		`<https://api.github.com/page2>; REL = "prev next"`,
		`<https://api.github.com/page2>; rel=next`,
	} {
		header := http.Header{"Link": []string{value}}
		if !hasNextPRReviewLink(header) {
			t.Fatalf("missed next page: %s", value)
		}
	}
}
