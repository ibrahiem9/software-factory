package worker_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/config"
	"github.com/ibrahiem9/software-factory-public/internal/worker"
)

var errFleetDenied = errors.New("fleet stopped or epoch revoked")

type epochPolicy struct {
	denied atomic.Bool
}

func (p *epochPolicy) CheckEpoch(ctx context.Context, epoch int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.denied.Load() || epoch != 7 {
		return errFleetDenied
	}
	return nil
}

func TestGuardEpochRejectsStaleJobBeforeWork(t *testing.T) {
	_, _, _, err := worker.GuardEpoch(context.Background(), &epochPolicy{}, 6, time.Millisecond)
	if !errors.Is(err, errFleetDenied) {
		t.Fatalf("stale dispatch epoch: %v", err)
	}
}

func TestGuardEpochCancelsAndCannotRecoverOldJob(t *testing.T) {
	p := &epochPolicy{}
	ctx, check, cancel, err := worker.GuardEpoch(context.Background(), p, 7, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	p.denied.Store(true)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("policy failure did not cancel active work")
	}
	p.denied.Store(false)
	if !errors.Is(check(context.Background()), errFleetDenied) {
		t.Fatal("a recovered fleet revived the cancelled old Job")
	}
}

func TestRunDeniesModelStart(t *testing.T) {
	_, err := worker.Run(context.Background(), worker.Options{
		Adapter: config.RuntimeAdapterStub,
		StubBin: "/must-not-start-model",
		CheckAction: func(context.Context) error {
			return errFleetDenied
		},
	}, newFakeStore(haltNever))
	if !errors.Is(err, errFleetDenied) {
		t.Fatalf("denial before model invocation: %v", err)
	}
}

type checkingFunc func(context.Context) (worker.CheckResult, error)

func (f checkingFunc) RunChecks(ctx context.Context) (worker.CheckResult, error) { return f(ctx) }

func TestRunTaskRechecksAfterChecksBeforeSideEffects(t *testing.T) {
	t.Setenv("STUB_FIXTURE_FILE", "")
	t.Setenv("STUB_FIXTURE_DIR", repoRoot(t)+"/local/fixtures")
	t.Setenv("STUB_OUTCOME", "happy")
	t.Setenv("STUB_LINE_DELAY_MS", "0")
	p := &epochPolicy{}
	ctx, check, cancel, err := worker.GuardEpoch(context.Background(), p, 7, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	side := &fakeSideEffects{}
	_, err = worker.RunTask(ctx, worker.TaskOptions{Run: worker.Options{
		Adapter: config.RuntimeAdapterStub, StubBin: buildStub(t), CheckAction: check,
	}}, worker.TaskDeps{
		Store: newFakeStore(haltNever),
		Checks: checkingFunc(func(context.Context) (worker.CheckResult, error) {
			p.denied.Store(true)
			return worker.CheckResult{Passed: true}, nil
		}),
		SideEffects: side,
	})
	if !errors.Is(err, errFleetDenied) || side.calls != 0 {
		t.Fatalf("stop raced checks: side effect calls=%d err=%v", side.calls, err)
	}
}

func TestRunningModelCancelledOnPolicyStoreFailure(t *testing.T) {
	t.Setenv("STUB_FIXTURE_FILE", "")
	t.Setenv("STUB_FIXTURE_DIR", repoRoot(t)+"/local/fixtures")
	t.Setenv("STUB_OUTCOME", "happy")
	t.Setenv("STUB_LINE_DELAY_MS", "100")
	p := &epochPolicy{}
	ctx, check, cancel, err := worker.GuardEpoch(context.Background(), p, 7, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	store := newFakeStore(haltNever)
	done := make(chan error, 1)
	go func() {
		_, err := worker.Run(ctx, worker.Options{Adapter: config.RuntimeAdapterStub, StubBin: buildStub(t), CheckAction: check}, store)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !store.inserted.Load() {
		if time.Now().After(deadline) {
			t.Fatal("model did not begin a session")
		}
		time.Sleep(time.Millisecond)
	}
	p.denied.Store(true)
	select {
	case err := <-done:
		if !errors.Is(err, errFleetDenied) {
			t.Fatalf("running model cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("running model remained alive after policy failure")
	}
}

func TestChecksDenyCommandsAndKillProcessGroup(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "started")
	check := &worker.ExecCheckRunner{Commands: [][]string{{"sh", "-c", "touch '" + marker + "'"}}, CheckAction: func(context.Context) error { return errFleetDenied }}
	if _, err := check.RunChecks(context.Background()); !errors.Is(err, errFleetDenied) {
		t.Fatalf("check command denial: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("denied check command ran")
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	done := make(chan error, 1)
	go func() {
		_, err := (&worker.ExecCheckRunner{Commands: [][]string{{"sh", "-c", "touch '" + marker + "'; sleep 30"}}}).RunChecks(ctx)
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("check command did not start")
		}
		time.Sleep(time.Millisecond)
	}
	cancel(errFleetDenied)
	select {
	case err := <-done:
		if !errors.Is(err, errFleetDenied) {
			t.Fatalf("check cancellation: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("check subprocess group retained stdout after cancellation")
	}
}
