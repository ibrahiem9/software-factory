package dispatcher_test

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory-public/internal/config"
	disp "github.com/ibrahiem9/software-factory-public/internal/dispatcher"
)

// fakeDispStore is an in-memory dispatcher.Store. The SQL (FOR UPDATE SKIP
// LOCKED, the retry/reclaim queries) is covered in store_integration_test.go.
type fakeDispStore struct {
	mu sync.Mutex

	queue        []disp.JobContext // leasable, FIFO
	leased       []uuid.UUID
	running      []uuid.UUID
	requeued     []uuid.UUID
	reclaim      int
	retryable    []disp.JobContext
	retryCreated []disp.JobContext // parents passed to CreateRetryJob
}

func (f *fakeDispStore) LeaseNextJob(_ context.Context, _ string, _ time.Duration) (*disp.JobContext, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		return nil, nil
	}
	jc := f.queue[0]
	f.queue = f.queue[1:]
	f.leased = append(f.leased, jc.JobID)
	return &jc, nil
}

func (f *fakeDispStore) MarkJobRunning(_ context.Context, jobID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = append(f.running, jobID)
	return nil
}

func (f *fakeDispStore) RequeueJob(_ context.Context, jobID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requeued = append(f.requeued, jobID)
	return nil
}

func (f *fakeDispStore) ReclaimExpiredLeases(_ context.Context) (int, error) {
	return f.reclaim, nil
}

func (f *fakeDispStore) RetryableInfraJobs(_ context.Context, _, _ int) ([]disp.JobContext, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.retryable
	f.retryable = nil // one-shot: a real query wouldn't re-return a job that now has a successor
	return out, nil
}

func (f *fakeDispStore) CreateRetryJob(_ context.Context, parent disp.JobContext, _ string) (uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retryCreated = append(f.retryCreated, parent)
	return uuid.New(), nil
}

func jc(branch, repo, ns string, issue int) disp.JobContext {
	return disp.JobContext{
		JobID: uuid.New(), TaskID: uuid.New(), Attempt: 1,
		Branch: branch, IssueNumber: issue, RepoFullName: repo, Namespace: ns,
	}
}

func TestDispatchOnce(t *testing.T) {
	store := &fakeDispStore{
		queue: []disp.JobContext{
			jc("feat/1-a", "agent-org/demo-repo", "agent-platform", 1),
			jc("feat/2-b", "agent-org/demo-repo", "agent-platform", 2),
		},
		reclaim:   3,
		retryable: []disp.JobContext{jc("feat/9-old", "agent-org/demo-repo", "agent-platform", 9)},
	}
	cs := fake.NewSimpleClientset()
	d := &disp.Dispatcher{
		Store:   store,
		Creator: &disp.ClientsetJobCreator{Client: cs},
		Renderer: &disp.Renderer{
			Template:    workerTemplate(t),
			WorkerImage: "registry/worker:dev",
			Base:        deploymentBaseVars(),
			RuntimeAuth: config.RuntimeAuthHostMount,
		},
		Owner: "dispatcher-test-0",
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	created, err := d.DispatchOnce(context.Background())
	if err != nil {
		t.Fatalf("DispatchOnce: %v", err)
	}
	if created != 2 {
		t.Errorf("created = %d, want 2", created)
	}

	// Two real Jobs landed in the namespace via the fake clientset.
	jobs, err := cs.BatchV1().Jobs("agent-platform").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 2 {
		t.Fatalf("k8s Jobs created = %d, want 2", len(jobs.Items))
	}
	for _, j := range jobs.Items {
		if j.Spec.Template.Spec.Containers[0].Image != "registry/worker:dev" {
			t.Errorf("job %s wrong image", j.Name)
		}
	}

	if len(store.running) != 2 {
		t.Errorf("marked running = %d, want 2", len(store.running))
	}
	if len(store.requeued) != 0 {
		t.Errorf("requeued = %d, want 0 (no create failures)", len(store.requeued))
	}
	// The single infra-error candidate was re-created.
	if len(store.retryCreated) != 1 {
		t.Errorf("retry jobs created = %d, want 1", len(store.retryCreated))
	}
}

func TestDispatchOnce_EmptyQueue(t *testing.T) {
	store := &fakeDispStore{}
	cs := fake.NewSimpleClientset()
	d := &disp.Dispatcher{
		Store:    store,
		Creator:  &disp.ClientsetJobCreator{Client: cs},
		Renderer: &disp.Renderer{Template: workerTemplate(t), WorkerImage: "x", Base: deploymentBaseVars(), RuntimeAuth: config.RuntimeAuthHostMount},
		Owner:    "d0",
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	created, err := d.DispatchOnce(context.Background())
	if err != nil || created != 0 {
		t.Errorf("DispatchOnce on empty queue = (%d, %v), want (0, nil)", created, err)
	}
}
