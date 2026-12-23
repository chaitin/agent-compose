package egress

import (
	"fmt"
	"strings"
)

// AllowEntry is one declared network allowance: a host (which may be a
// label-wise pattern) with a concrete port and protocol.
type AllowEntry struct {
	Host     string
	Port     int
	Protocol Protocol
	// Transport is the L4 transport this allowance covers. An omitted value
	// means TCP. UDP and any entries are L4-only: Methods, Paths, and
	// InjectHeaders require TCP.
	Transport Transport
	// AllowedIPs constrains which addresses a name may resolve to for this
	// allowance to apply. It is empty for an allowance that names an address
	// directly (nothing is resolved) or that deliberately trusts every address
	// a name resolves to. Each entry is a canonical CIDR, as produced by
	// NormalizeAllowedIPs.
	AllowedIPs []string
	// Binaries scopes the allowance to processes whose executable is one of
	// these absolute paths. It is empty when the allowance is not scoped to a
	// binary; that is a different declaration from an entry whose scoped list
	// is empty after validation. An unknown request binary never satisfies a
	// scoped allowance.
	Binaries []string
	// L7 optionally narrows this allowance to HTTP methods and paths. An empty
	// constraint keeps the destination-only behavior.
	L7 L7Constraint
	// InjectHeaders are header templates the proxy adds to allowed HTTP
	// requests. Values must reference environment variables; the guest never
	// sees the resolved values. Injection requires an L7 constraint.
	InjectHeaders map[string]string
	// Enforcement selects how a matched allowance is applied: enforce decides
	// normally, audit records the match and allows the request. The zero value
	// means the global behavior, which is enforce.
	Enforcement Enforcement
}

// DenyEntry is one declared refusal: a host (which may be a label-wise
// pattern), a concrete port, and a protocol. A denial refuses the destination
// itself; it deliberately has no AllowedIPs field, because constraining a
// refusal to selected addresses would make one entry mean two different things.
// Binaries optionally scopes the refusal to processes whose executable is one
// of these absolute paths; an unknown request binary is still refused by a
// binary-scoped denial, so it cannot be bypassed by omitting the attribution.
type DenyEntry struct {
	Host     string
	Port     int
	Protocol Protocol
	// Transport is the L4 transport this refusal covers. An omitted value
	// means TCP.
	Transport Transport
	Binaries  []string
}

// NetworkDeclaration is a declared sandbox outbound network policy. It is the
// declaration layer's representation before compilation; it is not itself a
// decision model, so the only decision representation in the engine remains
// Policy.
type NetworkDeclaration struct {
	// Default is the action applied when neither an engine-owned endpoint nor
	// a declared entry matches. It is only evaluated because a declaration
	// exists: an absent declaration is not default-deny (D3), and is modeled by
	// passing a nil declaration to EffectiveNetworkPolicy.
	//
	// Deny is allowlist mode; Allow is denylist mode. A Deny entry wins over an
	// Allow entry in either mode.
	Default Action
	// Allow are the declared allowances. Order does not change the outcome
	// because every entry allows, but it is preserved so a report can echo the
	// declaration.
	Allow []AllowEntry
	// Deny are the declared refusals. Order does not change the outcome because
	// every entry denies, but it is preserved so a report can echo the
	// declaration.
	Deny []DenyEntry
	// DerivedAllow are exact allowances the engine derives from the agent's own
	// effective declaration (currently its remote MCP servers). They are not
	// user entries: compose cannot declare them, they never participate in
	// daemon-policy layering or its outer-bound validation, and they are emitted
	// after every declared denial and allowance, so an explicit denial still
	// wins and engine-owned endpoints still precede them. They apply only when
	// the declaration restricts; a permissive declaration ignores them. When
	// UDP is refused entirely, a UDP-covering derived entry is narrowed to TCP
	// or dropped like a declared allowance.
	DerivedAllow []AllowEntry
}

// DerivedAllowRuleID is the decision rule ID every engine-derived allowance is
// recorded under, so an audit line distinguishes a derived allowance from a
// user-declared network.allow entry.
const DerivedAllowRuleID = "derived.allow"

