package meshsync

import (
	"context"
	"net"
	"net/url"
	"syscall"

	httpstreamspdy "k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	clientspdy "k8s.io/client-go/transport/spdy"
)

// newSessionAwareSPDYExecutor closes the underlying dialed connection when the
// request context ends. client-go's SPDY round tripper passes the context to
// Dial, but does not observe it while reading the upgrade response, so a
// stalled SPDY handshake otherwise keeps an exec session blocked after Stop.
func newSessionAwareSPDYExecutor(config *rest.Config, method string, url *url.URL) (remotecommand.Executor, error) {
	transport, upgrader, err := clientspdy.RoundTripperFor(config)
	if err != nil {
		return nil, err
	}

	// RoundTripperFor returns this SPDY implementation as its upgrader. Its
	// exported Dialer lets the session context shut down the socket even while
	// that implementation is blocked reading the 101 response.
	if roundTripper, ok := upgrader.(*httpstreamspdy.SpdyRoundTripper); ok {
		roundTripper.Dialer = &net.Dialer{
			ControlContext: func(ctx context.Context, _, _ string, rawConn syscall.RawConn) error {
				context.AfterFunc(ctx, func() { shutdownSPDYConn(rawConn) })
				return nil
			},
		}
	}

	return remotecommand.NewSPDYExecutorForTransports(transport, upgrader, method, url)
}
