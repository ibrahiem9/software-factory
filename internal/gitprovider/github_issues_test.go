package gitprovider_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
)

func TestGitHubEnsureIssueCreatesAndReplaysClosedIssue(t *testing.T) {
	posts := 0
	var stored map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if privateIssueRepo(w, r) {
			return
		}
		if r.URL.Path != "/repos/acme/widgets/issues" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.Method == http.MethodPost {
			posts++
			if err := json.NewDecoder(r.Body).Decode(&stored); err != nil {
				t.Error(err)
			}
			stored["number"], stored["state"] = 12, "closed"
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(stored)
			return
		}
		if r.URL.Query().Get("state") != "all" {
			t.Errorf("replay must include closed issues")
		}
		if stored == nil {
			_, _ = w.Write([]byte(`[]`))
		} else {
			_ = json.NewEncoder(w).Encode([]any{stored})
		}
	}))
	defer srv.Close()
	c := gitprovider.NewGitHub(srv.URL, "token", srv.Client())
	for i := 0; i < 2; i++ {
		issue, err := c.EnsureIssue(context.Background(), "acme", "widgets", "run:task", "Build", "Source and checks")
		if err != nil || issue.Number != 12 || issue.Body != "Source and checks\n\n<!-- factory-issue:run:task -->" {
			t.Fatalf("EnsureIssue = (%+v, %v)", issue, err)
		}
	}
	if posts != 1 {
		t.Fatalf("POST count = %d, want 1", posts)
	}
}

func TestGitHubEnsureIssuePaginatesAndSkipsPRs(t *testing.T) {
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if privateIssueRepo(w, r) {
			return
		}
		if r.Method != http.MethodGet {
			t.Fatalf("unexpected create after existing marker")
		}
		gets++
		if r.URL.Query().Get("page") == "1" {
			items := make([]map[string]any, 100)
			for i := range items {
				items[i] = map[string]any{"number": i + 1, "body": "unrelated"}
			}
			items[0] = map[string]any{"number": 1, "body": "body\n\n<!-- factory-issue:id -->", "pull_request": map[string]any{}}
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"number": 101, "title": "title", "body": "body\n\n<!-- factory-issue:id -->"}})
	}))
	defer srv.Close()
	c := gitprovider.NewGitHub(srv.URL, "token", srv.Client())
	issue, err := c.EnsureIssue(context.Background(), "acme", "widgets", "id", "title", "body")
	if err != nil || issue.Number != 101 || gets != 2 {
		t.Fatalf("EnsureIssue = (%+v, %v), GETs = %d", issue, err, gets)
	}
}

func TestGitHubEnsureIssueRecoversLostCreateResponse(t *testing.T) {
	posts := 0
	var stored map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if privateIssueRepo(w, r) {
			return
		}
		if r.Method == http.MethodPost {
			posts++
			_ = json.NewDecoder(r.Body).Decode(&stored)
			stored["number"] = 3
			// Creation committed remotely; connection drops before the reply.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		if stored == nil {
			_, _ = w.Write([]byte(`[]`))
		} else {
			_ = json.NewEncoder(w).Encode([]any{stored})
		}
	}))
	defer srv.Close()
	c := gitprovider.NewGitHub(srv.URL, "token", srv.Client())
	if _, err := c.EnsureIssue(context.Background(), "acme", "widgets", "id", "title", "body"); err == nil {
		t.Fatal("lost create response must fail this delivery")
	}
	// A new client represents a restarted publisher.
	c = gitprovider.NewGitHub(srv.URL, "token", srv.Client())
	issue, err := c.EnsureIssue(context.Background(), "acme", "widgets", "id", "title", "body")
	if err != nil || issue.Number != 3 || posts != 1 {
		t.Fatalf("replay = (%+v, %v), POSTs = %d", issue, err, posts)
	}
}

func TestGitHubEnsureIssueRejectsConflictingContent(t *testing.T) {
	for _, changed := range []string{"title", "body"} {
		t.Run(changed, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if privateIssueRepo(w, r) {
					return
				}
				if r.Method != http.MethodGet {
					t.Error("conflict must not create")
				}
				item := map[string]any{"number": 1, "title": "title", "body": "body\n\n<!-- factory-issue:id -->"}
				item[changed] = "edited " + item[changed].(string)
				_ = json.NewEncoder(w).Encode([]any{item})
			}))
			defer srv.Close()
			c := gitprovider.NewGitHub(srv.URL, "token", srv.Client())
			if _, err := c.EnsureIssue(context.Background(), "acme", "widgets", "id", "title", "body"); err == nil {
				t.Fatal("conflicting issue must require a revised plan")
			}
		})
	}
}

func privateIssueRepo(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/repos/acme/widgets" {
		return false
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "name": "widgets", "private": true, "owner": map[string]string{"login": "acme"}})
	return true
}

func TestGitHubEnsureIssueRejectsPublicRepositoryBeforePublication(t *testing.T) {
	issueCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/widgets" {
			_, _ = w.Write([]byte(`{"id":42,"name":"widgets","private":false,"owner":{"login":"acme"}}`))
			return
		}
		issueCalls++
		http.Error(w, "must not publish", 500)
	}))
	defer srv.Close()
	c := gitprovider.NewGitHub(srv.URL, "token", srv.Client())
	if _, err := c.EnsureIssue(context.Background(), "acme", "widgets", "id", "title", "private source excerpt"); err == nil {
		t.Fatal("published to public repository")
	}
	if issueCalls != 0 {
		t.Fatalf("issue API called %d times", issueCalls)
	}
}

func TestGitHubFindIssueNeverCreates(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(strconv.FormatBool(conflict), func(t *testing.T) {
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if privateIssueRepo(w, r) {
					return
				}
				if r.Method != http.MethodGet {
					posts++
					http.Error(w, "lookup cannot create", 500)
					return
				}
				if conflict {
					_ = json.NewEncoder(w).Encode([]map[string]any{{"number": 1, "title": "edited", "body": "body\n\n<!-- factory-issue:id -->"}})
				} else {
					_, _ = io.WriteString(w, "[]")
				}
			}))
			defer srv.Close()
			c := gitprovider.NewGitHub(srv.URL, "token", srv.Client())
			_, found, err := c.FindIssue(context.Background(), "acme", "widgets", "id", "title", "body")
			if found || (err != nil) != conflict || posts != 0 {
				t.Fatalf("FindIssue: found=%v error=%v POSTs=%d", found, err, posts)
			}
		})
	}
}
