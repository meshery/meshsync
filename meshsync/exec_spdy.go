package meshsync

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"syscall"
	"time"

	httpstreamspdy "k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	clientspdy "k8s.io/client-go/transport/spdy"
)

// newSessionAwareSPDYExecutor closes the underlying dialed connection when the
// exec stream context ends. client-go's SPDY round tripper does not observe the
// request context while reading the upgrade response, so a stalled SPDY
// handshake otherwise keeps an exec session blocked after Stop.
func newSessionAwareSPDYExecutor(
	streamCtx context.Context,
	config *rest.Config,
	method string,
	url *url.URL,
) (remotecommand.Executor, error) {
	transport, upgrader, err := clientspdy.RoundTripperFor(config)
	if err != nil {
		return nil, err
	}

	if err := configureSessionAwareSPDYDialer(streamCtx, upgrader); err != nil {
		return nil, err
	}

	return remotecommand.NewSPDYExecutorForTransports(transport, upgrader, method, url)
}

func configureSessionAwareSPDYDialer(streamCtx context.Context, upgrader clientspdy.Upgrader) error {
	roundTripper, ok := upgrader.(*httpstreamspdy.SpdyRoundTripper)
	if !ok {
		return fmt.Errorf("unexpected SPDY upgrader type %T; cannot bind socket shutdown to the exec stream", upgrader)
	}

	// RoundTripperFor currently leaves Dialer nil. The SOCKS5 path supplies a
	// 30-second Dialer only when that field is nil, so retain that connection
	// budget when installing our hook. Copy a configured dialer to preserve any
	// timeout, keep-alive, and control settings supplied by client-go.
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	if roundTripper.Dialer != nil {
		*dialer = *roundTripper.Dialer
	}
	roundTripper.Dialer = sessionAwareDialer(streamCtx, dialer)

	return nil
}

func sessionAwareDialer(streamCtx context.Context, base *net.Dialer) *net.Dialer {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	if base != nil {
		*dialer = *base
	}
	originalControl := dialer.Control
	originalControlContext := dialer.ControlContext
	dialer.Control = nil
	dialer.ControlContext = func(dialCtx context.Context, network, address string, rawConn syscall.RawConn) error {
		if originalControlContext != nil {
			if err := originalControlContext(dialCtx, network, address, rawConn); err != nil {
				return err
			}
		} else if originalControl != nil {
			if err := originalControl(network, address, rawConn); err != nil {
				return err
			}
		}

		// The dial context may be canceled as soon as Go's parallel dial returns
		// a healthy socket. Tie shutdown to streamCtx instead; runExecTTY cancels
		// that context as soon as StreamWithContext returns, so the hook does not
		// remain armed for the rest of the broker session.
		context.AfterFunc(streamCtx, func() { shutdownSPDYConn(rawConn) })
		return nil
	}

	return dialer
}
