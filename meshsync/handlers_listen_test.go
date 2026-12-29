package meshsync

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	meshkitconfig "github.com/meshery/meshkit/config"
	configprovider "github.com/meshery/meshkit/config/provider"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"go.uber.org/goleak"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

const meshsyncMetaEntity = "meshsync-meta"

type requestChannelCaptureBroker struct {
	broker.Handler
	subscribed chan chan *broker.Message
}

func (b *requestChannelCaptureBroker) SubscribeWithChannel(
	subject string,
	queue string,
	msgch chan *broker.Message,
) error {
	select {
	case b.subscribed <- msgch:
	default:
	}
	return nil
}

func TestHandleRequestNilMessage(t *testing.T) {
	h := &Handler{
		Log: newTestLogger(t),
	}

	// Neither a nil *broker.Message nor a *broker.Message with a nil Request
	// payload should panic.
	h.handleRequest(nil, nil)
	h.handleRequest(&broker.Message{}, nil)
}

type resubscribingRequestBroker struct {
	broker.Handler
	mu           sync.Mutex
	subscribed   chan chan *broker.Message
	unsubscribes atomic.Int32
	published    chan *broker.Message
}

func (b *resubscribingRequestBroker) SubscribeWithChannel(
	_ string,
	_ string,
	msgch chan *broker.Message,
) error {
	b.subscribed <- msgch
	return nil
}

func (b *resubscribingRequestBroker) Unsubscribe(_ string) error {
	b.unsubscribes.Add(1)
	return nil
}

func (b *resubscribingRequestBroker) Publish(_ string, msg *broker.Message) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.published != nil {
		b.published <- msg
	}
	return nil
}

func setRequestBackoff(t *testing.T, base, maxDelay time.Duration) {
	t.Helper()
	origBase := requestSubscribeBaseBackoff
	origMax := requestSubscribeMaxBackoff
	origHook := onRequestBackoffWait
	requestSubscribeBaseBackoff = base
	requestSubscribeMaxBackoff = maxDelay
	t.Cleanup(func() {
		requestSubscribeBaseBackoff = origBase
		requestSubscribeMaxBackoff = origMax
		onRequestBackoffWait = origHook
	})
}

func awaitReqChan(t *testing.T, ch <-chan chan *broker.Message, stop channels.StopChannel, done <-chan struct{}, msg string) chan *broker.Message {
	t.Helper()
	select {
	case reqCh := <-ch:
		return reqCh
	case <-time.After(2 * time.Second):
		close(stop)
		<-done
		t.Fatal(msg)
		return nil
	}
}

func newResubscribingTestHandler(t *testing.T, b broker.Handler, stop channels.StopChannel) *Handler {
	t.Helper()
	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem() error = %v", err)
	}
	if err := cfg.SetObject(config.ListenersKey, config.Listeners); err != nil {
		t.Fatalf("SetObject(ListenersKey) error = %v", err)
	}
	return &Handler{
		Config: cfg,
		Log:    newTestLogger(t),
		Broker: b,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stop,
		},
	}
}

func TestListenToRequestsResubscribesOnClosedChannel(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	setRequestBackoff(t, 10*time.Millisecond, 30*time.Millisecond)

	b := &resubscribingRequestBroker{
		Handler:    channel.NewChannelBrokerHandler(),
		subscribed: make(chan chan *broker.Message, 4),
		published:  make(chan *broker.Message, 4),
	}
	poolStop := channels.NewStopChannel()
	h := newResubscribingTestHandler(t, b, poolStop)

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	firstCh := awaitReqChan(t, b.subscribed, poolStop, done, "ListenToRequests did not subscribe initially")

	// Closing reqChan while stopCh is open must unsubscribe, back off, and
	// re-subscribe rather than exiting permanently.
	close(firstCh)
	secondCh := awaitReqChan(t, b.subscribed, poolStop, done, "ListenToRequests did not re-subscribe after request channel closed")
	if got := b.unsubscribes.Load(); got != 1 {
		close(poolStop)
		<-done
		t.Fatalf("expected 1 unsubscribe before re-subscribe, got %d", got)
	}

	// Subsequent requests on the new channel must still be handled.
	secondCh <- &broker.Message{
		Request: &broker.RequestObject{Entity: meshsyncMetaEntity},
	}
	select {
	case <-b.published:
	case <-time.After(2 * time.Second):
		close(poolStop)
		<-done
		t.Fatal("ListenToRequests did not handle request after re-subscribing")
	}

	close(poolStop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListenToRequests did not exit after stop signal")
	}
	if got := b.unsubscribes.Load(); got != 2 {
		t.Fatalf("expected 2 unsubscribes total after stop, got %d", got)
	}
}

