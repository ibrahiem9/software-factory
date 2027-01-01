package gitprovider_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ibrahiem9/software-factory/internal/gitprovider"
)

func TestGitHub_OpenPR_Created(t *testing.T) {
	var gotAuth, gotAccept, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/acme/widgets/pulls" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number":12,"html_url":"https://github.com/acme/widgets/pull/12","state":"open"}`))
	}))
	defer srv.Close()

	c := gitprovider.NewGitHub(srv.URL, "secret-pat", srv.Client())
	pr, err := c.OpenPR(context.Background(), gitprovider.OpenPRRequest{
		Owner: "acme", Repo: "widgets", Title: "t", Body: "b", Head: "feat/x", Base: "main",
	})
	if err != nil {
		t.Fatalf("OpenPR: %v", err)
	}
	if pr.Number != 12 || pr.URL != "https://github.com/acme/widgets/pull/12" || pr.State != "open" {
		t.Errorf("PR = %+v, not decoded from response", pr)
	}
	if gotAuth != "Bearer secret-pat" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer secret-pat")
	}
	if gotAccept != "application/vnd.github+json" {
		t.Errorf("Accept = %q, want the GitHub media type", gotAccept)
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(gotBody), &sent); err != nil {
		t.Fatalf("request body not JSON: %v", err)
	}
	if sent["head"] != "feat/x" || sent["base"] != "main" || sent["title"] != "t" {
		t.Errorf("request body = %v, missing head/base/title", sent)
	}
}

// GitHub returns 422 (not Gitea's 409) when a PR for the same head→base already
// exists; the client resolves it via the head/base query filter so the
// dispatcher's single infra-error retry is idempotent.
func TestGitHub_OpenPR_UnprocessableResolvesToExisting(t *testing.T) {
	var listQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"A pull request already exists for acme:feat/x."}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/pulls":
			listQuery = r.URL.RawQuery
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[
				{"number":5,"html_url":"https://github.com/acme/widgets/pull/5","state":"open","head":{"ref":"feat/x"},"base":{"ref":"main"}}
			]`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	c := gitprovider.NewGitHub(srv.URL, "tok", srv.Client())
	pr, err := c.OpenPR(context.Background(), gitprovider.OpenPRRequest{
		Owner: "acme", Repo: "widgets", Head: "feat/x", Base: "main",
	})
	if err != nil {
		t.Fatalf("OpenPR: %v", err)
	}
	if pr.Number != 5 {
		t.Errorf("PR number = %d, want 5 (the matching head→base)", pr.Number)
	}
	// The find query must qualify head as owner:branch and filter by base.
	if !strings.Contains(listQuery, "head=acme%3Afeat%2Fx") || !strings.Contains(listQuery, "base=main") {
		t.Errorf("find query = %q, want head=acme:feat/x & base=main", listQuery)
	}
}

// A 422 with no matching open PR (a genuinely invalid request) surfaces as an
// error rather than a silent success.
func TestGitHub_OpenPR_UnprocessableNoMatchErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Validation Failed"}`))
		case http.MethodGet:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	c := gitprovider.NewGitHub(srv.URL, "tok", srv.Client())
	_, err := c.OpenPR(context.Background(), gitprovider.OpenPRRequest{Owner: "a", Repo: "b", Head: "h", Base: "m"})
	if err == nil || !strings.Contains(err.Error(), "no matching open PR") {
		t.Fatalf("err = %v, want a no-matching-PR error", err)
	}
}

func TestGitHub_OpenPR_ServerErrorPropagates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`boom`))
	}))
	defer srv.Close()

	c := gitprovider.NewGitHub(srv.URL, "tok", srv.Client())
	_, err := c.OpenPR(context.Background(), gitprovider.OpenPRRequest{Owner: "a", Repo: "b", Head: "h", Base: "m"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v, want an HTTP 500 error", err)
	}
}

func TestGitHub_GetIssue(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/widgets/issues/7" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"number":7,"title":"Slice 1","body":"build the core spine"}`))
	}))
	defer srv.Close()

	c := gitprovider.NewGitHub(srv.URL, "tok", srv.Client())
	iss, err := c.GetIssue(context.Background(), "acme", "widgets", 7)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if iss.Number != 7 || iss.Title != "Slice 1" || iss.Body != "build the core spine" {
		t.Errorf("issue = %+v, not decoded", iss)
	}
}