// Validate rejects a declaration the engine cannot compile. It exists so a
// later Rego backend receives the same normalized input this pure Go
// evaluation does; validation must not move into the compiler.
func (d NetworkDeclaration) Validate() error {
	if d.Default != Allow && d.Default != Deny {
		return fmt.Errorf("network default must be %q or %q, got %q", Allow, Deny, d.Default)
	}
	for i, entry := range d.Allow {
		if err := validateAllowEntry(entry); err != nil {
			return fmt.Errorf("allow[%d]: %w", i, err)
		}
	}
	for i, entry := range d.DerivedAllow {
		if err := validateAllowEntry(entry); err != nil {
			return fmt.Errorf("derived_allow[%d]: %w", i, err)
		}
		// Derived allowances are engine-side entries that are not checked
		// against the daemon outer bound, so they must name one concrete
		// destination. A pattern or CIDR range could otherwise widen the
		// declaration past the daemon policy.
		host, err := NormalizeHost(entry.Host)
		if err != nil {
			return fmt.Errorf("derived_allow[%d]: %w", i, err)
		}
		if strings.Contains(host, "*") || strings.Contains(host, "/") {
			return fmt.Errorf("derived_allow[%d]: host %q must be an exact host name or IP address", i, host)
		}
	}
	for i, entry := range d.Deny {
		if err := ValidateHostPattern(entry.Host); err != nil {
			return fmt.Errorf("deny[%d]: %w", i, err)
		}
		if err := validatePort(entry.Port); err != nil {
			return fmt.Errorf("deny[%d]: %w", i, err)
		}
		if _, err := ParseProtocol(string(entry.Protocol)); err != nil {
			return fmt.Errorf("deny[%d]: %w", i, err)
		}
		if _, err := ParseTransport(string(entry.Transport)); err != nil {
			return fmt.Errorf("deny[%d]: %w", i, err)
		}
		if _, err := NormalizeBinaries(entry.Binaries); err != nil {
			return fmt.Errorf("deny[%d]: %w", i, err)
		}
	}
	return nil
}

// validateAllowEntry validates the fields shared by a declared and a derived
// allowance. The caller adds the list and index prefix so the error names the
// declaration path the operator must fix.
func validateAllowEntry(entry AllowEntry) error {
	if err := ValidateHostPattern(entry.Host); err != nil {
		return err
	}
	if err := validatePort(entry.Port); err != nil {
		return err
	}
	if _, err := ParseProtocol(string(entry.Protocol)); err != nil {
		return err
	}
	transport, err := ParseTransport(string(entry.Transport))
	if err != nil {
		return err
	}
	if transport != TransportTCP && (len(entry.L7.Methods) > 0 || len(entry.L7.Paths) > 0 || len(entry.InjectHeaders) > 0) {
		return fmt.Errorf("methods, paths, and inject_headers require transport %q, got %q", TransportTCP, transport)
	}
	for _, allowed := range entry.AllowedIPs {
		if _, err := ParseAllowedIP(allowed); err != nil {
			return err
		}
	}
	if _, err := NormalizeBinaries(entry.Binaries); err != nil {
		return err
	}
	l7, err := NormalizeL7Constraint(entry.L7.Methods, entry.L7.Paths)
	if err != nil {
		return err
	}
	injected, err := NormalizeInjectHeaders(entry.InjectHeaders)
	if err != nil {
		return err
	}
	if len(injected) > 0 && l7.Empty() {
		return fmt.Errorf("injected headers require methods or paths, because an opaque L4 tunnel cannot carry them")
	}
	if _, err := ParseEnforcement(string(entry.Enforcement)); err != nil {
		return err
	}
	return nil
}

// Restricts reports whether the declaration refuses any destination. It is true
// for allowlist mode (default deny) and for any declared denial, but false for a
// declaration whose default is allow and whose Deny list is empty: such a
// declaration cannot narrow egress.
func (d NetworkDeclaration) Restricts() bool {
	return d.Default == Deny || len(d.Deny) > 0
}

// EffectiveAllows returns the allowance entries the declaration compiles in
// evaluation order: declared allowances followed by derived allowances not
// already named by a declared allowance. Derived allowances are included only
// when the declaration restricts; a permissive declaration has no use for them.
func (d NetworkDeclaration) EffectiveAllows() []AllowEntry {
	allows := cloneAllowEntries(d.Allow)
	return append(allows, d.derivedAllowEntries()...)
}

// derivedAllowEntries returns the derived allowances that add a destination no
// declared allowance already names. Only a restricting declaration acts on them.
func (d NetworkDeclaration) derivedAllowEntries() []AllowEntry {
	if !d.Restricts() || len(d.DerivedAllow) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(d.Allow)+len(d.DerivedAllow))
	for _, entry := range d.Allow {
		seen[allowEntryEndpointKey(entry)] = struct{}{}
	}
	derived := make([]AllowEntry, 0, len(d.DerivedAllow))
	for _, entry := range d.DerivedAllow {
		key := allowEntryEndpointKey(entry)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		derived = append(derived, cloneAllowEntry(entry))
	}
	return derived
}