func TestListenToRequestsBackoffStopsOnStopSignal(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	setRequestBackoff(t, 5*time.Second, 10*time.Second)

	enteredBackoff := make(chan struct{}, 1)
	onRequestBackoffWait = func() {
		select {
		case enteredBackoff <- struct{}{}:
		default:
		}
	}

	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem() error = %v", err)
	}
	if err := cfg.SetObject(config.ListenersKey, config.Listeners); err != nil {
		t.Fatalf("SetObject(ListenersKey) error = %v", err)
	}

	b := &resubscribingRequestBroker{
		Handler:    channel.NewChannelBrokerHandler(),
		subscribed: make(chan chan *broker.Message, 2),
	}

	poolStop := channels.NewStopChannel()
	h := &Handler{
		Config: cfg,
		Log:    newTestLogger(t),
		Broker: b,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: poolStop,
		},
	}

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	firstCh := awaitReqChan(t, b.subscribed, poolStop, done, "ListenToRequests did not subscribe initially")
	close(firstCh)

	select {
	case <-enteredBackoff:
	case <-time.After(2 * time.Second):
		close(poolStop)
		<-done
		t.Fatal("ListenToRequests did not enter backoff after closed channel")
	}

	close(poolStop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListenToRequests did not exit promptly when stopCh closed during backoff")
	}
}

func TestListenToRequestsRepeatedImmediateClosesBackOff(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	setRequestBackoff(t, 20*time.Millisecond, 80*time.Millisecond)

	var backoffCalls atomic.Int32
	onRequestBackoffWait = func() {
		backoffCalls.Add(1)
	}

	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem() error = %v", err)
	}
	if err := cfg.SetObject(config.ListenersKey, config.Listeners); err != nil {
		t.Fatalf("SetObject(ListenersKey) error = %v", err)
	}

	b := &resubscribingRequestBroker{
		Handler:    channel.NewChannelBrokerHandler(),
		subscribed: make(chan chan *broker.Message, 8),
	}

	poolStop := channels.NewStopChannel()
	h := &Handler{
		Config: cfg,
		Log:    newTestLogger(t),
		Broker: b,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: poolStop,
		},
	}

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	// Close three consecutive channels immediately; each must enter backoff.
	for i := range 3 {
		select {
		case ch := <-b.subscribed:
			close(ch)
		case <-time.After(2 * time.Second):
			close(poolStop)
			<-done
			t.Fatalf("timed out waiting for subscription %d", i+1)
		}
	}

	close(poolStop)
	<-done

	if got := backoffCalls.Load(); got < 2 {
		t.Fatalf("expected backoff between repeated immediate closes, got %d calls", got)
	}
}

func TestListenToRequestsNilDependenciesDoNotPanic(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	poolStop := make(channels.StopChannel)
	h := &Handler{
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: poolStop,
		},
	}

	if _, err := h.loadListenerConfigs(); meshkiterrors.GetCode(err) != ErrGetObjectCode {
		t.Fatalf("loadListenerConfigs with nil Config error code = %q, want %q (err=%v)", meshkiterrors.GetCode(err), ErrGetObjectCode, err)
	}
	if _, _, err := h.initRequestListener(nil); meshkiterrors.GetCode(err) != ErrNilBrokerCode {
		t.Fatalf("initRequestListener with nil Broker error code = %q, want %q (err=%v)", meshkiterrors.GetCode(err), ErrNilBrokerCode, err)
	}

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	close(poolStop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListenToRequests did not exit after stop signal")
	}
}

