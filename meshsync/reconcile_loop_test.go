package meshsync

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type manualReconciliationTimer struct {
	channel chan time.Time
	stopped atomic.Bool
}

func newManualReconciliationTimer() *manualReconciliationTimer {
	return &manualReconciliationTimer{channel: make(chan time.Time, 1)}
}

func (timer *manualReconciliationTimer) C() <-chan time.Time {
	return timer.channel
}

func (timer *manualReconciliationTimer) Stop() bool {
	return !timer.stopped.Swap(true)
}

func (timer *manualReconciliationTimer) fire() {
	timer.channel <- time.Now()
}

func manualReconciliationTimerFactory() (func(time.Duration) reconciliationTimer, <-chan *manualReconciliationTimer) {
	created := make(chan *manualReconciliationTimer, 4)
	factory := func(time.Duration) reconciliationTimer {
		timer := newManualReconciliationTimer()
		created <- timer
		return timer
	}
	return factory, created
}

func receiveManualReconciliationTimer(t *testing.T, timers <-chan *manualReconciliationTimer) *manualReconciliationTimer {
	t.Helper()
	select {
	case timer := <-timers:
		return timer
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconciliation timer")
		return nil
	}
}

func waitForReconciliationLoop(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconciliation loop did not exit")
	}
}

func TestRunReconciliationLoopDisabled(t *testing.T) {
	factory, created := manualReconciliationTimerFactory()
	var cycles atomic.Int32

	runReconciliationLoopWithTimer(
		context.Background(),
		0,
		func(context.Context) { cycles.Add(1) },
		factory,
	)

	if got := cycles.Load(); got != 0 {
		t.Fatalf("disabled loop ran %d cycles, want 0", got)
	}
	if len(created) != 0 {
		t.Fatal("disabled loop created a timer")
	}
}

func TestRunReconciliationLoopWaitsForFirstInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory, timers := manualReconciliationTimerFactory()
	cycles := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		runReconciliationLoopWithTimer(ctx, time.Minute, func(context.Context) {
			cycles <- struct{}{}
		}, factory)
		close(done)
	}()

	timer := receiveManualReconciliationTimer(t, timers)
	select {
	case <-cycles:
		t.Fatal("cycle ran before the interval timer fired")
	default:
	}

	timer.fire()
	select {
	case <-cycles:
	case <-time.After(2 * time.Second):
		t.Fatal("first cycle did not run after the timer fired")
	}
	cancel()
	waitForReconciliationLoop(t, done)
	if !timer.stopped.Load() {
		t.Fatal("expired timer was not stopped")
	}
}

func TestRunReconciliationLoopCancellationDuringTimerWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	factory, timers := manualReconciliationTimerFactory()
	var cycles atomic.Int32
	done := make(chan struct{})
	go func() {
		runReconciliationLoopWithTimer(ctx, time.Minute, func(context.Context) {
			cycles.Add(1)
		}, factory)
		close(done)
	}()

	timer := receiveManualReconciliationTimer(t, timers)
	cancel()
	waitForReconciliationLoop(t, done)
	if !timer.stopped.Load() {
		t.Fatal("timer was not stopped after cancellation")
	}
	if got := cycles.Load(); got != 0 {
		t.Fatalf("cancelled loop ran %d cycles, want 0", got)
	}
}

func TestRunReconciliationLoopCancellationPreventsNextCycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	factory, timers := manualReconciliationTimerFactory()
	cycles := make(chan struct{}, 2)
	done := make(chan struct{})
	go func() {
		runReconciliationLoopWithTimer(ctx, time.Minute, func(context.Context) {
			cycles <- struct{}{}
			cancel()
		}, factory)
		close(done)
	}()

	receiveManualReconciliationTimer(t, timers).fire()
	select {
	case <-cycles:
	case <-time.After(2 * time.Second):
		t.Fatal("cycle did not start")
	}
	waitForReconciliationLoop(t, done)
	if len(cycles) != 0 {
		t.Fatalf("loop started %d additional cycles after cancellation", len(cycles))
	}
	if len(timers) != 0 {
		t.Fatal("loop created another timer after cancellation")
	}
}

func TestRunReconciliationLoopUsesFixedDelayWithoutOverlap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory, timers := manualReconciliationTimerFactory()
	firstCycleRelease := make(chan struct{})
	cyclesStarted := make(chan int32, 2)
	var active atomic.Int32
	var maxActive atomic.Int32
	var cycleCount atomic.Int32
	done := make(chan struct{})
	go func() {
		runReconciliationLoopWithTimer(ctx, time.Nanosecond, func(context.Context) {
			inFlight := active.Add(1)
			for observed := maxActive.Load(); inFlight > observed; observed = maxActive.Load() {
				if maxActive.CompareAndSwap(observed, inFlight) {
					break
				}
			}
			count := cycleCount.Add(1)
			cyclesStarted <- count
			if count == 1 {
				<-firstCycleRelease
			}
			active.Add(-1)
			if count == 2 {
				cancel()
			}
		}, factory)
		close(done)
	}()

	firstTimer := receiveManualReconciliationTimer(t, timers)
	firstTimer.fire()
	if got := <-cyclesStarted; got != 1 {
		t.Fatalf("first cycle number = %d, want 1", got)
	}

	select {
	case <-timers:
		t.Fatal("next timer was created while the first cycle was still running")
	default:
	}

	close(firstCycleRelease)
	secondTimer := receiveManualReconciliationTimer(t, timers)
	if got := cycleCount.Load(); got != 1 {
		t.Fatalf("cycle count before second timer fired = %d, want 1", got)
	}
	secondTimer.fire()
	if got := <-cyclesStarted; got != 2 {
		t.Fatalf("second cycle number = %d, want 2", got)
	}
	waitForReconciliationLoop(t, done)

	if got := maxActive.Load(); got != 1 {
		t.Fatalf("maximum concurrent cycles = %d, want 1", got)
	}
}
