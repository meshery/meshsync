package pipeline

import (
	"context"
	"sync"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	"golang.org/x/exp/slices"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
)

// defaultServiceURLBackoff spreads the checks over about 10 minutes, because a
// cloud load balancer can take a few minutes to start.
var defaultServiceURLBackoff = wait.Backoff{Duration: 5 * time.Second, Factor: 2, Jitter: 0.1, Steps: 7}

// serviceURLRetries holds the running checks by Service, at most one for each.
type serviceURLRetries struct {
	// mu is held while a check sends, so nothing is sent after stop returns.
	mu      sync.Mutex
	running map[string]*serviceURLRetry
	backoff wait.Backoff // the zero value selects defaultServiceURLBackoff
}

type serviceURLRetry struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func serviceKey(obj *unstructured.Unstructured) string {
	return obj.GetNamespace() + "/" + obj.GetName()
}

// stop ends the check for a Service. An update sent after a newer event would
// bring back old data, or a deleted Service.
func (r *serviceURLRetries) stop(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if retry, ok := r.running[key]; ok {
		retry.cancel()
		delete(r.running, key)
	}
}

func (r *serviceURLRetries) start(key string) (*serviceURLRetry, wait.Backoff) {
	ctx, cancel := context.WithCancel(context.Background())
	retry := &serviceURLRetry{ctx: ctx, cancel: cancel}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running == nil {
		r.running = map[string]*serviceURLRetry{}
	}
	r.running[key] = retry
	if r.backoff.Steps > 0 {
		return retry, r.backoff
	}
	return retry, defaultServiceURLBackoff
}

func (r *serviceURLRetries) finish(key string, retry *serviceURLRetry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	retry.cancel()
	if r.running[key] == retry {
		delete(r.running, key)
	}
}

// retryServiceURLs checks the external address of a LoadBalancer Service again
// when some of its URLs were left out of sent, and sends an update once one of
// them answers. The informers have no resync period, so nothing else would.
func (ri *RegisterInformer) retryServiceURLs(obj *unstructured.Unstructured, sent []string) {
	if ri.snapshot != nil || !slices.Contains(ri.config.Events, string(broker.Update)) || !model.ExternalURLsMissing(obj, sent) {
		return
	}
	key := serviceKey(obj)
	retry, backoff := ri.urlRetries.start(key)
	go func() {
		defer ri.urlRetries.finish(key, retry)
		for backoff.Steps > 0 && model.ExternalURLsMissing(obj, sent) {
			select {
			case <-retry.ctx.Done():
				return
			case <-ri.stopChan:
				return
			case <-time.After(backoff.Step()):
			}
			sent = ri.checkServiceURLs(retry, obj, sent)
		}
	}()
}

// checkServiceURLs sends an update if a URL answers that was not in sent, and
// returns the URLs sent last.
func (ri *RegisterInformer) checkServiceURLs(retry *serviceURLRetry, obj *unstructured.Unstructured, sent []string) []string {
	resource := model.ParseList(*obj, broker.Update, ri.clusterID)
	urls := model.ServiceURLs(resource)
	isNew := func(u string) bool { return !slices.Contains(sent, u) }
	if slices.ContainsFunc(urls, isNew) && ri.sendServiceURLs(retry, resource) {
		return urls
	}
	return sent
}

// sendServiceURLs sends resource unless the check was stopped meanwhile. It
// returns false if the output queue was full, so the next check tries again.
func (ri *RegisterInformer) sendServiceURLs(retry *serviceURLRetry, resource model.KubernetesResource) bool {
	ri.urlRetries.mu.Lock()
	defer ri.urlRetries.mu.Unlock()
	select {
	case <-retry.ctx.Done():
		return false
	case <-ri.stopChan:
		return false
	default:
	}
	if err := ri.emit(model.NewKubernetesDiscoveredResource(resource, ri.clusterID), broker.Update, ri.config); err != nil {
		if !output.IsQueueFull(err) {
			ri.logError(ErrWriteOutput(ri.config.Name, err))
		}
		return false
	}
	return true
}
