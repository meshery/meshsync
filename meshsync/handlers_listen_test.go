package meshsync

import (
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	configprovider "github.com/meshery/meshkit/config/provider"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

type publishRecordingBroker struct {
	broker.Handler
	subjects []string
}

func (b *publishRecordingBroker) Publish(subject string, _ *broker.Message) error {
	b.subjects = append(b.subjects, subject)
	return nil
}

func TestHandleInformerStoreRequestReplyValidation(t *testing.T) {
	const (
		informerStoreEntity = "informer-store"
		replyField          = "Reply"
		replySubject        = "reply.subject"
	)

	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
	}}
	obj.SetName("cm")
	obj.SetNamespace("default")
	require.NoError(t, store.Add(obj))

	recBroker := &publishRecordingBroker{}
	h := &Handler{
		Log:    newTestLogger(t),
		Broker: recBroker,
		stores: map[string]cache.Store{"configmaps": store},
	}

	for _, payload := range []interface{}{
		nil,
		map[string]interface{}{},
		map[string]interface{}{replyField: ""},
		map[string]interface{}{replyField: "   "},
	} {
		h.handleRequest(&broker.Message{
			Request: &broker.RequestObject{
				Entity:  informerStoreEntity,
				Payload: payload,
			},
		}, nil)
	}
	assert.Empty(t, recBroker.subjects)

	h.handleRequest(&broker.Message{
		Request: &broker.RequestObject{
			Entity:  informerStoreEntity,
			Payload: map[string]interface{}{replyField: replySubject},
		},
	}, nil)
	assert.Equal(t, []string{replySubject}, recBroker.subjects)

	// Nil broker must not panic even with a valid reply subject.
	hNoBroker := &Handler{
		Log:    newTestLogger(t),
		stores: map[string]cache.Store{"configmaps": store},
	}
	hNoBroker.handleRequest(&broker.Message{
		Request: &broker.RequestObject{
			Entity:  informerStoreEntity,
			Payload: map[string]interface{}{replyField: replySubject},
		},
	}, nil)
}

func TestListenToRequestsStopsOnClosedChannel(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem() error = %v", err)
	}
	if err := cfg.SetObject(config.ListenersKey, config.Listeners); err != nil {
		t.Fatalf("SetObject(ListenersKey) error = %v", err)
	}

	subscribed := make(chan chan *broker.Message, 1)
	b := &requestChannelCaptureBroker{
		Handler:    channel.NewChannelBrokerHandler(),
		subscribed: subscribed,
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

	var reqCh chan *broker.Message
	select {
	case reqCh = <-subscribed:
	case <-time.After(2 * time.Second):
		close(poolStop)
		<-done
		t.Fatal("ListenToRequests did not subscribe to request channel")
	}

	// Closing the request channel without closing the stop signal must cause
	// ListenToRequests to exit cleanly rather than dereferencing nil or
	// busy-looping on zero values.
	close(reqCh)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(poolStop)
		<-done
		t.Fatal("ListenToRequests did not exit after request channel closed")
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
			k8sKeyKind:       "Pod",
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
		stores: map[string]cache.Store{"pods.v1.": store},
	}

	h.handleRequest(nil, nil)
	h.handleRequest(&broker.Message{
		Request: &broker.RequestObject{
			Entity:  "informer-store",
			Payload: map[string]string{"Reply": "reply.subject"},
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
