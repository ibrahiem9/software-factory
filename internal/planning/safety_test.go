package planning

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	"testing"
	"time"
)

var errSafetyTest = errors.New("fleet stopped or stale epoch")

type testSafety struct {
	epoch       int64
	unavailable bool
}

func (g *testSafety) CurrentEpoch(context.Context) (int64, error) {
	if g.unavailable {
		return 0, errSafetyTest
	}
	return g.epoch, nil
}
func (g *testSafety) CheckEpoch(_ context.Context, epoch int64) error {
	if g.unavailable || epoch != g.epoch {
		return errSafetyTest
	}
	return nil
}
func TestPlanMutationsDenyWhenSafetyUnavailable(t *testing.T) {
	s := &Service{Safety: &testSafety{unavailable: true}}
	id := uuid.New()
	calls := map[string]func() error{
		"propose":  func() error { _, e := s.Propose(context.Background(), id, Plan{}); return e },
		"approve":  func() error { _, e := s.Approve(context.Background(), id, ""); return e },
		"publish":  func() error { _, e := s.Publish(context.Background(), id, ""); return e },
		"schedule": func() error { _, e := s.ScheduleSmoke(context.Background(), id, ""); return e },
		"outcome": func() error {
			_, e := s.Outcome(context.Background(), id, "", "", "blocked", "reason", false, false)
			return e
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			if err := call(); !errors.Is(err, errSafetyTest) {
				t.Fatalf("mutation did not fail closed: %v", err)
			}
		})
	}
}

type changeEpochIssues struct {
	*remoteIssues
	gate        *testSafety
	afterGet    bool
	afterCreate bool
}

func (r changeEpochIssues) GetIssue(ctx context.Context, owner, repo string, number int) (gitprovider.Issue, error) {
	i, e := r.remoteIssues.GetIssue(ctx, owner, repo, number)
	if r.afterGet {
		r.gate.epoch++
	}
	return i, e
}
func (r changeEpochIssues) EnsureIssue(ctx context.Context, owner, repo, id, title, body string) (gitprovider.Issue, error) {
	i, e := r.remoteIssues.EnsureIssue(ctx, owner, repo, id, title, body)
	if r.afterCreate {
		r.gate.epoch++
	}
	return i, e
}
func TestPlanSchedulingRejectsEpochChangeDuringProviderRead(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	rec := propose(t, s, id, p)
	approve(t, s, id, rec.Digest)
	publish(t, s, id, rec.Digest)
	gate := &testSafety{epoch: 1}
	s.Safety = gate
	s.Issues = changeEpochIssues{remoteIssues: s.Issues.(*remoteIssues), gate: gate, afterGet: true}
	if _, err := s.ScheduleSmoke(context.Background(), id, rec.Digest); !errors.Is(err, errSafetyTest) {
		t.Fatalf("schedule: %v", err)
	}
	if n := count(t, db, `SELECT count(*) FROM tasks`); n != 0 {
		t.Fatalf("stale scheduler created %d tasks", n)
	}
}
func TestPlanPublicationStopsAtEpochChangeBetweenIssues(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	rec := propose(t, s, id, p)
	approve(t, s, id, rec.Digest)
	gate := &testSafety{epoch: 1}
	remote := s.Issues.(*remoteIssues)
	s.Safety = gate
	s.Issues = changeEpochIssues{remoteIssues: remote, gate: gate, afterCreate: true}
	if _, err := s.Publish(context.Background(), id, rec.Digest); !errors.Is(err, errSafetyTest) {
		t.Fatalf("publish: %v", err)
	}
	if remote.creates != 1 {
		t.Fatalf("stale publication created %d issues", remote.creates)
	}
	if n := count(t, db, `SELECT count(*) FROM factory_plan_issues WHERE publication_started`); n != 1 {
		t.Fatalf("lost durable provider intent: %d", n)
	}
}

// This uses the real policy store so a scheduling transaction that is waiting
// for a provider cannot delay durable stop, then enqueue work after it returns.
type stopDuringRead struct {
	*remoteIssues
	stop func(context.Context) error
}

func (r stopDuringRead) GetIssue(ctx context.Context, owner, repo string, number int) (gitprovider.Issue, error) {
	if err := r.stop(ctx); err != nil {
		return gitprovider.Issue{}, err
	}
	return r.remoteIssues.GetIssue(ctx, owner, repo, number)
}
func TestDurableStopCommitsWhilePlanningWaitsForProvider(t *testing.T) {
	db := database(t)
	s, id, p := seed(t, db)
	rec := propose(t, s, id, p)
	approve(t, s, id, rec.Digest)
	publish(t, s, id, rec.Digest)
	policy := &safety.PGStore{DB: db}
	s.Safety = policy
	s.Issues = stopDuringRead{remoteIssues: s.Issues.(*remoteIssues), stop: func(ctx context.Context) error {
		_, err := policy.Stop(ctx, "operator", "stop during issue read")
		return err
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.ScheduleSmoke(ctx, id, rec.Digest); !errors.Is(err, safety.ErrStopped) {
		t.Fatalf("schedule: %v", err)
	}
	state, err := policy.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !state.Stopped {
		t.Fatal("provider call prevented durable stop")
	}
	if n := count(t, db, `SELECT count(*) FROM tasks`); n != 0 {
		t.Fatalf("stopped scheduler created %d tasks", n)
	}
}
