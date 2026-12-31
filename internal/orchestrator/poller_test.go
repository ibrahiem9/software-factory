package orchestrator_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	orch "github.com/ibrahiem9/software-factory-public/internal/orchestrator"
)

// fakeLister is an in-memory gitprovider.IssueLister keyed by "owner/repo".
type fakeLister struct {
	byRepo map[string][]gitprovider.Issue
	err    error
	calls  int
}

func (f *fakeLister) ListOpenIssuesByLabel(_ context.Context, owner, repo, _ string) ([]gitprovider.Issue, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.byRepo[owner+"/"+repo], nil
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
