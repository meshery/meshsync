package pipeline

import (
	"context"
	"sync"
	"sync/atomic"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
)

// informerFactory remembers which resources the API server doesn't serve. The
// pipelines of a discovery run share their informers, and an informer accepts an
// error handler only until any of them starts it, so no pipeline can keep track
// of this on its own.
type informerFactory struct {
	dynamicinformer.DynamicSharedInformerFactory

	// mu keeps Start from running a new informer before its error handler is set.
	mu       sync.Mutex
	unserved map[schema.GroupVersionResource]*atomic.Bool
}

// NewInformerFactory returns a shared informer factory whose pipelines don't wait
// for resources that the API server doesn't serve.
func NewInformerFactory(client dynamic.Interface, namespace string, tweakListOptions dynamicinformer.TweakListOptionsFunc) dynamicinformer.DynamicSharedInformerFactory {
	return &informerFactory{
		DynamicSharedInformerFactory: dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, namespace, tweakListOptions),
		unserved:                     make(map[schema.GroupVersionResource]*atomic.Bool),
	}
}

func (f *informerFactory) ForResource(gvr schema.GroupVersionResource) informers.GenericInformer {
	f.mu.Lock()
	defer f.mu.Unlock()
	informer := f.DynamicSharedInformerFactory.ForResource(gvr)
	if f.unserved[gvr] != nil {
		return informer
	}
	unserved := new(atomic.Bool)
	f.unserved[gvr] = unserved
	// This fails only for an informer that was started, and this one is new.
	_ = informer.Informer().SetWatchErrorHandlerWithContext(func(ctx context.Context, r *cache.Reflector, err error) {
		unserved.Store(apierrors.IsNotFound(err))
		cache.DefaultWatchErrorHandler(ctx, r, err)
	})
	return informer
}

func (f *informerFactory) Start(stopCh <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.DynamicSharedInformerFactory.Start(stopCh)
}

// unservedFlag returns the flag that is set while the API server answers the
// informer of gvr with 404. A factory that doesn't track this never sets it, so
// only the timeout ends the wait for such a resource.
func unservedFlag(factory dynamicinformer.DynamicSharedInformerFactory, gvr schema.GroupVersionResource) *atomic.Bool {
	if f, ok := factory.(*informerFactory); ok {
		f.mu.Lock()
		defer f.mu.Unlock()
		if unserved := f.unserved[gvr]; unserved != nil {
			return unserved
		}
	}
	return new(atomic.Bool)
}