func TestHandleRequestNilLogAndNilBrokerDoNotPanic(t *testing.T) {
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	pod := &unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       testPodKind,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName: "nil-broker-pod",
			},
		},
	}
	pod.SetNamespace("default")
	if err := store.Add(pod); err != nil {
		t.Fatalf("store.Add: %v", err)
	}

	h := &Handler{
		stores: map[string]cache.Store{testPodsPipeline: store},
	}

	h.handleRequest(nil, nil)
	h.handleRequest(&broker.Message{
		Request: &broker.RequestObject{
			Entity:  informerStoreEntity,
			Payload: map[string]string{informerStoreReplyKey: "reply.subject"},
		},
	}, nil)
	h.handleRequest(&broker.Message{
		Request: &broker.RequestObject{
			Entity: meshsyncMetaEntity,
		},
	}, nil)
	h.handleRequest(&broker.Message{
		Request: &broker.RequestObject{
			Entity: broker.ReSyncDiscoveryEntity,
		},
	}, nil)
	h.handleRequest(&broker.Message{
		Request: &broker.RequestObject{
			Entity: broker.LogRequestEntity,
		},
	}, nil)
	h.handleRequest(&broker.Message{
		Request: &broker.RequestObject{
			Entity: broker.ExecRequestEntity,
		},
	}, nil)
}

func TestHandleResyncRequest_NonBlocking(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	t.Run("coalesces when Run has not drained ReSync and stop is nil", func(t *testing.T) {
		resyncCh := channels.NewReSyncChannel()
		h := &Handler{
			Log: newTestLogger(t),
			channelPool: map[string]channels.GenericChannel{
				channels.ReSync: resyncCh,
			},
		}

		// Two consecutive resync requests with no active Run() consumer must
		// coalesce into a single buffered token without blocking.
		h.handleResyncRequest()
		h.handleResyncRequest()

		if len(resyncCh) != 1 {
			t.Fatalf("len(resyncCh) = %d, want 1", len(resyncCh))
		}
	})

	t.Run("drops resync when stop channel is closed", func(t *testing.T) {
		stopCh := channels.NewStopChannel()
		stopCh.Stop()
		resyncCh := channels.NewReSyncChannel()

		h := &Handler{
			Log: newTestLogger(t),
			channelPool: map[string]channels.GenericChannel{
				channels.Stop:   stopCh,
				channels.ReSync: resyncCh,
			},
		}

		h.handleResyncRequest()
		if len(resyncCh) != 0 {
			t.Fatalf("len(resyncCh) = %d, want 0 after stop", len(resyncCh))
		}
	})
}

func TestListenToRequests_DoesNotStallOnSaturatedReSync(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem() error = %v", err)
	}
	if err := cfg.SetObject(config.ListenersKey, config.Listeners); err != nil {
		t.Fatalf("SetObject(ListenersKey) error = %v", err)
	}

	subscribed := make(chan chan *broker.Message, 1)
	published := make(chan string, 1)
	b := &listenSpyBroker{
		requestChannelCaptureBroker: requestChannelCaptureBroker{
			Handler:    channel.NewChannelBrokerHandler(),
			subscribed: subscribed,
		},
		published: published,
	}

	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()
	// Pre-fill ReSync as if Run() is mid-restartDiscovery.
	resyncCh.ReSyncInformerWithStop(stopCh)

	h := &Handler{
		Config: cfg,
		Log:    newTestLogger(t),
		Broker: b,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop:   stopCh,
			channels.ReSync: resyncCh,
		},
	}

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	var reqCh chan *broker.Message
	select {
	case reqCh = <-subscribed:
	case <-time.After(2 * time.Second):
		stopCh.Stop()
		<-done
		t.Fatal("ListenToRequests did not subscribe")
	}

	reqCh <- &broker.Message{Request: &broker.RequestObject{Entity: broker.ReSyncDiscoveryEntity}}
	reqCh <- &broker.Message{Request: &broker.RequestObject{Entity: meshsyncMetaEntity}}

	select {
	case subj := <-published:
		if subj != meshsyncMetaEntity {
			t.Fatalf("published subject = %q, want %q", subj, meshsyncMetaEntity)
		}
	case <-time.After(2 * time.Second):
		stopCh.Stop()
		<-done
		t.Fatal("ListenToRequests stalled before handling subsequent request")
	}

	stopCh.Stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ListenToRequests did not exit after stop signal")
	}
}

type listenSpyBroker struct {
	requestChannelCaptureBroker
	published chan string
}

