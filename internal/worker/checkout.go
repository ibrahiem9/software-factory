package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
)

// CheckoutOptions describes the task-repo checkout the worker needs before it
// can run: a clone of the project repo at WorkDir with the task branch checked
// out (created off BaseBranch). All fields are required except GitToken, which
// is needed only for private repos / authenticated pushes (always set in local
// mode).
type CheckoutOptions struct {
	CheckAction func(context.Context) error
	WorkDir     string
	GitBaseURL  string // e.g. http://gitea-http.agent-platform.svc.cluster.local:3000
	Owner       string
	Repo        string
	Branch      string // the task branch to create + check out
	BaseBranch  string // branch to clone and branch off (default "main")
	GitUser     string
	GitToken    string
}

// EnsureCheckout makes WorkDir a clone of the project repo with the task branch
// checked out, ready for the run side-effects (commit/push/PR). It is
// idempotent: if WorkDir already contains a git repo it returns nil (a worker
// restart re-uses the existing checkout rather than re-cloning).
//
// rev 21 note: the worker template originally deferred the clone to "the
// dispatcher (A13)", but that step was never built; cloning here keeps the
// whole checkout in one image (the worker already depends on go-git for the
// push) and needs only a writable workspace volume in the Job.
func EnsureCheckout(ctx context.Context, opts CheckoutOptions) error {
	if opts.WorkDir == "" {
		return errors.New("worker: checkout WorkDir is required")
	}
	if opts.Owner == "" || opts.Repo == "" || opts.Branch == "" {
		return errors.New("worker: checkout Owner, Repo, and Branch are required")
	}
	if _, err := os.Stat(filepath.Join(opts.WorkDir, ".git")); err == nil {
		// A .git is present — confirm it's a usable repo, not a half-written
		// clone from an interrupted run, before trusting the existing checkout.
		if _, err := git.PlainOpen(opts.WorkDir); err == nil {
			return nil // already cloned (idempotent on worker restart)
		}
		return fmt.Errorf("worker: %s has a .git but is not a valid repo (corrupt checkout)", opts.WorkDir)
	}

	base := opts.BaseBranch
	if base == "" {
		base = "main"
	}
	url := strings.TrimSuffix(opts.GitBaseURL, "/") + "/" + opts.Owner + "/" + opts.Repo + ".git"

	cloneOpts := &git.CloneOptions{
		URL:           url,
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName(base),
	}
	var auth transport.AuthMethod
	if opts.GitToken != "" {
		auth = &http.BasicAuth{Username: orDefaultUser(opts.GitUser), Password: opts.GitToken}
		cloneOpts.Auth = auth
	}
	if err := checkAction(ctx, opts.CheckAction); err != nil {
		return err
	}
	repo, err := git.PlainCloneContext(ctx, opts.WorkDir, false, cloneOpts)
	if err != nil {
		return fmt.Errorf("worker: clone %s (branch %s): %w", url, base, err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("worker: worktree: %w", err)
	}
	// If the task branch already exists on the remote (a retry or a reviewer
	// correction run), continue from its remote tip instead of recreating it
	// from the base branch. Pushing the old history would otherwise be rejected.
	remote, err := repo.Remote("origin")
	if err != nil {
		return fmt.Errorf("worker: origin remote: %w", err)
	}
	refs, err := remote.List(&git.ListOptions{Auth: auth})
	if err != nil {
		return fmt.Errorf("worker: list remote refs: %w", err)
	}
	remoteBranch := plumbing.NewBranchReferenceName(opts.Branch)
	var remoteHash plumbing.Hash
	exists := false
	for _, ref := range refs {
		if ref.Name() == remoteBranch {
			remoteHash = ref.Hash()
			exists = true
			break
		}
	}
	if exists {
		if err := repo.Fetch(&git.FetchOptions{
			RemoteName: "origin",
			RefSpecs:   []config.RefSpec{config.RefSpec(fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", opts.Branch, opts.Branch))},
			Auth:       auth,
		}); err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
			return fmt.Errorf("worker: fetch task branch %s: %w", opts.Branch, err)
		}
		remoteRef, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", opts.Branch), true)
		if err != nil {
			return fmt.Errorf("worker: read remote task branch %s: %w", opts.Branch, err)
		}
		if remoteRef.Hash() != remoteHash {
			return fmt.Errorf("worker: task branch %s moved while checking out", opts.Branch)
		}
		if err := wt.Checkout(&git.CheckoutOptions{
			Branch: plumbing.NewBranchReferenceName(opts.Branch),
			Hash:   remoteRef.Hash(),
			Create: true,
			Force:  true,
		}); err != nil {
			return fmt.Errorf("worker: checkout existing task branch %s: %w", opts.Branch, err)
		}
		return nil
	}
	// Create and switch to the task branch off the cloned base.
	if err := wt.Checkout(&git.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(opts.Branch),
		Create: true,
	}); err != nil {
		return fmt.Errorf("worker: checkout task branch %s: %w", opts.Branch, err)
	}
	return nil
}

// ReviewCheckoutOptions pins the reviewer to one exact PR head commit.
type ReviewCheckoutOptions struct {
	CheckAction func(context.Context) error
	WorkDir     string
	GitBaseURL  string
	Owner       string
	Repo        string
	Branch      string
	BaseBranch  string
	ExpectedSHA string
	GitUser     string
	GitToken    string
}

// EnsureReviewCheckout clones all refs needed to inspect the PR diff and checks
// out the task branch at exactly ExpectedSHA. If the remote branch moved, the
// review fails rather than reviewing a different commit than the recorded one.
func EnsureReviewCheckout(ctx context.Context, opts ReviewCheckoutOptions) error {
	if opts.WorkDir == "" || opts.Owner == "" || opts.Repo == "" || opts.Branch == "" || opts.BaseBranch == "" {
		return errors.New("worker: review checkout requires WorkDir, Owner, Repo, Branch and BaseBranch")
	}
	if !validFullSHA(opts.ExpectedSHA) {
		return errors.New("worker: review checkout requires a full lowercase 40-character ExpectedSHA")
	}
	if _, err := os.Stat(filepath.Join(opts.WorkDir, ".git")); err == nil {
		if _, err := git.PlainOpen(opts.WorkDir); err == nil {
			return verifyReviewHead(opts.WorkDir, opts.ExpectedSHA)
		}
		return fmt.Errorf("worker: %s has a .git but is not a valid repo (corrupt checkout)", opts.WorkDir)
	}
	url := strings.TrimSuffix(opts.GitBaseURL, "/") + "/" + opts.Owner + "/" + opts.Repo + ".git"
	cloneOpts := &git.CloneOptions{
		URL:           url,
		SingleBranch:  true,
		ReferenceName: plumbing.NewBranchReferenceName(opts.BaseBranch),
	}
	var auth transport.AuthMethod
	if opts.GitToken != "" {
		auth = &http.BasicAuth{Username: orDefaultUser(opts.GitUser), Password: opts.GitToken}
		cloneOpts.Auth = auth
	}
	if err := checkAction(ctx, opts.CheckAction); err != nil {
		return err
	}
	repo, err := git.PlainCloneContext(ctx, opts.WorkDir, false, cloneOpts)
	if err != nil {
		return fmt.Errorf("worker: review clone %s: %w", url, err)
	}
	if err := repo.Fetch(&git.FetchOptions{
		RemoteName: "origin",
		RefSpecs: []config.RefSpec{
			config.RefSpec(fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", opts.Branch, opts.Branch)),
			config.RefSpec(fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", opts.BaseBranch, opts.BaseBranch)),
		},
		Auth: auth,
	}); err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("worker: review fetch branches: %w", err)
	}
	remoteRef, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", opts.Branch), true)
	if err != nil {
		return fmt.Errorf("worker: review branch %s unavailable: %w", opts.Branch, err)
	}
	if _, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", opts.BaseBranch), true); err != nil {
		return fmt.Errorf("worker: review base branch %s unavailable: %w", opts.BaseBranch, err)
	}
	if remoteRef.Hash().String() != opts.ExpectedSHA {
		return fmt.Errorf("worker: remote review branch %s is at %s, expected %s", opts.Branch, remoteRef.Hash(), opts.ExpectedSHA)
	}
	wt, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("worker: review worktree: %w", err)
	}
	if err := wt.Checkout(&git.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(opts.Branch),
		Hash:   remoteRef.Hash(),
		Create: true,
		Force:  true,
	}); err != nil {
		return fmt.Errorf("worker: review checkout %s: %w", opts.Branch, err)
	}
	return verifyReviewHead(opts.WorkDir, opts.ExpectedSHA)
}

func verifyReviewHead(workDir, expectedSHA string) error {
	repo, err := git.PlainOpen(workDir)
	if err != nil {
		return fmt.Errorf("worker: open review checkout: %w", err)
	}
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("worker: read review checkout HEAD: %w", err)
	}
	if head.Hash().String() != expectedSHA {
		return fmt.Errorf("worker: review checkout HEAD %s does not match recorded PR head %s", head.Hash(), expectedSHA)
	}
	return nil
}

func validFullSHA(s string) bool {
	if len(s) != 40 || s != strings.ToLower(s) || strings.Trim(s, "0123456789abcdef") != "" || s == strings.Repeat("0", 40) {
		return false
	}
	return true
}

// orDefaultUser keeps go-git's BasicAuth username non-empty (Gitea ignores the
// username when a token is the password, but go-git requires a value).
func orDefaultUser(u string) string {
	if u == "" {
		return "agent"
	}
	return u
}
