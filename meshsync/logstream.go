package meshsync

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	v1 "k8s.io/api/core/v1"
)

func (h *Handler) processLogRequest(obj interface{}, cfg config.ListenerConfig) error {
	reqs := make(model.LogRequests)
	d, err := json.Marshal(obj)
	if err != nil {
		return err
	}

	err = json.Unmarshal(d, &reqs)
	if err != nil {
		return err
	}

	for _, req := range reqs {
		id := logSessionID(req)
		if bool(req.Stop) {
			// Stop request: close the session's broadcast channel, if any, so
			// both an in-flight Stream(ctx) and awaitLogStreamStop wake up.
			h.stopSession(id)
			continue
		}
		if _, created := h.addSession(id); created {
			if !h.trackSession(func() {
				h.streamLogs(id, req, cfg)
			}) {
				h.deleteSession(id)
			}
		}
	}

	return nil
}

func (h *Handler) streamLogs(id string, req model.LogRequest, cfg config.ListenerConfig) {
	// Remove the session however this function exits (stream-open failure, EOF,
	// read error, or a stop request).
	defer h.deleteSession(id)

	if h.kubeClient == nil || h.kubeClient.KubeClient == nil {
		h.logError(ErrNilClient())
		return
	}
	if h.Broker == nil {
		h.logError(ErrNilBroker())
		return
	}

	sessionCh, ok := h.getSession(id)
	if !ok {
		return
	}

	ctx, cancel := h.sessionContext(sessionCh)
	defer cancel()

	resp, err := h.kubeClient.KubeClient.CoreV1().Pods(req.Namespace).GetLogs(req.Name, podLogOptions(req)).Stream(ctx)
	if err != nil {
		h.logError(ErrLogStream(err))
		return
	}
	defer resp.Close()

	// done unblocks the waiter goroutine when the stream ends on its own (EOF or
	// read error), so it is not leaked once streamLogs returns.
	done := make(chan struct{})
	waiterDone := make(chan struct{})
	defer func() {
		close(done)
		<-waiterDone
	}()

	go func() {
		defer close(waiterDone)
		h.awaitLogStreamStop(id, resp, done)
	}()

	// forwardChunks publishes the bytes of every Read, including the final ones
	// returned together with io.EOF, before acting on its error. A non-EOF read
	// error ends the stream.
	if err := forwardChunks(resp, logStreamReadSize, func(message string) {
		if pubErr := h.Broker.Publish(cfg.PublishTo, &broker.Message{
			ObjectType: broker.LogStreamObject,
			EventType:  broker.Add,
			Object: &model.LogObject{
				ID:        req.ID,
				Data:      message,
				Primary:   req.Name,
				Secondary: req.Container,
			},
		}); pubErr != nil {
			h.logError(ErrCopyBuffer(pubErr))
		}
	}); err != nil {
		h.logError(ErrCopyBuffer(err))
	}
}

// logStreamReadSize is the size of each read from a pod log stream, and so the
// largest log message published (plus at most utf8.UTFMax-1 bytes carried over
// to keep a character whole).
const logStreamReadSize = 2000

// logSessionPrefix namespaces log-stream session keys inside Handler.sessions,
// matching execSessionPrefix so getActiveChannels excludes log streams.
const logSessionPrefix = "logs."

// awaitLogStreamStop closes resp when the session receives an explicit stop
// signal or the process is shutting down (channels.Stop), and returns without
// closing when the stream has already ended on its own (done is closed by
// streamLogs). channelPool holds only the fixed system channels and is
// read-only after init, so reading channels.Stop from it needs no lock.
// logSessionID returns the per-request session key for a log stream, matching
// exec.go's per-request keying so concurrent viewers of the same container run
// and stop independently.
func logSessionID(req model.LogRequest) string {
	return fmt.Sprintf("%s%s.%s.%s.%s", logSessionPrefix, req.Namespace, req.Name, req.Container, req.ID)
}

// podLogOptions builds the Kubernetes log options for a log request. TailLines
// is only set when the request asks for a positive number of lines: an unset
// taillines decodes as 0, and tailLines=0 makes Kubernetes return no history.
func podLogOptions(req model.LogRequest) *v1.PodLogOptions {
	opts := &v1.PodLogOptions{
		Container:  req.Container,
		Follow:     req.Follow,
		Previous:   req.Previous,
		Timestamps: true,
		//SinceSeconds:
		//SinceTime:
		//LimitBytes:,
		//InsecureSkipTLSVerifyBackend: true,
	}
	if req.TailLines > 0 {
		tailLines := req.TailLines
		opts.TailLines = &tailLines
	}
	return opts
}

func (h *Handler) awaitLogStreamStop(id string, resp io.ReadCloser, done <-chan struct{}) {
	ch, ok := h.getSession(id)
	if !ok {
		return
	}
	select {
	case <-ch:
		h.logDebugf("Closing %s", id)
		resp.Close()
	case <-h.stopSignal():
		h.logDebugf("Stopping session %s on global stop", id)
		resp.Close()
	case <-done:
	}
}

func (h *Handler) logError(err error) {
	if h.Log != nil {
		h.Log.Error(err)
	}
}

func (h *Handler) logDebugf(format string, args ...any) {
	if h.Log != nil {
		h.Log.Debugf(format, args...)
	}
}

func (h *Handler) logWarn(err error) {
	if h.Log != nil {
		h.Log.Warn(err)
	}
}

func (h *Handler) logWarnf(format string, args ...any) {
	if h.Log != nil {
		h.Log.Warnf(format, args...)
	}
}

func (h *Handler) logInfo(args ...any) {
	if h.Log != nil {
		h.Log.Info(args...)
	}
}
