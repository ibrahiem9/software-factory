package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type memoryBlobs struct {
	objects map[string][]byte
	puts    int
}

func (b *memoryBlobs) Put(_ context.Context, k string, v []byte, _ string) error {
	b.puts++
	b.objects[k] = append([]byte(nil), v...)
	return nil
}
func (b *memoryBlobs) Get(_ context.Context, k string) ([]byte, error) { return b.objects[k], nil }
func (b *memoryBlobs) Exists(_ context.Context, k string) (bool, error) {
	_, ok := b.objects[k]
	return ok, nil
}
func (b *memoryBlobs) URI(k string) string { return "s3://test/" + k }

type memoryStore struct {
	records  map[string]Record
	reserves int
}

func (s *memoryStore) Lock(context.Context, string) (func(), error) { return func() {}, nil }
func (s *memoryStore) Check(_ context.Context, m Manifest, sha, raw string, approvedVersion int) error {
	if r, ok := s.records[fmt.Sprintf("%s/%d", m.ProjectKey, m.Version)]; ok && (r.ManifestSHA != sha || r.ArtifactSHA != m.ArtifactSHA256 || r.ManifestYAML != raw) {
		return ErrConflict
	}
	return nil
}
func (s *memoryStore) Reserve(_ context.Context, m Manifest, sha, uri, artifactURI, raw, actor string) (Record, bool, error) {
	k := fmt.Sprintf("%s/%d", m.ProjectKey, m.Version)
	if r, ok := s.records[k]; ok {
		if r.ManifestSHA != sha || r.ArtifactSHA != m.ArtifactSHA256 || r.ManifestYAML != raw {
			return Record{}, false, ErrConflict
		}
		return r, false, nil
	}
	r := Record{ID: uuid.New(), ProjectID: uuid.New(), ProjectKey: m.ProjectKey, Version: m.Version, ManifestSHA: sha, ArtifactSHA: m.ArtifactSHA256, ManifestURI: uri, ArtifactURI: artifactURI, ManifestYAML: raw, Status: "validated"}
	s.records[k] = r
	s.reserves++
	return r, true, nil
}
func (s *memoryStore) Pending(context.Context) ([]Record, error) {
	var out []Record
	for _, r := range s.records {
		if r.Status != "ready" {
			out = append(out, r)
		}
	}
	return out, nil
}
func (s *memoryStore) update(id uuid.UUID, f func(*Record)) {
	for k, r := range s.records {
		if r.ID == id {
			f(&r)
			s.records[k] = r
		}
	}
}
func (s *memoryStore) MarkRepo(_ context.Context, id uuid.UUID, repoID int64) error {
	s.update(id, func(r *Record) { r.RepoReady = true; r.RepoID.Int64 = repoID; r.RepoID.Valid = true })
	return nil
}
func (s *memoryStore) MarkNamespace(_ context.Context, id uuid.UUID) error {
	s.update(id, func(r *Record) { r.NamespaceReady = true })
	return nil
}
func (s *memoryStore) MarkReady(_ context.Context, id uuid.UUID) error {
	s.update(id, func(r *Record) { r.Status = "ready" })
	return nil
}

type memoryRepos struct {
	creates  int
	exists   bool
	failOnce bool
}

func (r *memoryRepos) FindPrivateRepo(context.Context, string, string) (int64, bool, error) {
	if r.exists {
		return 42, true, nil
	}
	return 0, false, nil
}

func (r *memoryRepos) EnsurePrivateRepo(context.Context, string, string) (int64, error) {
	if !r.exists {
		r.creates++
		r.exists = true
	}
	if r.failOnce {
		r.failOnce = false
		return 0, errors.New("lost repository create response")
	}
	return 42, nil
}

type memoryNamespaces struct {
	creates  int
	exists   bool
	failOnce bool
}

func (n *memoryNamespaces) Ensure(context.Context, string, string) error {
	if !n.exists {
		n.creates++
		n.exists = true
	}
	if n.failOnce {
		n.failOnce = false
		return errors.New("lost namespace create response")
	}
	return nil
}

