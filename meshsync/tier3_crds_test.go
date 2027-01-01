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
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

type errorCaptureLogger struct {
	logger.Handler
	mu     sync.Mutex
	errors []error
}

func (l *errorCaptureLogger) Error(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, err)
}

func (l *errorCaptureLogger) codes() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	codes := make([]string, 0, len(l.errors))
	for _, err := range l.errors {
		codes = append(codes, meshkiterrors.GetCode(err))
	}
	return codes
}

// tier3CRDCluster is a fake cluster with Istio's VirtualService CRD and one
// VirtualService, watched with the given watch-list.
type tier3CRDCluster struct {
	handler *Handler
	client  *dynamicfake.FakeDynamicClient
	log     *errorCaptureLogger

	mu        sync.Mutex
	published []string
}

func newTier3CRDCluster(t *testing.T, mode config.DiscoveryMode, watchList ...string) *tier3CRDCluster {
	t.Helper()
	base, err := logger.New("meshsync-tier3-crds-test", logger.Options{})
	require.NoError(t, err)

	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "namespaces"}:                                               "NamespaceList",
		{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}: "CustomResourceDefinitionList",
		{Group: testIstioGroup, Version: testIstioVSVersion, Resource: testIstioVSPlural}:     testIstioVSListKind,
	}, newTestIstioCRD(t), newTestVirtualService(testReviewsVSName, "default"))

	h, _ := newTier3TestHandler(t)
	h.tier3Starter = nil
	c := &tier3CRDCluster{handler: h, client: client, log: &errorCaptureLogger{Handler: base}}
	h.Log = c.log
	h.kubeClient = &mesherykube.Client{DynamicKubeClient: client}
	h.informer = dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, "", nil)
	h.SetEmitFunc(discovery.EmitFunc(func(r model.DiscoveredResource, _ broker.EventType, _ config.PipelineConfig) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.published = append(c.published, r.Kind)
		return nil
	}))
	h.DisableQueue = true

	var pipelines config.PipelineConfigs
	for _, name := range watchList {
		pipelines = append(pipelines, config.PipelineConfig{Name: name, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents})
	}
	require.NoError(t, h.Config.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{config.GlobalResourceKey: pipelines}))
	if mode != "" {
		require.NoError(t, h.Config.SetObject(config.DiscoveryKey, config.DiscoveryConfig{Mode: mode}))
	}
	return c
}

func newTestIstioCRD(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	store := newTestCRDStore(t, struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion})
	return store.List()[0].(*unstructured.Unstructured)
}

func (c *tier3CRDCluster) discover(t *testing.T) {
	t.Helper()
	pipelineCh := make(chan struct{})
	t.Cleanup(func() {
		c.handler.ShutdownTier3Pipelines()
		close(pipelineCh)
		c.handler.ShutdownInformer()
	})
	c.handler.startDiscovery(pipelineCh)
}

func (c *tier3CRDCluster) kinds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string{}, c.published...)
}

func (c *tier3CRDCluster) crdLists() int {
	n := 0
	for _, action := range c.client.Actions() {
		if action.Matches("list", "customresourcedefinitions") {
			n++
		}
	}
	return n
}

func (c *tier3CRDCluster) active(name string) bool {
	c.handler.tier3Mu.Lock()
	defer c.handler.tier3Mu.Unlock()
	_, ok := c.handler.tier3Managers[name]
	return ok
}

// The default watch-list does not name the CRDs, and a custom one need not.
func TestTier3_DetectsWhenWatchListLacksCRDs(t *testing.T) {
	c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey)
	c.discover(t)

	assert.Eventually(t, func() bool { return len(c.kinds()) > 0 }, testWaitTimeout, testWaitTimeout/100)
	assert.Equal(t, []string{"VirtualService"}, c.kinds(), "the CRDs are read for detection only")
	assert.NotContains(t, c.handler.stores, infra.CRDDefinitionsStoreKey, "a consumer would get an inventory of CRDs it never received")
	assert.Equal(t, 1, c.crdLists())
	assert.Empty(t, c.log.codes())
}

func TestTier3_ReadsCRDsOnlyWhenNeeded(t *testing.T) {
	t.Run("the watch-list has the CRDs", func(t *testing.T) {
		c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey, infra.CRDDefinitionsStoreKey)
		c.discover(t)
		assert.True(t, c.active(infra.InfraIstio))
		assert.Equal(t, 1, c.crdLists(), "only the informer lists them")
	})
	for _, mode := range []config.DiscoveryMode{"", config.DiscoveryModeWhitelistBlacklist} {
		t.Run("mode "+string(mode), func(t *testing.T) {
			c := newTier3CRDCluster(t, mode, infra.NamespacesStoreKey)
			c.discover(t)
			assert.False(t, c.active(infra.InfraIstio))
			assert.Zero(t, c.crdLists())
		})
	}
}

