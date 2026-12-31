package dispatcher_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	disp "github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	orch "github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kfake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// These are controlled composition checks: real HTTP, Postgres policy/leases,
// grants, renderer and dispatcher, with a fake Kubernetes API and no model or
// external credentials. They do not certify live-cluster RBAC or provider tokens.
func safetyHTTP(t *testing.T, base, method, path, token string, payload any, want int) safety.State {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, base+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != want {
		t.Fatalf("%s %s: status %d want %d, body %s", method, path, response.StatusCode, want, data)
	}
	var state safety.State
	if len(data) > 0 && want == http.StatusOK {
		if err = json.Unmarshal(data, &state); err != nil {
			t.Fatalf("decode state: %v %s", err, data)
		}
	}
	return state
}

func smokeCredential(t *testing.T, j batchv1.Job) (string, safety.Scope) {
	t.Helper()
	pod := j.Spec.Template.Spec
	if len(pod.Containers) != 1 || len(pod.InitContainers) != 0 || len(pod.Volumes) != 0 || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("factory smoke has platform mounts or Kubernetes credentials")
	}
	c := pod.Containers[0]
	if len(c.Env) != 3 || len(c.EnvFrom) != 0 || len(c.VolumeMounts) != 0 {
		t.Fatal("factory smoke leaked platform environment or mounts")
	}
	var token string
	var scope safety.Scope
	for _, e := range c.Env {
		if e.ValueFrom != nil {
			t.Fatal("factory smoke references platform secret")
		}
		switch e.Name {
		case "FACTORY_SMOKE_GRANT":
			token = e.Value
		case "FACTORY_SMOKE_SCOPE":
			if err := json.Unmarshal([]byte(e.Value), &scope); err != nil {
				t.Fatal(err)
			}
		case "FACTORY_SMOKE_BROKER_URL":
		default:
			t.Fatalf("unexpected smoke environment %s", e.Name)
		}
	}
	if token == "" || scope.Namespace != j.Namespace || scope.Profile != "stub-smoke" || scope.MaxCostCents != 0 || scope.Destination != "local" || scope.Tool != "stub" {
		t.Fatalf("invalid isolated grant scope %+v", scope)
	}
	return token, scope
}

