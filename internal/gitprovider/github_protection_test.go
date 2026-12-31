package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitHubReadBranchProtection(t *testing.T) {
	for _, mode := range []string{"valid", "loose", "empty", "not-found", "unbound", "negative-app", "missing-app", "missing-strict", "null-strict", "bad-strict", "missing-checks", "null-checks", "bad-checks", "duplicate", "blank", "spaced", "control", "format", "bad-app", "malformed", "trailing", "null", "oversize", "too-many", "pagination", "forbidden", "redirect"} {
		t.Run(mode, func(t *testing.T) {
			data := map[string]any{"strict": true, "checks": []any{map[string]any{"context": "test", "app_id": int64(1)}}, "url": "private-url", "contexts": []string{"untrusted-legacy"}}
			check := data["checks"].([]any)[0].(map[string]any)
			raw := ""
			status := 200
			switch mode {
			case "loose":
				data["strict"] = false
			case "empty":
				data["checks"] = []any{}
			case "not-found":
				status = 404
			case "unbound":
				check["app_id"] = nil
			case "negative-app":
				check["app_id"] = -1
			case "missing-app":
				delete(check, "app_id")
			case "missing-strict":
				delete(data, "strict")
			case "null-strict":
				data["strict"] = nil
			case "bad-strict":
				data["strict"] = "true"
			case "missing-checks":
				delete(data, "checks")
			case "null-checks":
				data["checks"] = nil
			case "bad-checks":
				data["checks"] = map[string]any{}
			case "duplicate":
				data["checks"] = []any{check, check}
			case "blank":
				check["context"] = ""
			case "spaced":
				check["context"] = " test"
			case "control":
				check["context"] = "test\nname"
			case "format":
				check["context"] = "test\u200bname"
			case "bad-app":
				check["app_id"] = "1"
			case "malformed":
				raw = `{"strict":`
			case "trailing":
				raw = `{} {}`
			case "null":
				raw = `null`
			case "oversize":
				raw = strings.Repeat(" ", (1<<20)+1)
			case "too-many":
				checks := make([]any, 1001)
				for i := range checks {
					checks[i] = map[string]any{"context": fmt.Sprintf("check-%d", i), "app_id": 1}
				}
				data["checks"] = checks
			case "forbidden":
				status = 403
				raw = "private-response"
			case "redirect":
				status = 302
			}
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "GET" || r.URL.EscapedPath() != "/repos/org/repo/branches/release%2F1/protection/required_status_checks" || r.URL.RawQuery != "" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if r.Header.Get("Authorization") != "Bearer read-secret" || r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
					t.Error("unexpected headers")
				}
				if mode == "pagination" {
					w.Header().Set("Link", `<https://unused.invalid/next>; rel="next"`)
				}
				w.Header().Set("Location", "/unexpected")
				w.WriteHeader(status)
				if raw != "" {
					_, _ = io.WriteString(w, raw)
					return
				}
				_ = json.NewEncoder(w).Encode(data)
			}))
			defer srv.Close()
			out, err := NewGitHub(srv.URL, "read-secret", srv.Client()).ReadBranchProtection(context.Background(), "org/repo", "release/1")
			pass := mode == "valid" || mode == "loose" || mode == "empty" || mode == "not-found" || mode == "unbound" || mode == "negative-app" || mode == "missing-app"
			if (err == nil) != pass {
				t.Fatalf("out=%+v err=%v", out, err)
			}
			if calls != 1 {
				t.Fatalf("made %d requests", calls)
			}
			if err != nil {
				if strings.Contains(err.Error(), "private-response") {
					t.Fatal("leaked response")
				}
				return
			}
			if out.Repository != "org/repo" || out.BaseRef != "release/1" || out.Checks == nil {
				t.Fatalf("bad identity %+v", out)
			}
			if out.Strict != (mode != "loose" && mode != "not-found") {
				t.Fatalf("bad strict %+v", out)
			}
			if mode == "empty" || mode == "not-found" {
				if len(out.Checks) != 0 {
					t.Fatalf("unexpected checks %+v", out)
				}
			} else {
				if len(out.Checks) != 1 || out.Checks[0].Name != "test" {
					t.Fatalf("bad checks %+v", out)
				}
				wantApp := int64(1)
				if mode == "unbound" || mode == "negative-app" || mode == "missing-app" {
					wantApp = 0
				}
				if out.Checks[0].AppID != wantApp {
					t.Fatalf("bad app %+v", out)
				}
			}
			encoded, _ := json.Marshal(out)
			if strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "untrusted") {
				t.Fatalf("leaked metadata %s", encoded)
			}
		})
	}
}

func TestBranchProtectionRejectsUnsafeIdentity(t *testing.T) {
	calls := 0
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("unexpected request") })
	client := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport})
	for _, repo := range []string{"", "../repo", "org/..", "org/.", "org/repo?query", "org/repo/extra", "org/%2e"} {
		if _, err := client.ReadBranchProtection(context.Background(), repo, "main"); err == nil {
			t.Fatalf("accepted repo %q", repo)
		}
	}
	for _, ref := range []string{"", "..", ".hidden", "main/../other", "main?query", "main\n", "main\u200b", "main.lock", "/main", "main/", "main//next", "-main", "main@{next}", "main.", "main*"} {
		if _, err := client.ReadBranchProtection(context.Background(), "org/repo", ref); err == nil {
			t.Fatalf("accepted ref %q", ref)
		}
	}
	if calls != 0 {
		t.Fatalf("made %d network requests", calls)
	}
}

func TestBranchProtectionNetworkErrors(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := NewGitHub("http://unused.invalid", "", nil).ReadBranchProtection(ctx, "org/repo", "main")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("transport", func(t *testing.T) {
		want := errors.New("provider unavailable")
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, want })
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadBranchProtection(context.Background(), "org/repo", "main")
		if !errors.Is(err, want) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("body-read", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(failingCommitBody{})}, nil
		})
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadBranchProtection(context.Background(), "org/repo", "main")
		if err == nil || strings.Contains(err.Error(), "sensitive-read-error") {
			t.Fatalf("err=%v", err)
		}
	})
}
