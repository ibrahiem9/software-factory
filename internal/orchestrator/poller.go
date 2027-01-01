package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ibrahiem9/software-factory/internal/gitprovider"
	"github.com/ibrahiem9/software-factory/internal/metrics"
)

// Poller is the polling-ingestion path (B8b): the local-mode alternative to the
// webhook receiver for a real GitHub repo with no public ingress on the box. On
// each tick it sweeps every onboarded project, lists that repo's open issues
// carrying the project's trigger label (or all open issues when the project
// explicitly sets trigger_label="*"), and ingests each through the same
// Ingestor the webhook uses.
//
// It needs no last-seen cursor: CreateTask is idempotent (an already-ingested
// issue returns Created=false), so re-listing the same labeled issue every tick
// is a cheap no-op rather than a duplicate task. The webhook receiver stays in
// place for Gitea/EKS; polling is purely additive and gated by GIT_POLL_INTERVAL.
type Poller struct {
	Store    Store
	Lister   gitprovider.IssueLister
	Ingestor *Ingestor
	Log      *slog.Logger
	// Metrics records poll passes and ingested tasks. Optional (nil-safe).
	Metrics *metrics.Orchestrator
}

// PollOnce performs a single sweep across all projects and returns the number of
// tasks newly created this pass. A per-project listing error is logged and
// skipped — one unreachable/misconfigured repo must not stall the others.
func (p *Poller) PollOnce(ctx context.Context) (int, error) {
	if p.Ingestor != nil {
		var err error
		ctx, err = pinSafety(ctx, p.Ingestor.Safety)
		if err != nil {
			return 0, err
		}
	}
	projects, err := p.Store.ListProjects(ctx)
	if err != nil {
		return 0, err
	}
	var created int
	for _, proj := range projects {
		if err := checkSafety(ctx); err != nil {
			return created, err
		}
		issues, err := p.listIssues(ctx, proj)
		if err != nil {
			p.Log.Warn("poll list issues failed", "repo", proj.RepoFullName, "err", err)
			continue
		}
		for _, iss := range issues {
			if err := checkSafety(ctx); err != nil {
				return created, err
			}
			res, err := p.Ingestor.Ingest(ctx, proj.RepoFullName, IssueRef{
				Number: iss.Number,
				Title:  iss.Title,
				Body:   iss.Body,
				Labels: iss.Labels,
			}, false)
			if err != nil {
				p.Log.Error("poll ingest failed", "repo", proj.RepoFullName, "issue", iss.Number, "err", err)
				continue
			}
			if res.Created {
				p.Log.Info("poll ingested task", "repo", proj.RepoFullName, "issue", iss.Number, "branch", res.Branch)
				p.Metrics.TaskIngested()
				created++
			}
		}
	}
	p.Metrics.PollPass()
	return created, nil
}

func (p *Poller) listIssues(ctx context.Context, proj Project) ([]gitprovider.Issue, error) {
	if proj.TriggerLabel != AllOpenIssuesTriggerLabel {
		return p.Lister.ListOpenIssuesByLabel(ctx, proj.Owner(), proj.Name(), proj.TriggerLabel)
	}
	all, ok := p.Lister.(gitprovider.AllOpenIssuesLister)
	if !ok {
		return nil, fmt.Errorf("gitprovider: all-open-issues polling is not supported by %T", p.Lister)
	}
	return all.ListAllOpenIssues(ctx, proj.Owner(), proj.Name())
}

// Run polls every interval until ctx is cancelled.
func (p *Poller) Run(ctx context.Context, interval time.Duration) error {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if n, err := p.PollOnce(ctx); err != nil {
				p.Log.Error("poll pass", "err", err)
			} else if n > 0 {
				p.Log.Info("poll pass", "created", n)
			}
		}
	}
}
