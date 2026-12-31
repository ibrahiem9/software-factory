package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestGitHubReadGitCommit(t *testing.T) {
	sha, tree, base, head := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	for _, name := range []string{
		"valid", "root", "single-parent", "octopus", "hundred-parents", "too-many-parents",
		"missing-sha", "null-sha", "wrong-sha", "sha-number", "missing-tree", "null-tree", "tree-string",
		"missing-tree-sha", "null-tree-sha", "bad-tree-sha", "zero-tree-sha", "uppercase-tree-sha", "tree-sha-number",
		"missing-parents", "null-parents", "parents-object", "null-parent", "parent-string", "missing-parent-sha",
		"null-parent-sha", "parent-sha-number", "bad-parent-sha", "zero-parent-sha", "uppercase-parent-sha", "duplicate-parent",
		"malformed", "trailing-document", "null", "oversize", "non200", "redirect",
	} {
		t.Run(name, func(t *testing.T) {
			data := map[string]any{
				"sha": sha, "tree": map[string]any{"sha": tree, "url": "https://unused.invalid/tree"},
				"parents": []any{map[string]any{"sha": base, "url": "https://unused.invalid/base"}, map[string]any{"sha": head}},
				"author":  map[string]any{"email": "private@example.invalid"}, "message": "private-message",
				"url": "https://unused.invalid/commit", "verification": map[string]any{"payload": "private-payload"},
			}
			raw := ""
			status := http.StatusOK
			parent := func() map[string]any { return data["parents"].([]any)[0].(map[string]any) }
			switch name {
			case "root":
				data["parents"] = []any{}
			case "single-parent":
				data["parents"] = data["parents"].([]any)[:1]
			case "octopus", "hundred-parents", "too-many-parents":
				count := 3
				if name == "hundred-parents" {
					count = 100
				}
				if name == "too-many-parents" {
					count = 101
				}
				parents := make([]any, count)
				for i := range parents {
					parents[i] = map[string]any{"sha": fmt.Sprintf("%040x", i+1)}
				}
				data["parents"] = parents
			case "missing-sha":
				delete(data, "sha")
			case "null-sha":
				data["sha"] = nil
			case "wrong-sha":
				data["sha"] = head
			case "sha-number":
				data["sha"] = 1
			case "missing-tree":
				delete(data, "tree")
			case "null-tree":
				data["tree"] = nil
			case "tree-string":
				data["tree"] = tree
			case "missing-tree-sha":
				delete(data["tree"].(map[string]any), "sha")
			case "null-tree-sha":
				data["tree"].(map[string]any)["sha"] = nil
			case "bad-tree-sha":
				data["tree"].(map[string]any)["sha"] = "short"
			case "zero-tree-sha":
				data["tree"].(map[string]any)["sha"] = strings.Repeat("0", 40)
			case "uppercase-tree-sha":
				data["tree"].(map[string]any)["sha"] = strings.ToUpper(tree)
			case "tree-sha-number":
				data["tree"].(map[string]any)["sha"] = 1
			case "missing-parents":
				delete(data, "parents")
			case "null-parents":
				data["parents"] = nil
			case "parents-object":
				data["parents"] = map[string]any{}
			case "null-parent":
				data["parents"].([]any)[0] = nil
			case "parent-string":
				data["parents"].([]any)[0] = base
			case "missing-parent-sha":
				delete(parent(), "sha")
			case "null-parent-sha":
				parent()["sha"] = nil
			case "parent-sha-number":
				parent()["sha"] = 1
			case "bad-parent-sha":
				parent()["sha"] = "short"
			case "zero-parent-sha":
				parent()["sha"] = strings.Repeat("0", 40)
			case "uppercase-parent-sha":
				parent()["sha"] = strings.ToUpper(base)
			case "duplicate-parent":
				data["parents"].([]any)[1].(map[string]any)["sha"] = base
			case "malformed":
				raw = `{"sha":`
			case "trailing-document":
				raw = `{} {}`
			case "null":
				raw = `null`
			case "oversize":
				raw = strings.Repeat(" ", (1<<20)+1)
			case "non200":
				status = http.StatusForbidden
				raw = "sensitive-response"
			case "redirect":
				status = http.StatusFound
			}
			var calls int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/repos/org/repo/git/commits/"+sha {
					t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.RequestURI())
				}
				if r.Header.Get("Authorization") != "Bearer read-secret" || r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
					t.Errorf("unexpected provider headers")
				}
				w.Header().Set("Location", "/unexpected")
				w.WriteHeader(status)
				if raw != "" {
					_, _ = w.Write([]byte(raw))
					return
				}
				_ = json.NewEncoder(w).Encode(data)
			}))
			defer server.Close()
			got, err := NewGitHub(server.URL, "read-secret", server.Client()).ReadGitCommit(context.Background(), "org/repo", sha)
			ok := name == "valid" || name == "root" || name == "single-parent" || name == "octopus" || name == "hundred-parents"
			if (err == nil) != ok {
				t.Fatalf("commit=%+v error=%v", got, err)
			}
			if atomic.LoadInt32(&calls) != 1 {
				t.Fatalf("made %d provider calls", calls)
			}
			if err != nil {
				if strings.Contains(err.Error(), "sensitive-response") {
					t.Fatal("leaked provider body")
				}
				return
			}
			if got.SHA != sha || got.TreeSHA != tree || got.ParentSHAs == nil {
				t.Fatalf("bad sanitized commit: %+v", got)
			}
			if name == "valid" && !reflect.DeepEqual(got.ParentSHAs, []string{base, head}) {
				t.Fatalf("bad ordered parents: %v", got.ParentSHAs)
			}
			wantParents := len(data["parents"].([]any))
			if len(got.ParentSHAs) != wantParents {
				t.Fatalf("parents=%v, want %d", got.ParentSHAs, wantParents)
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			if len(fields) != 3 || fields["sha"] != sha || fields["tree_sha"] != tree || fields["parent_shas"] == nil {
				t.Fatalf("unexpected sanitized fields: %s", encoded)
			}
			for _, private := range []string{"private-", "example.invalid", "unused.invalid", "author", "message", "verification", "url"} {
				if strings.Contains(string(encoded), private) {
					t.Fatalf("leaked %q: %s", private, encoded)
				}
			}
		})
	}
}

