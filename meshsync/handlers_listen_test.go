package meshsync

import (
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	configprovider "github.com/meshery/meshkit/config/provider"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
