// Tests the single RunSideEffects impl against real go-git: a real working repo
// is committed and pushed to a real (bare) origin, the artifact is written to an
// in-memory BlobStore, and the PR is opened through a fake GitProvider (the
// Gitea client has its own httptest coverage). Real git I/O over a fake model —
// fixtures > mocks (AGENTS.md).
package stub_side_effects_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/stub_side_effects"
	"github.com/ibrahiem9/software-factory-public/internal/worker"

	"github.com/google/uuid"
)

// --- fakes ------------------------------------------------------------------

type memBlob struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemBlob() *memBlob { return &memBlob{objects: map[string][]byte{}} }

func (m *memBlob) Put(_ context.Context, key string, body []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(body))
	copy(cp, body)
	m.objects[key] = cp
	return nil
}
func (m *memBlob) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.objects[key], nil
}
func (m *memBlob) Exists(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objects[key]
	return ok, nil
}
func (m *memBlob) URI(key string) string { return "s3://test-bucket/" + key }

type fakeProvider struct {
	gotReq gitprovider.OpenPRRequest
	pr     gitprovider.PullRequest
	calls  int
}

func (f *fakeProvider) OpenPR(_ context.Context, req gitprovider.OpenPRRequest) (gitprovider.PullRequest, error) {
	f.calls++
	f.gotReq = req
	return f.pr, nil
}

