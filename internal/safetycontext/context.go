// Package safetycontext carries a pinned fleet epoch across nested adapters.
// It does not grant capabilities; it only revalidates the durable stop boundary.
package safetycontext

import "context"

type Gate interface {
	CurrentEpoch(context.Context) (int64, error)
	CheckEpoch(context.Context, int64) error
}
type key struct{}
type pinned struct {
	gate  Gate
	epoch int64
}

// Pin takes one snapshot for an operation. Nested operations retain and check
// the original snapshot, so stop followed by resume cannot revive stale work.
// Nil gates preserve adapter-only tests; production callers provide a gate.
func Pin(ctx context.Context, gate Gate) (context.Context, error) {
	if _, ok := ctx.Value(key{}).(pinned); ok {
		return ctx, Check(ctx)
	}
	if gate == nil {
		return ctx, nil
	}
	epoch, err := gate.CurrentEpoch(ctx)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, key{}, pinned{gate, epoch}), nil
}

// Check denies stopped/stale operations and any policy-store uncertainty.
func Check(ctx context.Context) error {
	if p, ok := ctx.Value(key{}).(pinned); ok {
		return p.gate.CheckEpoch(ctx, p.epoch)
	}
	return nil
}
func Epoch(ctx context.Context) (int64, bool) { p, ok := ctx.Value(key{}).(pinned); return p.epoch, ok }
