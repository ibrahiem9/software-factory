// Package gitprovider is the GitProvider substitution seam: opening a pull
// request against the host that owns the repo. In EKS this is the GitHub App;
// in local mode it is the in-cluster Gitea (this file's GiteaClient). The
// worker's run-side-effects step depends on the Provider interface, never on a
// concrete host, so the smoke and full profiles share one code path (see
// local-setup-plan.md §"Substitution-seam mapping", GitProvider row).
package gitprovider

import "context"

// OpenPRRequest is the minimal set of fields needed to open a PR. Head and Base
// are branch names (not refs); the provider qualifies them as needed.
type OpenPRRequest struct {
	Owner string // repo owner / org
	Repo  string // repo name
	Title string
	Body  string
	Head  string // source branch (the task branch)
	Base  string // target branch (the repo's default branch)
}

// PullRequest is the provider-agnostic result of opening (or finding) a PR.
type PullRequest struct {
	Number int
	URL    string // browser URL, stored on the task/artifact for humans
	State  string // open | closed (provider's own value, lowercased where known)
}

// Provider opens pull requests. Implementations are safe for concurrent use.
type Provider interface {
	OpenPR(ctx context.Context, req OpenPRRequest) (PullRequest, error)
}

// Issue is the subset of an issue the run prompt needs (A17): the human-written
// title and body that tell the agent what to do. Labels is populated by the
// listing path (IssueLister) so the poller can apply the trigger-label gate and
// pick the fix/feat branch prefix; GetIssue leaves it empty (the run prompt
// doesn't need labels).
type Issue struct {
	Number int
	Title  string
	Body   string
	Labels []string
}

// IssueReader fetches an issue's content. It is a separate, optional capability
// from Provider — the real-Claude (full) worker type-asserts for it to build the
// run prompt; the stub path never needs it, and keeping it off Provider avoids
// forcing every implementation/fake to provide it.
type IssueReader interface {
	GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error)
}

// IssueLister enumerates a repo's open issues carrying a given label. It backs
// the orchestrator's polling ingestion (B8b) — the local-mode alternative to
// webhooks for a real GitHub repo with no public ingress. Like IssueReader it is
// an optional capability separate from Provider, so the stub/fake paths need not
// implement it.
type IssueLister interface {
	// ListOpenIssuesByLabel returns the repo's OPEN issues that carry label.
	// Pull requests (which GitHub's issues API also returns) are excluded — only
	// genuine issues are agent work. Each returned Issue carries its Labels.
	ListOpenIssuesByLabel(ctx context.Context, owner, repo, label string) ([]Issue, error)
}

// AllOpenIssuesLister is an optional extension of IssueLister for providers
// that can enumerate every open issue without a label. The orchestrator uses
// this only for projects that explicitly opt in with trigger_label="*".
// Keeping it separate avoids forcing label-only providers such as Gitea to
// implement the mode.
type AllOpenIssuesLister interface {
	// ListAllOpenIssues returns the repo's OPEN issues regardless of labels.
	// Pull requests are excluded; each returned Issue carries its Labels.
	ListAllOpenIssues(ctx context.Context, owner, repo string) ([]Issue, error)
}
