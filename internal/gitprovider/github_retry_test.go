package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ibrahiem9/software-factory/internal/safetycontext"
)

// retryRecorder records the backoff delays the client asks for instead of
// sleeping, so retry tests are deterministic and instant.
type retryRecorder struct {
	mu       sync.Mutex
	sleeps   []time.Duration
	requests atomic.Int64
}

func (r *retryRecorder) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	r.sleeps = append(r.sleeps, d)
	r.mu.Unlock()
	return nil
}

func (r *retryRecorder) recorded() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.sleeps...)
}

func newRetryTestClient(t *testing.T, h http.HandlerFunc) (*GitHubClient, *retryRecorder) {
	t.Helper()
	rec := &retryRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.requests.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	c := NewGitHub(srv.URL, "test-token", srv.Client())
	c.retryBaseDelay = 10 * time.Millisecond
	c.sleep = rec.sleep
	return c, rec
}

const testIssueJSON = `{"number":3,"title":"t","body":"b"}`

func TestGitHubRetryRetriesTransientReadResponses(t *testing.T) {
	reset := time.Now().Add(2 * time.Second).Unix()
	cases := []struct {
		name     string
		respond  func(w http.ResponseWriter)
		wantWait func(time.Duration) bool
	}{
		{
			name:     "503",
			respond:  func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) },
			wantWait: func(d time.Duration) bool { return d == 10*time.Millisecond },
		},
		{
			name:     "502",
			respond:  func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) },
			wantWait: func(d time.Duration) bool { return d == 10*time.Millisecond },
		},
		{
			name: "429-retry-after",
			respond: func(w http.ResponseWriter) {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
			},
			wantWait: func(d time.Duration) bool { return d == 2*time.Second },
		},
		{
			name: "403-secondary-rate-limit-body",
			respond: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit"}`))
			},
			wantWait: func(d time.Duration) bool { return d == 10*time.Millisecond },
		},
		{
			name: "403-primary-rate-limit-headers",
			respond: func(w http.ResponseWriter) {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
				w.WriteHeader(http.StatusForbidden)
			},
			wantWait: func(d time.Duration) bool { return d > 0 && d <= 2*time.Second },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					tc.respond(w)
					return
				}
				_, _ = w.Write([]byte(testIssueJSON))
			})
			issue, err := c.GetIssue(context.Background(), "org", "repo", 3)
			if err != nil {
				t.Fatalf("GetIssue: %v", err)
			}
			if issue.Number != 3 {
				t.Fatalf("issue = %+v", issue)
			}
			if rec.requests.Load() != 2 {
				t.Fatalf("requests = %d, want 2", rec.requests.Load())
			}
			sleeps := rec.recorded()
			if len(sleeps) != 1 {
				t.Fatalf("sleeps = %v, want exactly one backoff", sleeps)
			}
			if !tc.wantWait(sleeps[0]) {
				t.Fatalf("sleep = %v, not the expected wait", sleeps[0])
			}
		})
	}
}

