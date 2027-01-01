package orchestrator_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/gitprovider"
	orch "github.com/ibrahiem9/software-factory/internal/orchestrator"
)

// fakeLister is an in-memory gitprovider.IssueLister keyed by "owner/repo".
type fakeLister struct {
	byRepo     map[string][]gitprovider.Issue
	err        error
	calls      int
	labelCalls []string
	allCalls   int
}

func (f *fakeLister) ListOpenIssuesByLabel(_ context.Context, owner, repo, label string) ([]gitprovider.Issue, error) {
	f.calls++
	f.labelCalls = append(f.labelCalls, label)
	if f.err != nil {
		return nil, f.err
	}
	return f.byRepo[owner+"/"+repo], nil
}

func (f *fakeLister) ListAllOpenIssues(_ context.Context, owner, repo string) ([]gitprovider.Issue, error) {
	f.calls++
	f.allCalls++
	if f.err != nil {
		return nil, f.err
	}
	return f.byRepo[owner+"/"+repo], nil
}

// labelOnlyLister implements IssueLister but not AllOpenIssuesLister, like the
// Gitea client.
type labelOnlyLister struct {
	calls int
}

func (f *labelOnlyLister) ListOpenIssuesByLabel(_ context.Context, _, _ string, _ string) ([]gitprovider.Issue, error) {
	f.calls++
	return nil, nil
}

func newPoller(store orch.Store, lister gitprovider.IssueLister) *orch.Poller {
	log := slog.New(slog.NewTextHandler(testWriter{}, nil))
	return &orch.Poller{
		Store:    store,
		Lister:   lister,
		Ingestor: &orch.Ingestor{Store: store, Log: log, RuntimeType: "stub"},
		Log:      log,
	}
}

// testWriter discards log output in tests.
type testWriter struct{}

func (testWriter) Write(p []byte) (int, error) { return len(p), nil }

func TestPoller_IngestsLabeledIssues(t *testing.T) {
	store := newFakeStore()
	store.projects["acme/widgets"] = orch.Project{ID: uuid.New(), RepoFullName: "acme/widgets", TriggerLabel: "agent-go"}
	lister := &fakeLister{byRepo: map[string][]gitprovider.Issue{
		"acme/widgets": {
			{Number: 2, Title: "Slice 1", Body: "spine", Labels: []string{"agent-go"}},
			{Number: 3, Title: "Slice 2", Body: "more", Labels: []string{"agent-go"}},
		},
	}}

	p := newPoller(store, lister)
	created, err := p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if created != 2 {
		t.Errorf("created = %d, want 2", created)
	}
	if store.jobs != 2 {
		t.Errorf("jobs created = %d, want 2", store.jobs)
	}
}

// A second pass over the same issues must create nothing: CreateTask is
// idempotent, so polling needs no last-seen cursor.
func TestPoller_SecondPassIsIdempotent(t *testing.T) {
	store := newFakeStore()
	store.projects["acme/widgets"] = orch.Project{ID: uuid.New(), RepoFullName: "acme/widgets", TriggerLabel: "agent-go"}
	lister := &fakeLister{byRepo: map[string][]gitprovider.Issue{
		"acme/widgets": {{Number: 2, Title: "Slice 1", Labels: []string{"agent-go"}}},
	}}

	p := newPoller(store, lister)
	if _, err := p.PollOnce(context.Background()); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	created, err := p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if created != 0 {
		t.Errorf("second pass created = %d, want 0 (idempotent)", created)
	}
	if store.jobs != 1 {
		t.Errorf("total jobs = %d, want 1", store.jobs)
	}
}

// The label gate still applies on the polling path: the lister filters server
// side, but an issue that slips through without the trigger label is not
// ingested.
func TestPoller_LabelGateApplies(t *testing.T) {
	store := newFakeStore()
	store.projects["acme/widgets"] = orch.Project{ID: uuid.New(), RepoFullName: "acme/widgets", TriggerLabel: "agent-go"}
	lister := &fakeLister{byRepo: map[string][]gitprovider.Issue{
		"acme/widgets": {{Number: 4, Title: "no trigger", Labels: []string{"wontfix"}}},
	}}

	p := newPoller(store, lister)
	created, err := p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if created != 0 {
		t.Errorf("created = %d, want 0 (label gate)", created)
	}
}

