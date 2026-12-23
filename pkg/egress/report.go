package egress

import (
	"slices"
	"strings"
)

// AutoAllowedEndpoint is one engine-owned endpoint as it appears in a report.
// It exists so the auto-allow is an auditable fact rather than an invisible
// exemption: the endpoint, why it is allowed, where it came from, and whether
// the engine can actually inspect the traffic are all stated.
type AutoAllowedEndpoint struct {
	Purpose     EndpointPurpose
	Endpoint    string
	Inspectable bool
	Source      string
}

// DeclaredAllowance is one declared allowance as it appears in a report.
type DeclaredAllowance struct {
	// Endpoint is the canonical host:port/* pattern.
	Endpoint string
	// Transport is the L4 transport the allowance applies to: "tcp", "udp",
	// or "any". An omitted declaration transport is reported as "tcp".
	Transport Transport
	// AllowedIPs lists the canonical CIDR ranges this entry's name may resolve
	// to. It is empty when the declaration left the addresses unconstrained,
	// which the report must state rather than imply a constraint that is not
	// there.
	AllowedIPs []string

	// Binaries lists the absolute executable paths this allowance is scoped to.
	// It is empty when the allowance is not scoped to a binary.
	Binaries []string
	// Enforcement is the declared per-entry enforcement: "enforce" when omitted
	// or declared, "audit" when the allowance only records a match.

	// Methods and Paths are the entry's optional L7 constraint. Both empty is
	// the destination-only behavior; a non-empty list is a declaration the
	// mechanism must inspect to enforce.
	Methods []string
	Paths   []string
	// Enforcement reports whether the L7 constraint is enforced or only
	// audited.

	Enforcement Enforcement
	// InjectedHeaders names the headers the proxy will add; values are never
	// reported.
	InjectedHeaders []string
	// Sources names the declaration layers that contributed this allowance.
	// The values are "daemon" and "agent"; both are present when the effective
	// entry came from both layers. It is empty when the caller did not annotate
	// provenance, which keeps the pure decision-model report independent of
	// project admission.
	Sources []string
}

// DeclaredDenial is one declared refusal as it appears in a report.
type DeclaredDenial struct {
	// Endpoint is the canonical host:port/* pattern.
	Endpoint string
	// Transport is the L4 transport the denial applies to: "tcp", "udp", or
	// "any". An omitted declaration transport is reported as "tcp".
	Transport Transport
	// Binaries lists the absolute executable paths this denial is scoped to. It
	// is empty when the denial is not scoped to a binary.
	Binaries []string
	// Sources names the declaration layers that contributed this denial, using
	// the same values as DeclaredAllowance.Sources.
	Sources []string
}

// NetworkPolicyReport is the auditable account of one sandbox's declared
// network policy. A caller renders it into a capability or audit surface; it
// is derived from the same declaration the decision policy is compiled from, so
// it cannot describe a policy the engine does not have.
type NetworkPolicyReport struct {
	// Declared is false when neither the sandbox nor the daemon declared a
	// policy. In that case the engine is unrestricted and there is no exemption
	// to report.
	Declared bool
	// Restricts reports whether the declaration can refuse a destination: a
	// deny default or at least one denial. An allow default with no denial does
	// not restrict anything.
	Restricts bool
	// Default is the action applied to traffic no entry matches.
	Default Action
	// UDPEnabled reports whether the declaration explicitly enables UDP by
	// declaring at least one udp or any transport entry. Under an allow-all
	// default, a declaration without one keeps UDP refused; under a deny-all
	// default, UDP is denied regardless.
	UDPEnabled bool
	// Allow lists the effective allowances in evaluation order: declared
	// allowances followed by any derived allowances that apply when the policy
	// restricts. It mirrors the compiled allow rules.
	Allow []DeclaredAllowance
	// Deny lists the declared refusals.
	Deny []DeclaredDenial
	// EngineAutoAllowed lists the engine-owned endpoints that the compiled
	// policy allows ahead of every declared entry. It is populated whenever the
	// declaration restricts (an allowlist default or a declared denial), because
	// that is when the compiler emits the engine's own rules; it is empty when
	// nothing restricts and the rules would be no-ops.
	EngineAutoAllowed []AutoAllowedEndpoint
}

