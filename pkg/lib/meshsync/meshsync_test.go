package meshsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker/channel"
	configprovider "github.com/meshery/meshkit/config/provider"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// TestBrokerHost verifies that the host part of a broker URL is extracted
// correctly regardless of scheme, credentials (userinfo) or port.
func TestBrokerHost(t *testing.T) {
	const expectedHost = "host"
	testCases := []struct {
		name      string
		input     string
		expected  string
		expectErr bool
	}{
		{
			name:     "host and port without scheme",
			input:    "host:4222",
			expected: expectedHost,
		},
		{
			name:     "scheme prefixed",
			input:    "nats://host:4222",
			expected: expectedHost,
		},
		{
			name:     "token as userinfo",
			input:    "nats://TOKEN@host:4222",
			expected: expectedHost,
		},
		{
			name:     "user and password with tls scheme",
			input:    "tls://user:pass@host:4222",
			expected: expectedHost,
		},
		{
			name:     "ipv6 literal",
			input:    "nats://[::1]:4222",
			expected: "::1",
		},
		{
			name:     "bare host",
			input:    "host",
			expected: expectedHost,
		},
		{
			name:      "empty string",
			input:     "",
			expectErr: true,
		},
		{
			name:      "scheme without host",
			input:     "nats://",
			expectErr: true,
		},
		{
			name:      "invalid character in host",
			input:     "nats://ho st:4222",
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			host, err := brokerHost(tc.input)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error for input %q, got host %q", tc.input, host)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for input %q: %v", tc.input, err)
			}
			if host != tc.expected {
				t.Errorf("expected host %q for input %q, got %q", tc.expected, tc.input, host)
			}
		})
	}
}

func newLibTestLogger(t *testing.T) logger.Handler {
	t.Helper()
	log, err := logger.New("lib-meshsync-test", logger.Options{})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	return log
}

func TestWaitForShutdownDoesNotLeakTimerOnEarlyCancel(t *testing.T) {
	log := newLibTestLogger(t)
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	ctx, cancel := context.WithCancel(context.Background())
	osCh := make(chan os.Signal, 1)

	done := make(chan struct{})
	go func() {
		defer close(done)
		waitForShutdown(ctx, osCh, nil, time.Hour, log)
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waitForShutdown did not exit promptly after context cancel")
	}
}

func TestWaitForShutdownStopsAfterDuration(t *testing.T) {
	log := newLibTestLogger(t)
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	osCh := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitForShutdown(context.Background(), osCh, nil, 15*time.Millisecond, log)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waitForShutdown did not exit after stopAfter elapsed")
	}
}

// TestDetermineUseCRDFlagAndFallbackOnNotFound verifies that a NotFound CR
// disables CRD-backed config mode and falls back to GetMeshsyncCRDConfigsLocal.
func TestDetermineUseCRDFlagAndFallbackOnNotFound(t *testing.T) {
	log := newLibTestLogger(t)
	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	dynamicClient.PrependReactor("get", "meshsyncs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "meshery.io", Resource: "meshsyncs"}, "meshery-meshsync")
	})

	kubeClient := &mesherykube.Client{DynamicKubeClient: dynamicClient}
	useCRD, crNamespace := determineUseCRDFlag(Options{OutputMode: config.OutputModeBroker}, log, kubeClient)
	assert.False(t, useCRD, "determineUseCRDFlag must return false when MeshSync CR is not found")
	assert.Empty(t, crNamespace)

	crdCfg, err := getMeshsyncCRDConfigs(useCRD, kubeClient, crNamespace)
	require.NoError(t, err)
	localCfg, err := config.GetMeshsyncCRDConfigsLocal()
	require.NoError(t, err)
	assert.Equal(t, localCfg, crdCfg)
}

type stubDiscoverer struct {
	watchFn      func(ctx context.Context, stopCh <-chan struct{}, emit discovery.EmitFunc) error
	shutdownOnce sync.Once
	shutdownCh   chan struct{}
}

func (d *stubDiscoverer) Platform() string                        { return model.PlatformKubernetes }
func (d *stubDiscoverer) ScopeID(context.Context) (string, error) { return "test-scope", nil }
func (d *stubDiscoverer) Discover(context.Context, discovery.EmitFunc) error {
	return nil
}
func (d *stubDiscoverer) Watch(ctx context.Context, stopCh <-chan struct{}, emit discovery.EmitFunc) error {
	return d.watchFn(ctx, stopCh, emit)
}
func (d *stubDiscoverer) Shutdown() {
	if d.shutdownCh != nil {
		d.shutdownOnce.Do(func() { close(d.shutdownCh) })
	}
}

