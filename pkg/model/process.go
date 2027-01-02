package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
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
	urls = append(urls, s.reachableLoadBalancerURLs(ctx, svc, ports)...)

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

func parseIPAddr(s string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func matchesClusterIP(host string, hostAddr netip.Addr, hostIsIP bool, clusterIP string) bool {
	trimmed := strings.TrimSpace(clusterIP)
	if trimmed == "" || strings.EqualFold(trimmed, v1.ClusterIPNone) {
		return false
	}
	if hostIsIP {
		if ipAddr, ok := parseIPAddr(trimmed); ok {
			return hostAddr == ipAddr
		}
	}
	return strings.EqualFold(host, trimmed)
}

func isClusterIPEcho(host string, svc *v1.Service) bool {
	hostAddr, hostIsIP := parseIPAddr(host)
	if matchesClusterIP(host, hostAddr, hostIsIP, svc.Spec.ClusterIP) {
		return true
	}
	for _, cip := range svc.Spec.ClusterIPs {
		if matchesClusterIP(host, hostAddr, hostIsIP, cip) {
			return true
		}
	}
	return false
}

func validExternalHost(candidate string, svc *v1.Service) (string, bool) {
	host := strings.TrimSpace(candidate)
	if host == "" || strings.EqualFold(host, pendingIngressSentinel) || strings.EqualFold(host, v1.ClusterIPNone) {
		return "", false
	}
	if isClusterIPEcho(host, svc) {
		return "", false
	}
	return host, true
}

func canonicalHostKey(host string) string {
	if addr, ok := parseIPAddr(host); ok {
		return addr.String()
	}
	return strings.ToLower(host)
}

func loadBalancerHosts(svc *v1.Service) []string {
	if svc == nil {
		return nil
	}
	var hosts []string
	seen := make(map[string]struct{}, len(svc.Status.LoadBalancer.Ingress))
	add := func(candidate string) {
		host, ok := validExternalHost(candidate, svc)
		if !ok {
			return
		}
		key := canonicalHostKey(host)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		hosts = append(hosts, host)
	}
	for _, ing := range svc.Status.LoadBalancer.Ingress {
		add(ing.IP)
		add(ing.Hostname)
	}
	return hosts
}

func loadBalancerHost(svc *v1.Service) (string, bool) {
	hosts := loadBalancerHosts(svc)
	if len(hosts) == 0 {
		return "", false
	}
	return hosts[0], true
}

func (s *K8SService) effectiveProbeTimeout() time.Duration {
	if s != nil && s.probeTimeout > 0 {
		return s.probeTimeout
	}
	return defaultServiceProbeTimeout
}

// reachableLoadBalancerURLs tries candidate ingress hosts in order under a
// single shared probe timeout so invalid URLs or fast-failing unreachable
// candidates (for example IPv6 on an IPv4-only node) fall through without
// multiplying the probe budget.
func (s *K8SService) reachableLoadBalancerURLs(ctx context.Context, svc *v1.Service, ports []v1.ServicePort) []string {
	if len(ports) == 0 {
		return nil
	}
	hosts := loadBalancerHosts(svc)
	if len(hosts) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, s.effectiveProbeTimeout())
	defer cancel()
	for _, host := range hosts {
		if probeCtx.Err() != nil {
			break
		}
		if extURLs := s.reachableURLs(probeCtx, host, ports); len(extURLs) > 0 {
			return extURLs
		}
	}
	return nil
}

func internalServiceHost(svc *v1.Service) string {
	if svc == nil {
		return ""
	}
	clusterIP := strings.TrimSpace(svc.Spec.ClusterIP)
	if (clusterIP == "" || strings.EqualFold(clusterIP, v1.ClusterIPNone)) && svc.Spec.Type == v1.ServiceTypeExternalName {
		return strings.TrimSpace(svc.Spec.ExternalName)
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
	timeout := s.effectiveProbeTimeout()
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
