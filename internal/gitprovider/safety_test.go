package gitprovider_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/safetycontext"
)

var errProviderStopped = errors.New("stale fleet epoch")

type providerGate struct{ epoch atomic.Int64 }

func (g *providerGate) CurrentEpoch(context.Context) (int64, error) { return g.epoch.Load(), nil }
func (g *providerGate) CheckEpoch(_ context.Context, epoch int64) error {
	if epoch != g.epoch.Load() {
		return errProviderStopped
	}
	return nil
}
func TestGitHubRechecksEpochBetweenLookupAndCreate(t *testing.T) {
	gate := &providerGate{}
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Error("stale operation sent a create request")
		}
		gate.epoch.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	ctx, err := safetycontext.Pin(context.Background(), gate)
	if err != nil {
		t.Fatal(err)
	}
	_, err = gitprovider.NewGitHub(srv.URL, "token", srv.Client()).EnsurePrivateRepo(ctx, "acme", "widgets")
	if !errors.Is(err, errProviderStopped) {
		t.Fatalf("create: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("provider requests=%d", requests.Load())
	}
}
func TestProviderRedirectRechecksEpoch(t *testing.T) {
	for _, provider := range []string{"github", "gitea"} {
		t.Run(provider, func(t *testing.T) {
			gate := &providerGate{}
			var requests atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				gate.epoch.Add(1)
				http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
			}))
			defer srv.Close()
			ctx, e := safetycontext.Pin(context.Background(), gate)
			if e != nil {
				t.Fatal(e)
			}
			if provider == "github" {
				_, e = gitprovider.NewGitHub(srv.URL, "token", srv.Client()).GetIssue(ctx, "owner", "repo", 1)
			} else {
				_, e = gitprovider.NewGitea(srv.URL, "token", srv.Client()).GetIssue(ctx, "owner", "repo", 1)
			}
			if !errors.Is(e, errProviderStopped) {
				t.Fatalf("redirect: %v", e)
			}
			if requests.Load() != 1 {
				t.Fatalf("redirect escaped safety boundary: %d", requests.Load())
			}
		})
	}
}