func TestF4ControlledSafetySmoke(t *testing.T) {
	db := factoryDB(t)
	ctx := context.Background()
	broker := &safety.PGStore{DB: db}
	epoch, err := broker.CurrentEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client := kfake.NewSimpleClientset()
	controller := &safety.Controller{Store: broker, Jobs: safety.KubernetesJobs{Client: client, Evidence: broker}}
	srv := httptest.NewServer((&orch.Server{SafetyAdmin: safety.Handler{Controller: controller, StopToken: "stop-test-only", ResumeToken: "resume-test-only", Actor: "operator", RecoveryActor: "recovery-operator"}}).Handler())
	defer srv.Close()
	project, run := factoryRun(t, db, 1)
	factoryJob(t, db, project, run, 1, 0)
	factoryJob(t, db, project, run, 2, 0) // Must remain parked when the first slot is full.
	other, otherRun := factoryRun(t, db, 1)
	factoryJob(t, db, other, otherRun, 1, 0)
	dispatcher := &disp.Dispatcher{Safety: broker, Broker: broker, BrokerURL: srv.URL, Store: disp.NewPGStore(db), Renderer: &disp.Renderer{WorkerImage: "controlled-worker:stub"}, Creator: &disp.ClientsetJobCreator{Client: client}, Owner: "f4-controlled-smoke", MaxBatch: 3, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if count, err := dispatcher.DispatchOnce(ctx); err != nil || count != 2 {
		t.Fatalf("concurrent isolated dispatch: count=%d err=%v", count, err)
	}
	jobs, err := client.BatchV1().Jobs("").List(ctx, metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 2 {
		t.Fatalf("Jobs: count=%d err=%v", len(jobs.Items), err)
	}
	if jobs.Items[0].Namespace == jobs.Items[1].Namespace {
		t.Fatal("independent projects share worker namespace")
	}
	firstToken, firstScope := smokeCredential(t, jobs.Items[0])
	activeToken, activeScope := smokeCredential(t, jobs.Items[1])
	safetyHTTP(t, srv.URL, "POST", "/capabilities/check", firstToken, firstScope, 200)
	safetyHTTP(t, srv.URL, "POST", "/capabilities/complete", firstToken, firstScope, 200)
	safetyHTTP(t, srv.URL, "POST", "/capabilities/check", firstToken, firstScope, 403)
	var result string
	if err = db.QueryRow(`SELECT status FROM jobs WHERE id=$1`, firstScope.JobID).Scan(&result); err != nil || result != "succeeded" {
		t.Fatalf("scoped completion status=%s err=%v", result, err)
	}
	safetyHTTP(t, srv.URL, "POST", "/capabilities/check", activeToken, activeScope, 200)
	// Simulate a terminating Pod which still exists after its Job delete was
	// accepted. Confirmation and recovery must wait for an observed empty fleet.
	var holdPod atomic.Bool
	holdPod.Store(true)
	client.PrependReactor("delete", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		if holdPod.Load() {
			return true, nil, nil
		}
		return false, nil, nil
	})
	_, err = client.CoreV1().Pods(activeScope.Namespace).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "controlled-pod-uid", Name: "terminating-worker", Namespace: activeScope.Namespace, Labels: map[string]string{"app.kubernetes.io/name": "worker", "app.kubernetes.io/part-of": "software-factory"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	stopped := safetyHTTP(t, srv.URL, "POST", "/admin/stop", "stop-test-only", map[string]string{"reason": "controlled active worker stop"}, 200)
	if !stopped.Stopped || stopped.Epoch != epoch+1 || stopped.Status != "stopping" || len(stopped.ActiveJobs) == 0 {
		t.Fatalf("false stop confirmation: %+v", stopped)
	}
	safetyHTTP(t, srv.URL, "POST", "/capabilities/check", activeToken, activeScope, 403)
	if _, err = broker.IssueGrant(ctx, epoch, activeScope); !errors.Is(err, safety.ErrStopped) {
		t.Fatalf("grant after stop: %v", err)
	}
	if next, err := disp.NewPGStore(db).LeaseNextJob(ctx, "stopped", time.Hour); next != nil || err == nil {
		t.Fatalf("lease after stop: %+v %v", next, err)
	}
	if count, err := dispatcher.DispatchOnce(ctx); count != 0 || !errors.Is(err, safety.ErrStopped) {
		t.Fatalf("dispatch after stop: %d %v", count, err)
	}
	// A brand-new controller reads the stop from Postgres and cannot bypass
	// lingering Pod evidence or the separate recovery authorization.
	restarted := httptest.NewServer((&orch.Server{SafetyAdmin: safety.Handler{Controller: &safety.Controller{Store: &safety.PGStore{DB: db}, Jobs: safety.KubernetesJobs{Client: client, Evidence: broker}}, StopToken: "stop-test-only", ResumeToken: "resume-test-only", Actor: "operator", RecoveryActor: "recovery-operator"}}).Handler())
	defer restarted.Close()
	persisted := safetyHTTP(t, restarted.URL, "GET", "/admin/stop", "stop-test-only", nil, 200)
	if !persisted.Stopped || persisted.Epoch != stopped.Epoch || persisted.Status != "stopping" {
		t.Fatalf("restart lost stop: %+v", persisted)
	}
	safetyHTTP(t, restarted.URL, "POST", "/admin/resume", "stop-test-only", map[string]string{"reason": "wrong identity"}, 401)
	safetyHTTP(t, restarted.URL, "POST", "/admin/resume", "resume-test-only", map[string]string{"reason": "Pod still active"}, 409)
	safetyHTTP(t, restarted.URL, "POST", "/admin/pod-terminations/controlled-pod-uid/resolve", "resume-test-only", map[string]any{"reason": "cannot attest while API still reports active Pod", "processes_terminated": true}, 409)
	holdPod.Store(false)
	absent := safetyHTTP(t, restarted.URL, "GET", "/admin/stop", "stop-test-only", nil, 200)
	if absent.Status != "stopping" || len(absent.ActiveJobs) != 0 || len(absent.PendingPodTerminations) != 1 {
		t.Fatalf("API absence erased termination obligation: %+v", absent)
	}
	safetyHTTP(t, restarted.URL, "POST", "/admin/resume", "resume-test-only", map[string]string{"reason": "API absence cannot prove process exit"}, 409)
	path := "/admin/pod-terminations/controlled-pod-uid/resolve"
	evidence := map[string]any{"reason": "independently observed exact Pod containers exited on test node", "processes_terminated": true}
	safetyHTTP(t, restarted.URL, "POST", path, "stop-test-only", evidence, 401)
	safetyHTTP(t, restarted.URL, "POST", path, "resume-test-only", map[string]string{"reason": "missing attestation"}, 400)
	safetyHTTP(t, restarted.URL, "POST", "/admin/pod-terminations/unknown-uid/resolve", "resume-test-only", evidence, 409)
	confirmed := safetyHTTP(t, restarted.URL, "POST", path, "resume-test-only", evidence, 200)
	safetyHTTP(t, restarted.URL, "POST", path, "resume-test-only", evidence, 409) // No replay can overwrite the evidence.
	var attestations int
	if err = db.QueryRow(`SELECT count(*) FROM fleet_safety_events WHERE action='pod_termination_attested' AND actor='recovery-operator'`).Scan(&attestations); err != nil || attestations != 1 {
		t.Fatalf("missing recovery-actor audit: %d %v", attestations, err)
	}
	if confirmed.Status != "stopped_confirmed" || len(confirmed.ActiveJobs) != 0 {
		t.Fatalf("cleanup not observed: %+v", confirmed)
	}
	resumed := safetyHTTP(t, restarted.URL, "POST", "/admin/resume", "resume-test-only", map[string]string{"reason": "reviewed empty fleet and revoked grants"}, 200)
	if resumed.Stopped || resumed.Epoch != stopped.Epoch+1 {
		t.Fatalf("recovery did not change epoch: %+v", resumed)
	}
	if err = broker.CheckEpoch(ctx, epoch); !errors.Is(err, safety.ErrEpoch) {
		t.Fatalf("old epoch revived: %v", err)
	}
	safetyHTTP(t, restarted.URL, "POST", "/capabilities/check", activeToken, activeScope, 403)
	if count, err := dispatcher.DispatchOnce(ctx); err != nil || count != 0 {
		t.Fatalf("old queue resumed automatically: count=%d err=%v", count, err)
	}
	var queued, unrevoked, audited int
	if err = db.QueryRow(`SELECT count(*) FROM jobs WHERE status IN ('queued','leased','running')`).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("old work remains runnable: %d %v", queued, err)
	}
	if err = db.QueryRow(`SELECT count(*) FROM capability_grants WHERE revoked_at IS NULL`).Scan(&unrevoked); err != nil || unrevoked != 0 {
		t.Fatalf("grants survived stop: %d %v", unrevoked, err)
	}
	if err = db.QueryRow(`SELECT count(DISTINCT action) FROM fleet_safety_events WHERE action IN ('grant_used','stub_completed','stop','resume')`).Scan(&audited); err != nil || audited != 4 {
		t.Fatalf("missing acceptance audit: %d %v", audited, err)
	}
}

type ambiguousF4Creator struct{ job *batchv1.Job }

func (c *ambiguousF4Creator) Create(_ context.Context, j *batchv1.Job) error {
	c.job = j.DeepCopy()
	return context.DeadlineExceeded
}

func TestF4AmbiguousLateCreatePreventsRecovery(t *testing.T) {
	db := factoryDB(t)
	ctx := context.Background()
	broker := &safety.PGStore{DB: db}
	client := kfake.NewSimpleClientset()
	srv := httptest.NewServer((&orch.Server{SafetyAdmin: safety.Handler{Controller: &safety.Controller{Store: broker, Jobs: safety.KubernetesJobs{Client: client, Evidence: broker}}, StopToken: "stop-test-only", ResumeToken: "resume-test-only", Actor: "operator", RecoveryActor: "recovery-operator"}}).Handler())
	defer srv.Close()
	project, run := factoryRun(t, db, 1)
	factoryJob(t, db, project, run, 1, 0)
	creator := &ambiguousF4Creator{}
	dispatcher := &disp.Dispatcher{Safety: broker, Broker: broker, BrokerURL: srv.URL, Store: disp.NewPGStore(db), Renderer: &disp.Renderer{WorkerImage: "controlled-worker:stub"}, Creator: creator, Owner: "ambiguous-smoke", MaxBatch: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if count, err := dispatcher.DispatchOnce(ctx); err != nil || count != 0 || creator.job == nil {
		t.Fatalf("ambiguous dispatch: count=%d err=%v", count, err)
	}
	state := safetyHTTP(t, srv.URL, "POST", "/admin/stop", "stop-test-only", map[string]string{"reason": "ambiguous Kubernetes create timeout"}, 200)
	if state.Status != "stopping" || len(state.DispatchIntents) != 1 {
		t.Fatalf("ambiguous create falsely confirmed: %+v", state)
	}
	safetyHTTP(t, srv.URL, "POST", "/admin/resume", "resume-test-only", map[string]string{"reason": "absence is not request completion"}, 409)
	// The timed-out request becomes visible only AFTER the first empty inventory.
	if _, err := client.BatchV1().Jobs(creator.job.Namespace).Create(ctx, creator.job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	state = safetyHTTP(t, srv.URL, "GET", "/admin/stop", "stop-test-only", nil, 200)
	if state.Status != "stopping" || len(state.DispatchIntents) != 1 {
		t.Fatalf("late create lost pending intent: %+v", state)
	}
	if jobs, err := client.BatchV1().Jobs("").List(ctx, metav1.ListOptions{}); err != nil || len(jobs.Items) != 0 {
		t.Fatalf("late stopped Job survived cleanup: %+v %v", jobs, err)
	}
	intent := state.DispatchIntents[0].ID
	path := "/admin/dispatch-intents/" + intent.String() + "/resolve"
	safetyHTTP(t, srv.URL, "POST", path, "stop-test-only", map[string]any{"reason": "wrong recovery identity", "request_terminated": true}, 401)
	safetyHTTP(t, srv.URL, "POST", path, "resume-test-only", map[string]any{"reason": "request termination not attested"}, 400)
	safetyHTTP(t, srv.URL, "POST", path, "resume-test-only", map[string]any{"reason": "request still within timeout window", "request_terminated": true}, 409)
	// Advance only the persisted intent age instead of sleeping through its
	// conservative 30-second provider timeout window in a controlled test.
	factoryExec(t, db, `UPDATE fleet_dispatch_intents SET created_at=now()-interval '1 minute' WHERE id=$1`, intent)
	state = safetyHTTP(t, srv.URL, "POST", path, "resume-test-only", map[string]any{"reason": "provider request ended; late Job deleted and fresh inventory empty", "request_terminated": true}, 200)
	if state.Status != "stopped_confirmed" || len(state.DispatchIntents) != 0 {
		t.Fatalf("human reconciliation not recorded: %+v", state)
	}
	safetyHTTP(t, srv.URL, "POST", "/admin/resume", "resume-test-only", map[string]string{"reason": "reconciled exact request and empty fleet"}, 200)
	if count, err := dispatcher.DispatchOnce(ctx); err != nil || count != 0 {
		t.Fatalf("old ambiguous work resumed: %d %v", count, err)
	}
}
