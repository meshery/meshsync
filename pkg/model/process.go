package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/utils/kubernetes"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// defaultServiceProbeTimeout bounds external LoadBalancer reachability checks
// so unreachable addresses do not stall the informer or request-listener hot
// paths for MeshKit's 5s default TcpCheck timeout per service.
const (
	defaultServiceProbeTimeout = 300 * time.Millisecond
	pendingIngressSentinel     = "<pending>"

	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

type K8SService struct {
	probeTimeout time.Duration
	dialContext  func(ctx context.Context, network, address string) (net.Conn, error)
}

func (s *K8SService) Process(data []byte, k8sresource *KubernetesResource, evtype broker.EventType) error {
	if s == nil {
		return errors.New("nil K8SService processor")
	}
	if evtype == broker.Delete || k8sresource == nil {
		return nil
	}

	k8sservice := &v1.Service{}
	if err := json.Unmarshal(data, k8sservice); err != nil {
		return err
	}

	urls := s.extractServiceURLs(context.Background(), k8sservice)
	setServiceCapabilities(k8sresource, urls)
	return nil
}

func (s *K8SService) extractServiceURLs(ctx context.Context, svc *v1.Service) []string {
	if s == nil || svc == nil {
		return []string{}
	}
	ports := tcpServicePorts(svc.Spec.Ports)

	urls := []string{}
	if extHost, ok := loadBalancerHost(svc); ok {
		urls = append(urls, s.reachableURLs(ctx, extHost, ports)...)
	}

	intHost := internalServiceHost(svc)
	for _, port := range ports {
		urls = s.appendValidatedURL(urls, intHost, port)
	}
	seen := make(map[string]bool, len(urls))
	return slices.DeleteFunc(urls, func(u string) bool {
		duplicate := seen[u]
		seen[u] = true
		return duplicate
	})
}

// IsCoreService reports whether obj is a core v1 Service.
func IsCoreService(obj *unstructured.Unstructured) bool {
	return obj != nil && obj.GetKind() == "Service" && obj.GetAPIVersion() == "v1"
}

// ServiceURLs returns the URLs ParseList set on a Service.
func ServiceURLs(resource KubernetesResource) []string {
	capabilities, _ := resource.ComponentMetadata["capabilities"].(map[string]interface{})
	urls, _ := capabilities["urls"].([]string)
	return urls
}

// ExternalURLsMissing reports whether urls leaves out an external URL of a
// LoadBalancer Service, because its address did not answer.
func ExternalURLsMissing(obj *unstructured.Unstructured, urls []string) bool {
	if !IsCoreService(obj) {
		return false
	}
	svc := &v1.Service{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, svc); err != nil {
		return false
	}
	host, ok := loadBalancerHost(svc)
	if !ok {
		return false
	}
	s := &K8SService{}
	return slices.ContainsFunc(tcpServicePorts(svc.Spec.Ports), func(port v1.ServicePort) bool {
		external, err := s.validateURL(host, port)
		return err == nil && !slices.Contains(urls, external)
	})
}

// tcpServicePorts keeps the TCP ports in Service order. Kubernetes defaults an
// empty protocol to TCP.
func tcpServicePorts(ports []v1.ServicePort) []v1.ServicePort {
	tcpPorts := make([]v1.ServicePort, 0, len(ports))
	for _, port := range ports {
		if port.Protocol == "" || port.Protocol == v1.ProtocolTCP {
			tcpPorts = append(tcpPorts, port)
		}
	}
	return tcpPorts
}

// reachableURLs returns the URLs of the ports that accept a connection on host,
// in port order. Ports are probed concurrently so that several unreachable
// ports cost one probe timeout, not one each.
func (s *K8SService) reachableURLs(ctx context.Context, host string, ports []v1.ServicePort) []string {
	// Different schemes on the same port share one TCP reachability check.
	probeIndex := make(map[int32]int, len(ports))
	urls := make([]string, len(ports))
	reachable := make([]bool, len(ports))
	var wg sync.WaitGroup
	for i, port := range ports {
		validated, err := s.validateURL(host, port)
		if err != nil {
			continue
		}
		urls[i] = validated
		if _, seen := probeIndex[port.Port]; seen {
			continue
		}
		probeIndex[port.Port] = i
		wg.Go(func() {
			reachable[i] = s.isEndpointReachable(ctx, host, port.Port)
		})
	}
	wg.Wait()

	for i, port := range ports {
		if probe, ok := probeIndex[port.Port]; !ok || !reachable[probe] {
			urls[i] = ""
		}
	}
	return slices.DeleteFunc(urls, func(u string) bool { return u == "" })
}

func loadBalancerHost(svc *v1.Service) (string, bool) {
	if svc == nil || len(svc.Status.LoadBalancer.Ingress) == 0 {
		return "", false
	}
	ing := svc.Status.LoadBalancer.Ingress[0]
	ip := strings.TrimSpace(ing.IP)
	if ip != "" {
		if strings.EqualFold(ip, pendingIngressSentinel) || ip == strings.TrimSpace(svc.Spec.ClusterIP) {
			return "", false
		}
		return ip, true
	}
	host := strings.TrimSpace(ing.Hostname)
	if host == "" || strings.EqualFold(host, pendingIngressSentinel) {
		return "", false
	}
	return host, true
}

func internalServiceHost(svc *v1.Service) string {
	if svc == nil {
		return ""
	}
	clusterIP := strings.TrimSpace(svc.Spec.ClusterIP)
	if clusterIP == "" && svc.Spec.Type == v1.ServiceTypeExternalName {
		return svc.Spec.ExternalName
	}
	return clusterIP
}

func (s *K8SService) isEndpointReachable(ctx context.Context, host string, port int32) bool {
	if s == nil {
		return false
	}
	// Defensive fallback for unexported callers/tests that pass nil; Process passes context.Background().
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := s.probeTimeout
	if timeout <= 0 {
		timeout = defaultServiceProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dial := s.dialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: timeout}).DialContext
	}
	conn, err := dial(probeCtx, "tcp", net.JoinHostPort(strings.TrimSpace(host), strconv.Itoa(int(port))))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (s *K8SService) appendValidatedURL(urls []string, address string, port v1.ServicePort) []string {
	if validated, err := s.validateURL(address, port); err == nil {
		return append(urls, validated)
	}
	return urls
}