// The default trigger label remains an exact label filter: an unlabeled issue
// is not ingested even when the lister returns it.
func TestPoller_DefaultLabelIgnoresUnlabeledIssues(t *testing.T) {
	store := newFakeStore()
	store.projects["acme/widgets"] = orch.Project{ID: uuid.New(), RepoFullName: "acme/widgets", TriggerLabel: orch.DefaultTriggerLabel}
	lister := &fakeLister{byRepo: map[string][]gitprovider.Issue{
		"acme/widgets": {
			{Number: 4, Title: "No trigger label"},
			{Number: 5, Title: "Labeled", Labels: []string{orch.DefaultTriggerLabel}},
		},
	}}

	p := newPoller(store, lister)
	created, err := p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if created != 1 || store.jobs != 1 {
		t.Fatalf("created = %d, jobs = %d, want 1, 1", created, store.jobs)
	}
	if lister.allCalls != 0 {
		t.Errorf("all-open lister calls = %d, want 0 for default label", lister.allCalls)
	}
	if len(lister.labelCalls) != 1 || lister.labelCalls[0] != orch.DefaultTriggerLabel {
		t.Errorf("label lister calls = %v, want [%s]", lister.labelCalls, orch.DefaultTriggerLabel)
	}
	for _, task := range store.tasks {
		if task.issue != 5 {
			t.Errorf("ingested issue = %d, want only labeled issue #5", task.issue)
		}
	}
}

// trigger_label="*" uses the all-open-issues GitHub lister, ingests an
// unlabeled issue, and still drops pull requests.
func TestPoller_AllOpenIssuesIngestsUnlabeledAndSkipsPullRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/acme/widgets/issues" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("state") != "open" || q.Get("per_page") != "100" {
			t.Errorf("query = %q, want state=open & per_page=100", r.URL.RawQuery)
		}
		if q.Has("labels") {
			t.Errorf("query = %q, all-open polling must not send a labels filter", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"number": 4, "title": "Unlabeled work", "body": "do it"},
			{
				"number": 9, "title": "A pull request", "body": "x",
				"pull_request": map[string]any{"url": "https://api.github.com/repos/acme/widgets/pulls/9"},
			},
		})
	}))
	defer srv.Close()

	store := newFakeStore()
	store.projects["acme/widgets"] = orch.Project{
		ID: uuid.New(), RepoFullName: "acme/widgets", TriggerLabel: orch.AllOpenIssuesTriggerLabel,
	}
	p := newPoller(store, gitprovider.NewGitHub(srv.URL, "tok", srv.Client()))

	created, err := p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if created != 1 || store.jobs != 1 {
		t.Fatalf("created = %d, jobs = %d, want 1, 1", created, store.jobs)
	}
	if len(store.tasks) != 1 {
		t.Fatalf("tasks = %d, want 1", len(store.tasks))
	}
	for _, task := range store.tasks {
		if task.issue != 4 {
			t.Errorf("ingested issue = %d, want unlabeled issue #4 (not PR #9)", task.issue)
		}
	}

	// Polling is still idempotent in all-open mode.
	created, err = p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	if created != 0 || store.jobs != 1 {
		t.Errorf("second pass created = %d, jobs = %d, want 0, 1", created, store.jobs)
	}
}

// An all-open project on a provider without AllOpenIssuesLister is skipped,
// rather than falling back to a literal "*" label filter.
func TestPoller_AllOpenIssuesUnsupportedListerIsSkipped(t *testing.T) {
	store := newFakeStore()
	store.projects["acme/widgets"] = orch.Project{
		ID: uuid.New(), RepoFullName: "acme/widgets", TriggerLabel: orch.AllOpenIssuesTriggerLabel,
	}
	lister := &labelOnlyLister{}

	p := newPoller(store, lister)
	created, err := p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if created != 0 || lister.calls != 0 {
		t.Errorf("created = %d, label calls = %d, want 0, 0", created, lister.calls)
	}
}

// A per-project listing error is logged and skipped; the other projects still
// get swept.
func TestPoller_PerProjectErrorIsSkipped(t *testing.T) {
	store := newFakeStore()
	store.projects["acme/widgets"] = orch.Project{ID: uuid.New(), RepoFullName: "acme/widgets", TriggerLabel: "agent-go"}
	lister := &fakeLister{err: errors.New("github down")}

	p := newPoller(store, lister)
	created, err := p.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce returned a hard error, want soft-skip: %v", err)
	}
	if created != 0 {
		t.Errorf("created = %d, want 0", created)
	}
}
