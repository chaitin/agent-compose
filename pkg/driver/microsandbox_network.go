package driver

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/chaitin/agent-compose/pkg/egress"
)

// This file owns the pure mapping from the driver-boundary SandboxNetworkPolicy
// into the Microsandbox network model.
//
// Why the mapping targets a small local struct instead of
// *microsandbox.NetworkConfig directly: the Microsandbox Go SDK is imported only
// under the `linux && cgo && microsandboxcgo` build tag (see
// microsandbox_runtime.go), and an untagged mapping here must not pull the SDK
// into every build, including the docker-only macOS binary. The build-tagged
// adapter that turns a plan into *microsandbox.NetworkConfig lives beside the
// runtime that imports the SDK.
//
// SDK coupling: go.mod requires
// github.com/superradcompany/microsandbox/sdk/go v0.8.4. The mapping was written
// against that version's network model, where NetworkConfig carries
// Rules []PolicyRule, DefaultEgress, DefaultIngress, DenyDomains, DenyDomainSuffixes,
// DNS *DNSConfig, and DNSRebindProtection, and PolicyRule carries
// Action/Direction/Destination/Protocol(s)/Port(s); the v0.8.4 field set is
// unchanged from v0.7.14. The sandbox hypervisor semantics of a domain-suffix
// destination (".example.com") versus a label wildcard ("*.example.com") remain
// verified only by a real KVM run. The plan therefore converts a single leading
// wildcard label to the SDK's suffix form and refuses any other pattern rather
// than guessing.

// microsandboxNetworkPlan is the SDK-independent rendering of a sandbox network
// policy for the Microsandbox runtime.
type microsandboxNetworkPlan struct {
	// DefaultEgress is the SDK PolicyAction value for unmatched egress.
	DefaultEgress string
	// Rules are the ordered allow and deny rules an enforcing driver applies.
	// Engine endpoints come first, then denials, then allowances.
	Rules []microsandboxNetworkRule
	// DenyDomains are exact domains the in-VM DNS proxy refuses to resolve.
	DenyDomains []string
	// RebindProtection keeps the in-VM DNS rebind protection enabled. The
	// caller supplies the daemon-level setting: it defaults to true because a
	// guest that can resolve a name pointing at a private address can be
	// steered at internal services. Deployments that must resolve internal
	// names disable it explicitly.
	RebindProtection bool
}

// microsandboxNetworkRule is one firewall rule in a plan.
type microsandboxNetworkRule struct {
	Action      string
	Destination string
	Port        string
	Protocol    string
}

// microsandboxPlanDefaultEgressAllow and microsandboxPlanDefaultEgressDeny
// mirror the SDK's PolicyAction values. They are duplicated strings rather than
// SDK constants because this file must not import the SDK.
const (
	microsandboxPlanDefaultEgressAllow = "allow"
	microsandboxPlanDefaultEgressDeny  = "deny"
)

// planMicrosandboxNetwork maps a policy onto the Microsandbox network model. A
// nil policy renders the undeclared behavior: egress allowed, no rules, and
// rebindProtection verbatim. A declared policy that cannot restrict anything
// (allow default with no denial) renders the same, because its allow entries are
// no-ops. A restricting policy renders the engine-owned endpoints first, then
// the declared denials, then the declared allowances under a deny default, with
// DefaultEgress reflecting the declared default. An allow-default restricting
// policy with no udp or any transport entry also gets a wildcard UDP denial so
// the filter refuses UDP under the allow-all default as the compiled policy
// does.
//
// The function is pure and returns an error instead of dropping a host pattern
// it cannot express, so a declaration the mapping cannot honor fails closed.
func planMicrosandboxNetwork(policy *SandboxNetworkPolicy, rebindProtection bool) (microsandboxNetworkPlan, error) {
	plan := microsandboxNetworkPlan{
		DefaultEgress:    microsandboxPlanDefaultEgressAllow,
		RebindProtection: rebindProtection,
	}
	if policy == nil {
		return plan, nil
	}
	if err := policy.Validate(); err != nil {
		return microsandboxNetworkPlan{}, err
	}
	plan.DenyDomains = append([]string(nil), policy.DenyDomains...)
	if !policy.Restricts() {
		return plan, nil
	}
	if policy.DenyByDefault() {
		plan.DefaultEgress = microsandboxPlanDefaultEgressDeny
	}
	// The SDK evaluates rules in order, so the engine endpoints precede every
	// declared denial and a denial precedes every allowance. That is the same
	// precedence the engine decision model applies, and it keeps a project from
	// cutting off the facade or telemetry endpoint the sandbox needs.
	for _, entry := range policy.engineEndpoints() {
		if err := appendMicrosandboxRules(&plan, "allow", entry); err != nil {
			return microsandboxNetworkPlan{}, err
		}
	}
	for _, entry := range policy.denyingEndpoints() {
		if err := appendMicrosandboxRules(&plan, "deny", entry); err != nil {
			return microsandboxNetworkPlan{}, err
		}
	}
	for _, entry := range policy.allowingEndpoints() {
		if err := appendMicrosandboxRules(&plan, "allow", entry); err != nil {
			return microsandboxNetworkPlan{}, err
		}
	}
	if !policy.DenyByDefault() && !policy.UDPEnabled() {
		// Preserve the UDP refusal of an allow-all denylist declaration that
		// predates transport: the compiled policy refuses UDP unless a udp or
		// any entry opts in, so the driver filter must not inherit the SDK's
		// allow default for UDP. The predicate is the normalized one
		// (DenyByDefault treats an empty Default as Allow, which Validate
		// accepts), so a zero Default with a denial cannot skip the refusal
		// the compiled policy compiles into its rules. A pure allow-all
		// declaration never reaches here because it does not restrict anything.
		plan.Rules = append(plan.Rules, microsandboxNetworkRule{
			Action:      "deny",
			Destination: "*",
			Port:        "1-65535",
			Protocol:    "udp",
		})
	}
	return plan, nil
}

