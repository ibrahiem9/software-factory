package gitprovider_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
)

func TestGitHub_EnsurePrivateRepoExisting(t *testing.T) {
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/widgets" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":42,"name":"widgets","private":true,"owner":{"login":"Acme"}}`)
	}))
	defer srv.Close()

	id, err := gitprovider.NewGitHub(srv.URL, "tok", srv.Client()).EnsurePrivateRepo(context.Background(), "acme", "widgets")
	if err != nil || id != 42 {
		t.Fatalf("EnsurePrivateRepo = (%d, %v), want (42, nil)", id, err)
	}
	if len(methods) != 1 || methods[0] != http.MethodGet {
		t.Errorf("methods = %v, want only GET", methods)
	}
}

func TestGitHub_EnsurePrivateRepoCreatesPrivate(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/orgs/acme/repos":
			body, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":43,"name":"widgets","private":true,"owner":{"login":"acme"}}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	id, err := gitprovider.NewGitHub(srv.URL, "tok", srv.Client()).EnsurePrivateRepo(context.Background(), "acme", "widgets")
	if err != nil || id != 43 {
		t.Fatalf("EnsurePrivateRepo = (%d, %v), want (43, nil)", id, err)
	}
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("create body is not JSON: %v", err)
	}
	if request["name"] != "widgets" || request["private"] != true {
		t.Errorf("create request = %v, want private widgets repo", request)
	}
}

func TestGitHub_EnsurePrivateRepo422RechecksForReplay(t *testing.T) {
	gets := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			gets++
			if gets == 1 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":44,"name":"widgets","private":true,"owner":{"login":"acme"}}`)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"message":"name already exists"}`)
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()

	id, err := gitprovider.NewGitHub(srv.URL, "tok", srv.Client()).EnsurePrivateRepo(context.Background(), "acme", "widgets")
	if err != nil || id != 44 || gets != 2 {
		t.Fatalf("EnsurePrivateRepo = (%d, %v), GET count %d; want (44, nil), 2 GETs", id, err, gets)
	}
}

func TestGitHub_EnsurePrivateRepoRejectsPublicOrWrongOwner(t *testing.T) {
	for _, tc := range []struct {
		name string
		json string
	}{
		{name: "public", json: `{"id":1,"name":"widgets","private":false,"owner":{"login":"acme"}}`},
		{name: "wrong owner", json: `{"id":1,"name":"widgets","private":true,"owner":{"login":"other"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.json)
			}))
			defer srv.Close()
			if _, err := gitprovider.NewGitHub(srv.URL, "tok", srv.Client()).EnsurePrivateRepo(context.Background(), "acme", "widgets"); err == nil {
				t.Fatal("EnsurePrivateRepo succeeded for repository that fails ownership/privacy validation")
			}
		})
	}
}
