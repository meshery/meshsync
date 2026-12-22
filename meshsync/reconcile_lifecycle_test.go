package meshsync

import (
	"context"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

type reconciliationLifecycleWriter struct{}

func (reconciliationLifecycleWriter) Write(
	model.KubernetesResource,
	broker.EventType,
	config.PipelineConfig,
) error {
	return nil
}

func newReconciliationLifecycleHandler(t *testing.T, resourceName string) *Handler {
	t.Helper()
	gvr := schema.GroupVersionResource{
		Group: "apps", Version: "v1", Resource: "deployments",
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gvr: "DeploymentList"},
	)
	informer := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		client,
		0,
		metav1.NamespaceAll,
		nil,
	)
	h := newConfigTestHandler(t, config.PipelineConfigs{{
		Name:      resourceName,
		PublishTo: config.DefaultPublishingSubject,
		Events:    config.DefaultEvents,
	}})
	h.Log = testLogger(t)
	h.informer = informer
	h.outputWriter = reconciliationLifecycleWriter{}
	return h
}

func TestDiscoveryStartsLoopOnlyAfterStateInstallation(t *testing.T) {
	h := newConfigTestHandler(t, config.PipelineConfigs{})
	h.Log = testLogger(t)
	h.ReconcileInterval = time.Nanosecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cycleStarted := make(chan bool, 1)
	h.reconciliationCycle = func(context.Context) {
		h.storesMu.RLock()
		installed := h.stores["test-resource"] != nil &&
			len(h.reconcileTargets) == 1
		h.storesMu.RUnlock()
		cycleStarted <- installed
		cancel()
	}

	pipelineCh := make(chan struct{})
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	h.lifecycleMu.Lock()
	h.currentPipelineCh = pipelineCh
	h.lifecycleMu.Unlock()
	discoveryDone := make(chan struct{})
	go func() {
		h.runReconciliationAfterInstall(
			pipelineCh,
			ctx,
			map[string]cache.Store{"test-resource": store},
			[]reconcileTarget{{Store: store}},
		)
		close(discoveryDone)
	}()

	select {
	case installed := <-cycleStarted:
		if !installed {
			t.Fatal("reconciliation cycle started before Stores and targets were installed")
		}
	case <-discoveryDone:
		t.Fatalf("discovery exited before the reconciliation cycle; stores=%v targets=%d", h.stores, len(h.reconcileTargets))
	case <-time.After(5 * time.Second):
		h.storesMu.RLock()
		storeCount, targetCount := len(h.stores), len(h.reconcileTargets)
		h.storesMu.RUnlock()
		t.Fatalf("timed out waiting for reconciliation cycle; stores=%d targets=%d interval=%s", storeCount, targetCount, h.ReconcileInterval)
	}

	cancel()
	close(pipelineCh)
	select {
	case <-discoveryDone:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not stop after generation cancellation")
	}
}

func TestFailedOrInterruptedDiscoveryDoesNotStartLoop(t *testing.T) {
	tests := []struct {
		name         string
		resourceName string
		stopBefore   bool
	}{
		{name: "pipeline failure", resourceName: "widgets.example"},
		{name: "cache sync interruption", resourceName: "deployments.v1.apps", stopBefore: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newReconciliationLifecycleHandler(t, test.resourceName)
			h.ReconcileInterval = time.Nanosecond
			cycleStarted := make(chan struct{}, 1)
			h.reconciliationCycle = func(context.Context) {
				cycleStarted <- struct{}{}
			}

			pipelineCh := make(chan struct{})
			if test.stopBefore {
				close(pipelineCh)
			}
			h.lifecycleMu.Lock()
			h.currentPipelineCh = pipelineCh
			h.lifecycleMu.Unlock()

			ctx, cancel := context.WithCancel(context.Background())
			h.startDiscovery(pipelineCh, ctx)
			cancel()
			if !test.stopBefore {
				close(pipelineCh)
			}

			select {
			case <-cycleStarted:
				t.Fatal("reconciliation loop started after failed or interrupted discovery")
			default:
			}
			if h.stores != nil || len(h.reconcileTargets) != 0 {
				t.Fatal("failed or interrupted discovery installed state")
			}
		})
	}
}

func TestDiscoveryGenerationCancellationAcrossRestartAndShutdown(t *testing.T) {
	h := newConfigTestHandler(t, config.PipelineConfigs{})
	h.Log = testLogger(t)
	h.DebounceDuration = time.Millisecond
	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()
	h.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}
	started := make(chan struct{}, 2)
	h.DiscoveryStarter = func(pipelineCh chan struct{}) {
		started <- struct{}{}
		<-pipelineCh
	}
	h.InformerUpdater = func() error { return nil }

	runDone := make(chan struct{})
	go func() {
		h.Run()
		close(runDone)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("initial discovery generation did not start")
	}
	h.lifecycleMu.Lock()
	oldCtx := h.currentDiscoveryCtx
	oldCancel := h.currentDiscoveryCancel
	h.lifecycleMu.Unlock()

	resyncCh <- struct{}{}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("replacement discovery generation did not start")
	}
	h.lifecycleMu.Lock()
	newCtx := h.currentDiscoveryCtx
	h.lifecycleMu.Unlock()

	select {
	case <-oldCtx.Done():
	default:
		t.Fatal("restart did not cancel the old discovery generation")
	}
	oldCancel()
	select {
	case <-newCtx.Done():
		t.Fatal("old generation cancellation affected the new generation")
	default:
	}

	close(stopCh)
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop after shutdown")
	}
	select {
	case <-newCtx.Done():
	default:
		t.Fatal("shutdown did not cancel the current discovery generation")
	}
}
