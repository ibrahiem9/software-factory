package worker

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// EpochChecker is the durable fleet policy boundary. A missing policy record,
// stopped fleet, stale epoch or unavailable policy store must return an error.
type EpochChecker interface {
	CheckEpoch(context.Context, int64) error
}

// GuardEpoch checks the dispatcher's epoch before work starts and watches it
// throughout checkout, model execution, checks and side effects. Any policy
// uncertainty cancels the entire run. check must also be called immediately
// before each external action; polling alone is not an authorization check.
func GuardEpoch(parent context.Context, policy EpochChecker, epoch int64, interval time.Duration) (context.Context, func(context.Context) error, context.CancelFunc, error) {
	if policy == nil || epoch < 0 {
		return nil, nil, nil, errors.New("worker: durable epoch policy is required")
	}
	if interval <= 0 {
		interval = time.Second
	}
	ctx, cancel := context.WithCancelCause(parent)
	check := func(actionCtx context.Context) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		// A stalled connection must not leave an already-running model alive.
		queryCtx, queryCancel := context.WithTimeout(actionCtx, 2*time.Second)
		defer queryCancel()
		if err := policy.CheckEpoch(queryCtx, epoch); err != nil {
			err = fmt.Errorf("worker: fleet policy denied action: %w", err)
			cancel(err)
			return err
		}
		return context.Cause(ctx)
	}
	if err := check(ctx); err != nil {
		cancel(err)
		return nil, nil, nil, err
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if check(ctx) != nil {
					return
				}
			}
		}
	}()
	return ctx, check, func() { cancel(context.Canceled) }, nil
}

func checkAction(ctx context.Context, check func(context.Context) error) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if check != nil {
		return check(ctx)
	}
	return nil
}
