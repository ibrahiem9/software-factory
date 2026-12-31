package dispatcher_test

import (
	"context"
	"testing"
	"time"

	disp "github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	"k8s.io/client-go/kubernetes/fake"
)

func TestRetryRejectsPinnedEpochAfterStopResumeAndTaskReopen(t *testing.T) {
	db := factoryDB(t)
	ctx := context.Background()
	project, run := factoryRun(t, db, 2)
	task, _ := factoryJob(t, db, project, run, 1, 0)
	store := disp.NewPGStore(db)
	candidate, err := store.LeaseNextJob(ctx, "old-dispatcher", time.Hour)
	if err != nil || candidate == nil {
		t.Fatalf("lease: %+v %v", candidate, err)
	}
	policy := &safety.PGStore{DB: db}
	fleet := &safety.Controller{Store: policy, Jobs: safety.KubernetesJobs{Client: fake.NewSimpleClientset(), Evidence: policy}}
	if _, err = fleet.Stop(ctx, "operator", "test stale retry"); err != nil {
		t.Fatal(err)
	}
	if _, err = fleet.Resume(ctx, "recovery-operator", "remote state reconciled"); err != nil {
		t.Fatal(err)
	}
	// Even explicit reopening cannot revive an old dispatch pass's authority.
	factoryExec(t, db, `UPDATE tasks SET status='in_progress' WHERE id=$1`, task)
	if _, err = store.CreateRetryJob(ctx, *candidate, "stub"); err == nil {
		t.Fatal("old dispatch epoch retried work across stop/recovery")
	}
	var n int
	if err = db.QueryRow(`SELECT count(*) FROM jobs WHERE task_id=$1`, task).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("stale retry created a Job: %d", n)
	}
}
