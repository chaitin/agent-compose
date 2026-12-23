package app

import (
	"fmt"
	"sort"
	"strings"

	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/egress"
	"github.com/chaitin/agent-compose/pkg/sandboxinit"
)

// sandboxEgressMediation reports whether the engine's forward proxy will be in a
// sandbox's traffic path. It is satisfied by the adapters' egress proxy, which
// answers with the same address resolution the creation seam uses, so an
// admission report cannot claim mediation the seam would not install.
type sandboxEgressMediation interface {
	MediatesDriver(driver string) bool
}

// agentNetworkPolicyReports accounts for every agent in a normalized project
// with an effective outbound network policy: its own declaration, the
// daemon-wide policy, or both. It runs at admission, so an operator learns
// which mechanism will apply the effective policy before any sandbox exists;
// when neither layer declares anything, the agent is omitted because undeclared
// is not deny.
//
// A declaration the engine cannot translate is reported as an error rather than
// skipped: the project would not compile a policy for it either, so silently
// dropping it from the report would describe a project the engine does not have.
func agentNetworkPolicyReports(spec *compose.NormalizedProjectSpec, mediation sandboxEgressMediation, config *appconfig.Config) ([]driverpkg.AgentNetworkPolicyReport, error) {
	if spec == nil {
		return nil, nil
	}
	mode := appconfig.EgressUnenforceableWarn
	var global *egress.NetworkDeclaration
	if config != nil {
		mode = config.EgressUnenforceablePolicy
		global = config.GlobalNetworkPolicy
	}
	// The strict Docker network is a deployment-wide placement choice, so it is
	// resolved once. It is only a mechanism for a sandbox that actually joins
	// it: the switch is live only in enforce mode and it is inert without a
	// configured network name (the driver then fails the start closed).
	strictDockerNetwork := config != nil && driverpkg.DockerSandboxNetworkStrictRequested(config) &&
		strings.TrimSpace(config.DockerSandboxNetwork) != ""
	reports := make([]driverpkg.AgentNetworkPolicyReport, 0, len(spec.Agents))
	for _, agent := range spec.Agents {
		var declaration *egress.NetworkDeclaration
		if policy := agent.PolicyBlock(); policy != nil && policy.Network != nil {
			compiled, err := policy.Network.EgressDeclaration()
			if err != nil {
				return nil, fmt.Errorf("agent %q: %w", agent.Name, err)
			}
			declaration = &compiled
		}
		effective, err := egress.AssembleEffectiveNetworkDeclaration(global, declaration, func() ([]egress.AllowEntry, error) {
			return compose.DerivedRemoteMCPAllowances(agent)
		}, config.EnforcesUndeclaredDefaultDeny())
		if err != nil {
			return nil, fmt.Errorf("agent %q: %w", agent.Name, err)
		}
		if effective == nil {
			continue
		}
		driver := driverForAgent(agent)
		mediated := mediation != nil && mediation.MediatesDriver(driver)
		initMediated := mediated && config != nil && config.SandboxInitEnabled &&
			strings.TrimSpace(config.SandboxInitEgress) == string(sandboxinit.EgressModeEnforce)
		report, err := driverpkg.ReportAgentNetworkPolicy(agent.Name, driver, effective, driverpkg.NetworkPolicyReportOptions{
			Mediated:               mediated,
			InitMediated:           initMediated,
			K8sEgressNetworkPolicy: driver == driverpkg.RuntimeDriverK8s && initMediated,
			DockerInternalNetwork:  strictDockerNetwork && driver == driverpkg.RuntimeDriverDocker,
			UDP:                    projectSandboxUDPEnforcement(driver, config, initMediated),
			Mode:                   mode,
		})
		if err != nil {
			return nil, err
		}
		if initMediated && driverpkg.ResolveRuntimeDriver(driver) == driverpkg.RuntimeDriverBoxlite && report.Restricts {
			// BoxLite runs the same sandbox-init relay as Docker and Kubernetes,
			// but that relay path has not been exercised on a live BoxLite KVM
			// host yet. The admission report states the restriction the code
			// installs and discloses that verification gap instead of implying a
			// live run confirmed the UDP relay.
			report.Limitations = append(report.Limitations,
				"the BoxLite sandbox-init UDP relay path has not been verified on a live KVM run against a real daemon proxy; the driver and init capability handshake are verified in code and tests")
		}
		if config != nil {
			report.DaemonPolicySource = config.GlobalNetworkPolicyInfo.Path
			report.DaemonPolicySHA256 = config.GlobalNetworkPolicyInfo.SHA256
		}
		annotateNetworkPolicySources(&report, global, declaration, effective)
		reports = append(reports, report)
	}
	sort.SliceStable(reports, func(i, j int) bool { return reports[i].Agent < reports[j].Agent })
	return reports, nil
}

// driverForAgent resolves the runtime driver an agent's sandboxes use. The
// normalized driver name is authoritative: normalization always names one, and
// defaults an omitted block to docker.
func driverForAgent(agent compose.NormalizedAgentSpec) string {
	if agent.Driver == nil || agent.Driver.Name == "" {
		return driverpkg.RuntimeDriverDocker
	}
	return agent.Driver.Name
}

