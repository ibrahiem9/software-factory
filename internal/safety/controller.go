package safety

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

const cleanupTimeout = 15 * time.Second

type JobRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
}

// JobControl returns resources still observed active after requesting immediate
// deletion. A successful delete request alone is never termination evidence.
type JobControl interface {
	Terminate(context.Context) ([]JobRef, error)
}
type Controller struct {
	Store *PGStore
	Jobs  JobControl
	Log   *slog.Logger
}

func (c *Controller) Stop(ctx context.Context, actor, reason string) (State, error) {
	s, err := c.Store.Stop(ctx, actor, reason)
	if err != nil {
		return s, err
	}
	// The durable stop has already committed even if remote cleanup fails.
	return c.Reconcile(ctx)
}
func (c *Controller) Reconcile(ctx context.Context) (State, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()

	s, err := c.Store.State(ctx)
	if err != nil {
		return s, err
	}
	if !s.Stopped {
		return s, nil
	}
	cleanupLock, err := c.Store.lockCleanup(ctx)
	if err != nil {
		return s, err
	}
	defer cleanupLock.Rollback()
	// Re-read after the fence: recovery may have completed while it was acquired.
	s, err = c.Store.State(ctx)
	if err != nil || !s.Stopped {
		return s, err
	}
	failures := []string{}
	jobs := []JobRef{}
	affected := []JobRef{}
	if len(s.DispatchIntents) > 0 {
		failures = append(failures, "dispatch create intents unresolved at inventory start")
	}
	if err = c.Store.quarantineStopped(ctx, s.Epoch); err != nil {
		failures = append(failures, "quarantine: "+err.Error())
	}
	if c.Jobs == nil {
		failures = append(failures, "Kubernetes cleanup unavailable")
	} else {
		if reporter, ok := c.Jobs.(interface {
			TerminateWithEvidence(context.Context) ([]JobRef, []JobRef, error)
		}); ok {
			jobs, affected, err = reporter.TerminateWithEvidence(ctx)
		} else {
			jobs, err = c.Jobs.Terminate(ctx)
		}
		if err != nil {
			failures = append(failures, err.Error())
		}
	}
	s, err = c.Store.recordCleanup(ctx, s.Epoch, jobs, failures, affected)
	if err == nil && s.Status == "stopping" && c.Log != nil {
		c.Log.Error("fleet stop cleanup incomplete", "epoch", s.Epoch, "jobs", jobs, "failures", failures, "pending_pod_terminations", s.PendingPodTerminations, "dispatch_intents", s.DispatchIntents)
	}
	return s, err
}
func (c *Controller) Resume(ctx context.Context, actor, reason string) (State, error) {
	s, err := c.Reconcile(ctx)
	if err != nil {
		return s, err
	}
	if !s.Stopped || s.Status != "stopped_confirmed" {
		return s, ErrRecovery
	}
	return c.Store.resume(ctx, s.Epoch, actor, reason)
}
func (c *Controller) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = time.Second
	}
	timer := time.NewTicker(interval)
	defer timer.Stop()
	for {
		if _, err := c.Reconcile(ctx); err != nil && !errors.Is(err, context.Canceled) && c.Log != nil {
			c.Log.Error("fleet stop reconciliation failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// ResolveDispatch requires independent operator evidence that the provider
// request ended and a fresh observed empty fleet before releasing its intent.
func (c *Controller) ResolveDispatch(ctx context.Context, id uuid.UUID, actor, reason string) (State, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	cleanupLock, err := c.Store.lockCleanup(ctx)
	if err != nil {
		return State{}, err
	}
	defer cleanupLock.Rollback()

	s, err := c.Store.State(ctx)
	if err != nil {
		return s, err
	}
	if !s.Stopped {
		return s, ErrRecovery
	}
	if c.Jobs == nil {
		return s, ErrRecovery
	}
	jobs, err := c.Jobs.Terminate(ctx)
	if err != nil || len(jobs) > 0 {
		return s, ErrRecovery
	}
	if err = c.Store.ResolveDispatch(ctx, id, actor, reason); err != nil {
		return s, err
	}
	cleanupLock.Rollback()
	return c.Reconcile(ctx)
}
