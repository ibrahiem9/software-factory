package dispatcher

import (
	"context"
	"database/sql"
	"fmt"
)

// LeaderLockKey is the fixed advisory-lock key the dispatcher contends on. A
// session-level pg_advisory_lock on this key elects the single active
// dispatcher across the 1–2 replicas (master-plan §"Queue and workflow engine":
// "leader election via Postgres advisory lock"). The value is arbitrary but
// must be stable and unique among any advisory locks the system uses.
const LeaderLockKey int64 = 0x6167656e74646973 // "agentdis"

// Leadership holds an acquired advisory lock on a pinned connection. The lock is
// released — and leadership lost — when Release is called or the connection
// drops (e.g. the pod dies), which lets a follower take over.
type Leadership struct {
	conn *sql.Conn
}

// AcquireLeadership tries to become the active dispatcher without blocking. It
// pins a dedicated connection (advisory locks are session-scoped) and calls
// pg_try_advisory_lock. Returns (nil, nil) when another replica holds the lock —
// the caller should back off and retry.
func AcquireLeadership(ctx context.Context, db *sql.DB) (*Leadership, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("dispatcher: pin leader conn: %w", err)
	}
	var got bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, LeaderLockKey).Scan(&got); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("dispatcher: try advisory lock: %w", err)
	}
	if !got {
		_ = conn.Close() // releases the pinned conn back; we never held the lock
		return nil, nil
	}
	return &Leadership{conn: conn}, nil
}

// Release unlocks the advisory lock and returns the pinned connection. Safe to
// call once; subsequent calls are no-ops.
func (l *Leadership) Release(ctx context.Context) error {
	if l.conn == nil {
		return nil
	}
	conn := l.conn
	l.conn = nil
	// Best-effort unlock; closing the conn would also drop the session lock.
	_, unlockErr := conn.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, LeaderLockKey)
	closeErr := conn.Close()
	if unlockErr != nil {
		return fmt.Errorf("dispatcher: advisory unlock: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("dispatcher: close leader conn: %w", closeErr)
	}
	return nil
}

// Healthy reports whether the pinned leader connection is still alive (the lock
// is only held while it is). A failed ping means leadership should be re-sought.
func (l *Leadership) Healthy(ctx context.Context) bool {
	if l.conn == nil {
		return false
	}
	return l.conn.PingContext(ctx) == nil
}
