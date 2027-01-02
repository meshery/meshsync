// Copyright Meshery Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package meshsync

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/utils"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/kubectl/pkg/util/interrupt"
	"k8s.io/kubectl/pkg/util/term"
)

// KB stands for KiloByte
const KB = 1024

// execInputChannelBuffer bounds how many stdin messages can queue for a session
// before the broker's delivery goroutine backpressures. A cushion (rather than
// an unbuffered channel) keeps a burst of input - or a delivery already in
// flight when the session tears down - from blocking that delivery goroutine in
// the window before Unsubscribe stops further delivery. It is a cushion, not a
// correctness dependency: teardown unsubscribes the subject regardless.
const execInputChannelBuffer = 256

const (
	execSessionPrefix         = "exec."
	activeExecSessionsSubject = "active_sessions.exec"
)

// terminalSizeQueueAdapter adapts kubectl's term.TerminalSizeQueue to client-go's remotecommand.TerminalSizeQueue
type terminalSizeQueueAdapter struct {
	queue term.TerminalSizeQueue
}

// newTerminalSizeQueueAdapter adapts queue for client-go. term.TTY.MonitorSize
// returns a nil queue when its output is not a terminal; that has to stay an
// untyped nil, because client-go only skips resize handling when the interface
// itself is nil.
func newTerminalSizeQueueAdapter(queue term.TerminalSizeQueue) remotecommand.TerminalSizeQueue {
	if queue == nil {
		return nil
	}
	return &terminalSizeQueueAdapter{queue: queue}
}

// Next implements remotecommand.TerminalSizeQueue by converting term.TerminalSize to remotecommand.TerminalSize
func (a *terminalSizeQueueAdapter) Next() *remotecommand.TerminalSize {
	if a == nil || a.queue == nil {
		return nil
	}
	termSize := a.queue.Next()
	if termSize == nil {
		return nil
	}
	return &remotecommand.TerminalSize{
		Width:  termSize.Width,
		Height: termSize.Height,
	}
}

func (h *Handler) processExecRequest(obj interface{}, cfg config.ListenerConfig) error {
	reqs := make(model.ExecRequests)
	d, err := utils.Marshal(obj)
	if err != nil {
		return err
	}

	err = json.Unmarshal([]byte(d), &reqs)
	if err != nil {
		return err
	}

	var brokerErr error
	for _, req := range reqs {
		id := execSessionID(req)
		if bool(req.Stop) {
			// Stop request: tear down the running session if any (no-op otherwise).
			// The session's terminate() unsubscribes its input.<id> subject; the
			// 10s streamChannelPool ticker republishes the active-session list.
			execCleanup(h, id)
			continue
		}
		if h.Broker == nil {
			if brokerErr == nil {
				brokerErr = ErrNilBroker()
			}
			continue
		}
		if _, created := h.addSession(id); !created {
			// A session for this id is already running.
			continue
		}
		if !h.trackSession(func() {
			h.streamSession(id, req, cfg)
		}) {
			h.deleteSession(id)
			continue
		}
		h.logDebugf("Starting session")

		if err := h.publishActiveChannels(); err != nil {
			h.logError(err)
		}
	}

	return brokerErr
}
func (h *Handler) processActiveExecRequest() error {
	// Start the periodic stream before immediate publication so a transient
	// broker error does not leave periodic updates unstarted.
	h.streamChannelPoolOnce.Do(func() {
		h.trackSession(h.streamChannelPool)
	})

	return h.publishActiveChannels()
}

func (h *Handler) publishActiveChannels() error {
	if h.Broker == nil {
		return ErrNilBroker()
	}
	err := h.Broker.Publish(activeExecSessionsSubject, &broker.Message{
		ObjectType: broker.ActiveExecObject,
		Object:     h.getActiveChannels(),
	})
	if err != nil {
		return ErrGetObject(err)
	}
	return nil
}

// execSessionID builds the per-request session key for an exec terminal,
// matching logSessionID's format under execSessionPrefix so getActiveChannels
// can distinguish exec sessions from log streams in Handler.sessions.
func execSessionID(req model.ExecRequest) string {
	return fmt.Sprintf("%s%s.%s.%s.%s", execSessionPrefix, req.Namespace, req.Name, req.Container, req.ID)
}

func (h *Handler) getActiveChannels() []*string {
	ids := h.activeSessionIDs()
	activeChannels := make([]*string, 0, len(ids))
	for i := range ids {
		if !strings.HasPrefix(ids[i], execSessionPrefix) {
			continue
		}
		activeChannels = append(activeChannels, &ids[i])
	}

	return activeChannels
}

