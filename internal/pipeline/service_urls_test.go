package pipeline

import (
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	loopback         = "127.0.0.1"
	clusterIP        = "10.96.0.10"
	servicesPipeline = "services.v1."
)

// sentService is one message sent for a Service.
type sentService struct {
	event broker.EventType
	urls  []string
}

// serviceRecorder records what is sent. Retries send from their own goroutine.
type serviceRecorder struct {
	mu   sync.Mutex
	sent []sentService
	full bool // refuse everything, as a full output queue does
}

func (r *serviceRecorder) Write(obj model.KubernetesResource, evtype broker.EventType, _ internalconfig.PipelineConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.full {
		return output.ErrQueueFull()
	}
	r.sent = append(r.sent, sentService{evtype, model.ServiceURLs(obj)})
	return nil
}

func (r *serviceRecorder) setFull(full bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.full = full
}

func (r *serviceRecorder) all() []sentService {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sentService(nil), r.sent...)
}

func newServiceInformer(events ...broker.EventType) (*RegisterInformer, *serviceRecorder) {
	rec := &serviceRecorder{}
	cfg := internalconfig.PipelineConfig{Name: servicesPipeline}
	for _, event := range events {
		cfg.Events = append(cfg.Events, string(event))
	}
	return &RegisterInformer{
		emit:     discovery.WriterEmitFunc(rec),
		config:   cfg,
		stopChan: make(chan struct{}),
		urlRetries: serviceURLRetries{
			backoff: wait.Backoff{Duration: 50 * time.Millisecond, Factor: 1, Steps: 40},
		},
	}, rec
}

// closedPort returns a local port that nothing listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", loopback+":0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func listenOn(t *testing.T, port int) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", net.JoinHostPort(loopback, strconv.Itoa(port)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func urlFor(host string, port int) string {
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// loadBalancerService returns a Service whose external address is loopback.
func loadBalancerService(t *testing.T, ports ...int) *unstructured.Unstructured {
	t.Helper()
	svc := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: "grafana", Namespace: "default", ResourceVersion: "1"},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, ClusterIP: clusterIP},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{
			Ingress: []corev1.LoadBalancerIngress{{IP: loopback}},
		}},
	}
	for _, port := range ports {
		svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Port: int32(port)}) //nolint:gosec // a local TCP port
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(svc)
	require.NoError(t, err)
	return &unstructured.Unstructured{Object: obj}
}

func (r *serviceRecorder) waitFor(t *testing.T, count int) []sentService {
	t.Helper()
	require.Eventually(t, func() bool { return len(r.all()) >= count }, 5*time.Second, 5*time.Millisecond)
	return r.all()
}

func (ri *RegisterInformer) pendingURLRetries() int {
	ri.urlRetries.mu.Lock()
	defer ri.urlRetries.mu.Unlock()
	return len(ri.urlRetries.running)
}

func TestExternalURLIsSentOnceItAnswers(t *testing.T) {
	ri, rec := newServiceInformer(broker.Add, broker.Update)
	first, second := closedPort(t), closedPort(t)
	internal := []string{urlFor(clusterIP, first), urlFor(clusterIP, second)}

	ri.GetEventHandlers().AddFunc(loadBalancerService(t, first, second))
	require.Equal(t, []sentService{{broker.Add, internal}}, rec.all())

	listenOn(t, second)
	sent := rec.waitFor(t, 2)
	assert.Equal(t, sentService{broker.Update, append([]string{urlFor(loopback, second)}, internal...)}, sent[1])

	listenOn(t, first)
	sent = rec.waitFor(t, 3)
	assert.Equal(t, sentService{broker.Update, append([]string{urlFor(loopback, first), urlFor(loopback, second)}, internal...)}, sent[2])

	require.Eventually(t, func() bool { return ri.pendingURLRetries() == 0 }, time.Second, 5*time.Millisecond)
	assert.Len(t, rec.all(), 3)
}

// The number of URLs stays the same when one port starts to answer and another
// one stops.
func TestExternalURLIsSentWhenTheAnsweringPortChanges(t *testing.T) {
	ri, rec := newServiceInformer(broker.Add, broker.Update)
	first, second := closedPort(t), closedPort(t)
	internal := []string{urlFor(clusterIP, first), urlFor(clusterIP, second)}
	listener := listenOn(t, first)

	ri.GetEventHandlers().AddFunc(loadBalancerService(t, first, second))
	require.Equal(t, []sentService{{broker.Add, append([]string{urlFor(loopback, first)}, internal...)}}, rec.all())

	require.NoError(t, listener.Close())
	listenOn(t, second)
	sent := rec.waitFor(t, 2)
	assert.Equal(t, broker.Update, sent[1].event)
	// Another process may reuse the first port, so check only the second one.
	assert.Contains(t, sent[1].urls, urlFor(loopback, second))
	close(ri.stopChan)
}

