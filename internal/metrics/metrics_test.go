package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestNilSafe asserts every metric method no-ops on a nil receiver, so a
// component can run uninstrumented (tests, EMF path) without guarding each call.
func TestNilSafe(t *testing.T) {
	var o *Orchestrator
	var d *Dispatcher
	var w *Worker
	// None of these should panic.
	o.Webhook("ignored")
	o.TaskIngested()
	o.Transition("completed")
	o.ReconcilePass()
	d.JobLeased(3)
	d.JobCreated("ok")
	d.InfraRetry()
	d.LeasesReclaimed(2)
	d.Leader(true)
	w.RunFinished("completed", 1)
}

// TestHandlerExposesMetrics constructs each component's set once (promauto uses
// the default registry — a second construction of the same names would panic,
// which is the intended single-set-per-process contract), records a few
// observations, and asserts the exported text includes them.
func TestHandlerExposesMetrics(t *testing.T) {
	o := NewOrchestrator()
	d := NewDispatcher()
	w := NewWorker()

	o.Webhook("ingested")
	o.TaskIngested()
	o.Transition("completed")
	d.JobLeased(1)
	d.JobCreated("ok")
	d.Leader(true)
	w.RunFinished("completed", 2)

	srv := httptest.NewServer(Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)

	for _, want := range []string{
		"agent_orchestrator_webhooks_total",
		"agent_orchestrator_tasks_ingested_total",
		"agent_orchestrator_task_transitions_total",
		"agent_dispatcher_jobs_leased_total",
		"agent_dispatcher_jobs_created_total",
		"agent_dispatcher_is_leader 1",
		"agent_worker_up 1",
		"agent_worker_runs_total",
		"agent_worker_fix_rounds 2",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}
