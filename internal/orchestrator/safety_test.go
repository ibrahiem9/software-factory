package orchestrator_test

import (
	"context"
	"errors"
	"github.com/google/uuid"
	orch "github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
	"net/http"
	"testing"
)

var errSafetyTest = errors.New("fleet stopped or stale epoch")

type testSafety struct {
	epoch       int64
	unavailable bool
}

func (g *testSafety) CurrentEpoch(context.Context) (int64, error) {
	if g.unavailable {
		return 0, errSafetyTest
	}
	return g.epoch, nil
}
func (g *testSafety) CheckEpoch(_ context.Context, epoch int64) error {
	if g.unavailable || epoch != g.epoch {
		return errSafetyTest
	}
	return nil
}

type epochStore struct {
	*fakeStore
	gate *testSafety
}

func (s epochStore) ProjectByRepo(ctx context.Context, repo string) (orch.Project, error) {
	p, e := s.fakeStore.ProjectByRepo(ctx, repo)
	s.gate.epoch++
	return p, e
}
func (s epochStore) PendingPR(ctx context.Context, id uuid.UUID) (worker.PendingPR, bool, error) {
	r, ok, e := s.fakeStore.PendingPR(ctx, id)
	s.gate.epoch++
	return r, ok, e
}
func TestGlobalSafetyDeniesIngestionApprovalAndReconcile(t *testing.T) {
	gate := &testSafety{unavailable: true}
	in := &orch.Ingestor{Safety: gate}
	if _, e := in.Ingest(context.Background(), "owner/repo", orch.IssueRef{}, true); !errors.Is(e, errSafetyTest) {
		t.Fatalf("ingest: %v", e)
	}
	rc := &orch.Reconciler{Safety: gate}
	if _, e := rc.ReconcileOnce(context.Background()); !errors.Is(e, errSafetyTest) {
		t.Fatalf("reconcile: %v", e)
	}
	for _, decision := range []string{orch.DecisionResume, orch.DecisionApprove, orch.DecisionVerify, orch.DecisionSkip} {
		t.Run(decision, func(t *testing.T) {
			interactor, store := newInteractor(t, "")
			interactor.Safety = gate
			if _, e := interactor.Handle(context.Background(), http.Header{}, interactiveBody(t, uuid.New(), decision)); !errors.Is(e, errSafetyTest) {
				t.Fatalf("approval: %v", e)
			}
			if len(store.reopened)+len(store.verifyEnqueued)+len(store.prCompleted) != 0 {
				t.Fatal("stopped approval changed task state")
			}
		})
	}
}
func TestIngestionRejectsEpochChangeBeforeQueueWrite(t *testing.T) {
	in, store, project := newIngestor(t)
	gate := &testSafety{}
	in.Safety = gate
	in.Store = epochStore{store, gate}
	if _, e := in.Ingest(context.Background(), project.RepoFullName, orch.IssueRef{Number: 1, Title: "task"}, true); !errors.Is(e, errSafetyTest) {
		t.Fatalf("ingest: %v", e)
	}
	if store.jobs != 0 {
		t.Fatal("stale operation queued a job")
	}
}
func TestApprovalRechecksPinnedEpochBeforePRCall(t *testing.T) {
	interactor, store := newInteractor(t, "")
	gate := &testSafety{}
	id := uuid.New()
	store.pendingPR[id] = worker.PendingPR{Owner: "owner", Repo: "repo", Head: "feature", Base: "main"}
	provider := &fakeProvider{}
	interactor.Provider = provider
	interactor.Safety = gate
	interactor.Store = epochStore{store, gate}
	if _, e := interactor.Handle(context.Background(), http.Header{}, interactiveBody(t, id, orch.DecisionApprove)); !errors.Is(e, errSafetyTest) {
		t.Fatalf("approval: %v", e)
	}
	if provider.calls != 0 {
		t.Fatal("stale approval opened a PR")
	}
}