// projectSandboxUDPEnforcement derives how the selected driver path applies
// declared UDP constraints. Docker, Kubernetes, and BoxLite relay UDP on the
// sandbox-init path with egress enforcement and the daemon proxy; the Docker
// supervisor/no-NIC mode relays through the independent supervisor to that
// proxy, which requires a supervisor pair that supports the UDP relay operation
// and fails closed against an older supervisor. Other proxy-only paths,
// including BoxLite without sandbox-init egress enforcement, do not carry UDP.
// Microsandbox maps UDP rules in its own SDK network filter.
func projectSandboxUDPEnforcement(driver string, config *appconfig.Config, initMediated bool) driverpkg.SandboxUDPEnforcement {
	switch driverpkg.ResolveRuntimeDriver(driver) {
	case driverpkg.RuntimeDriverMicrosandbox:
		return driverpkg.SandboxUDPDriverPolicy
	case driverpkg.RuntimeDriverDocker, driverpkg.RuntimeDriverK8s, driverpkg.RuntimeDriverBoxlite:
		if !initMediated {
			return driverpkg.SandboxUDPUnenforced
		}
		return driverpkg.SandboxUDPProxyRelay
	default:
		return driverpkg.SandboxUDPUnenforced
	}
}

// annotateNetworkPolicySources attaches declaration provenance to each effective
// entry. The effective declaration is a merged value, so the source cannot be
// recovered from it; comparing the effective endpoint with the two inputs is
// what lets an operator tell a daemon rule from an agent rule after admission.
func annotateNetworkPolicySources(report *driverpkg.AgentNetworkPolicyReport, global, agent, effective *egress.NetworkDeclaration) {
	for index := range report.Allow {
		report.Allow[index].Sources = allowanceSources(report.Allow[index].Endpoint, report.Allow[index].Transport, global, agent, effective)
	}
	for index := range report.Deny {
		report.Deny[index].Sources = denialSources(report.Deny[index].Endpoint, report.Deny[index].Transport, global, agent)
	}
}

func allowanceSources(endpoint string, transport egress.Transport, global, agent, effective *egress.NetworkDeclaration) []string {
	sources := make([]string, 0, 2)
	if declarationHasAllowance(global, endpoint, transport) {
		sources = append(sources, "daemon")
	}
	if declarationHasAllowance(agent, endpoint, transport) {
		sources = append(sources, "agent")
	}
	if len(sources) == 0 && declarationHasDerivedAllowance(effective, endpoint, transport) {
		sources = append(sources, "derived")
	}
	return sources
}

// declarationHasDerivedAllowance reports whether the derived layer names one
// endpoint and transport. Derived allowances are only labelled when no declared
// layer already accounts for the same endpoint, so a project that wrote the
// destination by hand keeps its declared provenance.
func declarationHasDerivedAllowance(declaration *egress.NetworkDeclaration, endpoint string, transport egress.Transport) bool {
	if declaration == nil {
		return false
	}
	normalizedTransport, err := egress.ParseTransport(string(transport))
	if err != nil {
		return false
	}
	for _, entry := range declaration.DerivedAllow {
		if egress.FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol) != endpoint {
			continue
		}
		entryTransport, err := egress.ParseTransport(string(entry.Transport))
		if err != nil {
			continue
		}
		if sourceTransportCoversEffective(entryTransport, normalizedTransport) {
			return true
		}
	}
	return false
}

// sourceTransportCoversEffective reports whether a layer's entry transport
// accounts for an effective entry transport. UDP refusal during layering can
// narrow a transport:any entry to tcp, so an any source still accounts for the
// narrowed concrete entry. A concrete source never accounts for an any entry:
// the effective transport is already the narrowest one the layers support.
func sourceTransportCoversEffective(source, effective egress.Transport) bool {
	if source == effective {
		return true
	}
	return source == egress.TransportAny && effective != egress.TransportAny
}

func denialSources(endpoint string, transport egress.Transport, global, agent *egress.NetworkDeclaration) []string {
	sources := make([]string, 0, 2)
	if declarationHasDenial(global, endpoint, transport) {
		sources = append(sources, "daemon")
	}
	if declarationHasDenial(agent, endpoint, transport) {
		sources = append(sources, "agent")
	}
	return sources
}

func declarationHasAllowance(declaration *egress.NetworkDeclaration, endpoint string, transport egress.Transport) bool {
	if declaration == nil {
		return false
	}
	normalizedTransport, err := egress.ParseTransport(string(transport))
	if err != nil {
		return false
	}
	for _, entry := range declaration.Allow {
		if egress.FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol) != endpoint {
			continue
		}
		entryTransport, err := egress.ParseTransport(string(entry.Transport))
		if err != nil {
			continue
		}
		if sourceTransportCoversEffective(entryTransport, normalizedTransport) {
			return true
		}
	}
	return false
}

func declarationHasDenial(declaration *egress.NetworkDeclaration, endpoint string, transport egress.Transport) bool {
	if declaration == nil {
		return false
	}
	normalizedTransport, err := egress.ParseTransport(string(transport))
	if err != nil {
		return false
	}
	for _, entry := range declaration.Deny {
		if egress.FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol) != endpoint {
			continue
		}
		entryTransport, err := egress.ParseTransport(string(entry.Transport))
		if err != nil {
			continue
		}
		if sourceTransportCoversEffective(entryTransport, normalizedTransport) {
			return true
		}
	}
	return false
}
