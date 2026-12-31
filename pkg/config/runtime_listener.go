package config

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/chaitin/agent-compose/pkg/deployment"
	"github.com/chaitin/agent-compose/pkg/egress"
)

// RuntimeListenAddrEnvName selects a dedicated TCP listener for workloads.
const RuntimeListenAddrEnvName = "AGENT_COMPOSE_RUNTIME_LISTEN_ADDR"

// RuntimeBaseURLForDriver keeps Pod creation, exec, the facade, the proxy and
// engine allowances on the same address even when Pods use a different DNS name.
// The deployment mode, not the sandbox's runtime driver, decides which address
// guests can reach: Kubernetes Pods use K8S_RUNTIME_BASE_URL, and Docker
// deployments use the daemon's configured runtime base URL.
func (c *Config) RuntimeBaseURLForDriver(_ string) string {
	if c.IsKubernetesDeployment() {
		if base := strings.TrimRight(strings.TrimSpace(c.K8sRuntimeBaseURL), "/"); base != "" {
			return base
		}
	}
	return strings.TrimRight(strings.TrimSpace(c.RuntimeBaseURL), "/")
}

// Resolve both guest addresses at startup. A split listener must never fall
// back to the management port or a sandbox's persisted environment.
func (c *daemonHTTPConfig) resolveSplitRuntimeURLs() error {
	if err := validateTCPListenAddress(RuntimeListenAddrEnvName, c.RuntimeListenAddr); err != nil {
		return err
	}
	host, port, _ := net.SplitHostPort(c.RuntimeListenAddr)
	number, _ := net.LookupPort("tcp", port)
	if number == 0 {
		return fmt.Errorf("%s requires a fixed port", RuntimeListenAddrEnvName)
	}
	if c.HttpListen != "" {
		_, controlPort, _ := net.SplitHostPort(c.HttpListen)
		control, _ := net.LookupPort("tcp", controlPort)
		if number == control {
			return fmt.Errorf("%s must use a different port from HTTP_LISTEN (%d)", RuntimeListenAddrEnvName, control)
		}
	}
	if c.RuntimeBaseURL == "" {
		if host == "" || net.ParseIP(host).IsUnspecified() {
			return fmt.Errorf("set AGENT_COMPOSE_RUNTIME_BASE_URL when %s binds all interfaces", RuntimeListenAddrEnvName)
		}
		c.RuntimeBaseURL = "http://" + net.JoinHostPort(host, strconv.Itoa(number))
	}
	var err error
	c.RuntimeBaseURL, err = splitRuntimeBaseURL("AGENT_COMPOSE_RUNTIME_BASE_URL", c.RuntimeBaseURL, number)
	if err != nil {
		return err
	}
	if c.K8sRuntimeBaseURL != "" {
		c.K8sRuntimeBaseURL, err = splitRuntimeBaseURL("K8S_RUNTIME_BASE_URL", c.K8sRuntimeBaseURL, number)
	}
	return err
}

func splitRuntimeBaseURL(name, base string, port int) (string, error) {
	u, err := parseConcreteRuntimeBaseURL(name, base)
	if err != nil {
		return "", err
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	ip := net.ParseIP(host)
	if strings.EqualFold(host, "localhost") || ip.IsLoopback() {
		return "", fmt.Errorf("%s must use a guest-reachable host: loopback points to the guest itself and skips egress proxy injection, which can silently disable policy enforcement", name)
	}
	endpoint, err := egress.EndpointFromURL(base)
	if err != nil || ip.IsUnspecified() {
		return "", fmt.Errorf("%s must name a guest-reachable host on %s port %d", name, RuntimeListenAddrEnvName, port)
	}
	if endpoint.Port != port {
		return "", fmt.Errorf("%s=%s must use %s port %d", name, u.String(), RuntimeListenAddrEnvName, port)
	}
	u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(port))
	u.Scheme = "http"
	return u.String(), nil
}

func parseConcreteRuntimeBaseURL(name, base string) (*url.URL, error) {
	u, err := url.Parse(base)
	if err != nil || !strings.EqualFold(u.Scheme, "http") || u.User != nil || u.Path != "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(base, "#") || strings.Contains(u.Hostname(), "*") {
		return nil, fmt.Errorf("%s must be a concrete HTTP URL without credentials, path, query or fragment", name)
	}
	return u, nil
}

// validateDeploymentRuntimeBaseURL validates the Kubernetes sandbox callback
// origin when the daemon uses one shared HTTP listener. Split listener mode
// validates both guest URLs in resolveSplitRuntimeURLs; without a split
// listener an invalid or guest-unreachable K8S_RUNTIME_BASE_URL would
// otherwise be written into every sandbox Pod and only fail when the guest
// tries to call back. Docker deployment mode ignores K8S_RUNTIME_BASE_URL, so
// a stale value left in its environment is not an error.
func validateDeploymentRuntimeBaseURL(mode deployment.Mode, http daemonHTTPConfig) error {
	if !mode.IsKubernetes() || http.RuntimeListenAddr != "" || http.K8sRuntimeBaseURL == "" {
		return nil
	}
	u, err := parseConcreteRuntimeBaseURL("K8S_RUNTIME_BASE_URL", http.K8sRuntimeBaseURL)
	if err != nil {
		return err
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	ip := net.ParseIP(host)
	if strings.EqualFold(host, "localhost") || ip.IsLoopback() {
		return fmt.Errorf("K8S_RUNTIME_BASE_URL must use a guest-reachable host: loopback points to the guest itself and skips egress proxy injection, which can silently disable policy enforcement")
	}
	if host == "" || ip.IsUnspecified() {
		return fmt.Errorf("K8S_RUNTIME_BASE_URL must name a guest-reachable host")
	}
	return nil
}