func TestExternalURLIsSentAfterTheQueueWasFull(t *testing.T) {
	for _, event := range []string{"update", "add"} {
		t.Run(event+" dropped", func(t *testing.T) {
			ri, rec := newServiceInformer(broker.Add, broker.Update)
			port := closedPort(t)

			rec.setFull(event == "add")
			ri.GetEventHandlers().AddFunc(loadBalancerService(t, port))
			rec.setFull(true)
			listenOn(t, port)
			time.Sleep(200 * time.Millisecond) // a few checks run while it is full
			require.Equal(t, 1, ri.pendingURLRetries())

			rec.setFull(false)
			require.Eventually(t, func() bool { return ri.pendingURLRetries() == 0 }, 5*time.Second, 5*time.Millisecond)
			sent := rec.all()
			require.NotEmpty(t, sent)
			assert.Equal(t, sentService{broker.Update, []string{urlFor(loopback, port), urlFor(clusterIP, port)}}, sent[len(sent)-1])
		})
	}
}

// The queue logs its own drops, so the handlers must not report each of them.
func TestDroppedEventIsNotAnErrorForTheHandlers(t *testing.T) {
	ri, rec := newServiceInformer(broker.Add, broker.Update)
	rec.setFull(true)
	pod := newUnstructuredPod("web", "default")
	assert.NoError(t, ri.publishItem(pod, broker.Add, ri.config))
	assert.NoError(t, ri.publishItem(pod, broker.Update, ri.config))
}

func TestExternalURLRetryStops(t *testing.T) {
	withoutAddress := loadBalancerService(t)
	withoutAddress.SetResourceVersion("2")
	unstructured.RemoveNestedField(withoutAddress.Object, "status")

	tests := []struct {
		name string
		stop func(ri *RegisterInformer, svc *unstructured.Unstructured)
		want []broker.EventType
	}{
		{"Service deleted", func(ri *RegisterInformer, svc *unstructured.Unstructured) {
			ri.GetEventHandlers().DeleteFunc(svc)
		}, []broker.EventType{broker.Add}}, // DELETED is not in the watch-list here
		{"Service changed", func(ri *RegisterInformer, svc *unstructured.Unstructured) {
			ri.GetEventHandlers().UpdateFunc(svc, withoutAddress)
		}, []broker.EventType{broker.Add, broker.Update}},
		{"discovery stopped", func(ri *RegisterInformer, _ *unstructured.Unstructured) {
			close(ri.stopChan)
		}, []broker.EventType{broker.Add}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ri, rec := newServiceInformer(broker.Add, broker.Update)
			port := closedPort(t)
			svc := loadBalancerService(t, port)
			ri.GetEventHandlers().AddFunc(svc)
			require.Equal(t, 1, ri.pendingURLRetries())

			tt.stop(ri, svc)
			listenOn(t, port)
			require.Eventually(t, func() bool { return ri.pendingURLRetries() == 0 }, time.Second, 5*time.Millisecond)
			time.Sleep(150 * time.Millisecond)

			var events []broker.EventType
			for _, s := range rec.all() {
				events = append(events, s.event)
			}
			assert.Equal(t, tt.want, events)
		})
	}
}

func TestExternalURLRetryEndsAfterTheLastTry(t *testing.T) {
	ri, rec := newServiceInformer(broker.Add, broker.Update)
	ri.urlRetries.backoff = wait.Backoff{Duration: time.Millisecond, Factor: 1, Steps: 3}
	ri.GetEventHandlers().AddFunc(loadBalancerService(t, closedPort(t)))
	require.Eventually(t, func() bool { return ri.pendingURLRetries() == 0 }, 5*time.Second, 5*time.Millisecond)
	assert.Len(t, rec.all(), 1)
}

