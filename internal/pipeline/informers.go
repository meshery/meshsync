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
	err := informer.Informer().SetWatchErrorHandlerWithContext(func(ctx context.Context, r *cache.Reflector, err error) {
		unserved.Store(apierrors.IsNotFound(err))
		cache.DefaultWatchErrorHandler(ctx, r, err)
	})
	// An informer that was started behind this factory's back accepts no handler.
	// Without a flag, the pipelines report it as not tracked.
	if err == nil {
		f.unserved[gvr] = unserved
	}
	return informer
}

func (f *informerFactory) Start(stopCh <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.DynamicSharedInformerFactory.Start(stopCh)
}

// unservedFlag returns the flag that is set while the API server answers the
// informer of gvr with 404, or nil if that isn't tracked.
func unservedFlag(factory dynamicinformer.DynamicSharedInformerFactory, gvr schema.GroupVersionResource) *atomic.Bool {
	f, ok := factory.(*informerFactory)
	if !ok {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unserved[gvr]
}
