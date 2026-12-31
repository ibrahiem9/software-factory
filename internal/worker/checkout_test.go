package worker_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

// seedRemote builds a bare repo at <root>/<owner>/<repo>.git with one commit on
// `main` (a README), so EnsureCheckout can clone it via a file:// URL shaped
// like the real GIT_BASE_URL/owner/repo.git.
func seedRemote(t *testing.T, root, owner, repo string) {
	t.Helper()
	bareDir := filepath.Join(root, owner, repo+".git")
	if err := os.MkdirAll(filepath.Dir(bareDir), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := git.PlainInit(bareDir, true); err != nil {
		t.Fatalf("init bare remote: %v", err)
	}

	seed, err := git.PlainInit(t.TempDir(), false)
	if err != nil {
		t.Fatalf("init seed: %v", err)
	}
	wt, err := seed.Worktree()
	if err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt.Filesystem.Root(), "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := wt.Add("README.md"); err != nil {
		t.Fatalf("add: %v", err)
	}
	sig := &object.Signature{Name: "seed", Email: "seed@test", When: time.Unix(1700000000, 0)}
	if _, err := wt.Commit("init", &git.CommitOptions{Author: sig}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	// Move the commit onto `main`, then push it to the bare remote.
	if err := wt.Checkout(&git.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("main"), Create: true}); err != nil {
		t.Fatalf("checkout main: %v", err)
	}
	if _, err := seed.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{bareDir}}); err != nil {
		t.Fatalf("remote: %v", err)
	}
	if err := seed.Push(&git.PushOptions{
		RemoteName: "origin",
		RefSpecs:   []config.RefSpec{"refs/heads/main:refs/heads/main"},
	}); err != nil {
		t.Fatalf("push main: %v", err)
	}
}

func TestEnsureCheckout_ClonesAndBranches(t *testing.T) {
	root := t.TempDir()
	seedRemote(t, root, "agent-org", "demo-repo")

	workDir := filepath.Join(t.TempDir(), "repo")
	opts := worker.CheckoutOptions{
		WorkDir:    workDir,
		GitBaseURL: "file://" + root,
		Owner:      "agent-org",
		Repo:       "demo-repo",
		Branch:     "feat/42-thing",
		BaseBranch: "main",
	}
	if err := worker.EnsureCheckout(context.Background(), opts); err != nil {
		t.Fatalf("EnsureCheckout: %v", err)
	}

	// .git exists, the base content is present, and HEAD is the task branch.
	if _, err := os.Stat(filepath.Join(workDir, "README.md")); err != nil {
		t.Errorf("expected cloned README.md: %v", err)
	}
	repo, err := git.PlainOpen(workDir)
	if err != nil {
		t.Fatalf("open checkout: %v", err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if got := head.Name().String(); got != "refs/heads/feat/42-thing" {
		t.Errorf("HEAD = %q, want refs/heads/feat/42-thing", got)
	}

	// Idempotent: a second call on an existing checkout is a no-op (no error).
	if err := worker.EnsureCheckout(context.Background(), opts); err != nil {
		t.Errorf("second EnsureCheckout should be a no-op, got %v", err)
	}
}

func TestEnsureCheckout_Validation(t *testing.T) {
	if err := worker.EnsureCheckout(context.Background(), worker.CheckoutOptions{}); err == nil {
		t.Error("expected error for empty WorkDir")
	}
	if err := worker.EnsureCheckout(context.Background(), worker.CheckoutOptions{WorkDir: "/tmp/x"}); err == nil {
		t.Error("expected error for missing Owner/Repo/Branch")
	}
}

// seedBranch pushes an extra commit on a feature branch to the bare remote.
func seedBranch(t *testing.T, root, owner, repo, branch, file, content string) string {
	t.Helper()
	bareDir := filepath.Join(root, owner, repo+".git")
	seed, err := git.PlainClone(t.TempDir(), false, &git.CloneOptions{
		URL:           bareDir,
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName("main"),
	})
	if err != nil {
		t.Fatalf("clone seed: %v", err)
	}
	wt, err := seed.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := wt.Checkout(&git.CheckoutOptions{Branch: plumbing.NewBranchReferenceName(branch), Create: true}); err != nil {
		t.Fatalf("checkout branch: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt.Filesystem.Root(), file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add(file); err != nil {
		t.Fatal(err)
	}
	sig := &object.Signature{Name: "seed", Email: "seed@test", When: time.Unix(1700000100, 0)}
	hash, err := wt.Commit("branch commit", &git.CommitOptions{Author: sig})
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Push(&git.PushOptions{
		RemoteName: "origin",
		RefSpecs:   []config.RefSpec{config.RefSpec("refs/heads/" + branch + ":refs/heads/" + branch)},
	}); err != nil {
		t.Fatalf("push branch: %v", err)
	}
	return hash.String()
}

func TestEnsureCheckout_ContinuesExistingRemoteBranch(t *testing.T) {
	root := t.TempDir()
	seedRemote(t, root, "agent-org", "demo-repo")
	sha := seedBranch(t, root, "agent-org", "demo-repo", "feat/42-thing", "work.txt", "existing branch work\n")
	workDir := filepath.Join(t.TempDir(), "repo")
	err := worker.EnsureCheckout(context.Background(), worker.CheckoutOptions{
		WorkDir: workDir, GitBaseURL: "file://" + root,
		Owner: "agent-org", Repo: "demo-repo", Branch: "feat/42-thing", BaseBranch: "main",
	})
	if err != nil {
		t.Fatalf("EnsureCheckout: %v", err)
	}
	repo, err := git.PlainOpen(workDir)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if head.Hash().String() != sha {
		t.Fatalf("checkout HEAD = %s, want existing branch tip %s", head.Hash(), sha)
	}
	if data, err := os.ReadFile(filepath.Join(workDir, "work.txt")); err != nil || string(data) != "existing branch work\n" {
		t.Fatalf("existing branch content missing: %q %v", data, err)
	}
}

func TestEnsureReviewCheckoutPinsExactSHA(t *testing.T) {
	root := t.TempDir()
	seedRemote(t, root, "agent-org", "demo-repo")
	sha := seedBranch(t, root, "agent-org", "demo-repo", "feat/review", "review.txt", "review me\n")
	workDir := filepath.Join(t.TempDir(), "review")
	err := worker.EnsureReviewCheckout(context.Background(), worker.ReviewCheckoutOptions{
		WorkDir: workDir, GitBaseURL: "file://" + root,
		Owner: "agent-org", Repo: "demo-repo", Branch: "feat/review", BaseBranch: "main", ExpectedSHA: sha,
	})
	if err != nil {
		t.Fatalf("EnsureReviewCheckout: %v", err)
	}
	repo, err := git.PlainOpen(workDir)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	if head.Hash().String() != sha {
		t.Fatalf("review HEAD = %s, want %s", head.Hash(), sha)
	}
	// A moved/incorrect expected SHA must fail instead of reviewing another commit.
	badDir := filepath.Join(t.TempDir(), "review-bad")
	err = worker.EnsureReviewCheckout(context.Background(), worker.ReviewCheckoutOptions{
		WorkDir: badDir, GitBaseURL: "file://" + root,
		Owner: "agent-org", Repo: "demo-repo", Branch: "feat/review", BaseBranch: "main",
		ExpectedSHA: strings.Repeat("a", 40),
	})
	if err == nil {
		t.Fatal("EnsureReviewCheckout accepted a mismatched expected SHA")
	}
}
