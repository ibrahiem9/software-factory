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

func TestGitHubReadForcePushProtection(t *testing.T) {
	const enabledBody = `{"url":"https://private.invalid/branch","required_status_checks":{"strict":true,"contexts":["private-check"]},"allow_force_pushes":{"enabled":true},"required_pull_request_reviews":{"dismissal_restrictions":{"users":[{"login":"private-login"}]}}}`
	const disabledBody = `{"url":"https://private.invalid/branch","allow_force_pushes":{"enabled":false},"required_pull_request_reviews":{"dismissal_restrictions":{"users":[{"login":"private-login"}]}}}`
	for _, mode := range []string{
		"enabled", "disabled", "not-found", "missing", "null",
		"missing-enabled", "null-enabled", "bad-type-string", "bad-type-number",
		"bad-shape-array", "bad-shape-bool",
		"duplicate", "duplicate-mixed", "duplicate-metadata", "duplicate-nested-metadata",
		"malformed", "trailing", "empty", "null-document", "array-document", "scalar-document",
		"oversize", "pagination", "forbidden", "redirect",
	} {
		t.Run(mode, func(t *testing.T) {
			raw := enabledBody
			status := http.StatusOK
			switch mode {
			case "disabled":
				raw = disabledBody
			case "not-found":
				status = http.StatusNotFound
				raw = `{"message":"private-not-found"}`
			case "missing":
				raw = `{"url":"https://private.invalid/branch"}`
			case "null":
				raw = `{"allow_force_pushes":null}`
			case "missing-enabled":
				raw = `{"allow_force_pushes":{}}`
			case "null-enabled":
				raw = `{"allow_force_pushes":{"enabled":null}}`
			case "bad-type-string":
				raw = `{"allow_force_pushes":{"enabled":"true"}}`
			case "bad-type-number":
				raw = `{"allow_force_pushes":{"enabled":1}}`
			case "bad-shape-array":
				raw = `{"allow_force_pushes":[]}`
			case "bad-shape-bool":
				raw = `{"allow_force_pushes":true}`
			case "duplicate":
				raw = `{"allow_force_pushes":{"enabled":true,"enabled":false}}`
			case "duplicate-mixed":
				raw = `{"allow_force_pushes":{"enabled":true,"enabled":"false"}}`
			case "duplicate-metadata":
				raw = `{"url":"https://private.invalid/a","url":"https://private.invalid/b","allow_force_pushes":{"enabled":true}}`
			case "duplicate-nested-metadata":
				raw = `{"required_pull_request_reviews":{"dismissal_restrictions":{"users":[],"users":[]}},"allow_force_pushes":{"enabled":true}}`
			case "malformed":
				raw = `{"allow_force_pushes":`
			case "trailing":
				raw = `{"allow_force_pushes":{"enabled":true}} {}`
			case "empty":
				raw = ``
			case "null-document":
				raw = `null`
			case "array-document":
				raw = `[]`
			case "scalar-document":
				raw = `true`
			case "oversize":
				raw = strings.Repeat(" ", (1<<20)+1)
			case "pagination":
				// pagination is signalled by the response header below.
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
				if r.Method != http.MethodGet || r.URL.EscapedPath() != "/repos/org/repo/branches/release%2F1/protection" || r.URL.RawQuery != "" {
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
				return &http.Response{
					StatusCode: status,
					Header:     header,
					Body:       io.NopCloser(strings.NewReader(raw)),
					Request:    r,
				}, nil
			})
			out, err := NewGitHub("http://api.invalid", "read-secret", &http.Client{Transport: transport}).ReadForcePushProtection(context.Background(), "org/repo", "release/1")
			if calls != 1 {
				t.Fatalf("made %d requests", calls)
			}
			pass := mode == "enabled" || mode == "disabled" || mode == "not-found" || mode == "missing" || mode == "null"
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
			switch mode {
			case "enabled", "disabled":
				if out.Enabled == nil {
					t.Fatalf("missing enabled observation: %+v", out)
				}
				want := mode == "enabled"
				if *out.Enabled != want {
					t.Fatalf("enabled=%v, want %v", *out.Enabled, want)
				}
			default:
				if out.Enabled != nil {
					t.Fatalf("unknown setting was populated: %+v", out)
				}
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
			if mode == "enabled" && string(encoded) != `{"repository":"org/repo","base_ref":"release/1","enabled":true}` {
				t.Fatalf("result was not sanitized: %s", encoded)
			}
		})
	}
}

func TestForcePushProtectionRejectsUnsafeIdentity(t *testing.T) {
	calls := 0
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("unexpected request")
	})
	client := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport})
	for _, repo := range []string{"", "../repo", "org/..", "org/.", "org/repo?query", "org/repo/extra", "org/%2e"} {
		if _, err := client.ReadForcePushProtection(context.Background(), repo, "main"); err == nil {
			t.Fatalf("accepted repo %q", repo)
		}
	}
	for _, ref := range []string{"", "..", ".hidden", "main/../other", "main?query", "main\n", "main\u200b", "main.lock", "/main", "main/", "main//next", "-main", "main@{next}", "main.", "main*"} {
		if _, err := client.ReadForcePushProtection(context.Background(), "org/repo", ref); err == nil {
			t.Fatalf("accepted ref %q", ref)
		}
	}
	if calls != 0 {
		t.Fatalf("made %d network requests", calls)
	}
}

func TestForcePushProtectionNetworkErrors(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := NewGitHub("http://unused.invalid", "", nil).ReadForcePushProtection(ctx, "org/repo", "main")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("transport", func(t *testing.T) {
		want := errors.New("provider unavailable")
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, want })
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadForcePushProtection(context.Background(), "org/repo", "main")
		if !errors.Is(err, want) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("body-read", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(failingCommitBody{})}, nil
		})
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadForcePushProtection(context.Background(), "org/repo", "main")
		if err == nil || strings.Contains(err.Error(), "sensitive-read-error") {
			t.Fatalf("err=%v", err)
		}
	})
}
