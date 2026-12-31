package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitHubSubmitPRReview(t *testing.T) {
	sha := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{
			name:   "approve",
			status: http.StatusOK,
			body:   `{"id":55,"user":{"id":9001,"login":"factory-reviewer[bot]"},"state":"APPROVED","commit_id":"` + sha + `"}`,
		},
		{
			name:    "self approval",
			status:  http.StatusUnprocessableEntity,
			body:    `{"message":"Can not approve your own pull request"}`,
			wantErr: ErrReviewSelfApproval,
		},
		{
			name:   "wrong commit in response",
			status: http.StatusOK,
			body:   `{"id":55,"user":{"id":9001,"login":"bot"},"state":"APPROVED","commit_id":"` + other + `"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.RequestURI() != "/repos/org/repo/pulls/7/reviews" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.RequestURI())
				}
				if r.Header.Get("Authorization") != "Bearer secret" {
					t.Errorf("missing auth")
				}
				var got map[string]string
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Errorf("decode body: %v", err)
				}
				if got["commit_id"] != sha || got["event"] != "APPROVE" || got["body"] != "looks good" {
					t.Errorf("unexpected review payload: %#v", got)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			res, err := NewGitHub(server.URL, "secret", server.Client()).SubmitPRReview(context.Background(), PRReviewRequest{
				Repository: "org/repo", Number: 7, CommitSHA: sha, Event: "APPROVE", Body: "looks good",
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if tc.name == "wrong commit in response" {
				if err == nil {
					t.Fatal("accepted mismatched commit")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.ID != 55 || res.UserID != 9001 || res.UserLogin != "factory-reviewer[bot]" || res.State != "APPROVED" || res.CommitSHA != sha {
				t.Fatalf("unexpected review result: %+v", res)
			}
		})
	}
}

func TestGitHubMergePRExactSHA(t *testing.T) {
	sha := strings.Repeat("a", 40)
	merged := strings.Repeat("c", 40)
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{"merged", http.StatusOK, `{"sha":"` + merged + `","merged":true,"message":"Pull Request successfully merged"}`, nil},
		{"head moved", http.StatusConflict, `{"message":"Head branch was modified. Review and try the merge again."}`, ErrHeadMoved},
		{"not mergeable", http.StatusMethodNotAllowed, `{"message":"Pull Request is not mergeable"}`, ErrPRNotMergeable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.RequestURI() != "/repos/org/repo/pulls/7/merge" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.RequestURI())
				}
				var got map[string]string
				_ = json.NewDecoder(r.Body).Decode(&got)
				if got["sha"] != sha || got["merge_method"] != "merge" {
					t.Errorf("merge did not pin exact sha: %#v", got)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			res, err := NewGitHub(server.URL, "secret", server.Client()).MergePR(context.Background(), MergePRRequest{
				Repository: "org/repo", Number: 7, SHA: sha,
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !res.Merged || res.SHA != merged {
				t.Fatalf("unexpected merge result: %+v", res)
			}
		})
	}
}

func TestGitHubFindOpenPR(t *testing.T) {
	sha := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/org/repo/pulls/7" {
			_, _ = w.Write([]byte(`{"number":7,"state":"open","draft":false,"merged":false,"mergeable":true,"merge_commit_sha":"` + strings.Repeat("c", 40) + `","head":{"sha":"` + sha + `","ref":"feat/x"},"base":{"sha":"` + base + `","ref":"main","repo":{"full_name":"org/repo"}},"user":{"id":123,"login":"author"}}`))
			return
		}
		if r.URL.Path != "/repos/org/repo/pulls" || r.URL.Query().Get("head") != "org:feat/x" || r.URL.Query().Get("base") != "main" {
			t.Errorf("unexpected request: %s", r.URL.RequestURI())
		}
		_, _ = w.Write([]byte(`[
			{"number":7,"head":{"ref":"feat/x"},"base":{"ref":"main"}},
			{"number":8,"head":{"ref":"other"},"base":{"ref":"main"}}
		]`))
	}))
	defer server.Close()
	snap, err := NewGitHub(server.URL, "secret", server.Client()).FindOpenPR(context.Background(), "org/repo", "feat/x", "main")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Number != 7 || snap.HeadSHA != sha || snap.BaseSHA != base || snap.AuthorID != 123 || snap.AuthorLogin != "author" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func TestGitHubReadAuthenticatedUser(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"id":123,"login":"octocat"}`))
	}))
	defer server.Close()
	user, err := NewGitHub(server.URL, "secret", server.Client()).ReadAuthenticatedUser(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if user.ID != 123 || user.Login != "octocat" {
		t.Fatalf("unexpected user: %+v", user)
	}
}
