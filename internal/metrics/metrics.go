// Package metrics is the Prometheus instrumentation seam for the harness
// control plane (objective A18). METRICS_BACKEND=prometheus (the local-mode
// default in harness-config) selects this; the EKS overlay swaps in CloudWatch
// EMF behind the same call sites.
//
// Each long- or short-lived component constructs exactly one metric set
// (NewOrchestrator / NewDispatcher / NewWorker), registers it on the default
// registry, and exposes it over /metrics via Handler. The kube-prometheus-stack
// `full` profile scrapes those endpoints through the ServiceMonitor/PodMonitor
// objects in local/manifests/observability. The metric set methods are
// nil-safe so a component can run uninstrumented (e.g. in unit tests) without
// branching at every call site.
package metrics

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// DefaultListenAddr is the metrics+health port for components that don't already
// run an HTTP server (the dispatcher and worker). The orchestrator serves
// /metrics on its existing API port instead.
const DefaultListenAddr = ":9090"

// Handler returns the /metrics handler over the default registry. Mount it on a
// component's existing mux (orchestrator) or via Serve (dispatcher, worker).
func Handler() http.Handler { return promhttp.Handler() }

// Serve runs a minimal HTTP server exposing /metrics and /healthz on addr until
// ctx is cancelled, then shuts it down gracefully. Intended to run in its own
// goroutine for components without an HTTP server of their own. A server error
// other than the expected close-on-shutdown is logged, not fatal — losing
// metrics must never take down the dispatcher or fail a worker run.
func Serve(ctx context.Context, addr string, log *slog.Logger) {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		if log != nil {
			log.Error("metrics server stopped", "addr", addr, "err", err)
		}
	}
}

// ---- Orchestrator -------------------------------------------------------

// Orchestrator is the orchestrator's metric set: webhook ingestion outcomes and
// task-lifecycle transitions written by the reconcile loop.
type Orchestrator struct {
	Webhooks      *prometheus.CounterVec // labelled by result: ingested|ignored|rejected|error
	TasksIngested prometheus.Counter
	Transitions   *prometheus.CounterVec // labelled by terminal task status
	Reconciles    prometheus.Counter     // reconcile passes completed
	Polls         prometheus.Counter     // polling-ingestion passes completed
	BudgetHalts   prometheus.Counter     // tasks halted by the per-task cost cap
}

// NewOrchestrator registers and returns the orchestrator metric set.
func NewOrchestrator() *Orchestrator {
	return &Orchestrator{
		Webhooks: promauto.NewCounterVec(prometheus.CounterOpts{
			Name: "agent_orchestrator_webhooks_total",
			Help: "Git-provider webhooks received, by ingestion result.",
		}, []string{"result"}),
		TasksIngested: promauto.NewCounter(prometheus.CounterOpts{
			Name: "agent_orchestrator_tasks_ingested_total",
			Help: "Tasks created from a labeled-issue webhook or manual POST.",
		}),
		Transitions: promauto.NewCounterVec(prometheus.CounterOpts{
			Name: "agent_orchestrator_task_transitions_total",
			Help: "Terminal task-lifecycle transitions written by the reconcile loop, by status.",
		}, []string{"status"}),
		Reconciles: promauto.NewCounter(prometheus.CounterOpts{
			Name: "agent_orchestrator_reconcile_passes_total",
			Help: "Reconcile passes completed.",
		}),
		Polls: promauto.NewCounter(prometheus.CounterOpts{
			Name: "agent_orchestrator_poll_passes_total",
			Help: "Polling-ingestion passes completed.",
		}),
		BudgetHalts: promauto.NewCounter(prometheus.CounterOpts{
			Name: "agent_orchestrator_budget_halts_total",
			Help: "Tasks halted by the per-task cost cap.",
		}),
	}
}

func (o *Orchestrator) Webhook(result string) {
	if o == nil {
		return
	}
	o.Webhooks.WithLabelValues(result).Inc()
}

func (o *Orchestrator) TaskIngested() {
	if o == nil {
		return
	}
	o.TasksIngested.Inc()
}

func (o *Orchestrator) Transition(status string) {
	if o == nil {
		return
	}
	o.Transitions.WithLabelValues(status).Inc()
}

func (o *Orchestrator) ReconcilePass() {
	if o == nil {
		return
	}
	o.Reconciles.Inc()
}

