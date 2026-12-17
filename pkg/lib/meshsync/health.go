package meshsync

import (
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/meshery/meshkit/logger"
	"github.com/sirupsen/logrus"
	gormlogger "gorm.io/gorm/logger"
)

type noopLogger struct{}

func (noopLogger) Info(...interface{})                  {}
func (noopLogger) Infof(string, ...interface{})         {}
func (noopLogger) Debug(...interface{})                 {}
func (noopLogger) Debugf(string, ...interface{})        {}
func (noopLogger) Warn(error)                           {}
func (noopLogger) Warnf(string, ...interface{})         {}
func (noopLogger) Error(error)                          {}
func (noopLogger) Errorf(string, ...interface{})        {}
func (noopLogger) Fatal(error)                          {}
func (noopLogger) Fatalf(string, ...interface{})        {}
func (noopLogger) SetLevel(logrus.Level)                {}
func (noopLogger) GetLevel() logrus.Level               { return logrus.PanicLevel }
func (noopLogger) UpdateLogOutput(io.Writer)            {}
func (noopLogger) UpdateErrorLogOutput(io.Writer)       {}
func (noopLogger) ControllerLogger() logr.Logger        { return logr.Discard() }
func (noopLogger) DatabaseLogger() gormlogger.Interface { return gormlogger.Discard }

func normalizeLogger(log logger.Handler) logger.Handler {
	if log != nil {
		return log
	}
	return noopLogger{}
}

func logInfo(log logger.Handler, args ...any) {
	if log != nil {
		log.Info(args...)
	}
}

func logInfof(log logger.Handler, format string, args ...any) {
	if log != nil {
		log.Infof(format, args...)
	}
}

func logWarnf(log logger.Handler, format string, args ...any) {
	if log != nil {
		log.Warnf(format, args...)
	}
}

func logDebug(log logger.Handler, args ...any) {
	if log != nil {
		log.Debug(args...)
	}
}

func logDebugf(log logger.Handler, format string, args ...any) {
	if log != nil {
		log.Debugf(format, args...)
	}
}

func logError(log logger.Handler, err error) {
	if log != nil {
		log.Error(err)
	}
}

// healthServer exposes minimal liveness and readiness endpoints:
//
//   - GET /healthz always returns 200 and only signals that the process
//     is alive.
//   - GET /readyz returns 503 until markReady has been called (i.e. the
//     broker handler has been created successfully). After that it returns
//     200, unless markReady was given a check function that currently
//     reports false (e.g. the broker connection is down), in which case it
//     returns 503 again until the check recovers.
type healthServer struct {
	ready atomic.Bool
	// check is optional; nil means "ready as soon as markReady is called".
	check atomic.Pointer[func() bool]
}

func newHealthServer() *healthServer {
	return &healthServer{}
}

// markReady flips the readiness flag so that /readyz starts returning 200.
// isConnected, if non-nil, is consulted on every /readyz request afterwards;
// a nil isConnected clears any previously stored check.
// It is stored before the flag flips so a reader that sees ready also sees it.
func (h *healthServer) markReady(isConnected func() bool) {
	if isConnected != nil {
		h.check.Store(&isConnected)
	} else {
		h.check.Store(nil)
	}
	h.ready.Store(true)
}

// handler returns the http.Handler serving the health endpoints.
func (h *healthServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !h.ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
			return
		}
		if check := h.check.Load(); check != nil && !(*check)() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("broker disconnected"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

// start serves the health endpoints on addr in a background goroutine and
// returns a stop function that shuts the server down (releasing the port and
// goroutine — Run is a library entry point, so callers may outlive it).
// A failure to serve (e.g. the port is already taken) is logged and otherwise
// ignored: health reporting must never take the process down.
func (h *healthServer) start(log logger.Handler, addr string) func() {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h.handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	logInfof(log, "meshsync: health endpoints /healthz and /readyz listening on %s", addr)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logWarnf(log, "meshsync: health endpoints server on %s stopped: %v", addr, err)
		}
	}()
	return func() {
		if err := srv.Close(); err != nil {
			logWarnf(log, "meshsync: health endpoints server close failed: %v", err)
		}
	}
}