func setServiceCapabilities(k8sresource *KubernetesResource, urls []string) {
	k8sresource.ComponentMetadata = map[string]interface{}{
		"capabilities": map[string]interface{}{
			// indicates that this svc can be upgraded to "Meshery Connection".
			"connection": true,
			"urls":       urls,
		},
	}
}

// serviceURLScheme picks the URL scheme: an explicit http/https appProtocol
// wins, then an "https" or "https-*" port name, then port 443.
func serviceURLScheme(port v1.ServicePort) string {
	if port.AppProtocol != nil {
		switch appProtocol := strings.ToLower(*port.AppProtocol); appProtocol {
		case schemeHTTP, schemeHTTPS:
			return appProtocol
		}
	}
	if port.Name == schemeHTTPS || strings.HasPrefix(port.Name, schemeHTTPS+"-") || port.Port == 443 {
		return schemeHTTPS
	}
	return schemeHTTP
}

// validateURL is nil-safe (does not access s) so appendValidatedURL and direct callers on nil *K8SService cannot panic.
func (s *K8SService) validateURL(address string, port v1.ServicePort) (serviceurl string, err error) {
	trimmed := strings.TrimSpace(address)
	// Headless ClusterIP services set ClusterIP to "None", and ExternalName /
	// portless services may omit an IP or port; reject all of them rather than
	// publishing unroutable ":0" or hostless URLs.
	if trimmed == "" || strings.EqualFold(trimmed, "none") || port.Port <= 0 || port.Port > 65535 {
		return serviceurl, kubernetes.ErrEndpointNotFound
	}

	// JoinHostPort brackets IPv6 literals as RFC 3986 requires; without the
	// brackets ParseRequestURI rejects the URL and the Service gets no URL.
	serviceurl = fmt.Sprintf("%s://%s", serviceURLScheme(port), net.JoinHostPort(trimmed, strconv.Itoa(int(port.Port))))
	_, err = url.ParseRequestURI(serviceurl)
	return serviceurl, err
}
