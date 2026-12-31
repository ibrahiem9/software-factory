package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const smokeScope = `{"job_id":"test","profile":"stub-smoke","tool":"stub","destination":"local"}`

func TestFactorySmokeChecksThenCompletes(t *testing.T) {
	var actions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actions = append(actions, r.URL.Path)
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer scoped-test-token" {
			t.Error("missing scoped authorization")
		}
		b, _ := io.ReadAll(r.Body)
		if string(b) != smokeScope {
			t.Errorf("scope changed: %s", b)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := runFactorySmoke(context.Background(), srv.URL, "scoped-test-token", smokeScope, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actions, []string{"/capabilities/check", "/capabilities/check", "/capabilities/check", "/capabilities/complete"}) {
		t.Fatalf("unexpected broker actions: %v", actions)
	}
}

func TestFactorySmokeDeniesRevocationExpiryAndOutage(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()
			if err := runFactorySmoke(context.Background(), srv.URL, "scoped", smokeScope, time.Millisecond); err == nil {
				t.Fatal("broker denial allowed smoke success")
			}
			if calls != 2 {
				t.Fatalf("denied grant continued to be used: %d calls", calls)
			}
		})
	}
}

func TestFactorySmokeCompletionDeniedAfterStop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/capabilities/complete" {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	if err := runFactorySmoke(context.Background(), srv.URL, "scoped", smokeScope, time.Millisecond); err == nil {
		t.Fatal("stop before completion recorded successful smoke")
	}
}

func TestFactorySmokeDoesNotFollowCredentialRedirect(t *testing.T) {
	forwarded := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded = true
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if err := runFactorySmoke(context.Background(), srv.URL, "scoped", smokeScope, time.Millisecond); err == nil || forwarded {
		t.Fatalf("redirect was accepted or leaked credential: forwarded=%t err=%v", forwarded, err)
	}
}

func TestFactorySmokeStartupDoesNotLoadLegacyConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	t.Setenv("FACTORY_SMOKE_BROKER_URL", srv.URL)
	t.Setenv("FACTORY_SMOKE_GRANT", "scoped")
	t.Setenv("FACTORY_SMOKE_SCOPE", smokeScope)
	t.Setenv("RUNTIME_ADAPTER", "invalid-no-model-configuration")
	t.Setenv("DATABASE_URL", "invalid-no-database")
	if err := run(); err == nil || !strings.Contains(err.Error(), "broker denied") {
		t.Fatalf("isolated smoke accessed legacy setup: %v", err)
	}
}
