package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestGitHubReadReviewProtection(t *testing.T) {
	for _, mode := range []string{
		"valid", "zero", "six", "not-found",
		"missing-count", "null-count", "bad-count", "negative-count", "too-large-count",
		"missing-dismiss", "null-dismiss", "bad-dismiss",
		"missing-last-push", "null-last-push", "bad-last-push",
		"missing-code-owner", "null-code-owner", "bad-code-owner",
		"malformed", "trailing", "null-document", "array-document", "oversize",
		"pagination", "forbidden", "redirect",
	} {
		t.Run(mode, func(t *testing.T) {
			data := map[string]any{
				"required_approving_review_count": 2,
				"dismiss_stale_reviews":           true,
				"require_last_push_approval":      true,
				"require_code_owner_reviews":      true,
				"url":                             "https://private.invalid/review-protection",
				"dismissal_restrictions":          map[string]any{"users": []any{map[string]any{"login": "private-login"}}},
				"bypass_pull_request_allowances":  map[string]any{"users": []any{}, "teams": []any{}, "apps": []any{map[string]any{"slug": "private-app"}}},
			}
			raw := ""
			status := http.StatusOK
			switch mode {
			case "zero":
				data["required_approving_review_count"] = 0
				data["dismiss_stale_reviews"] = false
				data["require_last_push_approval"] = false
				data["require_code_owner_reviews"] = false
			case "six":
				data["required_approving_review_count"] = 6
			case "not-found":
				status = http.StatusNotFound
			case "missing-count":
				delete(data, "required_approving_review_count")
			case "null-count":
				data["required_approving_review_count"] = nil
			case "bad-count":
				data["required_approving_review_count"] = "2"
			case "negative-count":
				data["required_approving_review_count"] = -1
			case "too-large-count":
				data["required_approving_review_count"] = 7
			case "missing-dismiss":
				delete(data, "dismiss_stale_reviews")
			case "null-dismiss":
				data["dismiss_stale_reviews"] = nil
			case "bad-dismiss":
				data["dismiss_stale_reviews"] = "true"
			case "missing-last-push":
				delete(data, "require_last_push_approval")
			case "null-last-push":
				data["require_last_push_approval"] = nil
			case "bad-last-push":
				data["require_last_push_approval"] = 1
			case "missing-code-owner":
				delete(data, "require_code_owner_reviews")
			case "null-code-owner":
				data["require_code_owner_reviews"] = nil
			case "bad-code-owner":
				data["require_code_owner_reviews"] = "true"
			case "malformed":
				raw = `{"required_approving_review_count":`
			case "trailing":
				raw = `{} {}`
			case "null-document":
				raw = `null`
			case "array-document":
				raw = `[]`
			case "oversize":
				raw = strings.Repeat(" ", (1<<20)+1)
			case "pagination":
				// pagination is signalled by the response header below.
			case "forbidden":
				status = http.StatusForbidden
				raw = "private-response"
			case "redirect":
				status = http.StatusFound
			}
			calls := 0
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodGet || r.URL.EscapedPath() != "/repos/org/repo/branches/release%2F1/protection/required_pull_request_reviews" || r.URL.RawQuery != "" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if r.Header.Get("Authorization") != "Bearer read-secret" || r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
					t.Error("unexpected headers")
				}
				header := make(http.Header)
				if mode == "pagination" {
					header.Set("Link", `<https://unused.invalid/next>; rel="next"`)
				}
				header.Set("Location", "/unexpected")
				body := raw
				if body == "" {
					encoded, err := json.Marshal(data)
					if err != nil {
						t.Fatal(err)
					}
					body = string(encoded)
				}
				return &http.Response{
					StatusCode: status,
					Header:     header,
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    r,
				}, nil
			})
			out, err := NewGitHub("http://api.invalid", "read-secret", &http.Client{Transport: transport}).ReadReviewProtection(context.Background(), "org/repo", "release/1")
			if calls != 1 {
				t.Fatalf("made %d requests", calls)
			}
			pass := mode == "valid" || mode == "zero" || mode == "six" || mode == "not-found"
			if (err == nil) != pass {
				t.Fatalf("out=%+v err=%v", out, err)
			}
			if err != nil {
				if strings.Contains(err.Error(), "private") {
					t.Fatalf("leaked response: %v", err)
				}
				return
			}
			if out.Repository != "org/repo" || out.BaseRef != "release/1" {
				t.Fatalf("bad identity %+v", out)
			}
			if mode == "not-found" {
				if out != (ReviewProtection{Repository: "org/repo", BaseRef: "release/1"}) {
					t.Fatalf("404 was not zero configuration: %+v", out)
				}
			} else {
				want := ReviewProtection{
					Repository:                   "org/repo",
					BaseRef:                      "release/1",
					RequiredApprovingReviewCount: 2,
					DismissStaleReviews:          true,
					RequireLastPushApproval:      true,
					RequireCodeOwnerReviews:      true,
					BypassAllowances:             &ReviewBypassAllowances{Apps: 1},
				}
				if mode == "zero" {
					want = ReviewProtection{Repository: "org/repo", BaseRef: "release/1", BypassAllowances: &ReviewBypassAllowances{Apps: 1}}
				}
				if mode == "six" {
					want.RequiredApprovingReviewCount = 6
				}
				if !reflect.DeepEqual(out, want) {
					t.Fatalf("out=%+v, want %+v", out, want)
				}
			}
			encoded, _ := json.Marshal(out)
			for _, key := range []string{`"repository"`, `"base_ref"`, `"required_approving_review_count"`, `"dismiss_stale_reviews"`, `"require_last_push_approval"`, `"require_code_owner_reviews"`} {
				if !strings.Contains(string(encoded), key) {
					t.Fatalf("missing JSON key %s in %s", key, encoded)
				}
			}
			if strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "unexpected") {
				t.Fatalf("leaked metadata %s", encoded)
			}
		})
	}
}

func TestReviewProtectionRejectsUnsafeIdentity(t *testing.T) {
	calls := 0
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("unexpected request") })
	client := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport})
	for _, repo := range []string{"", "../repo", "org/..", "org/.", "org/repo?query", "org/repo/extra", "org/%2e"} {
		if _, err := client.ReadReviewProtection(context.Background(), repo, "main"); err == nil {
			t.Fatalf("accepted repo %q", repo)
		}
	}
	for _, ref := range []string{"", "..", ".hidden", "main/../other", "main?query", "main\n", "main\u200b", "main.lock", "/main", "main/", "main//next", "-main", "main@{next}", "main.", "main*"} {
		if _, err := client.ReadReviewProtection(context.Background(), "org/repo", ref); err == nil {
			t.Fatalf("accepted ref %q", ref)
		}
	}
	if calls != 0 {
		t.Fatalf("made %d network requests", calls)
	}
}

func TestReviewProtectionNetworkErrors(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := NewGitHub("http://unused.invalid", "", nil).ReadReviewProtection(ctx, "org/repo", "main")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("transport", func(t *testing.T) {
		want := errors.New("provider unavailable")
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, want })
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadReviewProtection(context.Background(), "org/repo", "main")
		if !errors.Is(err, want) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("body-read", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(failingCommitBody{})}, nil
		})
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadReviewProtection(context.Background(), "org/repo", "main")
		if err == nil || strings.Contains(err.Error(), "sensitive-read-error") {
			t.Fatalf("err=%v", err)
		}
	})
}
