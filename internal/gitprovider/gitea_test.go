package gitprovider_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
)

func TestGitea_OpenPR_Created(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/acme/widgets/pulls" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number":12,"html_url":"http://gitea/acme/widgets/pulls/12","state":"open"}`))
	}))
	defer srv.Close()

	c := gitprovider.NewGitea(srv.URL, "secret-token", srv.Client())
	pr, err := c.OpenPR(context.Background(), gitprovider.OpenPRRequest{
		Owner: "acme", Repo: "widgets", Title: "t", Body: "b", Head: "feat/x", Base: "main",
	})
	if err != nil {
		t.Fatalf("OpenPR: %v", err)
	}
	if pr.Number != 12 || pr.URL != "http://gitea/acme/widgets/pulls/12" || pr.State != "open" {
		t.Errorf("PR = %+v, not decoded from response", pr)
	}
	if gotAuth != "token secret-token" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "token secret-token")
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(gotBody), &sent); err != nil {
		t.Fatalf("request body not JSON: %v", err)
	}
	if sent["head"] != "feat/x" || sent["base"] != "main" || sent["title"] != "t" {
		t.Errorf("request body = %v, missing head/base/title", sent)
	}
}

// A 409 (PR already exists) is resolved by listing open PRs and matching
// head→base, so the dispatcher's single infra-error retry is idempotent.
func TestGitea_OpenPR_ConflictResolvesToExisting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"pull request already exists"}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/acme/widgets/pulls"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[
				{"number":3,"html_url":"http://gitea/pulls/3","state":"open","head":{"ref":"other"},"base":{"ref":"main"}},
				{"number":5,"html_url":"http://gitea/pulls/5","state":"open","head":{"ref":"feat/x"},"base":{"ref":"main"}}
			]`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	c := gitprovider.NewGitea(srv.URL, "tok", srv.Client())
	pr, err := c.OpenPR(context.Background(), gitprovider.OpenPRRequest{
		Owner: "acme", Repo: "widgets", Head: "feat/x", Base: "main",
	})
	if err != nil {
		t.Fatalf("OpenPR: %v", err)
	}
	if pr.Number != 5 {
		t.Errorf("PR number = %d, want 5 (the matching head→base)", pr.Number)
	}
}

func TestGitea_OpenPR_ServerErrorPropagates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`boom`))
	}))
	defer srv.Close()

	c := gitprovider.NewGitea(srv.URL, "tok", srv.Client())
	_, err := c.OpenPR(context.Background(), gitprovider.OpenPRRequest{Owner: "a", Repo: "b", Head: "h", Base: "m"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v, want an HTTP 500 error", err)
	}
}

// ListOpenIssuesByLabel filters by state+label and asks Gitea to exclude PRs
// (type=issues), carrying each issue's labels through.
func TestGitea_ListOpenIssuesByLabel(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repos/acme/widgets/issues" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[
			{"number":2,"title":"Slice 1","body":"spine","labels":[{"name":"agent-go"}]},
			{"number":3,"title":"Slice 2","body":"more","labels":[{"name":"agent-go"},{"name":"fix"}]}
		]`))
	}))
	defer srv.Close()

	c := gitprovider.NewGitea(srv.URL, "tok", srv.Client())
	issues, err := c.ListOpenIssuesByLabel(context.Background(), "acme", "widgets", "agent-go")
	if err != nil {
		t.Fatalf("ListOpenIssuesByLabel: %v", err)
	}
	if len(issues) != 2 || issues[0].Number != 2 || issues[1].Number != 3 {
		t.Fatalf("issues = %+v, want #2 and #3", issues)
	}
	if len(issues[1].Labels) != 2 || issues[1].Labels[1] != "fix" {
		t.Errorf("issue #3 labels = %v, want [agent-go fix]", issues[1].Labels)
	}
	if !strings.Contains(gotQuery, "state=open") || !strings.Contains(gotQuery, "labels=agent-go") || !strings.Contains(gotQuery, "type=issues") {
		t.Errorf("query = %q, want state=open & labels=agent-go & type=issues", gotQuery)
	}
}