func fixture() ([]byte, []byte) {
	artifact := []byte("private research")
	h := sha256.Sum256(artifact)
	manifest := fmt.Sprintf("api_version: factory/v1\nproject_key: room-bookings\nversion: 1\nowner_org: acme\nrepo: acme/room-bookings\nnamespace: factory-room-bookings\nartifact_sha256: %s\ndeliverable: Scheduling app\naudience: Staff\nacceptance_criteria: [Bookings can be created]\nrun_budget_usd: 40\ndaily_budget_usd: 20\nmax_concurrent_jobs: 2\nprofiles: [github-code]\npreview_target: internal-k3d\nplan_approver: operator1\nfinal_reviewer: reviewer1\n", hex.EncodeToString(h[:]))
	return []byte(manifest), artifact
}

func TestDeliveryReplayAndReconciliation(t *testing.T) {
	b := &memoryBlobs{objects: map[string][]byte{}}
	store := &memoryStore{records: map[string]Record{}}
	repos := &memoryRepos{failOnce: true}
	ns := &memoryNamespaces{failOnce: true}
	s := &Service{Store: store, Blobs: b, Repos: repos, Namespaces: ns, Policy: Policy{MaxConcurrentJobs: 4, AllowedProfiles: map[string]bool{"github-code": true}, AllowedPreviewTargets: map[string]bool{"internal-k3d": true}, AllowedReviewers: map[string]bool{"operator1": true, "reviewer1": true}}}
	m, a := fixture()
	first, created, err := s.Deliver(context.Background(), m, a, 0)
	if err == nil || !created || first.ID == uuid.Nil {
		t.Fatalf("first delivery = %+v %v %v", first, created, err)
	}
	if err := s.Reconcile(context.Background()); err == nil {
		t.Fatal("expected namespace response failure")
	}
	if err := s.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, created, err := s.Deliver(context.Background(), m, a, 0)
	if err != nil || created || second.ID != first.ID || second.Status != "ready" {
		t.Fatalf("replay = %+v %v %v", second, created, err)
	}
	if repos.creates != 1 || ns.creates != 1 || store.reserves != 1 || b.puts != 2 {
		t.Fatalf("duplicate effects: repos=%d namespaces=%d reserves=%d puts=%d", repos.creates, ns.creates, store.reserves, b.puts)
	}
	changed := []byte(strings.Replace(string(m), "Scheduling app", "Different app", 1))
	_, _, err = s.Deliver(context.Background(), changed, a, 0)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("changed manifest = %v, want conflict", err)
	}
	if b.puts != 2 {
		t.Fatalf("conflicting delivery wrote %d objects", b.puts-2)
	}
	for key := range b.objects {
		if !strings.Contains(key, "/manifests/") {
			b.objects[key] = []byte("tampered")
		}
	}
	if _, _, err = s.Deliver(context.Background(), m, a, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("tampered stored object: %v", err)
	}
}

func TestManifestRejectsUnsafeInputsBeforeEffects(t *testing.T) {
	m, a := fixture()
	p := Policy{MaxConcurrentJobs: 4, AllowedProfiles: map[string]bool{"github-code": true}, AllowedPreviewTargets: map[string]bool{"internal-k3d": true}, AllowedReviewers: map[string]bool{"operator1": true, "reviewer1": true}}
	for _, change := range []string{"unknown_field: yes\n", "", "check_commands: ['go test ./...; curl example.com']\n", "run_budget_usd: .nan\n"} {
		input := append(append([]byte{}, m...), []byte(change)...)
		if change == "" {
			input = append([]byte{}, m...)
			a = []byte("changed")
		}
		if _, _, err := Decode(input, a, p); err == nil {
			t.Fatalf("accepted invalid manifest: %q", change)
		}
		a = []byte("private research")
	}
}

func TestExistingRepoIDNeverCreatesRepo(t *testing.T) {
	m, a := fixture()
	m = append(m, []byte("existing_repo_id: 99\n")...)
	b := &memoryBlobs{objects: map[string][]byte{}}
	store := &memoryStore{records: map[string]Record{}}
	repos := &memoryRepos{}
	s := &Service{Store: store, Blobs: b, Repos: repos, Namespaces: &memoryNamespaces{}, Policy: Policy{MaxConcurrentJobs: 4, AllowedProfiles: map[string]bool{"github-code": true}, AllowedPreviewTargets: map[string]bool{"internal-k3d": true}, AllowedReviewers: map[string]bool{"operator1": true, "reviewer1": true}}}
	if _, _, err := s.Deliver(context.Background(), m, a, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("existing missing repo: %v", err)
	}
	if repos.creates != 0 || store.reserves != 0 || b.puts != 0 {
		t.Fatalf("unexpected side effects: repo=%d reserves=%d puts=%d", repos.creates, store.reserves, b.puts)
	}
}
