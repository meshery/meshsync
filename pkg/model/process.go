package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/utils/kubernetes"
	v1 "k8s.io/api/core/v1"
)

// defaultServiceProbeTimeout bounds external LoadBalancer reachability checks
// so unreachable addresses do not stall the informer or request-listener hot
// paths for MeshKit's 5s default TcpCheck timeout per service.
const (
	defaultServiceProbeTimeout = 300 * time.Millisecond
	pendingIngressSentinel     = "<pending>"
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
	// Match MeshKit's GetEndpoint behavior with an empty PortSelector: iterate
	// through all ports so the final port wins, while skipping non-positive
	// entries so a trailing invalid port cannot drop an earlier valid one.
	var clusterPort int32
	for _, port := range svc.Spec.Ports {
		if port.Port > 0 {
			clusterPort = port.Port
		}
	}

	urls := []string{}
	if extHost, ok := loadBalancerHost(svc); ok && clusterPort > 0 {
		if validated, err := s.validateURL(extHost, clusterPort); err == nil {
			if s.isEndpointReachable(ctx, extHost, clusterPort) {
				urls = append(urls, validated)
			}
		}
	}

	intHost := internalServiceHost(svc)
	urls = s.appendValidatedURL(urls, intHost, clusterPort)
	return urls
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

func (s *K8SService) appendValidatedURL(urls []string, address string, port int32) []string {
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

// validateURL is nil-safe (does not access s) so appendValidatedURL and direct callers on nil *K8SService cannot panic.
func (s *K8SService) validateURL(address string, port int32) (serviceurl string, err error) {
	trimmed := strings.TrimSpace(address)
	// Headless ClusterIP services set ClusterIP to "None", and ExternalName /
	// portless services may omit an IP or port; reject all of them rather than
	// publishing unroutable ":0" or hostless URLs.
	if trimmed == "" || strings.EqualFold(trimmed, "none") || port <= 0 || port > 65535 {
		return serviceurl, kubernetes.ErrEndpointNotFound
	}

	protocol := "http"
	if port == 443 {
		protocol = "https"
	}

	// JoinHostPort brackets IPv6 literals as RFC 3986 requires; without the
	// brackets ParseRequestURI rejects the URL and the Service gets no URL.
	serviceurl = fmt.Sprintf("%s://%s", protocol, net.JoinHostPort(trimmed, strconv.Itoa(int(port))))
	_, err = url.ParseRequestURI(serviceurl)
	return serviceurl, err
}