func TestExternalURLIsNotRetried(t *testing.T) {
	t.Run("updates are not in the watch-list", func(t *testing.T) {
		ri, _ := newServiceInformer(broker.Add)
		ri.GetEventHandlers().AddFunc(loadBalancerService(t, closedPort(t)))
		assert.Zero(t, ri.pendingURLRetries())
	})
	t.Run("one-shot run", func(t *testing.T) {
		ri, _ := newServiceInformer(broker.Add, broker.Update)
		ri.snapshot = &Snapshot{}
		ri.retryServiceURLs(loadBalancerService(t, closedPort(t)), nil)
		assert.Zero(t, ri.pendingURLRetries())
	})
	t.Run("address answers", func(t *testing.T) {
		ri, _ := newServiceInformer(broker.Add, broker.Update)
		port := closedPort(t)
		listenOn(t, port)
		ri.GetEventHandlers().AddFunc(loadBalancerService(t, port))
		assert.Zero(t, ri.pendingURLRetries())
	})
}

func namedLoadBalancerService(t *testing.T, name string, port int) *unstructured.Unstructured {
	t.Helper()
	svc := loadBalancerService(t, port)
	svc.SetName(name)
	return svc
}

func TestServiceURLRetry_WaitGroupTracksRetriesAndSkipsClosedStopChan(t *testing.T) {
	ri, _ := newServiceInformer(broker.Add, broker.Update)
	var wg sync.WaitGroup
	ri.urlRetries.wg = &wg

	svc := loadBalancerService(t, closedPort(t))
	ri.GetEventHandlers().AddFunc(svc)
	require.Equal(t, 1, ri.pendingURLRetries())

	close(ri.stopChan)
	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Service URL retry WaitGroup after stopChan closed")
	}
	assert.Zero(t, ri.pendingURLRetries())

	// After stopChan is closed, retryServiceURLs must not spawn or increment wg.
	ri.retryServiceURLs(svc, nil)
	assert.Zero(t, ri.pendingURLRetries())
}

func TestServiceURLRetry_SlowEmitDoesNotBlockOtherServiceStop(t *testing.T) {
	portA, portB := closedPort(t), closedPort(t)
	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var blockOnce sync.Once
	var wg sync.WaitGroup

	rec := &blockingServiceEmit{
		onWrite: func(name string) {
			if name == "svc-a" {
				blockOnce.Do(func() {
					close(enteredA)
					<-releaseA
				})
			}
		},
	}
	ri := &RegisterInformer{
		emit:     discovery.WriterEmitFunc(rec),
		config:   internalconfig.PipelineConfig{Name: servicesPipeline, Events: []string{string(broker.Add), string(broker.Update)}},
		stopChan: make(chan struct{}),
		urlRetries: serviceURLRetries{
			backoff: wait.Backoff{Duration: 20 * time.Millisecond, Factor: 1, Steps: 40},
			wg:      &wg,
		},
	}

	ri.GetEventHandlers().AddFunc(namedLoadBalancerService(t, "svc-a", portA))
	ri.GetEventHandlers().AddFunc(namedLoadBalancerService(t, "svc-b", portB))
	require.Equal(t, 2, ri.pendingURLRetries())

	listenOn(t, portA)
	select {
	case <-enteredA:
	case <-time.After(5 * time.Second):
		close(releaseA)
		close(ri.stopChan)
		t.Fatal("timed out waiting for svc-a retry emit to block")
	}

	// Stopping svc-b must return promptly even while svc-a is blocked inside emit.
	stopBDone := make(chan struct{})
	go func() {
		defer close(stopBDone)
		ri.urlRetries.stop("default/svc-b")
	}()
	select {
	case <-stopBDone:
	case <-time.After(time.Second):
		close(releaseA)
		close(ri.stopChan)
		t.Fatal("stop(svc-b) blocked behind svc-a's in-flight emit")
	}

	// Stopping svc-a must wait for svc-a's in-flight emit to finish.
	stopADone := make(chan struct{})
	go func() {
		defer close(stopADone)
		ri.urlRetries.stop("default/svc-a")
	}()
	select {
	case <-stopADone:
		close(releaseA)
		close(ri.stopChan)
		t.Fatal("stop(svc-a) returned before svc-a's in-flight emit finished")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseA)
	select {
	case <-stopADone:
	case <-time.After(3 * time.Second):
		close(ri.stopChan)
		t.Fatal("stop(svc-a) did not finish after releasing emit")
	}
	close(ri.stopChan)
	wg.Wait()
}

type blockingServiceEmit struct {
	onWrite func(name string)
}

func (b *blockingServiceEmit) Write(obj model.KubernetesResource, evtype broker.EventType, _ internalconfig.PipelineConfig) error {
	if evtype == broker.Update && b.onWrite != nil {
		b.onWrite(obj.KubernetesResourceMeta.Name)
	}
	return nil
}
