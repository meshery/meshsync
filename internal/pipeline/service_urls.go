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
	mu      sync.Mutex
	running map[string]*serviceURLRetry
	backoff wait.Backoff // the zero value selects defaultServiceURLBackoff
	wg      *sync.WaitGroup
}

type serviceURLRetry struct {
	ctx    context.Context
	cancel context.CancelFunc
	// sendMu is held while this check sends, so stop waits only for this
	// Service's in-flight emit without holding serviceURLRetries.mu across I/O.
	sendMu sync.Mutex
}

func serviceKey(obj *unstructured.Unstructured) string {
	return obj.GetNamespace() + "/" + obj.GetName()
}

// stop ends the check for a Service. An update sent after a newer event would
// bring back old data, or a deleted Service.
func (r *serviceURLRetries) stop(key string) {
	r.mu.Lock()
	retry, ok := r.running[key]
	if ok {
		retry.cancel()
		delete(r.running, key)
	}
	r.mu.Unlock()
	if ok {
		// Wait for any in-flight emit for this key without blocking other Services.
		retry.sendMu.Lock()
		retry.sendMu.Unlock() //nolint:staticcheck // intentional barrier wait
	}
}

func (r *serviceURLRetries) start(key string, stopChan <-chan struct{}) (*serviceURLRetry, wait.Backoff, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if stopChan != nil {
		select {
		case <-stopChan:
			return nil, wait.Backoff{}, false
		default:
		}
	}
	if r.running == nil {
		r.running = map[string]*serviceURLRetry{}
	}
	if prev, ok := r.running[key]; ok {
		prev.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	retry := &serviceURLRetry{ctx: ctx, cancel: cancel}
	r.running[key] = retry
	if r.wg != nil {
		r.wg.Add(1)
	}
	if r.backoff.Steps > 0 {
		return retry, r.backoff, true
	}
	return retry, defaultServiceURLBackoff, true
}

func (r *serviceURLRetries) finish(key string, retry *serviceURLRetry) {
	r.mu.Lock()
	retry.cancel()
	if r.running[key] == retry {
		delete(r.running, key)
	}
	wg := r.wg
	r.mu.Unlock()
	if wg != nil {
		wg.Done()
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
	retry, backoff, ok := ri.urlRetries.start(key, ri.stopChan)
	if !ok {
		return
	}
	go func() {
		defer ri.urlRetries.finish(key, retry)
		for backoff.Steps > 0 && model.ExternalURLsMissing(obj, sent) {
			timer := time.NewTimer(backoff.Step())
			select {
			case <-retry.ctx.Done():
				timer.Stop()
				return
			case <-ri.stopChan:
				timer.Stop()
				return
			case <-timer.C:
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
	retry.sendMu.Lock()
	defer retry.sendMu.Unlock()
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
