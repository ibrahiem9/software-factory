package intake

import (
	"context"
	"errors"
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

type stopAfterRepo struct {
	*memoryRepos
	gate *testSafety
}

func (r stopAfterRepo) EnsurePrivateRepo(ctx context.Context, owner, name string) (int64, error) {
	id, err := r.memoryRepos.EnsurePrivateRepo(ctx, owner, name)
	r.gate.epoch++ // stop+resume while provider was in flight
	return id, err
}

func TestIntakeSafetyDeniesBeforeEffectsAndPinsProvisioningEpoch(t *testing.T) {
	gate := &testSafety{unavailable: true}
	s := &Service{Safety: gate}
	// A missing policy store must deny even before calling any intake adapter.
	if _, _, err := s.Deliver(context.Background(), nil, nil, 0); !errors.Is(err, errSafetyTest) {
		t.Fatalf("deliver: %v", err)
	}
	if err := s.Reconcile(context.Background()); !errors.Is(err, errSafetyTest) {
		t.Fatalf("reconcile: %v", err)
	}
	gate.unavailable = false
	b := &memoryBlobs{objects: map[string][]byte{}}
	store := &memoryStore{records: map[string]Record{}}
	repos := &memoryRepos{}
	ns := &memoryNamespaces{}
	s = &Service{Safety: gate, Store: store, Blobs: b, Repos: stopAfterRepo{repos, gate}, Namespaces: ns,
		Policy: Policy{MaxConcurrentJobs: 4, AllowedProfiles: map[string]bool{"github-code": true}, AllowedPreviewTargets: map[string]bool{"internal-k3d": true}, AllowedReviewers: map[string]bool{"operator1": true, "reviewer1": true}}}
	m, a := fixture()
	record, created, err := s.Deliver(context.Background(), m, a, 0)
	if !errors.Is(err, errSafetyTest) || !created {
		t.Fatalf("delivery after epoch change: %v %v", created, err)
	}
	if repos.creates != 1 || ns.creates != 0 || record.NamespaceReady {
		t.Fatalf("stale operation continued: repos=%d namespaces=%d", repos.creates, ns.creates)
	}
	if !record.RepoReady {
		t.Fatal("completed provider effect was not retained for reconciliation")
	}
	// Only a fresh reconciliation in the recovered epoch can continue.
	if err := s.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if repos.creates != 1 || ns.creates != 1 {
		t.Fatalf("reconcile duplicated effects: %d %d", repos.creates, ns.creates)
	}
}