// ListOpenIssuesByLabel filters by state+label and drops pull requests (which
// GitHub's /issues endpoint also returns), carrying each issue's labels through.
func TestGitHub_ListOpenIssuesByLabel(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/widgets/issues" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[
			{"number":2,"title":"Slice 1","body":"spine","labels":[{"name":"agent-go"},{"name":"bug"}]},
			{"number":9,"title":"a PR","body":"x","labels":[{"name":"agent-go"}],"pull_request":{"url":"https://api.github.com/repos/acme/widgets/pulls/9"}},
			{"number":3,"title":"Slice 2","body":"more","labels":[{"name":"agent-go"}]}
		]`))
	}))
	defer srv.Close()

	c := gitprovider.NewGitHub(srv.URL, "tok", srv.Client())
	issues, err := c.ListOpenIssuesByLabel(context.Background(), "acme", "widgets", "agent-go")
	if err != nil {
		t.Fatalf("ListOpenIssuesByLabel: %v", err)
	}
	if len(issues) != 2 {
		t.Fatalf("got %d issues, want 2 (PR #9 filtered out)", len(issues))
	}
	if issues[0].Number != 2 || issues[1].Number != 3 {
		t.Errorf("issue numbers = %d,%d, want 2,3", issues[0].Number, issues[1].Number)
	}
	if len(issues[0].Labels) != 2 || issues[0].Labels[0] != "agent-go" || issues[0].Labels[1] != "bug" {
		t.Errorf("issue labels = %v, want [agent-go bug]", issues[0].Labels)
	}
	if !strings.Contains(gotQuery, "state=open") || !strings.Contains(gotQuery, "labels=agent-go") {
		t.Errorf("query = %q, want state=open & labels=agent-go", gotQuery)
	}
}

// ListAllOpenIssues must omit the label filter, paginate like the existing
// issue lookup, carry labels through, and drop pull requests returned by the
// issues endpoint.
func TestGitHub_ListAllOpenIssuesPaginatesAndSkipsPRs(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/widgets/issues" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("state") != "open" || q.Get("per_page") != "100" {
			t.Errorf("query = %q, want state=open & per_page=100", r.URL.RawQuery)
		}
		if q.Has("labels") {
			t.Errorf("query = %q, all-open listing must not send a labels filter", r.URL.RawQuery)
		}
		page := q.Get("page")
		pages = append(pages, page)
		w.WriteHeader(http.StatusOK)
		if page == "1" {
			items := make([]map[string]any, 100)
			items[0] = map[string]any{"number": 2, "title": "Unlabeled", "body": "spine"}
			items[1] = map[string]any{
				"number": 9, "title": "a PR", "body": "x",
				"pull_request": map[string]any{"url": "https://api.github.com/repos/acme/widgets/pulls/9"},
			}
			for i := 2; i < len(items); i++ {
				items[i] = map[string]any{"number": i + 10, "title": "filler", "body": "b"}
			}
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"number": 200, "title": "Second page", "body": "more", "labels": []map[string]string{{"name": "bug"}}},
		})
	}))
	defer srv.Close()

	c := gitprovider.NewGitHub(srv.URL, "tok", srv.Client())
	issues, err := c.ListAllOpenIssues(context.Background(), "acme", "widgets")
	if err != nil {
		t.Fatalf("ListAllOpenIssues: %v", err)
	}
	if len(issues) != 100 {
		t.Fatalf("got %d issues, want 100 (PR #9 filtered out, both pages included)", len(issues))
	}
	if issues[0].Number != 2 || len(issues[0].Labels) != 0 {
		t.Errorf("first issue = %+v, want unlabeled issue #2", issues[0])
	}
	if issues[len(issues)-1].Number != 200 || len(issues[len(issues)-1].Labels) != 1 || issues[len(issues)-1].Labels[0] != "bug" {
		t.Errorf("last issue = %+v, want page-2 issue #200 with bug label", issues[len(issues)-1])
	}
	for _, iss := range issues {
		if iss.Number == 9 {
			t.Fatal("pull request #9 was returned as an issue")
		}
	}
	if len(pages) != 2 || pages[0] != "1" || pages[1] != "2" {
		t.Errorf("pages requested = %v, want [1 2]", pages)
	}
}

// NewGitHub defaults the base URL to the public API host when given an empty string.
func TestGitHub_DefaultBaseURL(t *testing.T) {
	c := gitprovider.NewGitHub("", "tok", nil)
	if c == nil {
		t.Fatal("NewGitHub returned nil")
	}
	// No network call — just assert construction succeeds with an empty baseURL.
	// (The default is exercised end-to-end by the live smoke in B8b.)
}
