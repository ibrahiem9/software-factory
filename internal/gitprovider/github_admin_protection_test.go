package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestGitHubReadAdminProtection(t *testing.T) {
	for _, mode := range []string{
		"enabled", "disabled", "not-found",
		"missing", "null", "bad-type", "case-mismatch",
		"duplicate", "duplicate-mixed", "malformed", "trailing", "null-document",
		"array-document", "oversize", "pagination", "forbidden", "redirect",
	} {
		t.Run(mode, func(t *testing.T) {
			raw := ""
			status := http.StatusOK
			switch mode {
			case "disabled":
				raw = `{"enabled":false,"url":"https://private.invalid/admin"}`
			case "not-found":
				status = http.StatusNotFound
				raw = `{"message":"private-not-found"}`
			case "missing":
				raw = `{}`
			case "null":
				raw = `{"enabled":null}`
			case "bad-type":
				raw = `{"enabled":"true"}`
			case "case-mismatch":
				raw = `{"Enabled":true}`
			case "duplicate":
				raw = `{"enabled":true,"enabled":false}`
			case "duplicate-mixed":
				raw = `{"enabled":true,"enabled":"false"}`
			case "malformed":
				raw = `{"enabled":`
			case "trailing":
				raw = `{"enabled":true} {}`
			case "null-document":
				raw = `null`
			case "array-document":
				raw = `[]`
			case "oversize":
				raw = strings.Repeat(" ", (1<<20)+1)
			case "pagination":
				raw = `{"enabled":true}`
			case "forbidden":
				status = http.StatusForbidden
				raw = "private-response"
			case "redirect":
				status = http.StatusFound
				raw = "private-redirect"
			}
			calls := 0
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodGet || r.URL.EscapedPath() != "/repos/org/repo/branches/release%2F1/protection/enforce_admins" || r.URL.RawQuery != "" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if r.Header.Get("Authorization") != "Bearer read-secret" || r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
					t.Error("unexpected headers")
				}
				header := make(http.Header)
				if mode == "pagination" {
					header.Set("Link", `<https://private.invalid/next>; rel="next"`)
				}
				if mode == "redirect" {
					header.Set("Location", "https://private.invalid/redirect")
				}
				body := raw
				if body == "" {
					body = `{"enabled":true,"url":"https://private.invalid/admin"}`
				}
				return &http.Response{
					StatusCode: status,
					Header:     header,
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    r,
				}, nil
			})
			out, err := NewGitHub("http://api.invalid", "read-secret", &http.Client{Transport: transport}).ReadAdminProtection(context.Background(), "org/repo", "release/1")
			if calls != 1 {
				t.Fatalf("made %d requests", calls)
			}
			pass := mode == "enabled" || mode == "disabled" || mode == "not-found"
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
			wantEnabled := mode == "enabled"
			if out.Enabled != wantEnabled {
				t.Fatalf("enabled=%v, want %v", out.Enabled, wantEnabled)
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{`"repository"`, `"base_ref"`, `"enabled"`} {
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

func TestAdminProtectionRejectsUnsafeIdentity(t *testing.T) {
	calls := 0
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("unexpected request")
	})
	client := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport})
	for _, repo := range []string{"", "../repo", "org/..", "org/.", "org/repo?query", "org/repo/extra", "org/%2e"} {
		if _, err := client.ReadAdminProtection(context.Background(), repo, "main"); err == nil {
			t.Fatalf("accepted repo %q", repo)
		}
	}
	for _, ref := range []string{"", "..", ".hidden", "main/../other", "main?query", "main\n", "main\u200b", "main.lock", "/main", "main/", "main//next", "-main", "main@{next}", "main.", "main*"} {
		if _, err := client.ReadAdminProtection(context.Background(), "org/repo", ref); err == nil {
			t.Fatalf("accepted ref %q", ref)
		}
	}
	if calls != 0 {
		t.Fatalf("made %d network requests", calls)
	}
}

func TestAdminProtectionNetworkErrors(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := NewGitHub("http://unused.invalid", "", nil).ReadAdminProtection(ctx, "org/repo", "main")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("transport", func(t *testing.T) {
		want := errors.New("provider unavailable")
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, want })
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadAdminProtection(context.Background(), "org/repo", "main")
		if !errors.Is(err, want) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("body-read", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(failingCommitBody{})}, nil
		})
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadAdminProtection(context.Background(), "org/repo", "main")
		if err == nil || strings.Contains(err.Error(), "sensitive-read-error") {
			t.Fatalf("err=%v", err)
		}
	})
}