func TestReadGitCommitRejectsUnsafeIdentityWithoutNetwork(t *testing.T) {
	var calls int32
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("unexpected request")
	})
	client := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport})
	sha := strings.Repeat("a", 40)
	for _, repo := range []string{"", "../repo", "./repo", "org/..", "org/.", "org/./repo", "org/repo?x=y", "org/repo#fragment", "org/repo/extra", "org/%2e%2e"} {
		if _, err := client.ReadGitCommit(context.Background(), repo, sha); err == nil {
			t.Fatalf("accepted repository %q", repo)
		}
	}
	for _, bad := range []string{"", "short", strings.Repeat("A", 40), strings.Repeat("g", 40), strings.Repeat("0", 40), sha + "a", sha + "?x=y"} {
		if _, err := client.ReadGitCommit(context.Background(), "org/repo", bad); err == nil {
			t.Fatalf("accepted SHA %q", bad)
		}
	}
	if calls != 0 {
		t.Fatalf("made %d network requests for invalid identity", calls)
	}
}

func TestReadGitCommitContextAndNetworkErrors(t *testing.T) {
	sha := strings.Repeat("a", 40)
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := NewGitHub("http://unused.invalid", "", nil).ReadGitCommit(ctx, "org/repo", sha)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error=%v, want canceled", err)
		}
	})
	t.Run("transport", func(t *testing.T) {
		want := errors.New("provider unavailable")
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, want })
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadGitCommit(context.Background(), "org/repo", sha)
		if !errors.Is(err, want) {
			t.Fatalf("error=%v, want transport error", err)
		}
	})
	t.Run("body-read", func(t *testing.T) {
		transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(failingCommitBody{})}, nil
		})
		_, err := NewGitHub("http://unused.invalid", "", &http.Client{Transport: transport}).ReadGitCommit(context.Background(), "org/repo", sha)
		if err == nil || strings.Contains(err.Error(), "sensitive-read-error") {
			t.Fatalf("error=%v, want sanitized body error", err)
		}
	})
}

type failingCommitBody struct{}

func (failingCommitBody) Read([]byte) (int, error) { return 0, errors.New("sensitive-read-error") }
