package orchestrator

import (
	"context"
	"database/sql"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
	"github.com/ibrahiem9/software-factory-public/internal/safetycontext"
)

type SafetyGate = safetycontext.Gate

func pinSafety(ctx context.Context, gate SafetyGate) (context.Context, error) {
	return safetycontext.Pin(ctx, gate)
}
func checkSafety(ctx context.Context) error { return safetycontext.Check(ctx) }

// lockSafety serializes a scheduling write with stop. Acquire capacity locks
// before this row lock, and never hold it across an external provider call.
func lockSafety(ctx context.Context, tx *sql.Tx) error {
	pinnedEpoch, ok := safetycontext.Epoch(ctx)
	if !ok {
		return nil
	}
	var epoch int64
	var stopped bool
	if err := tx.QueryRowContext(ctx, `SELECT epoch,stopped FROM fleet_safety WHERE singleton=true FOR SHARE`).Scan(&epoch, &stopped); err != nil {
		return err
	}
	if stopped {
		return safety.ErrStopped
	}
	if epoch != pinnedEpoch {
		return safety.ErrEpoch
	}
	return checkSafety(ctx)
}