func (b *listenSpyBroker) Publish(subject string, _ *broker.Message) error {
	select {
	case b.published <- subject:
	default:
	}
	return nil
}

const (
	informerStoreEntity       = "informer-store"
	informerStoreReplyKey     = "Reply"
	informerStoreReplySubject = "reply.informer-store"
	testPodKind               = "Pod"
)

type blockingSnapshotBroker struct {
	requestChannelCaptureBroker
	snapshotEntered  chan struct{}
	releaseSnapshot  chan struct{}
	once             sync.Once
	snapshotBatches  atomic.Int64
	metaPublished    chan struct{}
	metaPublishCount atomic.Int64
}

func (b *blockingSnapshotBroker) Publish(subject string, _ *broker.Message) error {
	switch subject {
	case informerStoreReplySubject:
		b.snapshotBatches.Add(1)
		b.once.Do(func() {
			close(b.snapshotEntered)
			<-b.releaseSnapshot
		})
	case meshsyncMetaEntity:
		if b.metaPublishCount.Add(1) == 1 && b.metaPublished != nil {
			close(b.metaPublished)
		}
	}
	return nil
}

func newPodStore(t *testing.T, count int) cache.Store {
	t.Helper()
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for i := 0; i < count; i++ {
		pod := &unstructured.Unstructured{
			Object: map[string]interface{}{
				k8sKeyAPIVersion: "v1",
				k8sKeyKind:       testPodKind,
				k8sKeyMetadata: map[string]interface{}{
					k8sKeyName: fmt.Sprintf("pod-%d", i),
				},
			},
		}
		pod.SetNamespace("default")
		if err := store.Add(pod); err != nil {
			t.Fatalf("store.Add(pod-%d): %v", i, err)
		}
	}
	return store
}

func newInformerStoreMessage() *broker.Message {
	return &broker.Message{
		Request: &broker.RequestObject{
			Entity:  informerStoreEntity,
			Payload: map[string]string{informerStoreReplyKey: informerStoreReplySubject},
		},
	}
}

func startListenToRequestsWithStores(
	t *testing.T,
	b *blockingSnapshotBroker,
	stores map[string]cache.Store,
) (*Handler, chan *broker.Message, channels.StopChannel, chan struct{}) {
	t.Helper()
	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem() error = %v", err)
	}
	if err := cfg.SetObject(config.ListenersKey, config.Listeners); err != nil {
		t.Fatalf("SetObject(ListenersKey) error = %v", err)
	}

	stopCh := channels.NewStopChannel()
	h := &Handler{
		Config: cfg,
		Log:    newTestLogger(t),
		Broker: b,
		stores: stores,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
	}

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	select {
	case reqCh := <-b.subscribed:
		return h, reqCh, stopCh, done
	case <-time.After(2 * time.Second):
		stopCh.Stop()
		<-done
		t.Fatal("ListenToRequests did not subscribe")
		return nil, nil, nil, nil
	}
}

func waitForSignal(t *testing.T, ch <-chan struct{}, cleanup func(), msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		if cleanup != nil {
			cleanup()
		}
		t.Fatal(msg)
	}
}

func TestListenToRequests_InformerStoreDoesNotBlockOtherRequests(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	b := &blockingSnapshotBroker{
		requestChannelCaptureBroker: requestChannelCaptureBroker{
			Handler:    channel.NewChannelBrokerHandler(),
			subscribed: make(chan chan *broker.Message, 1),
		},
		snapshotEntered: make(chan struct{}),
		releaseSnapshot: make(chan struct{}),
		metaPublished:   make(chan struct{}),
	}

	h, reqCh, stopCh, done := startListenToRequestsWithStores(t, b, map[string]cache.Store{
		testPodsPipeline: newPodStore(t, 6),
	})
	cleanup := func() {
		close(b.releaseSnapshot)
		stopCh.Stop()
		<-done
		h.sessionsWg.Wait()
	}

	reqCh <- newInformerStoreMessage()
	waitForSignal(t, b.snapshotEntered, cleanup, "informer-store snapshot did not begin publishing")

	// Send a second request while the first snapshot batch is blocked.
	reqCh <- &broker.Message{Request: &broker.RequestObject{Entity: meshsyncMetaEntity}}
	waitForSignal(t, b.metaPublished, cleanup, "ListenToRequests stalled behind in-flight informer-store publish")

	close(b.releaseSnapshot)
	stopCh.Stop()
	waitForSignal(t, done, nil, "ListenToRequests did not exit after stop signal")
	h.sessionsWg.Wait()
}

