package channels

import (
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
)

func TestReSyncChannel_CoalescesAndNeverBlocksOrDrops(t *testing.T) {
	ch := NewReSyncChannel()
	if cap(ch) != 1 {
		t.Fatalf("NewReSyncChannel() cap = %d, want 1", cap(ch))
	}

	// Nil stop must still enqueue instead of dropping when no receiver is waiting yet.
	if !ch.ReSyncInformerWithStop(nil) {
		t.Fatal("ReSyncInformerWithStop(nil) returned false, want true")
	}
	// Second send coalesces cleanly without blocking.
	if !ch.ReSyncInformerWithStop(nil) {
		t.Fatal("coalesced ReSyncInformerWithStop(nil) returned false, want true")
	}

	stop := NewStopChannel()
	if !ch.ReSyncInformerWithStop(stop) {
		t.Fatal("coalesced ReSyncInformerWithStop(open stop) returned false, want true")
	}

	ch.ReSyncInformer()
	if len(ch) != 1 {
		t.Fatalf("coalesced buffer len = %d, want 1", len(ch))
	}

	// Drain pending token; closed stop must return false immediately.
	<-ch
	close(stop)
	if ch.ReSyncInformerWithStop(stop) {
		t.Fatal("ReSyncInformerWithStop(closed stop) returned true, want false")
	}

	var nilResync ReSyncChannel
	nilResync.ReSyncInformer()
	if nilResync.ReSyncInformerWithStop(nil) {
		t.Fatal("nil ReSyncChannel.ReSyncInformerWithStop returned true, want false")
	}
}

func TestChannels_StopDoesNotDeadlockOrPanic(t *testing.T) {
	pool := NewChannelPool()
	stopCh := pool[Stop].(StopChannel)

	stopCh.Stop()
	select {
	case <-stopCh:
	case <-time.After(time.Second):
		t.Fatal("StopChannel.Stop() did not close StopChannel")
	}
	// Repeating Stop() on an already-closed StopChannel must be safe.
	stopCh.Stop()

	osCh := pool[OS].(OSChannel)
	osCh <- syscall.SIGTERM
	osCh.Stop()
	if len(osCh) != 0 {
		t.Fatalf("OSChannel len after Stop = %d, want 0", len(osCh))
	}
	osCh.Stop()

	resyncCh := pool[ReSync].(ReSyncChannel)
	resyncCh.ReSyncInformer()
	resyncCh.Stop()
	resyncCh.Stop()

	structCh := make(StructChannel, 1)
	structCh <- struct{}{}
	structCh.Stop()
	structCh.Stop()

	subCh := make(BrokerSubscribeChannel, 1)
	subCh <- &broker.Message{}
	subCh.Stop()
	subCh.Stop()

	pubCh := make(BrokerPublishChannel, 1)
	pubCh <- &BrokerPublishPayload{}
	pubCh.Stop()
	pubCh.Stop()

	var (
		nilStop StopChannel
		nilOS   OSChannel
		nilSt   StructChannel
		nilSub  BrokerSubscribeChannel
		nilPub  BrokerPublishChannel
	)
	nilStop.Stop()
	nilOS.Stop()
	nilSt.Stop()
	nilSub.Stop()
	nilPub.Stop()
	var _ os.Signal = syscall.SIGTERM
}

func TestStopChannel_ConcurrentStopSafe(t *testing.T) {
	stopCh := NewStopChannel()
	const workers = 32

	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			stopCh.Stop()
		})
	}
	close(start)
	wg.Wait()

	select {
	case <-stopCh:
	case <-time.After(time.Second):
		t.Fatal("StopChannel.Stop() did not close StopChannel under concurrent callers")
	}
}

func TestChannels_StopReturnsPromptlyOnClosedOrBusyChannel(t *testing.T) {
	assertStopsPromptly := func(name string, stopFn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			stopFn()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("%s Stop() did not return promptly", name)
		}
	}

	closedResync := NewReSyncChannel()
	close(closedResync)
	assertStopsPromptly("closed ReSyncChannel", closedResync.Stop)

	closedOS := NewOSChannel()
	close(closedOS)
	assertStopsPromptly("closed OSChannel", closedOS.Stop)

	closedStruct := make(StructChannel)
	close(closedStruct)
	assertStopsPromptly("closed StructChannel", closedStruct.Stop)

	closedSub := make(BrokerSubscribeChannel)
	close(closedSub)
	assertStopsPromptly("closed BrokerSubscribeChannel", closedSub.Stop)

	closedPub := make(BrokerPublishChannel)
	close(closedPub)
	assertStopsPromptly("closed BrokerPublishChannel", closedPub.Stop)

	busySub := make(BrokerSubscribeChannel, 4)
	stopProducer := make(chan struct{})
	var producerWG sync.WaitGroup
	producerWG.Go(func() {
		for {
			select {
			case <-stopProducer:
				return
			case busySub <- &broker.Message{}:
			}
		}
	})
	assertStopsPromptly("busy BrokerSubscribeChannel", busySub.Stop)
	close(stopProducer)
	producerWG.Wait()
}
