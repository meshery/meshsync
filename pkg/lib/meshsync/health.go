package meshsync

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/meshery/meshkit/logger"
	meshsyncpkg "github.com/meshery/meshsync/meshsync"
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

// StatusSnapshot re-exports meshsync.StatusSnapshot for callers of the
// library package.
type StatusSnapshot = meshsyncpkg.StatusSnapshot

// healthServer exposes minimal liveness, readiness, and discovery status endpoints:
//
//   - GET /healthz always returns 200 and only signals that the process
//     is alive.
//   - GET /readyz returns 503 until markReady has been called (i.e. the
//     broker handler has been created successfully). After that it returns
//     200, unless markReady was given a check function that currently
//     reports false (e.g. the broker connection is down), in which case it
//     returns 503 again until the check recovers.
//   - GET /statusz returns a read-only JSON snapshot of live discovery state
//     (503 until setStatusProvider is registered).
type healthServer struct {
	ready atomic.Bool
	// check is optional; nil means "ready as soon as markReady is called".
	check    atomic.Pointer[func() bool]
	statusFn atomic.Pointer[func() StatusSnapshot]
}

func newHealthServer() *healthServer {
	return &healthServer{}
}

// setStatusProvider registers the callback used by GET /statusz. Passing nil
// clears any previously registered provider.
func (h *healthServer) setStatusProvider(fn func() StatusSnapshot) {
	if fn != nil {
		h.statusFn.Store(&fn)
	} else {
		h.statusFn.Store(nil)
	}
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
	mux.HandleFunc("/statusz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fn := h.statusFn.Load()
		if fn == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "starting"})
			return
		}
		snap := (*fn)()
		if check := h.check.Load(); check != nil {
			snap.BrokerConnected = (*check)()
		} else {
			snap.BrokerConnected = h.ready.Load()
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(snap)
	})
	return mux
}

// start binds addr synchronously, serves the health endpoints in a background
// goroutine, and returns an idempotent stop function that closes the listener
// and waits for the serving goroutine to exit. A bind or serve failure is
// logged and otherwise ignored: health reporting must never take the process
// down.
func (h *healthServer) start(log logger.Handler, addr string) func() {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logWarnf(log, "meshsync: health endpoints server on %s failed to listen: %v", addr, err)
		return func() {}
	}
	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           h.handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	logInfof(log, "meshsync: health endpoints /healthz, /readyz, and /statusz listening on %s", ln.Addr().String())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logWarnf(log, "meshsync: health endpoints server on %s stopped: %v", ln.Addr().String(), serveErr)
		}
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			if closeErr := srv.Close(); closeErr != nil {
				logWarnf(log, "meshsync: health endpoints server close failed: %v", closeErr)
			}
			<-done
		})
	}
}
