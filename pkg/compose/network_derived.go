package compose

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/chaitin/agent-compose/pkg/egress"
)

// DerivedRemoteMCPAllowances returns the exact egress allowances implied by the
// remote MCP servers in one agent's effective normalized spec. A guest connects
// to a remote MCP server directly, so under a restricting network policy the
// destination its URL names must be allowed without the project also declaring
// it by hand.
//
// Only entries the agent actually selected are considered: project MCP servers
// the agent does not reference are absent from NormalizedAgentSpec.MCPServers,
// local MCP servers are ignored, and octobus servers, workspaces, skills,
// models, environment variables, and schedulers are not inputs at all. Each URL
// is reduced to its exact host and port with any protocol over TCP: the
// forward proxy classifies only ports 80 and 443 by scheme and tunnels every
// other port as opaque TCP, so a protocol-specific allowance would miss the
// guest's real connection. The result is deterministic, deduplicated, and never widened to a
// subnet or wildcard.
//
// A remote MCP URL the engine cannot parse is an error rather than a skipped
// entry, so a caller that needs the derived layer fails closed. Callers decide
// whether the derived layer is needed; an unrestricted policy does not call
// this function and keeps its existing behavior for legacy specs.
func DerivedRemoteMCPAllowances(agent NormalizedAgentSpec) ([]egress.AllowEntry, error) {
	if len(agent.MCPServers) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(agent.MCPServers))
	for name := range agent.MCPServers {
		names = append(names, name)
	}
	slices.Sort(names)
	allowances := make([]egress.AllowEntry, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		server := agent.MCPServers[name]
		if server.Type != "remote" {
			continue
		}
		endpoint, err := remoteMCPEndpoint(server.URL)
		if err != nil {
			return nil, fmt.Errorf("remote MCP server %q: %w", name, err)
		}
		key := endpoint.Name()
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		allowances = append(allowances, egress.AllowEntry{
			Host:     endpoint.Host,
			Port:     endpoint.Port,
			Protocol: egress.ProtocolAny,
		})
	}
	slices.SortFunc(allowances, func(a, b egress.AllowEntry) int {
		if a.Host != b.Host {
			return strings.Compare(a.Host, b.Host)
		}
		return a.Port - b.Port
	})
	return allowances, nil
}

// remoteMCPEndpoint parses one remote MCP URL into its exact destination. The
// error deliberately does not echo the URL, because an interpolated URL may
// carry a credential or token.
func remoteMCPEndpoint(rawURL string) (egress.Endpoint, error) {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return egress.Endpoint{}, errors.New("url is empty")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return egress.Endpoint{}, errors.New("url is not a valid URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return egress.Endpoint{}, errors.New("url must use the http or https scheme")
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return egress.Endpoint{}, errors.New("url must name a host")
	}
	port := 80
	if scheme == "https" {
		port = 443
	}
	if rawPort := parsed.Port(); rawPort != "" {
		parsedPort, err := strconv.Atoi(rawPort)
		if err != nil || parsedPort < 1 || parsedPort > 65535 {
			return egress.Endpoint{}, errors.New("url port must be between 1 and 65535")
		}
		port = parsedPort
	}
	endpoint, err := egress.NewEndpoint(host, port, egress.ProtocolAny)
	if err != nil {
		return egress.Endpoint{}, err
	}
	if strings.Contains(endpoint.Host, "*") || strings.Contains(endpoint.Host, "/") {
		return egress.Endpoint{}, errors.New("url host must be an exact host name or IP address")
	}
	return endpoint, nil
}
