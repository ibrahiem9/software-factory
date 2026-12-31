package worker

import (
	"context"

	"github.com/google/uuid"
)

// SideEffectInput is everything the run-side-effects step needs to commit the
// agent's work, persist a run artifact, and open the PR — for one run. It is
// assembled by the wrapper from the job/task identity and the worker Job env.
// The checkout already exists at WorkDir on Branch — cmd/worker clones it at
// startup via EnsureCheckout (A15) before the run.
type SideEffectInput struct {
	TaskID uuid.UUID

	WorkDir    string // git checkout root (already on Branch)
	Owner      string // repo owner / org (for the PR call)
	Repo       string // repo name
	Branch     string // task branch — the commit target and PR head
	BaseBranch string // PR base (the repo default branch)

	CommitMessage string
	PRTitle       string
	PRBody        string

	// GateBeforePR holds the PR open behind a human approval (B5, the second
	// half of the cost-cap guardrail). When true, Apply does everything up to
	// and including pushing the branch + writing the artifact, but does NOT open
	// the PR — the run-side-effects step stops one step short so the work is safe
	// on the remote while a human approves. The wrapper then persists the PR
	// request (PendingPR) and parks the task at awaiting_approval; the
	// orchestrator opens the PR on approval. Set from the worker's
	// REQUIRE_PR_APPROVAL env (dispatcher-resolved from the project override ??
	// the global default). When false the PR is opened inline as before.
	GateBeforePR bool

	// VerifyBeforePR selects WHICH gate applies when GateBeforePR is true: when
	// true the task parks at awaiting_verification (an external-resource verify
	// step must pass first); when false it parks at awaiting_approval (B5). The
	// branch push + pending_pr persist are identical either way — only the parked
	// state differs. Set when the project has a verify_command.
	VerifyBeforePR bool

	// Artifact is the run-summary blob written to the BlobStore at
	// ArtifactKey (under blobstore.PrefixArtifacts). Small JSON in Phase A.
	Artifact    []byte
	ArtifactKey string
}

// PendingPR is the OpenPR request the worker assembled but deferred when the
// project gates PR opening behind approval (SideEffectInput.GateBeforePR). It is
// persisted verbatim to tasks.pending_pr and replayed by the orchestrator on
// approval, so the approved PR is byte-for-byte what the run produced (rather
// than recomputed from a possibly-drifted template). The JSON field names are
// the wire contract shared with the orchestrator's approval handler.
type PendingPR struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	Title string `json:"title"`
	Body  string `json:"body"`
	Head  string `json:"head"` // source branch (the task branch)
	Base  string `json:"base"` // target branch (the repo default)
}

// SideEffectResult reports what the run-side-effects step produced, so the
// wrapper can record the artifacts row and surface the PR to humans.
type SideEffectResult struct {
	CommitSHA      string
	Pushed         bool
	ArtifactURI    string
	ArtifactSize   int64
	ArtifactSHA256 string
	PRNumber       int
	PRURL          string
	// Gated is true when the PR was deferred for approval
	// (SideEffectInput.GateBeforePR): the branch was pushed and the artifact
	// written, but no PR was opened, so PRNumber/PRURL are zero and the wrapper
	// parks the task at awaiting_approval instead of completed.
	Gated bool
}

// RunSideEffects is the single seam (rev 21 — replaces the per-phase
// PhaseSideEffects) that performs the deterministic outputs of one run: a
// commit on the task branch, a run artifact written to the BlobStore, and a PR
// opened via the GitProvider. internal/stub_side_effects satisfies it for the
// smoke profile; a real-tool-execution impl satisfies it on the
// RUNTIME_ADAPTER=claude path. The worker never branches on profile.
type RunSideEffects interface {
	Apply(ctx context.Context, in SideEffectInput) (SideEffectResult, error)
}
