package meshsync

import (
	"context"
	"time"
)

type reconciliationTimer interface {
	C() <-chan time.Time
	Stop() bool
}

type realReconciliationTimer struct {
	timer *time.Timer
}

func (timer realReconciliationTimer) C() <-chan time.Time {
	return timer.timer.C
}

func (timer realReconciliationTimer) Stop() bool {
	return timer.timer.Stop()
}

func runReconciliationLoop(
	ctx context.Context,
	interval time.Duration,
	cycle func(context.Context),
) {
	runReconciliationLoopWithTimer(ctx, interval, cycle, func(delay time.Duration) reconciliationTimer {
		return realReconciliationTimer{timer: time.NewTimer(delay)}
	})
}

func runReconciliationLoopWithTimer(
	ctx context.Context,
	interval time.Duration,
	cycle func(context.Context),
	newTimer func(time.Duration) reconciliationTimer,
) {
	if interval <= 0 || cycle == nil || newTimer == nil {
		return
	}

	for {
		if ctx.Err() != nil {
			return
		}

		timer := newTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
			timer.Stop()
		}

		if ctx.Err() != nil {
			return
		}
		cycle(ctx)
	}
}
