package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/chaitin/agent-compose/pkg/egress"
)

// RuntimeListenAddrEnvName selects a dedicated TCP listener for workloads.
const RuntimeListenAddrEnvName = "AGENT_COMPOSE_RUNTIME_LISTEN_ADDR"

// splitRuntimeBaseURL resolves the guest address once, before the facade,
// forward proxy and engine allowances consume it. Never fall back to the
// management listener or a sandbox's persisted environment in split mode.
func splitRuntimeBaseURL(management, listen, base string) (string, error) {
	if err := validateTCPListenAddress(RuntimeListenAddrEnvName, listen); err != nil {
		return "", err
	}
	host, port, _ := net.SplitHostPort(listen)
	number, _ := net.LookupPort("tcp", port)
	if number == 0 {
		return "", fmt.Errorf("%s requires a fixed port", RuntimeListenAddrEnvName)
	}
	if management != "" {
		_, controlPort, _ := net.SplitHostPort(management)
		control, _ := net.LookupPort("tcp", controlPort)
		if number == control {
			return "", fmt.Errorf("%s must use a different port from HTTP_LISTEN", RuntimeListenAddrEnvName)
		}
	}
	if base == "" {
		if host == "" || net.ParseIP(host).IsUnspecified() {
			return "", fmt.Errorf("set AGENT_COMPOSE_RUNTIME_BASE_URL when %s binds all interfaces", RuntimeListenAddrEnvName)
		}
		base = "http://" + net.JoinHostPort(host, strconv.Itoa(number))
	}
	u, err := url.Parse(base)
	if err != nil || !strings.EqualFold(u.Scheme, "http") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.Contains(u.Hostname(), "*") {
		return "", errors.New("AGENT_COMPOSE_RUNTIME_BASE_URL must be a concrete HTTP URL without credentials, path, query or fragment")
	}
	endpoint, err := egress.EndpointFromURL(base)
	if err != nil || endpoint.Port != number || net.ParseIP(endpoint.Host).IsUnspecified() {
		return "", fmt.Errorf("AGENT_COMPOSE_RUNTIME_BASE_URL must name a guest-reachable host on the %s port", RuntimeListenAddrEnvName)
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(number))
	}
	u.Scheme = "http"
	return u.String(), nil
}
