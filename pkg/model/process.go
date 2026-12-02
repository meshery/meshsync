package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/utils/kubernetes"
	v1 "k8s.io/api/core/v1"
)

type K8SService struct{}

func (s *K8SService) Process(data []byte, k8sresource *KubernetesResource, evtype broker.EventType) error {
	if evtype == broker.Delete {
		return nil
	}

	k8sservice := &v1.Service{}

	err := json.Unmarshal(data, k8sservice)
	if err != nil {
		return err
	}

	urls := []string{}
	endpoint, err := kubernetes.GetEndpoint(context.Background(), &kubernetes.ServiceOptions{}, k8sservice)
	// GetEndpoint can return the endpoint it has built together with an error.
	// Any error returned with a non-nil endpoint drops the external address, not
	// only ErrEndpointNotFound: MeshSync calls GetEndpoint with empty
	// ServiceOptions, so an unreachable LoadBalancer address surfaces as
	// ErrInvalidAPIServer from the empty APIServerURL fallback. The in-cluster
	// endpoint is still kept, and it is checked by validateURL below.
	if err != nil && endpoint == nil {
		return err
	}
	externalVerified := err == nil

	if endpoint != nil {
		if endpoint.External != nil && externalVerified {
			urls = s.appendValidatedURL(urls, endpoint.External.Address, endpoint.External.Port)
		}
		if endpoint.Internal != nil {
			urls = s.appendValidatedURL(urls, endpoint.Internal.Address, endpoint.Internal.Port)
		}
	}

	setServiceCapabilities(k8sresource, urls)

	return nil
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

func (s *K8SService) validateURL(address string, port int32) (serviceurl string, err error) {
	protocol := "http"
	if port == 443 {
		protocol = "https"
	}

	// For some Cluster IP type svc the address is set as None
	// Hence to prevent adding these IPs as URLs, below check is added.
	if strings.EqualFold(strings.TrimSpace(address), "none") {
		return serviceurl, kubernetes.ErrEndpointNotFound
	}
	// JoinHostPort brackets IPv6 literals as RFC 3986 requires; without the
	// brackets ParseRequestURI rejects the URL and the Service gets no URL.
	serviceurl = fmt.Sprintf("%s://%s", protocol, net.JoinHostPort(address, strconv.Itoa(int(port))))
	_, err = url.ParseRequestURI(serviceurl)
	return serviceurl, err
}
