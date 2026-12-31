package safetycontext

import (
	"context"
	"errors"
	"testing"
)

var errStale = errors.New("stale epoch")

type gate struct {
	epoch     int64
	snapshots int
}

func (g *gate) CurrentEpoch(context.Context) (int64, error) { g.snapshots++; return g.epoch, nil }
func (g *gate) CheckEpoch(_ context.Context, epoch int64) error {
	if epoch != g.epoch {
		return errStale
	}
	return nil
}
func TestNestedOperationCannotResnapshotAfterRecovery(t *testing.T) {
	g := &gate{epoch: 1}
	ctx, err := Pin(context.Background(), g)
	if err != nil {
		t.Fatal(err)
	}
	g.epoch = 3
	if _, err = Pin(ctx, g); !errors.Is(err, errStale) {
		t.Fatalf("nested operation: %v", err)
	}
	if g.snapshots != 1 {
		t.Fatalf("recaptured epoch %d times", g.snapshots)
	}
}