func (o *Orchestrator) PollPass() {
	if o == nil {
		return
	}
	o.Polls.Inc()
}

func (o *Orchestrator) BudgetHalt() {
	if o == nil {
		return
	}
	o.BudgetHalts.Inc()
}

// ---- Dispatcher ---------------------------------------------------------

// Dispatcher is the dispatcher's metric set: the job-queue lease/create path,
// the single infra-error re-create, lease reclamation, and leadership.
type Dispatcher struct {
	JobsLeased   prometheus.Counter
	JobsCreated  *prometheus.CounterVec // result: ok|error
	InfraRetries prometheus.Counter
	Reclaimed    prometheus.Counter
	IsLeader     prometheus.Gauge // 1 while this replica holds the advisory lock
}

// NewDispatcher registers and returns the dispatcher metric set.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		JobsLeased: promauto.NewCounter(prometheus.CounterOpts{
			Name: "agent_dispatcher_jobs_leased_total",
			Help: "Queued jobs leased from Postgres (SELECT ... FOR UPDATE SKIP LOCKED).",
		}),
		JobsCreated: promauto.NewCounterVec(prometheus.CounterOpts{
			Name: "agent_dispatcher_jobs_created_total",
			Help: "Worker Jobs the dispatcher attempted to create, by result.",
		}, []string{"result"}),
		InfraRetries: promauto.NewCounter(prometheus.CounterOpts{
			Name: "agent_dispatcher_infra_retries_total",
			Help: "Infra-error worker Job re-creates (the dispatcher's only retry).",
		}),
		Reclaimed: promauto.NewCounter(prometheus.CounterOpts{
			Name: "agent_dispatcher_leases_reclaimed_total",
			Help: "Expired job leases reclaimed for re-dispatch.",
		}),
		IsLeader: promauto.NewGauge(prometheus.GaugeOpts{
			Name: "agent_dispatcher_is_leader",
			Help: "1 when this replica holds the dispatcher advisory lock, else 0.",
		}),
	}
}

func (d *Dispatcher) JobLeased(n int) {
	if d == nil || n <= 0 {
		return
	}
	d.JobsLeased.Add(float64(n))
}

func (d *Dispatcher) JobCreated(result string) {
	if d == nil {
		return
	}
	d.JobsCreated.WithLabelValues(result).Inc()
}

func (d *Dispatcher) InfraRetry() {
	if d == nil {
		return
	}
	d.InfraRetries.Inc()
}

func (d *Dispatcher) LeasesReclaimed(n int) {
	if d == nil || n <= 0 {
		return
	}
	d.Reclaimed.Add(float64(n))
}

func (d *Dispatcher) Leader(isLeader bool) {
	if d == nil {
		return
	}
	if isLeader {
		d.IsLeader.Set(1)
	} else {
		d.IsLeader.Set(0)
	}
}

// ---- Worker -------------------------------------------------------------

// Worker is the worker's metric set. The worker is a short-lived Job, scraped
// mid-run by the PodMonitor: Info is set at startup so the target reads `up`
// immediately, and the run-outcome series are populated before the process
// exits so an end-of-run scrape captures them.
type Worker struct {
	Info      prometheus.Gauge       // constant 1 — proves the target is up
	Runs      *prometheus.CounterVec // terminal task state
	FixRounds prometheus.Gauge       // self-correction rounds used this run
}

// NewWorker registers and returns the worker metric set and sets Info=1.
func NewWorker() *Worker {
	w := &Worker{
		Info: promauto.NewGauge(prometheus.GaugeOpts{
			Name: "agent_worker_up",
			Help: "Constant 1 while the worker process is running (scrape liveness).",
		}),
		Runs: promauto.NewCounterVec(prometheus.CounterOpts{
			Name: "agent_worker_runs_total",
			Help: "Worker runs reaching a terminal task state, by state.",
		}, []string{"state"}),
		FixRounds: promauto.NewGauge(prometheus.GaugeOpts{
			Name: "agent_worker_fix_rounds",
			Help: "Self-correction (--resume) rounds used by the current run.",
		}),
	}
	w.Info.Set(1)
	return w
}

func (w *Worker) RunFinished(state string, fixRounds int) {
	if w == nil {
		return
	}
	w.Runs.WithLabelValues(state).Inc()
	w.FixRounds.Set(float64(fixRounds))
}