func TestListenToRequests_InformerStoreStopsOnStopSignal(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	b := &blockingSnapshotBroker{
		snapshotEntered: make(chan struct{}),
		releaseSnapshot: make(chan struct{}),
	}
	stopCh := channels.NewStopChannel()
	h := &Handler{
		Log:    newTestLogger(t),
		Broker: b,
		// 12 pods split into 3 batches (5, 5, 2).
		stores: map[string]cache.Store{testPodsPipeline: newPodStore(t, 12)},
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
	}

	h.handleInformerStoreRequest(newInformerStoreMessage())
	waitForSignal(t, b.snapshotEntered, func() {
		close(b.releaseSnapshot)
		h.sessionsWg.Wait()
	}, "informer-store snapshot did not enter Publish")

	// Close stop before releasing batch 1 so batches 2 and 3 must be skipped.
	stopCh.Stop()
	close(b.releaseSnapshot)
	h.sessionsWg.Wait()

	if got := b.snapshotBatches.Load(); got != 1 {
		t.Fatalf("published %d batches after stop signal, want 1", got)
	}
}

func TestListenToRequests_DropsConcurrentInformerStoreWhenBusy(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	b := &blockingSnapshotBroker{
		requestChannelCaptureBroker: requestChannelCaptureBroker{
			Handler:    channel.NewChannelBrokerHandler(),
			subscribed: make(chan chan *broker.Message, 1),
		},
		snapshotEntered: make(chan struct{}),
		releaseSnapshot: make(chan struct{}),
		metaPublished:   make(chan struct{}),
	}

	// 6 pods produce 2 batches (5, 1) for a single accepted snapshot.
	h, reqCh, stopCh, done := startListenToRequestsWithStores(t, b, map[string]cache.Store{
		testPodsPipeline: newPodStore(t, 6),
	})
	cleanup := func() {
		close(b.releaseSnapshot)
		stopCh.Stop()
		<-done
		h.sessionsWg.Wait()
	}

	reqCh <- newInformerStoreMessage()
	waitForSignal(t, b.snapshotEntered, cleanup, "first informer-store snapshot did not begin publishing")

	// Second snapshot arriving while the first is in flight must be dropped
	// without queueing a goroutine, while metadata requests still run.
	reqCh <- newInformerStoreMessage()
	reqCh <- &broker.Message{Request: &broker.RequestObject{Entity: meshsyncMetaEntity}}
	waitForSignal(t, b.metaPublished, cleanup, "metadata request did not run after dropped snapshot")

	close(b.releaseSnapshot)
	h.sessionsWg.Wait()

	if got := b.snapshotBatches.Load(); got != 2 {
		t.Fatalf("published %d batches across overlapping requests, want 2 (second request dropped)", got)
	}

	// Once the first snapshot finishes, the slot is released for future requests.
	h.handleInformerStoreRequest(newInformerStoreMessage())
	h.sessionsWg.Wait()
	if got := b.snapshotBatches.Load(); got != 4 {
		t.Fatalf("published %d batches after sequential follow-up request, want 4", got)
	}

	stopCh.Stop()
	waitForSignal(t, done, nil, "ListenToRequests did not exit after stop signal")
}