func (h *Handler) streamChannelPool() {
	interval := h.poolTickerInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	loggedNilBroker := false
	publish := func() {
		err := h.publishActiveChannels()
		if err == nil {
			return
		}
		if meshkiterrors.GetCode(err) == ErrNilBrokerCode {
			if loggedNilBroker {
				return
			}
			loggedNilBroker = true
		}
		h.logError(err)
	}

loop:
	for {
		select {
		case <-h.stopSignal():
			break loop
		case <-ticker.C:
			publish()
		}
	}
	h.logDebugf("Stopping streamChannelPool")
}

// streamSession wires up one exec session: its input subscription and teardown,
// the TTY exec stream, stdout publishing, and the stdin pump.
func (h *Handler) streamSession(id string, req model.ExecRequest, cfg config.ListenerConfig) {
	if h.kubeClient == nil || h.kubeClient.KubeClient == nil {
		h.deleteSession(id)
		h.logError(ErrNilClient())
		return
	}
	if h.Broker == nil {
		h.deleteSession(id)
		h.logError(ErrNilBroker())
		return
	}
	// Resolve the stop channel for this session instance before launching
	// child goroutines so a fast teardown cannot rebind a reused ID.
	sessionCh, ok := h.getSession(id)
	if !ok {
		h.logDebugf("Session closed for: %s", id)
		return
	}

	// Buffered (see execInputChannelBuffer) so a burst of stdin - or a delivery
	// already in flight at teardown - lands in the buffer instead of blocking the
	// broker's delivery goroutine on an unread channel in the window before
	// Unsubscribe (in terminate) takes effect.
	subCh := make(chan *broker.Message, execInputChannelBuffer)
	tstdin, putStdin := io.Pipe()
	stdin := io.NopCloser(tstdin)
	getStdout, stdout := io.Pipe()

	// inputSubject is the per-session subject the client publishes stdin to; it is
	// subscribed below and torn down in terminate().
	inputSubject := fmt.Sprintf("input.%s", id)

	// done is closed exactly once when the session ends (stream EOF/error,
	// explicit Stop, or the global channels.Stop). Closing the pipes unblocks the
	// stdout reader and any in-flight stdin write, so no goroutine is left blocked.
	done := make(chan struct{})
	var once sync.Once
	// inputSubscribed is only written on this goroutine before any child
	// goroutine that can call terminate() is spawned, so reading it inside
	// terminate() has no concurrent writer. Keep the assignment before the
	// child goroutines start (or guard it with a mutex/atomic if reordered).
	var inputSubscribed bool
	terminate := func() {
		once.Do(func() {
			close(done)
			// Tear down the input subscription so the broker stops delivering to
			// subCh and releases the delivery goroutine it started for it. The main
			// loop has already stopped reading subCh (it returns on done), so
			// without this the subscription and its goroutine would leak for the
			// process lifetime. Unsubscribe is idempotent, so the repeated
			// terminate() calls (defer + TTY goroutine) are safe.
			//
			// Skipping unsubscribe when SubscribeWithChannel returns an error
			// relies on the broker leaving no registration behind on failure:
			// meshkit/broker/nats.SubscribeWithChannel closes/cancels before
			// returning on every error path, and broker/channel never returns
			// an error.
			if inputSubscribed {
				h.unsubscribeSessionInput(inputSubject)
			}
			// Closing both ends of both pipes unblocks the TTY streamer, the
			// stdout reader (Read returns io.ErrClosedPipe) and any stdin writer.
			_ = putStdin.Close()
			_ = tstdin.Close()
			_ = stdout.Close()
			_ = getStdout.Close()
			h.deleteSession(id)
		})
	}
	defer terminate()

	if err := h.Broker.SubscribeWithChannel(inputSubject, generateID(), subCh); err != nil {
		h.publishExecError(id, err)
		return
	}
	inputSubscribed = true

	var childWg sync.WaitGroup
	childWg.Add(3)
	defer childWg.Wait()

	// Put the terminal into raw mode to prevent it echoing characters twice.
	t := term.TTY{
		Parent: interrupt.New(func(s os.Signal) {}),
		Out:    stdout,
		In:     stdin,
		Raw:    true,
	}
	sizeQueue := newTerminalSizeQueueAdapter(t.MonitorSize(t.GetSize()))

	ctx, cancel := h.sessionContext(sessionCh)
	defer cancel()

	go h.runExecTTY(ctx, id, req, t, sizeQueue, terminate, &childWg)
	go h.streamExecStdout(id, getStdout, &childWg)
	// Writing to putStdin is synchronous and blocks until StreamWithContext
	// drains tstdin, so keeping it off the control select prevents a slow
	// handshake or non-reading container from blocking Stop or shutdown.
	go h.pumpExecInput(id, subCh, putStdin, done, terminate, &childWg)

	select {
	case <-sessionCh:
		h.logDebugf("Closing session %s", id)
	case <-h.stopSignal():
		h.logDebugf("Stopping session %s on global stop", id)
	case <-done:
		h.logDebugf("Session closed for: %s", id)
	}
}

