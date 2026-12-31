package gitprovider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGitHubPRSnapshot(t *testing.T) {
	good := func() map[string]any {
		return map[string]any{"number": 7, "state": "open", "draft": false, "merged": false, "mergeable": true, "merge_commit_sha": strings.Repeat("c", 40), "mergeable_state": "dirty", "head": map[string]any{"sha": strings.Repeat("a", 40)}, "base": map[string]any{"sha": strings.Repeat("b", 40), "ref": "main", "repo": map[string]any{"full_name": "Org/Repo"}}}
	}
	for _, name := range []string{"valid", "draft", "closed", "mergeable-false", "mergeable-null", "mergeable-omitted", "missing-merge-sha", "null-merge-sha", "number", "repository", "missing-draft", "null-draft", "missing-merged", "null-merged", "missing-head", "bad-base", "bad-merge-sha", "uppercase-merge-sha", "zero-merge-sha", "wrong-type-merge-sha", "wrong-type-mergeability", "unknown-state", "oversize", "malformed", "unauthorized", "rate-limit", "not-found", "redirect"} {
		t.Run(name, func(t *testing.T) {
			data := good()
			switch name {
			case "draft":
				data["draft"] = true
			case "closed":
				data["state"] = "closed"
				data["merged"] = true
			case "mergeable-false":
				data["mergeable"] = false
			case "mergeable-null":
				data["mergeable"] = nil
			case "mergeable-omitted":
				delete(data, "mergeable")
			case "missing-merge-sha":
				delete(data, "merge_commit_sha")
			case "null-merge-sha":
				data["merge_commit_sha"] = nil
			case "number":
				data["number"] = 8
			case "repository":
				data["base"].(map[string]any)["repo"] = map[string]string{"full_name": "other/repo"}
			case "missing-draft":
				delete(data, "draft")
			case "null-draft":
				data["draft"] = nil
			case "missing-merged":
				delete(data, "merged")
			case "null-merged":
				data["merged"] = nil
			case "missing-head":
				delete(data, "head")
			case "bad-base":
				data["base"].(map[string]any)["sha"] = "short"
			case "bad-merge-sha":
				data["merge_commit_sha"] = strings.Repeat("z", 40)
			case "uppercase-merge-sha":
				data["merge_commit_sha"] = strings.Repeat("C", 40)
			case "zero-merge-sha":
				data["merge_commit_sha"] = strings.Repeat("0", 40)
			case "wrong-type-merge-sha":
				data["merge_commit_sha"] = 42
			case "wrong-type-mergeability":
				data["mergeable"] = "true"
			case "unknown-state":
				data["state"] = "unknown"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.RequestURI() != "/repos/org/repo/pulls/7" || r.Header.Get("Authorization") != "Bearer read-secret" {
					t.Errorf("unexpected provider request: %s %s", r.Method, r.URL)
				}
				switch name {
				case "oversize":
					_, _ = w.Write([]byte(strings.Repeat(" ", (1<<20)+1)))
					return
				case "malformed":
					_, _ = w.Write([]byte(`{"number":`))
					return
				case "rate-limit":
					w.WriteHeader(429)
					return
				case "not-found":
					w.WriteHeader(404)
					return
				case "unauthorized":
					w.WriteHeader(401)
					_, _ = w.Write([]byte("sensitive response"))
					return
				case "redirect":
					w.Header().Set("Location", "/unexpected")
					w.WriteHeader(302)
					return
				}
				_ = json.NewEncoder(w).Encode(data)
			}))
			defer server.Close()
			snapshot, err := NewGitHub(server.URL, "read-secret", server.Client()).ReadPRSnapshot(context.Background(), "org/repo", 7)
			ok := name == "valid" || name == "draft" || name == "closed" || name == "mergeable-false" || name == "mergeable-null" || name == "mergeable-omitted" || name == "missing-merge-sha" || name == "null-merge-sha"
			if (err == nil) != ok {
				t.Fatalf("snapshot=%+v error=%v", snapshot, err)
			}
			if ok {
				wantMergeability := "mergeable"
				wantMergeCommitSHA := strings.Repeat("c", 40)
				switch name {
				case "mergeable-false":
					wantMergeability = "conflicting"
				case "mergeable-null", "mergeable-omitted":
					wantMergeability = "unknown"
				case "missing-merge-sha", "null-merge-sha":
					wantMergeCommitSHA = ""
				}
				want := PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), BaseRef: "main", State: "open", Draft: false, Merged: false, Mergeability: wantMergeability, MergeCommitSHA: wantMergeCommitSHA}
				if name == "draft" {
					want.Draft = true
				}
				if name == "closed" {
					want.State = "closed"
					want.Merged = true
				}
				if snapshot != want {
					t.Fatalf("snapshot=%+v want=%+v", snapshot, want)
				}
				encoded, err := json.Marshal(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				var returned map[string]any
				if err := json.Unmarshal(encoded, &returned); err != nil {
					t.Fatal(err)
				}
				if len(returned) != 10 || returned["mergeable_state"] != nil || returned["mergeability"] != wantMergeability || returned["merge_commit_sha"] != wantMergeCommitSHA {
					t.Fatalf("unexpected returned snapshot fields: %s", encoded)
				}
			}
			if err != nil && strings.Contains(err.Error(), "sensitive response") {
				t.Fatal("leaked response")
			}
		})
	}
}

func TestSnapshotRejectsUnsafeIdentity(t *testing.T) {
	client := NewGitHub("http://unused.invalid", "", nil)
	for _, repo := range []string{"../repo", "org/..", "org/repo?x=y", "org/repo/extra", "org/%2e%2e"} {
		if _, err := client.ReadPRSnapshot(context.Background(), repo, 7); err == nil {
			t.Fatalf("accepted %q", repo)
		}
	}
	if _, err := client.ReadPRSnapshot(context.Background(), "org/repo", 0); err == nil {
		t.Fatal("accepted zero PR")
	}
}