// ReportNetworkPolicy returns the auditable account of a declaration. It
// compiles the policy first, so a report that disagrees with the decision
// model is impossible. It is pure and reads no sandbox state.
func ReportNetworkPolicy(declaration *NetworkDeclaration, engine []EngineEndpoint) (NetworkPolicyReport, error) {
	if declaration == nil {
		// Undeclared is not deny (D3): there is no policy to report and no
		// engine exemption in effect.
		return NetworkPolicyReport{Default: Allow}, nil
	}
	if _, err := CompileNetworkPolicy(*declaration, engine); err != nil {
		return NetworkPolicyReport{}, err
	}
	// The compiled policy narrows UDP coverage away from a default-allow
	// declaration that did not opt into UDP; report the same effective entries
	// so the report cannot describe a UDP allowance the policy refuses.
	effective := *declaration
	if effective.Default == Allow && !effective.UDPEnabled() {
		if err := denyUDPInDeclaration(&effective); err != nil {
			return NetworkPolicyReport{}, err
		}
	}
	report := NetworkPolicyReport{
		Declared:   true,
		Restricts:  effective.Restricts(),
		Default:    effective.Default,
		UDPEnabled: effective.UDPEnabled(),
	}
	// The report mirrors the compiled allow rules: declared allowances first,
	// then the derived layer that only applies when the policy restricts. The
	// Sources field stays empty here; admission annotates declaration layers so
	// a pure report does not have to know which consumer reads it.
	for _, entry := range effective.EffectiveAllows() {
		enforcement, err := ParseEnforcement(string(entry.Enforcement))
		if err != nil {
			return NetworkPolicyReport{}, err
		}
		transport, err := ParseTransport(string(entry.Transport))
		if err != nil {
			return NetworkPolicyReport{}, err
		}
		report.Allow = append(report.Allow, DeclaredAllowance{
			Endpoint:   FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol),
			Transport:  transport,
			AllowedIPs: append([]string(nil), entry.AllowedIPs...),

			Binaries: append([]string(nil), entry.Binaries...),

			Methods:         append([]string(nil), entry.L7.Methods...),
			Paths:           append([]string(nil), entry.L7.Paths...),
			Enforcement:     enforcement,
			InjectedHeaders: InjectedHeaderNames(entry.InjectHeaders),
		})
	}
	for _, entry := range effective.Deny {
		transport, err := ParseTransport(string(entry.Transport))
		if err != nil {
			return NetworkPolicyReport{}, err
		}
		report.Deny = append(report.Deny, DeclaredDenial{
			Endpoint:  FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol),
			Transport: transport,
			Binaries:  append([]string(nil), entry.Binaries...),
		})
	}
	if !report.Restricts {
		return report, nil
	}
	// EngineAllowRules collapses endpoints that render to the same pattern, so
	// the report must collapse them the same way: listing two exemptions for
	// one compiled rule would describe an exemption the decision model does not
	// have. The first occurrence wins, matching the compiler.
	seen := make(map[string]struct{}, len(engine))
	for _, endpoint := range engine {
		if err := endpoint.Validate(); err != nil {
			return NetworkPolicyReport{}, err
		}
		pattern := FormatEndpointPattern(endpoint.Endpoint.Host, endpoint.Endpoint.Port, endpoint.Endpoint.Protocol)
		if _, duplicate := seen[pattern]; duplicate {
			continue
		}
		seen[pattern] = struct{}{}
		report.EngineAutoAllowed = append(report.EngineAutoAllowed, AutoAllowedEndpoint{
			Purpose:     endpoint.Purpose,
			Endpoint:    endpoint.Endpoint.Name(),
			Inspectable: endpoint.Endpoint.Protocol.Inspectable(),
			Source:      endpoint.Source,
		})
	}
	slices.SortFunc(report.EngineAutoAllowed, func(a, b AutoAllowedEndpoint) int {
		if a.Purpose != b.Purpose {
			return strings.Compare(string(a.Purpose), string(b.Purpose))
		}
		if a.Endpoint != b.Endpoint {
			return strings.Compare(a.Endpoint, b.Endpoint)
		}
		return strings.Compare(a.Source, b.Source)
	})
	return report, nil
}