// crdLister answers a list of the CRDs itself: the fake client drops the context
// and the page asked for.
type crdLister struct {
	dynamic.Interface
	list func(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (c *crdLister) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &crdListerResource{c.Interface.Resource(gvr), c.list}
}

type crdListerResource struct {
	dynamic.NamespaceableResourceInterface
	list func(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

func (r *crdListerResource) List(ctx context.Context, options metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return r.list(ctx, options)
}

// secondPage is the continue token of a list with two pages.
const secondPage = "page 2"

func TestTier3_ReadsEveryPageOfCRDs(t *testing.T) {
	c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey)
	pages := map[string]*unstructured.UnstructuredList{"": {}, secondPage: {}}
	pages[""].SetContinue(secondPage)
	pages[secondPage].Items = []unstructured.Unstructured{*newTestIstioCRD(t)}
	var asked []metav1.ListOptions
	c.handler.kubeClient.DynamicKubeClient = &crdLister{c.client, func(_ context.Context, options metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		asked = append(asked, options)
		return pages[options.Continue], nil
	}}
	c.discover(t)

	assert.Equal(t, []metav1.ListOptions{{Limit: crdPageSize}, {Limit: crdPageSize, Continue: secondPage}}, asked)
	assert.True(t, c.active(infra.InfraIstio))
}

// A cluster with many CRDs can take longer than the API server keeps the list for.
func TestTier3_StartsOverOnceWhenThePageExpires(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expired int
		found   bool
	}{{"once", 1, true}, {"every time", 9, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey)
			c.handler.crdRetryDelay = time.Hour
			c.handler.Snapshot = newTestSnapshot()
			first := &unstructured.UnstructuredList{}
			first.SetContinue(secondPage)
			var asked []string
			c.handler.kubeClient.DynamicKubeClient = &crdLister{c.client, func(_ context.Context, options metav1.ListOptions) (*unstructured.UnstructuredList, error) {
				asked = append(asked, options.Continue)
				if options.Continue == "" {
					return first, nil
				}
				if tc.expired--; tc.expired >= 0 {
					return nil, apierrors.NewResourceExpired("the provided continue parameter is too old")
				}
				return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*newTestIstioCRD(t)}}, nil
			}}
			stores, ok := c.handler.infraDetectionStores(nil, c.handler.loadDiscoveryConfig(), nil)

			assert.Equal(t, []string{"", secondPage, "", secondPage}, asked)
			assert.Equal(t, tc.found, ok)
			if tc.found {
				assert.Len(t, stores[infra.CRDDefinitionsStoreKey].List(), 1)
			}
		})
	}
}

// Nothing else would start the Tier-3 pipelines again, which a resync has stopped.
func TestTier3_ReadsCRDsAgainAfterAFailure(t *testing.T) {
	c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey)
	c.handler.crdRetryDelay = time.Millisecond
	failures := 2
	c.client.PrependReactor("list", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
		failures--
		return failures >= 0, nil, errors.New("the API server is starting")
	})
	c.discover(t)

	assert.True(t, c.active(infra.InfraIstio))
	assert.Equal(t, []string{ErrListCRDsCode, ErrListCRDsCode}, c.log.codes())
	assert.Empty(t, c.handler.StatusSnapshot().LastDiscoveryError, "the read worked in the end")
}

// The blacklist holds for what tiered mode finds by itself, and only for that.
func TestTier3_KeepsBlacklistedKindsOut(t *testing.T) {
	const gateways = "gateways.v1." + testIstioGroup
	c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey)
	c.handler.BlackList = []string{infra.CRDDefinitionsStoreKey, testIstioVSName}
	c.discover(t)
	assert.False(t, c.active(infra.InfraIstio))
	assert.Empty(t, c.log.codes())

	scoped := scopedTier3Configs(infra.DetectedInfra{MatchedCRDs: []string{testIstioVSName, gateways}}, nil, c.handler.currentBlackList())
	require.Len(t, scoped[config.LocalResourceKey], 1)
	assert.Equal(t, gateways, scoped[config.LocalResourceKey][0].Name)
}

func TestTier3_ReportsAMissingClient(t *testing.T) {
	c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey)
	c.handler.kubeClient = nil
	c.discover(t)
	assert.Equal(t, []string{ErrNilClientCode}, c.log.codes())
}

// Not knowing the CRDs is no reason to report infrastructure as gone.
func TestTier3_KeepsStateWhenCRDsCannotBeRead(t *testing.T) {
	c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey)
	c.client.PrependReactor("list", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	mb := &mockTier3Broker{}
	c.handler.Broker = mb
	c.handler.tier3Delegated = map[string]infra.DetectedInfra{infra.InfraLinkerd: {Name: infra.InfraLinkerd}}
	c.handler.Snapshot = newTestSnapshot() // a one-shot run does not try again
	_, ok := c.handler.infraDetectionStores(nil, c.handler.loadDiscoveryConfig(), nil)
	assert.False(t, ok)
	c.handler.Snapshot.Finish()
	assert.Error(t, c.handler.Snapshot.Result().Err)

	assert.Equal(t, []string{ErrListCRDsCode}, c.log.codes())
	assert.Contains(t, c.handler.tier3Delegated, infra.InfraLinkerd)
	assert.Empty(t, mb.snapshot())
}

func TestTier3_ReadingCRDsEndsWithTheRun(t *testing.T) {
	c := newTier3CRDCluster(t, config.DiscoveryModeTiered, infra.NamespacesStoreKey)
	pipelineCh, reading, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	c.handler.kubeClient.DynamicKubeClient = &crdLister{c.client, func(ctx context.Context, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		close(reading)
		<-ctx.Done() // the API server does not answer
		return nil, ctx.Err()
	}}
	c.handler.Snapshot = newTestSnapshot("namespaces")
	stop := sync.OnceFunc(func() { close(pipelineCh) })
	t.Cleanup(func() {
		stop()
		c.handler.ShutdownInformer()
	})
	go func() {
		defer close(done)
		c.handler.startDiscovery(pipelineCh)
	}()
	waitClosed(t, reading, testWaitTimeout, "the CRDs were not read")
	stop()
	waitClosed(t, done, testWaitTimeout, "discovery did not end with its run")

	assert.Empty(t, c.log.codes(), "a restart is not an error")
	c.handler.Snapshot.Finish()
	result := c.handler.Snapshot.Result()
	assert.NoError(t, result.Err)
	assert.False(t, result.Complete)
	assert.ErrorIs(t, result.Cause, context.Canceled, "but the run has not looked for the infrastructure")
}
