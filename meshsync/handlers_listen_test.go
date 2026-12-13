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
	"go.uber.org/goleak"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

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
			Entity: "meshsync-meta",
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
