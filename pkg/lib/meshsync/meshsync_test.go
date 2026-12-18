package meshsync

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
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
		waitForShutdown(ctx, osCh, time.Hour, log)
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
		waitForShutdown(context.Background(), osCh, 15*time.Millisecond, log)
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
	useCRD := determineUseCRDFlag(Options{OutputMode: config.OutputModeBroker}, log, kubeClient)
	assert.False(t, useCRD, "determineUseCRDFlag must return false when MeshSync CR is not found")

	crdCfg, err := getMeshsyncCRDConfigs(useCRD, kubeClient)
	require.NoError(t, err)
	localCfg, err := config.GetMeshsyncCRDConfigsLocal()
	require.NoError(t, err)
	assert.Equal(t, localCfg, crdCfg)
}