func TestGitHubRetryExhaustsAndReturnsLastResponse(t *testing.T) {
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"message":"unavailable"}`))
	})
	_, err := c.GetIssue(context.Background(), "org", "repo", 3)
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("err = %v, want HTTP 503 with the response body", err)
	}
	if rec.requests.Load() != 3 {
		t.Fatalf("requests = %d, want 3 attempts", rec.requests.Load())
	}
	sleeps := rec.recorded()
	if len(sleeps) != 2 || sleeps[0] != 10*time.Millisecond || sleeps[1] != 20*time.Millisecond {
		t.Fatalf("sleeps = %v, want [10ms 20ms]", sleeps)
	}
}

func TestGitHubRetryDoesNotRetryPlainForbidden(t *testing.T) {
	const body = `{"message":"Resource not accessible by integration"}`
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
	})
	_, err := c.GetIssue(context.Background(), "org", "repo", 3)
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") || !strings.Contains(err.Error(), "Resource not accessible by integration") {
		t.Fatalf("err = %v, want the plain 403 body preserved", err)
	}
	if rec.requests.Load() != 1 || len(rec.recorded()) != 0 {
		t.Fatalf("requests=%d sleeps=%v, want a single attempt", rec.requests.Load(), rec.recorded())
	}
}

func TestGitHubSafeDoRetryRestoresForbiddenBody(t *testing.T) {
	const want = `{"message":"not allowed"}`
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(want))
	})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, c.baseURL+"/repos/org/repo/pulls/7", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.safeDoRetry(c.http, req)
	if err != nil {
		t.Fatalf("safeDoRetry: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != want {
		t.Fatalf("body = %q, want the peeked 403 payload restored", raw)
	}
	if rec.requests.Load() != 1 || len(rec.recorded()) != 0 {
		t.Fatalf("requests=%d sleeps=%v, want a single attempt", rec.requests.Load(), rec.recorded())
	}
}

func TestGitHubRetryStopsWhenContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := c.GetIssue(ctx, "org", "repo", 3)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if rec.requests.Load() != 1 || len(rec.recorded()) != 0 {
		t.Fatalf("requests=%d sleeps=%v, want no retry after cancel", rec.requests.Load(), rec.recorded())
	}
}

func TestGitHubRetrySkipsServerDelayBeyondCap(t *testing.T) {
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := c.GetIssue(context.Background(), "org", "repo", 3)
	if err == nil || !strings.Contains(err.Error(), "HTTP 429") {
		t.Fatalf("err = %v, want the 429 returned to the caller", err)
	}
	if rec.requests.Load() != 1 || len(rec.recorded()) != 0 {
		t.Fatalf("requests=%d sleeps=%v, want no in-client wait over the cap", rec.requests.Load(), rec.recorded())
	}
}

type retryGate struct{ epoch atomic.Int64 }

func (g *retryGate) CurrentEpoch(context.Context) (int64, error) { return g.epoch.Load(), nil }
func (g *retryGate) CheckEpoch(_ context.Context, epoch int64) error {
	if epoch != g.epoch.Load() {
		return errRetryGateStopped
	}
	return nil
}

var errRetryGateStopped = errors.New("fleet epoch stopped")

func TestGitHubRetryDoesNotRetryWhenSafetyGateStops(t *testing.T) {
	gate := &retryGate{}
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(testIssueJSON))
	})
	ctx, err := safetycontext.Pin(context.Background(), gate)
	if err != nil {
		t.Fatal(err)
	}
	gate.epoch.Add(1)
	if _, err := c.GetIssue(ctx, "org", "repo", 3); !errors.Is(err, errRetryGateStopped) {
		t.Fatalf("err = %v, want the stopped gate error", err)
	}
	if rec.requests.Load() != 0 || len(rec.recorded()) != 0 {
		t.Fatalf("requests=%d sleeps=%v, want the gate to stop before any attempt", rec.requests.Load(), rec.recorded())
	}
}

func TestGitHubRetryStopsMidRetryWhenSafetyGateChanges(t *testing.T) {
	gate := &retryGate{}
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gate.epoch.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, err := safetycontext.Pin(context.Background(), gate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetIssue(ctx, "org", "repo", 3); !errors.Is(err, errRetryGateStopped) {
		t.Fatalf("err = %v, want the stopped gate error", err)
	}
	if rec.requests.Load() != 1 || len(rec.recorded()) != 0 {
		t.Fatalf("requests=%d sleeps=%v, want a single attempt stopped by the gate", rec.requests.Load(), rec.recorded())
	}
}

func TestGitHubWritesAreNotRetried(t *testing.T) {
	sha := strings.Repeat("a", 40)
	t.Run("open-pr", func(t *testing.T) {
		c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("unexpected method %s", r.Method)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		_, err := c.OpenPR(context.Background(), OpenPRRequest{Owner: "org", Repo: "repo", Title: "t", Body: "b", Head: "feat/x", Base: "main"})
		if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("err = %v, want HTTP 503", err)
		}
		if rec.requests.Load() != 1 || len(rec.recorded()) != 0 {
			t.Fatalf("requests=%d sleeps=%v, want a single POST", rec.requests.Load(), rec.recorded())
		}
	})
	t.Run("submit-review", func(t *testing.T) {
		c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("unexpected method %s", r.Method)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		_, err := c.SubmitPRReview(context.Background(), PRReviewRequest{Repository: "org/repo", Number: 7, CommitSHA: sha, Event: "APPROVE", Body: "ok"})
		if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("err = %v, want HTTP 503", err)
		}
		if rec.requests.Load() != 1 || len(rec.recorded()) != 0 {
			t.Fatalf("requests=%d sleeps=%v, want a single POST", rec.requests.Load(), rec.recorded())
		}
	})
	t.Run("merge-pr", func(t *testing.T) {
		c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut {
				t.Errorf("unexpected method %s", r.Method)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		_, err := c.MergePR(context.Background(), MergePRRequest{Repository: "org/repo", Number: 7, SHA: sha})
		if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("err = %v, want HTTP 503", err)
		}
		if rec.requests.Load() != 1 || len(rec.recorded()) != 0 {
			t.Fatalf("requests=%d sleeps=%v, want a single PUT", rec.requests.Load(), rec.recorded())
		}
	})
	t.Run("ensure-issue", func(t *testing.T) {
		var posts atomic.Int64
		c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				posts.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if r.URL.Path == "/repos/org/repo" {
				_, _ = w.Write([]byte(`{"id":1,"name":"repo","private":true,"owner":{"login":"org"}}`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		})
		_, err := c.EnsureIssue(context.Background(), "org", "repo", "stable-1", "title", "body")
		if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("err = %v, want HTTP 503", err)
		}
		if posts.Load() != 1 || len(rec.recorded()) != 0 {
			t.Fatalf("posts=%d sleeps=%v, want a single create request", posts.Load(), rec.recorded())
		}
	})
}

type flakyTransport struct {
	failures int
	err      error
	calls    atomic.Int64
	next     http.RoundTripper
}

func (f *flakyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	if f.failures > 0 {
		f.failures--
		return nil, f.err
	}
	return f.next.RoundTrip(r)
}

func TestGitHubRetryRetriesTransportErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"connection-reset", errors.New("read tcp 127.0.0.1:443: connection reset by peer")},
		{"client-timeout", &url.Error{Op: http.MethodGet, URL: "https://api.github.com", Err: context.DeadlineExceeded}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &retryRecorder{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rec.requests.Add(1)
				_, _ = w.Write([]byte(testIssueJSON))
			}))
			defer srv.Close()
			tr := &flakyTransport{failures: 1, err: tc.err, next: srv.Client().Transport}
			c := NewGitHub(srv.URL, "token", &http.Client{Transport: tr})
			c.sleep = rec.sleep
			issue, err := c.GetIssue(context.Background(), "org", "repo", 3)
			if err != nil {
				t.Fatalf("GetIssue: %v", err)
			}
			if issue.Number != 3 {
				t.Fatalf("issue = %+v", issue)
			}
			if tr.calls.Load() != 2 || rec.requests.Load() != 1 {
				t.Fatalf("round trips=%d requests=%d, want one failed round trip then one success", tr.calls.Load(), rec.requests.Load())
			}
			if sleeps := rec.recorded(); len(sleeps) != 1 || sleeps[0] != defaultGitHubRetryBase {
				t.Fatalf("sleeps = %v, want the default 250ms backoff", sleeps)
			}
		})
	}
}

func TestGitHubDirectReadRetriesTransient503(t *testing.T) {
	var calls atomic.Int64
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": 7, "state": "open", "draft": false, "merged": false, "mergeable": true,
			"merge_commit_sha": strings.Repeat("c", 40), "mergeable_state": "clean",
			"head": map[string]any{"sha": strings.Repeat("a", 40)},
			"base": map[string]any{"sha": strings.Repeat("b", 40), "ref": "main", "repo": map[string]any{"full_name": "org/repo"}},
		})
	})
	snap, err := c.ReadPRSnapshot(context.Background(), "org/repo", 7)
	if err != nil {
		t.Fatalf("ReadPRSnapshot: %v", err)
	}
	if snap.Number != 7 || snap.HeadSHA != strings.Repeat("a", 40) {
		t.Fatalf("snapshot = %+v", snap)
	}
	if rec.requests.Load() != 2 {
		t.Fatalf("requests = %d, want a retried direct read", rec.requests.Load())
	}
}

func TestGitHubDirectReadSurfacesErrorAfterRetries(t *testing.T) {
	c, rec := newRetryTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := c.ReadCheckRuns(context.Background(), "org/repo", strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("err = %v, want HTTP 503 after the retry budget", err)
	}
	if rec.requests.Load() != 3 {
		t.Fatalf("requests = %d, want 3 attempts", rec.requests.Load())
	}
}
