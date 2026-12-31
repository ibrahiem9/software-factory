package dispatcher

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/metrics"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	batchv1 "k8s.io/api/batch/v1"
)

var ErrCreatePending = errors.New("dispatcher: external create intent requires reconciliation")

// Defaults for the dispatch loop.
const (
	defaultLeaseTTL      = 2 * time.Hour   // must exceed the worker Job activeDeadlineSeconds so a live job is never reclaimed
	defaultMaxBatch      = 10              // jobs leased+created per tick
	defaultPollInterval  = 2 * time.Second // queue poll cadence while leader
	defaultFollowerSleep = 5 * time.Second // re-contest leadership cadence
	retryScanLimit       = 50              // infra-retry candidates scanned per tick
)

// Dispatcher pumps queued jobs into Kubernetes Jobs and performs the single
// infra-error re-create. It is the active component only while it holds the
// Postgres advisory lock (leader election).
type SafetyGate interface {
	CurrentEpoch(context.Context) (int64, error)
	CheckEpoch(context.Context, int64) error
}

type Dispatcher struct {
	Safety    SafetyGate
	Broker    *safety.PGStore
	BrokerURL string
	Store     Store
	Renderer  interface {
		Render(JobContext) (*batchv1.Job, error)
	}
	Creator  JobCreator
	Owner    string // lease owner identity (the pod name)
	LeaseTTL time.Duration
	MaxBatch int
	// RuntimeType is the jobs.runtime_type stamped on infra-retry jobs (the
	// configured worker runtime). Defaults to "stub" when empty.
	RuntimeType string
	Log         *slog.Logger
	// Metrics records the lease/create/retry/reclaim path + leadership. Optional
	// (nil-safe), so unit tests and the EMF path leave it unset.
	Metrics *metrics.Dispatcher
}

// DispatchOnce performs one full pass: reclaim dead leases, enqueue any
// infra-error re-creates, then attempt up to MaxBatch worker Job creations. It
// returns the number of worker Jobs created this pass.
func (d *Dispatcher) DispatchOnce(ctx context.Context) (int, error) {
	var epoch int64
	if d.Safety != nil {
		var err error
		epoch, err = d.Safety.CurrentEpoch(ctx)
		if err != nil {
			return 0, err
		}
	}
	leaseTTL := d.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}
	maxBatch := d.MaxBatch
	if maxBatch <= 0 {
		maxBatch = defaultMaxBatch
	}

	// 1. Reclaim leases of pods that died without reporting — they become
	//    infra_error and feed the retry pass below.
	if n, err := d.Store.ReclaimExpiredLeases(ctx); err != nil {
		d.Log.Error("reclaim expired leases", "err", err)
	} else if n > 0 {
		d.Metrics.LeasesReclaimed(n)
		d.Log.Warn("reclaimed expired leases", "count", n)
	}

	// 2. Infra-error re-creates (the only dispatcher retry, N=1 per task).
	d.retryInfraErrors(ctx, epoch)

	// 3. Drain the queue: lease → render → create → running.
	var created int
	for attempted := 0; attempted < maxBatch; attempted++ {
		if d.Safety != nil {
			if err := d.Safety.CheckEpoch(ctx, epoch); err != nil {
				return created, err
			}
		}
		jc, err := d.Store.LeaseNextJob(ctx, d.Owner, leaseTTL)
		if err != nil {
			return created, err
		}
		if jc == nil {
			break // queue empty
		}
		if d.Safety != nil {
			// The lease transaction stamps its epoch; never replace an older lease
			// with the current epoch after a stop/resume.
			if jc.SafetyEpoch != epoch {
				return created, fmt.Errorf("dispatcher: stale lease epoch")
			}
		}
		d.Metrics.JobLeased(1)
		if err := d.createWorkerJob(ctx, *jc); err != nil {
			d.Metrics.JobCreated("error")
			d.Log.Error("create worker job failed", "job_id", jc.JobID, "err", err)
			if errors.Is(err, ErrCreatePending) {
				continue
			}
			if rerr := d.Store.RequeueJob(ctx, jc.JobID); rerr != nil {
				d.Log.Error("requeue after create failure", "job_id", jc.JobID, "err", rerr)
			}
			// Count failed attempts too: a persistent failure such as namespace
			// RBAC must not spin forever re-leasing the same oldest queued job.
			continue
		}
		d.Metrics.JobCreated("ok")
		if err := d.Store.MarkJobRunning(ctx, jc.JobID); err != nil {
			d.Log.Error("mark job running", "job_id", jc.JobID, "err", err)
		}
		created++
		d.Log.Info("dispatched worker job", "job_id", jc.JobID, "task_id", jc.TaskID,
			"namespace", jc.Namespace, "branch", jc.Branch, "attempt", jc.Attempt)
	}
	return created, nil
}