// allowEntryEndpointKey is the canonical endpoint key used to decide whether a
// derived allowance duplicates a declared one. An invalid entry falls back to
// its raw pattern; validation rejects it before it reaches a decision.
func allowEntryEndpointKey(entry AllowEntry) string {
	endpoint, err := NewEndpoint(entry.Host, entry.Port, entry.Protocol)
	if err != nil {
		return FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol) + "/" + normalizedAllowTransport(entry.Transport)
	}
	return endpoint.Name() + "/" + normalizedAllowTransport(entry.Transport)
}

// normalizedAllowTransport returns the transport a matching rule carries. An
// omitted transport is the TCP default, so an allowance declared without one
// and an explicit TCP allowance name the same entry.
func normalizedAllowTransport(transport Transport) string {
	parsed, err := ParseTransport(string(transport))
	if err != nil {
		return string(transport)
	}
	return string(parsed)
}

// UDPEnabled reports whether the declaration explicitly enables UDP by naming
// a udp or any transport on at least one allowance or denial. A default
// allow-all declaration without such an entry keeps UDP refused; a default
// deny-all declaration denies UDP regardless, while explicit UDP allowances can
// permit it.
func (d NetworkDeclaration) UDPEnabled() bool {
	return UDPEnabled(d.Allow, d.Deny)
}

const (
	// udpNotEnabledRuleID names the implicit denial compiled under a default
	// allow-all declaration that declares no udp or any transport entry. It
	// keeps UDP refused as it was before UDP forwarding existed, while an
	// explicit udp or any entry opts UDP in.
	udpNotEnabledRuleID = "network.udp-not-enabled"
	// udpNotEnabledDenialReason explains that implicit denial in decision
	// records.
	udpNotEnabledDenialReason = "the declaration does not explicitly enable UDP: under the allow-all default, declare a udp or any transport entry to forward UDP"
)

// CompileNetworkPolicy compiles a declared network policy into the single
// egress decision model. Engine-owned endpoints are emitted first whenever the
// declaration restricts, so no declared denial or allowance can shadow them and
// a permissive declaration is not misreported as relying on them.
// Derived allowances are emitted after every declared denial and allowance, so
// an explicit denial still wins; they are emitted only when the declaration
// restricts.
//
// This is the documented seam for a future Rego backend: a Rego compiler
// produces the same Policy from the same validated NetworkDeclaration, so no
// caller and no decision record has to change.
func CompileNetworkPolicy(declaration NetworkDeclaration, engine []EngineEndpoint) (Policy, error) {
	if err := declaration.Validate(); err != nil {
		return Policy{}, err
	}
	udpEnabled := declaration.UDPEnabled()
	if declaration.Default == Allow && !udpEnabled {
		// A default-allow declaration that never names a udp or any transport
		// entry refuses UDP entirely. Engine-derived allowances are not user
		// entries and are not counted by UDPEnabled, so narrow or drop any UDP
		// coverage they carry before it can shadow the implicit refusal.
		if err := denyUDPInDeclaration(&declaration); err != nil {
			return Policy{}, err
		}
	}
	rules := make([]Rule, 0, len(engine)+len(declaration.Allow)+len(declaration.DerivedAllow)+len(declaration.Deny))
	if declaration.Restricts() {
		// Engine-owned endpoints precede every declared rule, including a
		// denial: a project must not be able to cut off the facade or telemetry
		// endpoint the sandbox itself needs, whether the restriction comes from
		// a deny default or from a denylist entry.
		engineRules, err := EngineAllowRules(engine)
		if err != nil {
			return Policy{}, err
		}
		rules = append(rules, engineRules...)
	}
	// Denials precede allowances, so a denial wins over an allowance that
	// matches the same destination in either mode.
	for _, entry := range declaration.Deny {
		binaries, err := NormalizeBinaries(entry.Binaries)
		if err != nil {
			return Policy{}, fmt.Errorf("deny entry %q port %d: %w", entry.Host, entry.Port, err)
		}
		transport, err := ParseTransport(string(entry.Transport))
		if err != nil {
			return Policy{}, fmt.Errorf("deny entry %q port %d: %w", entry.Host, entry.Port, err)
		}
		rules = append(rules, Rule{
			ID:        "network.deny",
			Match:     MatchEndpoint,
			Names:     []string{FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol)},
			Action:    Deny,
			Binaries:  binaries,
			Transport: transport,
		})
	}
	for _, entry := range declaration.Allow {
		rule, err := compileAllowRule("network.allow", "allow", entry)
		if err != nil {
			return Policy{}, err
		}
		rules = append(rules, rule)
	}
	for _, entry := range declaration.derivedAllowEntries() {
		rule, err := compileAllowRule(DerivedAllowRuleID, "derived", entry)
		if err != nil {
			return Policy{}, err
		}
		rules = append(rules, rule)
	}
	if declaration.Default == Allow && !udpEnabled {
		// UDP forwarding is newer than declarations that omit transport, and an
		// allow-all declaration that never mentioned UDP must not start
		// admitting relayed UDP merely because the relay exists. Compile the
		// refusal into the policy itself so the proxy, the driver decision
		// helper, and decision records all see the same rule and rule ID. A
		// default deny-all already denies UDP by its default, and a declaration
		// that names any udp or any transport is an explicit opt-in.
		rules = append(rules, Rule{
			ID:        udpNotEnabledRuleID,
			Match:     MatchEndpoint,
			Action:    Deny,
			Transport: TransportUDP,
			Reason:    udpNotEnabledDenialReason,
		})
	}
	return buildPolicy(declaration.Default, rules, udpEnabled), nil
}

