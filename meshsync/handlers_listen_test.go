package meshsync

import (
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	configprovider "github.com/meshery/meshkit/config/provider"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"go.uber.org/goleak"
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