func TestHandleInformerStoreRequest_SkipsWhenStopped(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	t.Run("stop signal already closed", func(t *testing.T) {
		b := &blockingSnapshotBroker{
			snapshotEntered: make(chan struct{}),
			releaseSnapshot: make(chan struct{}),
		}
		stopCh := channels.NewStopChannel()
		stopCh.Stop()
		h := &Handler{
			Log:    newTestLogger(t),
			Broker: b,
			stores: map[string]cache.Store{testPodsPipeline: newPodStore(t, 2)},
			channelPool: map[string]channels.GenericChannel{
				channels.Stop: stopCh,
			},
		}

		h.handleInformerStoreRequest(newInformerStoreMessage())
		h.sessionsWg.Wait()

		if got := b.snapshotBatches.Load(); got != 0 {
			t.Fatalf("published %d batches with closed stop signal, want 0", got)
		}
	})

	t.Run("handler already stopped", func(t *testing.T) {
		b := &blockingSnapshotBroker{
			snapshotEntered: make(chan struct{}),
			releaseSnapshot: make(chan struct{}),
		}
		stopCh := channels.NewStopChannel()
		h := &Handler{
			Log:     newTestLogger(t),
			Broker:  b,
			stopped: true,
			stores:  map[string]cache.Store{testPodsPipeline: newPodStore(t, 2)},
			channelPool: map[string]channels.GenericChannel{
				channels.Stop: stopCh,
			},
		}

		h.handleInformerStoreRequest(newInformerStoreMessage())
		h.sessionsWg.Wait()

		if got := b.snapshotBatches.Load(); got != 0 {
			t.Fatalf("published %d batches after handler stopped, want 0", got)
		}
	})
}

func TestListStoreObjectsWithStop_AbortsOnClosedStop(t *testing.T) {
	stopCh := make(chan struct{})
	close(stopCh)

	h := &Handler{
		stores: map[string]cache.Store{testPodsPipeline: newPodStore(t, 3)},
	}

	objs, ok := h.listStoreObjectsWithStop(stopCh)
	if ok {
		t.Fatalf("listStoreObjectsWithStop returned ok=true with closed stopCh (len=%d)", len(objs))
	}
	if len(objs) != 0 {
		t.Fatalf("len(objs) = %d, want 0", len(objs))
	}
}

type flakySubscribeBroker struct {
	broker.Handler
	mu            sync.Mutex
	failRemaining int
	attempts      int
	subscribed    chan chan *broker.Message
	unsubscribed  chan string
	published     chan string
}

func (b *flakySubscribeBroker) SubscribeWithChannel(subject, _ string, msgch chan *broker.Message) error {
	b.mu.Lock()
	b.attempts++
	fail := b.failRemaining > 0
	if fail {
		b.failRemaining--
	}
	b.mu.Unlock()
	if fail {
		return errors.New("temporary subscribe failure")
	}
	if b.subscribed != nil {
		b.subscribed <- msgch
	}
	return nil
}

func (b *flakySubscribeBroker) Unsubscribe(subject string) error {
	if b.unsubscribed != nil {
		b.unsubscribed <- subject
	}
	return nil
}

func (b *flakySubscribeBroker) Publish(subject string, _ *broker.Message) error {
	if b.published != nil {
		b.published <- subject
	}
	return nil
}

func setFastRequestBackoff(t *testing.T) {
	t.Helper()
	prevBase, prevMax := requestSubscribeBaseBackoff, requestSubscribeMaxBackoff
	requestSubscribeBaseBackoff = 5 * time.Millisecond
	requestSubscribeMaxBackoff = 10 * time.Millisecond
	t.Cleanup(func() {
		requestSubscribeBaseBackoff = prevBase
		requestSubscribeMaxBackoff = prevMax
	})
}

func newListenerTestConfig(t *testing.T) meshkitconfig.Handler {
	t.Helper()
	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem() error = %v", err)
	}
	if err := cfg.SetObject(config.ListenersKey, config.Listeners); err != nil {
		t.Fatalf("SetObject(ListenersKey) error = %v", err)
	}
	return cfg
}

func awaitSubscribedAndMeta(t *testing.T, b *flakySubscribeBroker, stopCh channels.StopChannel, done <-chan struct{}) {
	t.Helper()
	var reqCh chan *broker.Message
	select {
	case reqCh = <-b.subscribed:
	case <-time.After(2 * time.Second):
		stopCh.Stop()
		<-done
		t.Fatal("ListenToRequests did not subscribe")
	}

	reqCh <- &broker.Message{Request: &broker.RequestObject{Entity: meshsyncMetaEntity}}
	select {
	case subj := <-b.published:
		if subj != meshsyncMetaEntity {
			t.Fatalf("published subject = %q, want %q", subj, meshsyncMetaEntity)
		}
	case <-time.After(2 * time.Second):
		stopCh.Stop()
		<-done
		t.Fatal("ListenToRequests did not serve request after subscribe")
	}
}