func runWithStubDiscoverer(t *testing.T, disc discovery.Discoverer, extraOpts ...OptionsSetter) error {
	t.Helper()
	ignoreCurrent := goleak.IgnoreCurrent()
	t.Cleanup(func() {
		goleak.VerifyNone(t, ignoreCurrent)
	})

	log := newLibTestLogger(t)
	br := channel.NewChannelBrokerHandler()
	t.Cleanup(br.CloseConnection)

	opts := append([]OptionsSetter{
		WithOutputMode(config.OutputModeBroker),
		WithBrokerHandler(br),
		WithKubeConfig(newFakeKubeAPI(t, 200)),
	}, extraOpts...)

	done := make(chan error, 1)
	go func() {
		done <- runWithPlatformRegistry(
			log,
			func(r *discovery.Registry) {
				r.Register(model.PlatformKubernetes, func() (discovery.Discoverer, error) {
					return disc, nil
				})
			},
			opts...,
		)
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("Run hung in waitForShutdown after discoverer.Watch exited")
		return nil
	}
}

func TestRunExitsPromptlyAndPropagatesEarlyWatchExit(t *testing.T) {
	t.Run("returns Watch error without hanging in waitForShutdown", func(t *testing.T) {
		wantErr := errors.New("watch failed immediately")
		disc := &stubDiscoverer{
			shutdownCh: make(chan struct{}),
			watchFn: func(_ context.Context, _ <-chan struct{}, _ discovery.EmitFunc) error {
				return wantErr
			},
		}

		err := runWithStubDiscoverer(t, disc)
		require.ErrorIs(t, err, wantErr)
		<-disc.shutdownCh
	})

	t.Run("exits cleanly when Watch returns nil early", func(t *testing.T) {
		disc := &stubDiscoverer{
			shutdownCh: make(chan struct{}),
			watchFn: func(_ context.Context, _ <-chan struct{}, _ discovery.EmitFunc) error {
				return nil
			},
		}

		err := runWithStubDiscoverer(t, disc)
		require.NoError(t, err)
		<-disc.shutdownCh
	})

	t.Run("returns nil when Watch returns context.Canceled on normal shutdown", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		disc := &stubDiscoverer{
			shutdownCh: make(chan struct{}),
			watchFn: func(ctx context.Context, stopCh <-chan struct{}, _ discovery.EmitFunc) error {
				close(started)
				select {
				case <-stopCh:
					return context.Canceled
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}

		go func() {
			<-started
			cancel()
		}()

		err := runWithStubDiscoverer(t, disc, WithContext(ctx))
		require.NoError(t, err)
		<-disc.shutdownCh
	})
}

func TestRunAndWaitForShutdownNilContext(t *testing.T) {
	t.Run("waitForShutdown guards nil context on watchDone", func(t *testing.T) {
		watchDone := make(chan struct{})
		close(watchDone)
		var exited bool
		require.NotPanics(t, func() {
			exited = waitForShutdown(nil, nil, watchDone, -1, nil) //nolint:staticcheck // intentionally testing nil ctx guard
		})
		assert.True(t, exited)
	})

	t.Run("waitForShutdown guards nil context on stopAfter", func(t *testing.T) {
		var exited bool
		require.NotPanics(t, func() {
			exited = waitForShutdown(nil, nil, nil, 10*time.Millisecond, nil) //nolint:staticcheck // intentionally testing nil ctx guard
		})
		assert.False(t, exited)
	})

	t.Run("Run normalizes WithContext(nil) to context.Background()", func(t *testing.T) {
		var gotNilCtx bool
		disc := &stubDiscoverer{
			shutdownCh: make(chan struct{}),
			watchFn: func(ctx context.Context, _ <-chan struct{}, _ discovery.EmitFunc) error {
				gotNilCtx = ctx == nil
				return nil
			},
		}

		err := runWithStubDiscoverer(t, disc, WithContext(nil)) //nolint:staticcheck // intentionally testing nil ctx guard
		require.NoError(t, err)
		assert.False(t, gotNilCtx, "expected Run to normalize nil options.Context to context.Background()")
		<-disc.shutdownCh
	})
}

func TestNilKubeClientInCRDHelpers(t *testing.T) {
	t.Run("determineUseCRDFlag returns false for nil kubeClient", func(t *testing.T) {
		var got bool
		var crNamespace string
		require.NotPanics(t, func() {
			got, crNamespace = determineUseCRDFlag(Options{OutputMode: config.OutputModeBroker}, nil, nil)
		})
		assert.False(t, got)
		assert.Empty(t, crNamespace)
	})

	t.Run("getMeshsyncCRDConfigs returns error for nil kubeClient when useCRDFlag is true", func(t *testing.T) {
		var cfg *config.MeshsyncConfig
		var err error
		require.NotPanics(t, func() {
			cfg, err = getMeshsyncCRDConfigs(true, nil, config.DefaultMeshsyncCRNamespace)
		})
		assert.Nil(t, cfg)
		require.Error(t, err)
	})

	t.Run("getMeshsyncCRDConfigs falls back to local config when useCRDFlag is false", func(t *testing.T) {
		cfg, err := getMeshsyncCRDConfigs(false, nil, "")
		require.NoError(t, err)
		assert.NotNil(t, cfg)
	})
}

func newCRDWatchListKubeConfig(t *testing.T, crdWatchListJSON string, onCRDGet func()) []byte {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/apis/meshery.io/v1alpha1/namespaces/meshery/meshsyncs/meshery-meshsync" {
			if onCRDGet != nil {
				onCRDGet()
			}
			if crdWatchListJSON == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
				return
			}
			body, err := json.Marshal(map[string]any{
				"apiVersion": "meshery.io/v1alpha1",
				"kind":       "MeshSync",
				"metadata": map[string]any{
					"name":      "meshery-meshsync",
					"namespace": "meshery",
				},
				"spec": map[string]any{
					"watch-list": map[string]any{
						"data": map[string]string{
							"whitelist": crdWatchListJSON,
						},
					},
				},
			})
			require.NoError(t, err)
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	t.Cleanup(srv.Close)
	return fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: %s
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user:
    token: fake
`, srv.URL)
}

type startupConfigSnapshot struct {
	server    map[string]string
	pipelines map[string]config.PipelineConfigs
	listeners map[string]config.ListenerConfig
}

func snapshotStartupGlobals() startupConfigSnapshot {
	server := make(map[string]string, len(config.Server))
	for k, v := range config.Server {
		server[k] = v
	}
	pipelines := make(map[string]config.PipelineConfigs, len(config.Pipelines))
	for k, v := range config.Pipelines {
		pipelines[k] = slices.Clone(v)
	}
	listeners := make(map[string]config.ListenerConfig, len(config.Listeners))
	for k, v := range config.Listeners {
		listeners[k] = v
	}
	return startupConfigSnapshot{
		server:    server,
		pipelines: pipelines,
		listeners: listeners,
	}
}

func awaitN[T any](t *testing.T, ch <-chan T, count int, timeout time.Duration, msg string) []T {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	items := make([]T, 0, count)
	for range count {
		select {
		case item := <-ch:
			items = append(items, item)
		case <-timer.C:
			t.Fatal(msg)
		}
	}
	return items
}

func TestConcurrentEmbeddedRunsDoNotRaceOnStartupConfig(t *testing.T) {
	const workers = 8
	const unregistered = "unregistered-startup-test-platform"

	savedPlatforms := AllowedPlatforms
	AllowedPlatforms = append(slices.Clone(savedPlatforms), unregistered)
	t.Cleanup(func() { AllowedPlatforms = savedPlatforms })

	orig := snapshotStartupGlobals()

	arrived := make(chan struct{}, workers)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	errsCh := make(chan error, workers)

	for i := range workers {
		var crdHits atomic.Int32
		kubeCfg := newCRDWatchListKubeConfig(t, `[{"Resource":"pods.v1.","Events":["ADDED"]}]`, func() {
			// determineUseCRDFlag fetches the CRD once, then getMeshsyncCRDConfigs
			// fetches it again right before Run enters startup config setup.
			if crdHits.Add(1) == 2 {
				arrived <- struct{}{}
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				select {
				case <-release:
				case <-timer.C:
				}
			}
		})
		br := channel.NewChannelBrokerHandler()
		t.Cleanup(br.CloseConnection)
		log := newLibTestLogger(t)
		version := fmt.Sprintf("v0.0.%d", i+1)

		go func() {
			errsCh <- Run(
				log,
				WithPlatform(unregistered),
				WithOutputMode(config.OutputModeBroker),
				WithMeshkitConfigProvider(configprovider.InMemKey),
				WithBrokerHandler(br),
				WithKubeConfig(kubeCfg),
				WithVersion(version),
			)
		}()
	}

	awaitN(t, arrived, workers, 5*time.Second, "timed out waiting for concurrent Run calls to reach CRD lookup")
	closeRelease()
	errs := awaitN(t, errsCh, workers, 10*time.Second, "timed out waiting for concurrent Run calls to finish")

	require.Len(t, errs, workers)
	for _, err := range errs {
		require.Error(t, err)
	}
	require.Equal(t, orig.server, config.Server, "Run must not mutate package global config.Server")
	require.True(t, reflect.DeepEqual(orig.pipelines, config.Pipelines), "Run must not mutate package global config.Pipelines")
	require.True(t, reflect.DeepEqual(orig.listeners, config.Listeners), "Run must not mutate package global config.Listeners")
}