// compileAllowRule renders one declared or derived allowance as a rule so the
// two layers share canonicalization and validation. Only the rule ID and the
// error label differ.
func compileAllowRule(ruleID, label string, entry AllowEntry) (Rule, error) {
	allowed, err := canonicalAllowedIPs(entry.AllowedIPs)
	if err != nil {
		return Rule{}, fmt.Errorf("%s entry %q port %d: %w", label, entry.Host, entry.Port, err)
	}
	binaries, err := NormalizeBinaries(entry.Binaries)
	if err != nil {
		return Rule{}, fmt.Errorf("%s entry %q port %d: %w", label, entry.Host, entry.Port, err)
	}
	l7, err := NormalizeL7Constraint(entry.L7.Methods, entry.L7.Paths)
	if err != nil {
		return Rule{}, fmt.Errorf("%s entry %q port %d: %w", label, entry.Host, entry.Port, err)
	}
	injected, err := NormalizeInjectHeaders(entry.InjectHeaders)
	if err != nil {
		return Rule{}, fmt.Errorf("%s entry %q port %d: %w", label, entry.Host, entry.Port, err)
	}
	if len(injected) > 0 && l7.Empty() {
		return Rule{}, fmt.Errorf("%s entry %q port %d: injected headers require methods or paths", label, entry.Host, entry.Port)
	}
	enforcement, err := ParseEnforcement(string(entry.Enforcement))
	if err != nil {
		return Rule{}, fmt.Errorf("%s entry %q port %d: %w", label, entry.Host, entry.Port, err)
	}
	transport, err := ParseTransport(string(entry.Transport))
	if err != nil {
		return Rule{}, fmt.Errorf("%s entry %q port %d: %w", label, entry.Host, entry.Port, err)
	}
	return Rule{
		ID:            ruleID,
		Match:         MatchEndpoint,
		Names:         []string{FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol)},
		Action:        Allow,
		Transport:     transport,
		AllowedIPs:    allowed,
		Binaries:      binaries,
		L7:            l7,
		InjectHeaders: injected,
		Enforcement:   enforcement,
	}, nil
}

// canonicalAllowedIPs returns address constraints in the canonical CIDR form
// the rule matches with. Validate accepts the shorthand a declaration may use
// (a bare address, an unmasked prefix), so compiling the raw strings would
// store an entry whose decision-time parse never matches and would enforce a
// narrower allowance than the declaration asked for.
func canonicalAllowedIPs(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	canonical := make([]string, 0, len(values))
	for _, value := range values {
		prefix, err := ParseAllowedIP(value)
		if err != nil {
			return nil, err
		}
		canonical = append(canonical, prefix)
	}
	return canonical, nil
}

// EffectiveNetworkPolicy returns the policy that governs one sandbox. A nil
// declaration returns a pass-through policy, which is byte-for-byte the
// behavior the engine had before the declaration existed: undeclared is not
// deny (D3). Default-deny applies only because a declaration asked for it.
func EffectiveNetworkPolicy(declaration *NetworkDeclaration, engine []EngineEndpoint) (Policy, error) {
	if declaration == nil {
		return NewPolicy(Allow), nil
	}
	return CompileNetworkPolicy(*declaration, engine)
}

// NetworkRequest describes one attempt to reach one network endpoint as an
// egress request, so a caller records and decides it through the same entry
// point as every other mediated path.
func NetworkRequest(consumer string, endpoint Endpoint) Request {
	return Request{
		Consumer:  consumer,
		Kind:      KindNetworkEndpoint,
		Name:      endpoint.Name(),
		Transport: TransportForProtocol(endpoint.Protocol),
	}
}