// appendMicrosandboxRules renders one endpoint into the plan, refusing a host
// pattern the SDK cannot express instead of dropping it. A transport-any entry
// expands to one rule per supported L4 protocol because the SDK's empty
// protocol matches every protocol, including ICMP, which this scope does not
// declare.
func appendMicrosandboxRules(plan *microsandboxNetworkPlan, action string, entry networkRuleEndpoint) error {
	destination, err := microsandboxDestination(entry.Endpoint.Host)
	if err != nil {
		return err
	}
	protocols, err := microsandboxProtocols(entry)
	if err != nil {
		return err
	}
	port := strconv.Itoa(entry.Endpoint.Port)
	for _, protocol := range protocols {
		plan.Rules = append(plan.Rules, microsandboxNetworkRule{
			Action:      action,
			Destination: destination,
			Port:        port,
			Protocol:    protocol,
		})
	}
	return nil
}

// microsandboxDestination renders one entry host as a PolicyRule destination.
// An exact host and the SDK's wildcard "*" destination are passed through. A
// single leading wildcard label becomes the SDK's domain-suffix form
// (".example.com"); every other pattern is rejected because the SDK does not
// document a general pattern destination.
func microsandboxDestination(host string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(host))
	if normalized == "*" {
		return "*", nil
	}
	if !strings.Contains(normalized, "*") {
		return normalized, nil
	}
	if strings.HasPrefix(normalized, "*.") && !strings.Contains(normalized[2:], "*") {
		return "." + normalized[2:], nil
	}
	return "", fmt.Errorf("microsandbox network mapping cannot express host pattern %q", host)
}

// microsandboxProtocols renders the SDK L4 protocols the firewall can match
// from the declared transport. The SDK set is tcp/udp/icmpv4/icmpv6 with an
// empty protocol meaning any; the empty value is never emitted because it
// would also admit ICMP, which this network policy cannot declare. A TCP
// default therefore renders as tcp instead of the SDK wildcard, and a
// transport-any entry renders as separate tcp and udp rules. The L7 http/https
// intent is enforced as TCP because a firewall rule cannot itself inspect a
// request.
//
// The endpoint's internal protocol is still respected where it names a
// concrete L4 transport: a protocol-only internal entry (one that predates
// transport and carries no declared transport) keeps UDP when it names UDP and
// takes the TCP default for HTTP, HTTPS, TCP, and Any; and an any-transport
// entry with a concrete endpoint protocol narrows to that protocol's transport
// instead of widening to both supported transports.
func microsandboxProtocols(entry networkRuleEndpoint) ([]string, error) {
	rawTransport := strings.TrimSpace(string(entry.Transport))
	if rawTransport == "" {
		if entry.Endpoint.Protocol == egress.ProtocolUDP {
			return []string{"udp"}, nil
		}
		return []string{"tcp"}, nil
	}
	transport, err := egress.ParseTransport(rawTransport)
	if err != nil {
		return nil, fmt.Errorf("microsandbox network mapping: %w", err)
	}
	switch transport {
	case egress.TransportAny:
		switch entry.Endpoint.Protocol {
		case egress.ProtocolUDP:
			return []string{"udp"}, nil
		case egress.ProtocolHTTP, egress.ProtocolHTTPS, egress.ProtocolTCP:
			return []string{"tcp"}, nil
		default:
			return []string{"tcp", "udp"}, nil
		}
	case egress.TransportUDP:
		return []string{"udp"}, nil
	default:
		return []string{"tcp"}, nil
	}
}