func (h *Handler) runExecTTY(
	ctx context.Context,
	id string,
	req model.ExecRequest,
	tty term.TTY,
	sizeQueue remotecommand.TerminalSizeQueue,
	terminate func(),
	childWg *sync.WaitGroup,
) {
	defer childWg.Done()
	defer terminate()
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	fn := func() error {
		request := h.kubeClient.KubeClient.CoreV1().RESTClient().Post().
			Namespace(req.Namespace).
			Resource("pods").
			Name(req.Name).
			SubResource("exec")
		request.VersionedParams(&corev1.PodExecOptions{
			Container: req.Container,
			Command:   []string{"/bin/sh"},
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
			TTY:       true,
		}, scheme.ParameterCodec)

		exec, postErr := newSessionAwareSPDYExecutor(streamCtx, &h.kubeClient.RestConfig, "POST", request.URL())
		if postErr != nil {
			return postErr
		}

		return exec.StreamWithContext(streamCtx, remotecommand.StreamOptions{
			Stdin:             tty.In,
			Stdout:            tty.Out,
			Stderr:            tty.Out,
			Tty:               true,
			TerminalSizeQueue: sizeQueue,
		})
	}

	if err := tty.Safe(fn); err != nil {
		h.publishExecError(id, err)
	}
}

func (h *Handler) publishExecError(id string, err error) {
	h.logError(ErrExecTerminal(err))
	if pubErr := h.Broker.Publish(id, &broker.Message{
		ObjectType: broker.ErrorObject,
		Object:     err.Error(),
	}); pubErr != nil {
		h.logError(ErrExecTerminal(pubErr))
	}
}

func (h *Handler) streamExecStdout(id string, getStdout io.Reader, childWg *sync.WaitGroup) {
	defer childWg.Done()
	// forwardChunks keeps UTF-8 characters whole across 1KB reads. EOF or a
	// closed pipe (session terminated) ends the reader, so its error is not
	// logged. No cleanup on EOF alone as it can be a false positive mid-session.
	_ = forwardChunks(bufio.NewReader(getStdout), 1*KB, func(out string) {
		if pubErr := h.Broker.Publish(id, &broker.Message{
			ObjectType: broker.ExecOutputObject,
			Object:     out,
		}); pubErr != nil {
			h.logError(ErrExecTerminal(pubErr))
		}
	})
}

func (h *Handler) pumpExecInput(
	id string,
	subCh <-chan *broker.Message,
	putStdin io.Writer,
	done <-chan struct{},
	terminate func(),
	childWg *sync.WaitGroup,
) {
	defer childWg.Done()

	for {
		select {
		case <-done:
			return
		case msg, ok := <-subCh:
			if !ok {
				// A broker implementation that closes the delivery channel on
				// Unsubscribe would make this receive return (nil, false); end the
				// session rather than spin on the closed channel or dereference a
				// nil message.
				h.logDebugf("Input channel closed for session %s", id)
				terminate()
				return
			}
			if !h.forwardExecInputMessage(msg, putStdin) {
				// Stop pumping stdin on write error (for example, if the container
				// closed stdin while still emitting stdout) without tearing down
				// the active session.
				return
			}
		}
	}
}

func (h *Handler) forwardExecInputMessage(msg *broker.Message, putStdin io.Writer) bool {
	if msg == nil || msg.ObjectType != broker.ExecInputObject {
		return true
	}
	// Guard the payload assertion: a malformed ExecInput message with a
	// non-string object must not panic the stdin pump.
	input, ok := msg.Object.(string)
	if !ok {
		return true
	}
	if _, err := io.WriteString(putStdin, input+"\n"); err != nil {
		if !errors.Is(err, io.ErrClosedPipe) {
			h.logError(ErrExecTerminal(err))
		}
		return false
	}
	return true
}

// unsubscribeSessionInput tears down an exec session's stdin subscription
// (input.<id>) so the broker stops delivering to its channel and releases the
// delivery goroutine it started for it. It runs during session teardown, so the
// error is logged rather than returned; Unsubscribe is a no-op for a subject
// with no active subscription and is safe to call more than once.
func (h *Handler) unsubscribeSessionInput(subject string) {
	if h.Broker == nil {
		h.logError(ErrNilBroker())
		return
	}
	if err := h.Broker.Unsubscribe(subject); err != nil {
		h.logError(ErrExecTerminal(err))
	}
}

func execCleanup(h *Handler, id string) {
	h.stopSession(id)
}

func generateID() string {
	return uuid.New().String()
}