func waitForBackoffHook(t *testing.T) <-chan struct{} {
	t.Helper()
	backoffEntered := make(chan struct{})
	var once sync.Once
	prevHook := onRequestBackoffWait
	onRequestBackoffWait = func() {
		once.Do(func() { close(backoffEntered) })
	}
	t.Cleanup(func() { onRequestBackoffWait = prevHook })
	return backoffEntered
}

func TestListenToRequests_RetriesTransientSubscribeFailure(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	setFastRequestBackoff(t)

	b := &flakySubscribeBroker{
		failRemaining: 2,
		subscribed:    make(chan chan *broker.Message, 1),
		unsubscribed:  make(chan string, 1),
		published:     make(chan string, 1),
	}
	logSpy := &countingErrorLogger{Handler: newTestLogger(t)}
	stopCh := channels.NewStopChannel()
	h := &Handler{
		Config:      newListenerTestConfig(t),
		Log:         logSpy,
		Broker:      b,
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	awaitSubscribedAndMeta(t, b, stopCh, done)
	stopCh.Stop()
	waitForSignal(t, done, nil, "ListenToRequests did not exit after stop")

	select {
	case <-b.unsubscribed:
	default:
		t.Fatal("expected Unsubscribe to be called after successful subscribe")
	}

	b.mu.Lock()
	attempts := b.attempts
	b.mu.Unlock()
	if attempts != 3 {
		t.Fatalf("subscribe attempts = %d, want 3", attempts)
	}
	logSpy.mu.Lock()
	errCount := len(logSpy.codes)
	logSpy.mu.Unlock()
	if errCount != 1 {
		t.Fatalf("repeated identical subscribe error logged %d times at error level, want 1", errCount)
	}
}

func TestListenToRequests_RetriesMissingListenerConfig(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	setFastRequestBackoff(t)

	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem() error = %v", err)
	}
	backoffEntered := waitForBackoffHook(t)

	b := &flakySubscribeBroker{
		subscribed:   make(chan chan *broker.Message, 1),
		unsubscribed: make(chan string, 1),
		published:    make(chan string, 1),
	}
	stopCh := channels.NewStopChannel()
	h := &Handler{
		Config:      cfg,
		Log:         newTestLogger(t),
		Broker:      b,
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	waitForSignal(t, backoffEntered, func() {
		stopCh.Stop()
		<-done
	}, "ListenToRequests did not back off on missing listener config")

	b.mu.Lock()
	attemptsBefore := b.attempts
	b.mu.Unlock()
	if attemptsBefore != 0 {
		t.Fatalf("SubscribeWithChannel called %d times with missing listener config, want 0", attemptsBefore)
	}

	if err := cfg.SetObject(config.ListenersKey, config.Listeners); err != nil {
		stopCh.Stop()
		<-done
		t.Fatalf("SetObject(ListenersKey) error = %v", err)
	}

	awaitSubscribedAndMeta(t, b, stopCh, done)
	stopCh.Stop()
	waitForSignal(t, done, nil, "ListenToRequests did not exit after stop")
}

func TestListenToRequests_StopsDuringSubscribeBackoff(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	prevBase, prevMax := requestSubscribeBaseBackoff, requestSubscribeMaxBackoff
	requestSubscribeBaseBackoff = 5 * time.Second
	requestSubscribeMaxBackoff = 5 * time.Second
	t.Cleanup(func() {
		requestSubscribeBaseBackoff = prevBase
		requestSubscribeMaxBackoff = prevMax
	})

	backoffEntered := waitForBackoffHook(t)

	b := &flakySubscribeBroker{
		failRemaining: 100,
		unsubscribed:  make(chan string, 1),
	}
	stopCh := channels.NewStopChannel()
	h := &Handler{
		Config:      newListenerTestConfig(t),
		Log:         newTestLogger(t),
		Broker:      b,
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	done := make(chan struct{})
	go func() {
		h.ListenToRequests()
		close(done)
	}()

	waitForSignal(t, backoffEntered, func() {
		stopCh.Stop()
		<-done
	}, "ListenToRequests did not enter active backoff timer wait")

	stopCh.Stop()
	waitForSignal(t, done, nil, "ListenToRequests did not exit promptly during subscribe backoff")

	select {
	case subj := <-b.unsubscribed:
		t.Fatalf("unexpected Unsubscribe(%q) without successful subscribe", subj)
	default:
	}
}
