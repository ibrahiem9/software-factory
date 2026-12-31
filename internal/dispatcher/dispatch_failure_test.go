package dispatcher_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	disp "github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	batchv1 "k8s.io/api/batch/v1"
)

// Model a persistent queue entry: every lease sees the same oldest job after
// RequeueJob returns it to the queue, as the Postgres store would do.
type repeatingFailureStore struct {
	fakeDispStore
	job disp.JobContext
}

func (s *repeatingFailureStore) LeaseNextJob(ctx context.Context, _ string, _ time.Duration) (*disp.JobContext, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &s.job, nil
}

type forbiddenCreator struct {
	attempts int
	max      int
	cancel   context.CancelFunc
}

func (c *forbiddenCreator) Create(_ context.Context, _ *batchv1.Job) error {
	c.attempts++
	// Bound the regression itself: the old infinite loop must fail this test
	// without leaving a spinning goroutine behind.
	if c.attempts > c.max {
		c.cancel()
	}
	return errors.New("forbidden: namespace is not prepared for worker Jobs")
}
func TestDispatchOnceBoundsFailedCreateAttempts(t *testing.T) {
	const maxBatch = 3
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &repeatingFailureStore{job: testJobContext()}
	creator := &forbiddenCreator{max: maxBatch, cancel: cancel}
	dispatcher := &disp.Dispatcher{
		Store: store, Creator: creator,
		Renderer: &disp.Renderer{Template: workerTemplate(t), WorkerImage: "controlled-worker:stub", Base: deploymentBaseVars()},
		MaxBatch: maxBatch, Owner: "test", Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	created, err := dispatcher.DispatchOnce(ctx)
	if err != nil {
		t.Fatalf("DispatchOnce: %v", err)
	}
	if created != 0 || creator.attempts != maxBatch || len(store.requeued) != maxBatch || len(store.running) != 0 {
		t.Fatalf("created=%d attempts=%d requeued=%d running=%d; want 0,%d,%d,0", created, creator.attempts, len(store.requeued), len(store.running), maxBatch, maxBatch)
	}
}