// initRepoOnBranch creates a working repo with one initial commit, checks out
// `branch`, and wires an `origin` remote pointing at a fresh bare repo. It
// returns the working dir and the bare remote's path.
func initRepoOnBranch(t *testing.T, branch string) (workDir, remoteDir string) {
	t.Helper()
	remoteDir = t.TempDir()
	if _, err := git.PlainInit(remoteDir, true); err != nil {
		t.Fatalf("init bare remote: %v", err)
	}

	workDir = t.TempDir()
	repo, err := git.PlainInit(workDir, false)
	if err != nil {
		t.Fatalf("init work repo: %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	writeFile(t, workDir, "README.md", "initial\n")
	if _, err := wt.Add("README.md"); err != nil {
		t.Fatalf("add: %v", err)
	}
	sig := &object.Signature{Name: "seed", Email: "seed@test", When: time.Unix(1700000000, 0)}
	if _, err := wt.Commit("init", &git.CommitOptions{Author: sig}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	if err := wt.Checkout(&git.CheckoutOptions{Branch: plumbing.NewBranchReferenceName(branch), Create: true}); err != nil {
		t.Fatalf("checkout branch: %v", err)
	}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{remoteDir}}); err != nil {
		t.Fatalf("create remote: %v", err)
	}
	// A tracked change so the run commit is non-empty (real-work shape).
	writeFile(t, workDir, "README.md", "edited by run\n")
	return workDir, remoteDir
}

func TestApply_CommitPushArtifactPR(t *testing.T) {
	const branch = "feat/x"
	workDir, remoteDir := initRepoOnBranch(t, branch)

	blob := newMemBlob()
	prov := &fakeProvider{pr: gitprovider.PullRequest{Number: 9, URL: "http://gitea/pulls/9", State: "open"}}
	se := &stub_side_effects.SideEffects{Blob: blob, Git: prov}

	artifact := []byte(`{"task":"demo"}`)
	key := "artifacts/" + uuid.NewString() + "/run.json"
	in := worker.SideEffectInput{
		TaskID:        uuid.New(),
		WorkDir:       workDir,
		Owner:         "acme",
		Repo:          "widgets",
		Branch:        branch,
		BaseBranch:    "main",
		CommitMessage: "agent-harness: run",
		PRTitle:       "Automated run",
		PRBody:        "body",
		Artifact:      artifact,
		ArtifactKey:   key,
	}

	res, err := se.Apply(context.Background(), in)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// --- commit landed on the branch with our message + author ---
	if res.CommitSHA == "" {
		t.Fatal("CommitSHA empty")
	}
	repo, err := git.PlainOpen(workDir)
	if err != nil {
		t.Fatalf("reopen work repo: %v", err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if head.Name().Short() != branch {
		t.Errorf("HEAD on %q, want %q", head.Name().Short(), branch)
	}
	if head.Hash().String() != res.CommitSHA {
		t.Errorf("HEAD %s != reported commit %s", head.Hash(), res.CommitSHA)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatalf("commit object: %v", err)
	}
	if commit.Message != "agent-harness: run" {
		t.Errorf("commit message = %q", commit.Message)
	}
	if commit.Author.Name != "agent-harness" {
		t.Errorf("commit author = %q, want default agent-harness", commit.Author.Name)
	}

	// --- branch was pushed to origin ---
	if !res.Pushed {
		t.Error("Pushed = false")
	}
	remote, err := git.PlainOpen(remoteDir)
	if err != nil {
		t.Fatalf("open remote: %v", err)
	}
	ref, err := remote.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		t.Fatalf("remote branch %q not found: %v", branch, err)
	}
	if ref.Hash().String() != res.CommitSHA {
		t.Errorf("remote %q = %s, want pushed commit %s", branch, ref.Hash(), res.CommitSHA)
	}

	// --- artifact written + described correctly ---
	stored, _ := blob.Get(context.Background(), key)
	if string(stored) != string(artifact) {
		t.Errorf("stored artifact = %q, want %q", stored, artifact)
	}
	if res.ArtifactURI != "s3://test-bucket/"+key {
		t.Errorf("ArtifactURI = %q", res.ArtifactURI)
	}
	if res.ArtifactSize != int64(len(artifact)) {
		t.Errorf("ArtifactSize = %d, want %d", res.ArtifactSize, len(artifact))
	}
	sum := sha256.Sum256(artifact)
	if res.ArtifactSHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("ArtifactSHA256 = %q, not sha256 of body", res.ArtifactSHA256)
	}

	// --- PR opened with the right head→base ---
	if res.PRNumber != 9 || res.PRURL != "http://gitea/pulls/9" {
		t.Errorf("PR result = %+v, want #9", res)
	}
	if prov.gotReq.Head != branch || prov.gotReq.Base != "main" || prov.gotReq.Owner != "acme" || prov.gotReq.Repo != "widgets" {
		t.Errorf("OpenPR request = %+v", prov.gotReq)
	}
}

// When the PR is gated for approval (B5), Apply still commits + pushes + writes
// the artifact, but must NOT open a PR — it returns Gated=true with a zero PR.
func TestApply_GatedDefersPR(t *testing.T) {
	const branch = "feat/gated"
	workDir, remoteDir := initRepoOnBranch(t, branch)

	blob := newMemBlob()
	prov := &fakeProvider{pr: gitprovider.PullRequest{Number: 9}}
	se := &stub_side_effects.SideEffects{Blob: blob, Git: prov}

	key := "artifacts/" + uuid.NewString() + "/run.json"
	res, err := se.Apply(context.Background(), worker.SideEffectInput{
		TaskID: uuid.New(), WorkDir: workDir, Owner: "acme", Repo: "widgets",
		Branch: branch, BaseBranch: "main", CommitMessage: "run",
		PRTitle: "t", PRBody: "b", GateBeforePR: true,
		Artifact: []byte(`{"x":1}`), ArtifactKey: key,
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Gated {
		t.Error("Gated = false, want true")
	}
	if res.PRNumber != 0 || res.PRURL != "" {
		t.Errorf("PR fields set on a gated run: %+v", res)
	}
	if prov.calls != 0 {
		t.Errorf("OpenPR called %d times on a gated run, want 0", prov.calls)
	}
	// The branch is still pushed and the artifact written — the work is safe.
	if !res.Pushed {
		t.Error("Pushed = false; the branch must still be pushed when gated")
	}
	remote, err := git.PlainOpen(remoteDir)
	if err != nil {
		t.Fatalf("open remote: %v", err)
	}
	if _, err := remote.Reference(plumbing.NewBranchReferenceName(branch), true); err != nil {
		t.Errorf("remote branch %q not pushed: %v", branch, err)
	}
	if stored, _ := blob.Get(context.Background(), key); len(stored) == 0 {
		t.Error("artifact not written on a gated run")
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(dir+"/"+name, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}
