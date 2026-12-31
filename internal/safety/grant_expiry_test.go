package safety

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// waitForPolicyLock proves the public broker call started its transaction and
// reached the deliberately held policy row before we advance beyond expiry.
func waitForPolicyLock(t *testing.T, db *sql.DB, blocker int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var blocked bool
		requireNoError(t, db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, blocker).Scan(&blocked))
		if blocked {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("broker call did not reach held row lock")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestGrantExpiresDuringPolicyLockWait(t *testing.T) {
	for _, row := range []string{"grant", "job"} {
		for _, action := range []string{"check", "complete"} {
			t.Run(row+"/"+action, func(t *testing.T) {
				db := database(t)
				scope, _ := seed(t, db)
				broker := &PGStore{DB: db}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				g, err := broker.IssueGrant(ctx, 1, scope)
				requireNoError(t, err)
				// Keep production's full-minute scope; only the disposable grant expiry
				// is shortened so this test exercises a real lock crossing the deadline.
				_, err = db.ExecContext(ctx, `UPDATE capability_grants SET expires_at=clock_timestamp()+interval '300 milliseconds' WHERE id=$1`, g.ID)
				requireNoError(t, err)
				blocker, err := db.BeginTx(ctx, nil)
				requireNoError(t, err)
				defer blocker.Rollback()
				var pid int
				requireNoError(t, blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
				if row == "grant" {
					_, err = blocker.ExecContext(ctx, `SELECT id FROM capability_grants WHERE id=$1 FOR UPDATE`, g.ID)
				} else {
					_, err = blocker.ExecContext(ctx, `SELECT id FROM jobs WHERE id=$1 FOR UPDATE`, scope.JobID)
				}
				requireNoError(t, err)
				done := make(chan error, 1)
				go func() {
					if action == "check" {
						done <- broker.CheckGrant(ctx, g.Token, scope)
					} else {
						done <- broker.CompleteGrant(ctx, g.Token, scope)
					}
				}()
				waitForPolicyLock(t, db, pid)
				for {
					var expired bool
					requireNoError(t, db.QueryRowContext(ctx, `SELECT expires_at<=clock_timestamp() FROM capability_grants WHERE id=$1`, g.ID).Scan(&expired))
					if expired {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				requireNoError(t, blocker.Commit())
				if err = <-done; !errors.Is(err, ErrDenied) {
					t.Fatalf("expired grant authorized after %s lock wait: %v", row, err)
				}
				var uses int
				requireNoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM fleet_safety_events WHERE action IN ('grant_used','stub_completed')`).Scan(&uses))
				if uses != 0 {
					t.Fatalf("expired grant recorded %d successful actions", uses)
				}
				var status string
				requireNoError(t, db.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id=$1`, scope.JobID).Scan(&status))
				if status != "leased" {
					t.Fatalf("expired completion changed job to %s", status)
				}
			})
		}
	}
}

func TestGrantTTLStartsAfterIssuanceLockWait(t *testing.T) {
	db := database(t)
	scope, _ := seed(t, db)
	scope.MaxDurationSeconds = 1
	broker := &PGStore{DB: db}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	blocker, err := db.BeginTx(ctx, nil)
	requireNoError(t, err)
	defer blocker.Rollback()
	var pid int
	requireNoError(t, blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
	_, err = blocker.ExecContext(ctx, `SELECT id FROM jobs WHERE id=$1 FOR UPDATE`, scope.JobID)
	requireNoError(t, err)
	type result struct {
		grant Grant
		err   error
	}
	done := make(chan result, 1)
	go func() { g, e := broker.IssueGrant(ctx, 1, scope); done <- result{g, e} }()
	waitForPolicyLock(t, db, pid)
	// This is a bounded real wait, necessary to distinguish the transaction's
	// start timestamp from the issuance timestamp after the lock is released.
	time.Sleep(50 * time.Millisecond)
	var releaseAt time.Time
	requireNoError(t, db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&releaseAt))
	requireNoError(t, blocker.Commit())
	out := <-done
	requireNoError(t, out.err)
	if out.grant.ExpiresAt.Before(releaseAt.Add(time.Second)) {
		t.Fatalf("grant lost TTL while waiting for policy lock: expiry=%s release=%s", out.grant.ExpiresAt, releaseAt)
	}
}
