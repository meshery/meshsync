package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	"github.com/meshery/meshkit/broker/nats"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/output"
	libmeshsync "github.com/meshery/meshsync/pkg/lib/meshsync"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/sirupsen/logrus"
	"gotest.tools/v3/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestMeshsyncLibraryWithK8sClusterCustomBrokerIntegration(t *testing.T) {
	if !runIntegrationTest {
		t.Skip("skipping integration test")
	}

	br := channel.NewChannelBrokerHandler()

	for i, tc := range meshsyncLibraryWithK8SClusterCustomBrokerTestCaseData {
		t.Run(
			tc.name,
			runWithMeshsyncLibraryAndk8sClusterCustomBrokerTestCase(
				br,
				i,
				tc,
			),
		)
	}
}

func runWithMeshsyncLibraryAndk8sClusterCustomBrokerTestCase(
	br broker.Handler,
	tcIndex int,
	tc meshsyncLibraryWithK8SClusterCustomBrokerTestCaseStruct,
) func(t *testing.T) {
	return func(t *testing.T) {
		for _, cleanupHook := range tc.cleanupHooks {
			defer cleanupHook()
		}

		for _, setupHook := range tc.setupHooks {
			setupHook()
		}

		loggerOptions, deferFunc := withMeshsyncLibraryAndk8sClusterCustomBrokerPrepareMeshsyncLoggerOptions(t, tcIndex)
		defer deferFunc()

		// Initialize Logger instance
		log, errLoggerNew := logger.New(
			fmt.Sprintf("TestWithMeshsyncLibraryAndK8sClusterIntegration-%02d", tcIndex),
			loggerOptions,
		)
		if errLoggerNew != nil {
			t.Fatal("must not end with error when creating logger", errLoggerNew)
		}

		errCh := make(chan error)
		out := make(chan *broker.Message)

		// Step 1: subscribe to the queue
		if err := br.SubscribeWithChannel(
			testMeshsyncTopic,
			// important to have a different queue group per test case
			// so that every test case receive message for each event
			fmt.Sprintf("meshsync-as-library-queue-group-%02d", tcIndex),
			out,
		); err != nil {
			t.Fatalf("error subscribing to topic: %v", err)
		}

		// Step 2: process messages
		resultData := make(map[string]any)
		if tc.brokerMessageHandler != nil {
			go tc.brokerMessageHandler(t, out, resultData)
		}

		// Step 3: run meshsync library
		runMeshsyncLibraryAsync(br, log, tc, errCh)

		// intentionally big timeout to wait till the run execution ended
		timeout := time.Duration(time.Hour * 24)
		if tc.waitMeshsyncTimeout > 0 {
			timeout = tc.waitMeshsyncTimeout
		}

		handleLibraryCompletion(t, errCh, timeout, tc)

		// Step 4: do final assertion, if any
		if tc.finalHandler != nil {
			tc.finalHandler(t, resultData)
		}

		t.Logf("done %s", tc.name)
	}
}

// introduced these below function to decrease cyclomatic complexity
func withMeshsyncLibraryAndk8sClusterCustomBrokerPrepareMeshsyncLoggerOptions(
	t *testing.T,
	tcIndex int,
) (logger.Options, func()) {
	options := logger.Options{
		Format:   logger.SyslogLogFormat,
		LogLevel: int(logrus.InfoLevel),
	}
	deferFunc := func() {}
	// there is quite rich output from meshsync
	// save to file instead of stdout
	if saveMeshsyncOutput {
		meshsyncOutputFileName := fmt.Sprintf("meshsync-as-library-with-k8s-cluster-custom-broker-test-case-%02d.meshsync-output.txt", tcIndex)
		meshsyncOutputFile, err := os.Create(meshsyncOutputFileName)
		if err != nil {
			t.Logf("Could not create meshsync output file %s", meshsyncOutputFileName)
			// if not possible to create output file, leave default output for logger
		} else {
			deferFunc = func() {
				meshsyncOutputFile.Close()
			}
			options.Output = meshsyncOutputFile
		}
	} else {
		options.Output = io.Discard
	}

	return options, deferFunc
}

func runMeshsyncLibraryAsync(
	br broker.Handler,
	log logger.Handler,
	tc meshsyncLibraryWithK8SClusterCustomBrokerTestCaseStruct,
	errCh chan<- error,
) {
	go func() {
		runOptions := make([]libmeshsync.OptionsSetter, 0, len(tc.meshsyncRunOptions)+1)
		runOptions = append(runOptions, tc.meshsyncRunOptions...)
		runOptions = append(runOptions, libmeshsync.WithBrokerHandler(br))

		errCh <- libmeshsync.Run(log, runOptions...)
	}()
}

func handleLibraryCompletion(
	t *testing.T,
	errCh <-chan error,
	timeout time.Duration,
	tc meshsyncLibraryWithK8SClusterCustomBrokerTestCaseStruct,
) {
	select {
	case err := <-errCh:
		validateErrorOutcome(t, err, tc)
	case <-time.After(timeout):
		self, findErr := os.FindProcess(os.Getpid())
		if findErr != nil {
			t.Fatalf("could not find self process: %v", findErr)
		}
		if err := self.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("error terminating meshsync library: %v", err)
		}
		t.Logf("processing after timeout %d", timeout)
	}
}

func validateErrorOutcome(
	t *testing.T,
	err error,
	tc meshsyncLibraryWithK8SClusterCustomBrokerTestCaseStruct,
) {
	if err != nil {
		if !tc.expectError {
			t.Fatal("must not end with error", err)
		}
		assert.ErrorContains(t, err, tc.expectedErrorMessage, "must end with expected error")
		return
	}

	// err == nil
	if tc.expectError {
		if tc.expectedErrorMessage != "" {
			t.Fatalf("must end with expected error message %s", tc.expectedErrorMessage)
		}
		t.Fatalf("must end with error")
	}
}

// Needs only NATS with its default 1 MB message limit, not the cluster.
func TestOversizedDeleteIntegration(t *testing.T) {
	if !runIntegrationTest {
		t.Skip("skipping integration test")
	}

	br, err := nats.New(nats.Options{
		URLS:           []string{testMeshsyncNatsURL},
		ConnectionName: "oversized-delete",
		ReconnectWait:  time.Second,
		MaxReconnect:   2,
	})
	assert.NilError(t, err)
	defer br.CloseConnection()

	// Own subject, so messages from the other tests don't show up here.
	const subject = "meshsync.test.oversized-delete"
	received := make(chan *broker.Message, 10)
	assert.NilError(t, br.SubscribeWithChannel(subject, "", received))

	obj := model.ParseList(unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "dashboard", "namespace": "default", "uid": "uid-1"},
		"data":       map[string]any{"dashboard.json": strings.Repeat("a", 2<<20)},
	}}, broker.Delete, "cluster")

	qw := output.NewQueuingWriter(output.NewBrokerWriter(br), nil, output.QueueConfig{})
	defer qw.Shutdown(false)
	assert.NilError(t, qw.Write(obj, broker.Delete, config.PipelineConfig{PublishTo: subject}))

	select {
	case msg := <-received:
		assert.Equal(t, msg.EventType, broker.Delete)
		data, err := json.Marshal(msg.Object)
		assert.NilError(t, err)
		var got model.KubernetesResource
		assert.NilError(t, json.Unmarshal(data, &got))
		assert.Equal(t, got.ID, obj.ID)
		assert.Equal(t, got.KubernetesResourceMeta.Uid, "uid-1")
		assert.Equal(t, got.Data, "")
	case <-time.After(5 * time.Second):
		t.Fatal("the delete never arrived")
	}
}