func (d *Dispatcher) createWorkerJob(ctx context.Context, jc JobContext) error {
	if jc.FactorySmoke && d.Broker != nil {
		scope := safety.Scope{JobID: jc.JobID, Profile: "stub-smoke", Repo: jc.RepoFullName, Branch: jc.Branch, Namespace: jc.Namespace, Tool: "stub", Destination: "local", MaxDurationSeconds: 60}
		grant, err := d.Broker.IssueGrant(ctx, jc.SafetyEpoch, scope)
		if err != nil {
			return err
		}
		jc.SmokeGrant = &grant
		jc.BrokerURL = d.BrokerURL
	}
	job, err := d.Renderer.Render(jc)
	if err != nil {
		return err
	}
	if d.Safety != nil {
		if err := d.Safety.CheckEpoch(ctx, jc.SafetyEpoch); err != nil {
			return err
		}
	}
	// Persist the external create intent before sending it. A transport failure
	// or process crash is ambiguous and must keep stop confirmation incomplete.
	var intent uuid.UUID
	if d.Broker != nil {
		intent, err = d.Broker.BeginDispatch(ctx, jc.SafetyEpoch, jc.JobID, job.Namespace, job.Name)
		if err != nil {
			return err
		}
	}
	createCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err = d.Creator.Create(createCtx, job); err != nil {
		if intent != uuid.Nil {
			return fmt.Errorf("%w: %v", ErrCreatePending, err)
		}
		return err
	}
	if d.Broker != nil {
		if err = d.Broker.EndDispatch(ctx, intent); err != nil {
			return fmt.Errorf("%w: %v", ErrCreatePending, err)
		}
	}
	if d.Safety != nil {
		return d.Safety.CheckEpoch(ctx, jc.SafetyEpoch)
	}
	return nil
}

func (d *Dispatcher) retryInfraErrors(ctx context.Context, epoch int64) {
	candidates, err := d.Store.RetryableInfraJobs(ctx, maxJobAttempts, retryScanLimit)
	if err != nil {
		d.Log.Error("scan retryable infra jobs", "err", err)
		return
	}
	runtimeType := d.RuntimeType
	if runtimeType == "" {
		runtimeType = "stub"
	}
	for _, jc := range candidates {
		if d.Safety != nil {
			if err := d.Safety.CheckEpoch(ctx, epoch); err != nil {
				return
			}
		}
		jc.SafetyEpoch = epoch
		newID, err := d.Store.CreateRetryJob(ctx, jc, runtimeType)
		if err != nil {
			d.Log.Error("create retry job", "parent_job_id", jc.JobID, "err", err)
			continue
		}
		d.Metrics.InfraRetry()
		d.Log.Warn("infra-error re-create", "parent_job_id", jc.JobID, "retry_job_id", newID,
			"task_id", jc.TaskID, "attempt", jc.Attempt+1)
	}
}

// Run contends for leadership and dispatches while leader, until ctx is done.
// A non-leader replica sleeps and re-contests; the leader polls every interval
// and yields if its advisory-lock connection drops.
func (d *Dispatcher) Run(ctx context.Context, db *sql.DB, pollInterval time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		lease, err := AcquireLeadership(ctx, db)
		if err != nil {
			d.Log.Error("acquire leadership", "err", err)
			if !sleepCtx(ctx, defaultFollowerSleep) {
				return ctx.Err()
			}
			continue
		}
		if lease == nil {
			// Another replica leads; back off and re-contest.
			if !sleepCtx(ctx, defaultFollowerSleep) {
				return ctx.Err()
			}
			continue
		}
		d.Log.Info("acquired dispatcher leadership", "owner", d.Owner)
		d.Metrics.Leader(true)
		d.leaderLoop(ctx, lease, pollInterval)
		d.Metrics.Leader(false)
		_ = lease.Release(ctx)
	}
}

func (d *Dispatcher) leaderLoop(ctx context.Context, lease *Leadership, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !lease.Healthy(ctx) {
				d.Log.Warn("leader connection unhealthy; relinquishing")
				return
			}
			if _, err := d.DispatchOnce(ctx); err != nil {
				d.Log.Error("dispatch pass", "err", err)
			}
		}
	}
}

// sleepCtx sleeps for d unless ctx is cancelled first. Returns false if ctx was
// cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
