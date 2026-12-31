// Package stub_side_effects satisfies the worker's single RunSideEffects seam
// (rev 21 — replaces the deleted per-phase PhaseSideEffects) for the smoke
// profile. claude-stub is a no-op model, so the deterministic outputs of a run
// happen here against the real local infra: a commit on the task branch via
// go-git, the branch pushed to Gitea, a run artifact written to the BlobStore
// (MinIO), and a PR opened through the GitProvider. The point is to exercise
// the real commit/blob/PR code paths without burning model tokens.
//
// The same RunSideEffects seam has a real-tool-execution implementation on the
// RUNTIME_ADAPTER=claude path, so the worker harness never branches on profile.
//
// See local-setup-plan.md §"Stub runtime adapter" and master-plan.md
// §"Self-correction loop"; objective A12 (#53).
package stub_side_effects

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"github.com/ibrahiem9/software-factory-public/internal/blobstore"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

const (
	defaultAuthorName  = "agent-harness"
	defaultAuthorEmail = "agent@harness.local"
	artifactPushRemote = "origin"
)

// SideEffects is the smoke-profile RunSideEffects implementation.
type SideEffects struct {
	CheckAction func(context.Context) error
	Blob        blobstore.BlobStore
	Git         gitprovider.Provider

	// GitUser / GitToken authenticate the branch push to Gitea over HTTP. The
	// token is the same bot credential the GitProvider uses.
	GitUser  string
	GitToken string

	// AuthorName / AuthorEmail sign the commit. Empty values fall back to the
	// agent-harness defaults.
	AuthorName  string
	AuthorEmail string
}

var _ worker.RunSideEffects = (*SideEffects)(nil)

// Apply runs the three deterministic side effects of one run, in order:
// commit → push → artifact → PR. A failure at any step returns an error (the
// wrapper maps it to infra_error); partial progress (e.g. commit done, PR
// failed) is reported via the populated SideEffectResult fields alongside the
// error so callers can see how far it got.
func (s *SideEffects) Apply(ctx context.Context, in worker.SideEffectInput) (worker.SideEffectResult, error) {
	var res worker.SideEffectResult
	if err := s.check(ctx); err != nil {
		return res, err
	}

	repo, err := git.PlainOpen(in.WorkDir)
	if err != nil {
		return res, fmt.Errorf("stub_side_effects: open repo %q: %w", in.WorkDir, err)
	}

	// 1. Commit on the task branch.
	sha, err := s.commit(repo, in)
	if err != nil {
		return res, err
	}
	res.CommitSHA = sha

	// 2. Push the branch to Gitea so the PR has a head with content.
	if err := s.push(ctx, repo, in); err != nil {
		return res, err
	}
	res.Pushed = true

	// 3. Write the run artifact to the BlobStore.
	if err := s.check(ctx); err != nil {
		return res, err
	}
	if err := s.Blob.Put(ctx, in.ArtifactKey, in.Artifact, "application/json"); err != nil {
		return res, fmt.Errorf("stub_side_effects: put artifact: %w", err)
	}
	sum := sha256.Sum256(in.Artifact)
	res.ArtifactURI = s.Blob.URI(in.ArtifactKey)
	res.ArtifactSize = int64(len(in.Artifact))
	res.ArtifactSHA256 = hex.EncodeToString(sum[:])

	// 4. Open the PR — UNLESS the project gates it behind approval (B5). When
	// gated we stop here: the branch is pushed and the artifact written (the work
	// is safe on the remote), but the one externally-visible side effect is
	// deferred. The wrapper persists the PR request and parks the task; the
	// orchestrator opens the PR on approval.
	if in.GateBeforePR {
		res.Gated = true
		return res, nil
	}
	if err := s.check(ctx); err != nil {
		return res, err
	}
	pr, err := s.Git.OpenPR(ctx, gitprovider.OpenPRRequest{
		Owner: in.Owner,
		Repo:  in.Repo,
		Title: in.PRTitle,
		Body:  in.PRBody,
		Head:  in.Branch,
		Base:  in.BaseBranch,
	})
	if err != nil {
		return res, fmt.Errorf("stub_side_effects: open pr: %w", err)
	}
	res.PRNumber = pr.Number
	res.PRURL = pr.URL

	return res, nil
}

// commit stages all worktree changes and commits them on the current branch
// (the checkout is already on in.Branch). Empty commits are allowed so the
// no-op stub model — which edits no files — still produces a pushable commit.
func (s *SideEffects) commit(repo *git.Repository, in worker.SideEffectInput) (string, error) {
	wt, err := repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("stub_side_effects: worktree: %w", err)
	}
	if err := wt.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		return "", fmt.Errorf("stub_side_effects: stage changes: %w", err)
	}
	sig := &object.Signature{
		Name:  orDefault(s.AuthorName, defaultAuthorName),
		Email: orDefault(s.AuthorEmail, defaultAuthorEmail),
		When:  time.Now(),
	}
	hash, err := wt.Commit(in.CommitMessage, &git.CommitOptions{
		Author:            sig,
		AllowEmptyCommits: true,
	})
	if err != nil {
		return "", fmt.Errorf("stub_side_effects: commit: %w", err)
	}
	return hash.String(), nil
}

// push sends the task branch to origin. NoErrAlreadyUpToDate is not a failure.
func (s *SideEffects) push(ctx context.Context, repo *git.Repository, in worker.SideEffectInput) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	ref := plumbing.NewBranchReferenceName(in.Branch)
	opts := &git.PushOptions{
		RemoteName: artifactPushRemote,
		RefSpecs:   []config.RefSpec{config.RefSpec(ref + ":" + ref)},
	}
	if s.GitToken != "" {
		opts.Auth = &githttp.BasicAuth{Username: orDefault(s.GitUser, "agent"), Password: s.GitToken}
	}
	if err := repo.PushContext(ctx, opts); err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("stub_side_effects: push %s: %w", in.Branch, err)
	}
	return nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (s *SideEffects) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.CheckAction != nil {
		return s.CheckAction(ctx)
	}
	return nil
}
