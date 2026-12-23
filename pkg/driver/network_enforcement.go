package driver

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	config "github.com/chaitin/agent-compose/pkg/config"
)

// This file owns the honest strength of sandbox egress enforcement per driver
// and the gate that keeps a declared restricting policy from silently
// degrading to unrestricted egress: it either reports the degradation or, when
// the deployment configures it, refuses the sandbox.
//
// The strength is a driver-local descriptor rather than a pkg/capmatrix type
// because pkg/driver cannot import pkg/capmatrix (pkg/llms imports pkg/driver).
// pkg/capmatrix consumes it through the egress_policy dimension's Mechanism and
// Observed fields, which is the seam SEC-3 wires into the runtime API.

// SandboxEgressStrength is how strongly a driver enforces a declared egress
// policy. It is reported alongside the driver capability facts, never assumed.
type SandboxEgressStrength string

const (
	// SandboxEgressStrengthNone means the driver applies no part of a declared
	// policy; egress stays as open as it is without one.
	SandboxEgressStrengthNone SandboxEgressStrength = "none"
	// SandboxEgressStrengthAllowList means the driver applies default deny plus
	// the ordered allowance list, including the engine-owned endpoints.
	SandboxEgressStrengthAllowList SandboxEgressStrength = "allowlist"
	// SandboxEgressStrengthDenyList means the driver applies an allow default
	// plus the ordered denial list, with the engine-owned endpoints ahead of it.
	SandboxEgressStrengthDenyList SandboxEgressStrength = "denylist"
	// mechanismForwardProxy names the engine-side mediation: the daemon decides
	// every connection in its own forward proxy, so the strength does not come
	// from a driver feature.
	mechanismForwardProxy = "forward_proxy"
)

// SandboxUDPEnforcement describes whether and how a sandbox's egress path
// applies declared UDP constraints. A driver name alone does not determine it:
// the same driver applies UDP differently depending on whether sandbox init
// relays UDP through the daemon proxy (directly or through the independent
// supervisor), or the driver's own network filter maps UDP rules.
type SandboxUDPEnforcement string

const (
	// SandboxUDPUnenforced means the path does not apply declared UDP
	// constraints. A path without the sandbox-init UDP relay — a proxy-only
	// path, or BoxLite without sandbox-init egress enforcement — does not relay
	// UDP, so a declared UDP rule is left unapplied and UDP traffic is not
	// decided by the declaration.
	SandboxUDPUnenforced SandboxUDPEnforcement = ""
	// SandboxUDPProxyRelay means sandbox init relays UDP through the engine's
	// forward proxy, either directly or through the independent sandbox
	// supervisor on the supervisor/no-NIC path. The proxy applies declared UDP
	// and any-transport rules as opaque L4 datagrams. On the supervisor path the
	// relay operation requires a supervisor and daemon pair that supports it and
	// fails closed against an older supervisor.
	SandboxUDPProxyRelay SandboxUDPEnforcement = "proxy_relay"
	// SandboxUDPDriverPolicy means the driver's own network filter maps and
	// applies UDP rules (the Microsandbox SDK network policy).
	SandboxUDPDriverPolicy SandboxUDPEnforcement = "driver_policy"
)

// applies reports whether the path enforces declared UDP rules.
func (u SandboxUDPEnforcement) applies() bool {
	return u == SandboxUDPProxyRelay || u == SandboxUDPDriverPolicy
}

// SandboxUDPEnforcementForPath returns how the selected driver path applies
// declared UDP constraints. Microsandbox maps UDP rules in its own SDK network
// filter. Docker, Kubernetes, and BoxLite relay UDP through the daemon forward
// proxy when the sandbox-init path enforces egress, directly or through the
// independent supervisor; without that relay, declared UDP rules are left
// unenforced and UDP traffic is not decided by the declaration. Every other
// driver leaves UDP unenforced.
func SandboxUDPEnforcementForPath(driver string, initMediated bool) SandboxUDPEnforcement {
	switch resolveRuntimeDriver(driver) {
	case RuntimeDriverMicrosandbox:
		return SandboxUDPDriverPolicy
	case RuntimeDriverDocker, RuntimeDriverK8s, RuntimeDriverBoxlite:
		if !initMediated {
			return SandboxUDPUnenforced
		}
		return SandboxUDPProxyRelay
	default:
		return SandboxUDPUnenforced
	}
}

// SandboxNetworkEnforcement describes one runtime driver's egress enforcement.
type SandboxNetworkEnforcement struct {
	Driver    string
	Strength  SandboxEgressStrength
	Mechanism string
	// AppliesAllowEntries reports whether declared allowances reach the driver.
	AppliesAllowEntries bool
	// AppliesDenyEntries reports whether declared denials reach the driver.
	AppliesDenyEntries bool
	// AppliesEngineEndpoints reports whether the engine-owned endpoints stay
	// reachable when the policy restricts.
	AppliesEngineEndpoints bool
	// AppliesDenyDomains reports whether the declared deny domains reach the
	// driver's DNS resolution path.
	AppliesDenyDomains bool
	// AppliesAllowedAddresses reports whether this mechanism can constrain which
	// addresses a declared name may resolve to. Only a mediator that resolves the
	// destination itself can, so a driver that pushes host patterns to a runtime
	// leaves that part of a declaration unapplied rather than applying it
	// partially without saying so.
	AppliesAllowedAddresses bool
	// AppliesBinaries reports whether this mechanism can scope a declaration to
	// the executable that produced the connection. Only the forward proxy used
	// by the sandbox init process can attribute a connection to a binary.
	AppliesBinaries bool
	// Notes is the human-readable limit of what the driver applies, so a report
	// never presents a partial mechanism as complete.
	Notes string
}

// SandboxNetworkEnforcementFor returns the enforcement declaration for one
// runtime driver. It is pure and never probes a runtime.
func SandboxNetworkEnforcementFor(driver string) SandboxNetworkEnforcement {
	switch resolveRuntimeDriver(driver) {
	case RuntimeDriverMicrosandbox:
		return SandboxNetworkEnforcement{
			Driver:                 RuntimeDriverMicrosandbox,
			Strength:               SandboxEgressStrengthAllowList,
			Mechanism:              mechanismSDKNetworkPolicy,
			AppliesAllowEntries:    true,
			AppliesDenyEntries:     true,
			AppliesEngineEndpoints: true,
			AppliesDenyDomains:     true,
			// The declaration is what the driver asks the SDK to install. A real KVM
			// run confirmed the deny default and the allow rules (a name without an
			// allowance fails to resolve, and an address allowance is refused on
			// every other address and port) and showed a limit the note records: an
			// allowed HTTPS destination did not complete a TLS handshake there, so
			// the engine's proxy is what carries an HTTPS allowance today.
			Notes: "verified on a real KVM run: the SDK NetworkConfig applies the deny egress default and the allow rules (a name without an allowance fails to resolve, and an address allowance is refused on every other address and port), but it matches the name the sandbox asked for and does not constrain which addresses that name may resolve to; its firewall maps each declared transport to a TCP or UDP rule (any expands to separate TCP and UDP rules) and cannot inspect L7 payloads, but UDP rule enforcement was not exercised in that run; an allowed HTTPS destination did not complete a TLS handshake in that run, so the engine's forward proxy is what carries an HTTPS allowance when the sandbox can reach the daemon; the mechanism's own refusals are not recorded by the daemon",
		}
	case RuntimeDriverK8s:
		// A per-sandbox egress NetworkPolicy would deny all egress, including
		// the engine's OWN LLM facade and telemetry endpoints: NetworkPolicy is
		// L3/L4 and cannot express the declared allowances or those endpoints,
		// and the engine cannot even verify that the cluster CNI enforces
		// NetworkPolicy. Applying it would produce a healthy-looking sandbox
		// that can never call its model, so the engine refuses instead.
		return SandboxNetworkEnforcement{
			Driver:                 RuntimeDriverK8s,
			Strength:               SandboxEgressStrengthNone,
			Mechanism:              reasonNotConfigured,
			AppliesAllowEntries:    false,
			AppliesEngineEndpoints: false,
			AppliesDenyDomains:     false,
			Notes:                  "no egress filter is installed by this driver: a per-sandbox egress NetworkPolicy cannot express the declared DNS-named allowances or keep the engine's own LLM facade and telemetry endpoints reachable (NetworkPolicy is L3/L4 and cannot match DNS names), and the engine cannot verify that the cluster CNI would enforce it at all; the engine's forward proxy enforces the declaration instead when the sandbox can reach the daemon",
		}
	case RuntimeDriverDocker:
		// NetworkMode=none is a real outer deny, but it also severs the
		// engine's OWN endpoints: the sandbox reaches the daemon's LLM facade
		// and telemetry over host:port HTTP, and a loopback-only network
		// namespace cannot reach them. Applying it would produce a
		// healthy-looking sandbox that can never call its model, so the engine
		// refuses a declared restriction instead.
		return SandboxNetworkEnforcement{
			Driver:                 RuntimeDriverDocker,
			Strength:               SandboxEgressStrengthNone,
			Mechanism:              reasonNotConfigured,
			AppliesAllowEntries:    false,
			AppliesEngineEndpoints: false,
			AppliesDenyDomains:     false,
			Notes:                  "no egress filter is installed by this driver: NetworkMode=none is a real outer deny but it would also deny the engine's own LLM facade and telemetry endpoints, leaving a healthy-looking sandbox that can never call its model, and the base compose grants neither NET_ADMIN nor root for a per-sandbox netns; the engine's forward proxy enforces the declaration instead when the sandbox can reach the daemon",
		}
	case RuntimeDriverBoxlite:
		return SandboxNetworkEnforcement{
			Driver:                 RuntimeDriverBoxlite,
			Strength:               SandboxEgressStrengthNone,
			Mechanism:              reasonNotConfigured,
			AppliesAllowEntries:    false,
			AppliesEngineEndpoints: false,
			AppliesDenyDomains:     false,
			Notes:                  "the driver sets network_enabled unconditionally and binds neither boxlite_options_add_network_allow nor boxlite_options_set_network_disabled, so a declared deny policy is not applied by the driver until the FFI binding is verified on a real KVM host; the engine's forward proxy enforces the declaration instead when the sandbox can reach the daemon",
		}
	default:
		return SandboxNetworkEnforcement{
			Driver:    resolveRuntimeDriver(driver),
			Strength:  SandboxEgressStrengthNone,
			Mechanism: reasonUnsupported,
			Notes:     "the driver has no egress enforcement surface",
		}
	}
}

// SandboxEgressForwardProxyEnforcement is the enforcement a sandbox gains from
// the engine's own forward proxy rather than from its driver. The decision is
// the engine's and it applies the declared allowances, denials, and
// engine-owned endpoints, so the strength is an allowlist or denylist on every
// driver whose guest reaches the daemon.
//
// On a path that relies only on the proxy environment, a process that ignores it
// dials the internet directly and is not decided. Sandbox init enforcement
// closes that gap for TCP and UDP by redirecting them; UDP is recorded as
// relayed only when the caller's path capability says so.
func SandboxEgressForwardProxyEnforcement(driver string) SandboxNetworkEnforcement {
	return SandboxNetworkEnforcement{
		Driver:                  resolveRuntimeDriver(driver),
		Strength:                SandboxEgressStrengthAllowList,
		Mechanism:               mechanismForwardProxy,
		AppliesAllowEntries:     true,
		AppliesDenyEntries:      true,
		AppliesEngineEndpoints:  true,
		AppliesAllowedAddresses: true,
		AppliesBinaries:         true,
		Notes:                   "the engine's forward proxy decides every connection the sandbox routes through it: the declared allowances and the engine-owned endpoints are applied in the daemon, the guest is given the proxy as its egress path, and a change to the declaration reaches a running sandbox because the policy is read per request; the binary identity used to scope an entry comes from the sandbox init process reading /proc/<pid>/exe, so a connection that does not cross that process carries no executable attribution; on a path that relies only on the proxy environment, a process that ignores it is not decided until transparent capture is in place; UDP is relayed when sandbox init redirects UDP sockets to the proxy, where it is decided as opaque L4 without payload inspection or QUIC man-in-the-middle",
	}
}

// ErrSandboxNetworkEnforcementUnavailable reports a declared restricting
// policy the selected driver cannot enforce. It is returned instead of
// starting a sandbox with unrestricted egress.
var ErrSandboxNetworkEnforcementUnavailable = errors.New("sandbox network enforcement unavailable")

// egressPolicyFacts derives the egress_policy capability declaration from the
// driver's actual enforcement strength, so the capability report can never
// claim more than the driver applies. pkg/capmatrix consumes these facts; the
// strength string travels in Observed because the capability contract has no
// separate strength field.
func egressPolicyFacts(driver string) RuntimeCapabilityDimensionFacts {
	enforcement := SandboxNetworkEnforcementFor(driver)
	facts := RuntimeCapabilityDimensionFacts{
		Dimension:       dimensionEgressPolicy,
		Observed:        fmt.Sprintf("strength=%s; %s", enforcement.Strength, enforcement.Notes),
		DefaultBehavior: "an undeclared network policy is not deny, so egress stays unrestricted (D3); when a sandbox declares default: deny-all or a deny entry the engine auto-allows its own runtime LLM facade and telemetry endpoints as non-overridable engine-side rules; when the sandbox can reach the daemon the engine enforces the declaration itself in its forward proxy, and the driver's own strength above does not apply; on a driver that cannot apply the declaration and a sandbox that cannot reach the proxy, the sandbox reports the declaration as unenforced and runs, unless the deployment sets EGRESS_UNENFORCEABLE_POLICY=refuse, in which case the sandbox is refused instead",
	}
	if enforcement.Strength == SandboxEgressStrengthNone {
		facts.Mechanism = reasonNotConfigured
		return facts
	}
	facts.Enforced = true
	facts.Mechanism = enforcement.Mechanism
	return facts
}

// RequireSandboxNetworkEnforcement applies the configured policy to a sandbox
// that declares restricting egress on a driver that cannot apply any part of
// it. A nil or non-restricting policy returns nil: an undeclared policy keeps
// today's behavior (D3), so this gate never tightens a sandbox that did not ask
// for it.
//
// A restriction the driver cannot deliver must not become an availability
// failure, so the default (warn) starts the sandbox and reports that the
// declaration is unenforced; refuse is opt-in for deployments that require the
// declaration to be real. Either way the sandbox is never presented as
// constrained when it is not.
func RequireSandboxNetworkEnforcement(driver, sandboxID string, policy *SandboxNetworkPolicy, mode config.EgressUnenforceablePolicy) error {
	udp := SandboxUDPEnforcementForPath(driver, false)
	return RequireSandboxNetworkEnforcementOnPath(driver, sandboxID, policy, udp, mode)
}

// RequireSandboxNetworkEnforcementOnPath is RequireSandboxNetworkEnforcement
// with the UDP capability of the sandbox's concrete path. A driver that calls
// the plain function only states what its own filter maps; a caller that knows
// whether sandbox init relay, the supervisor/no-NIC mode, or a proxy-only path
// is in effect passes that answer here so refuse mode refuses declarations the
// path cannot apply instead of silently dropping their UDP rules.
func RequireSandboxNetworkEnforcementOnPath(driver, sandboxID string, policy *SandboxNetworkPolicy, udp SandboxUDPEnforcement, mode config.EgressUnenforceablePolicy) error {
	if policy == nil {
		return nil
	}
	if err := policy.Validate(); err != nil {
		return fmt.Errorf("sandbox network policy: %w", err)
	}
	if !policy.Restricts() {
		return nil
	}
	driverEnforcement := SandboxNetworkEnforcementFor(driver)
	enforcement := driverEnforcement
	if policy.MediatedByForwardProxy {
		// The engine is in the traffic path, so the declaration is enforced
		// whatever the driver provides on its own.
		enforcement = SandboxEgressForwardProxyEnforcement(driver)
	}
	if enforcement.Strength != SandboxEgressStrengthNone {
		// The mechanism applies the declaration, but possibly not every part of
		// it. A part it does not apply is a sandbox running as if the declaration
		// said less than it did, which is the failure this gate exists to prevent.
		//
		// A mediated sandbox can have a driver mechanism that applies the
		// destinations but not allowed_ips. The proxy still applies the address
		// constraint to traffic it sees, but a process that bypasses the proxy is
		// only subject to the driver's narrower rule, so the declaration is not
		// fully enforced. Report that separately from the no-mediation case below:
		// naming the proxy as the mechanism that lacks the addresses would be
		// false, and silently treating the proxy as complete would hide the gap.
		if constrained := policy.AddressConstrainedAllowances(); constrained > 0 && policy.MediatedByForwardProxy &&
			driverEnforcement.Strength != SandboxEgressStrengthNone && !driverEnforcement.AppliesAllowedAddresses {
			return reportUndeclaredEnforcement(mode, sandboxID, enforcement, egressGapPartial,
				fmt.Sprintf("%d declared allowance(s) constrain the addresses a name may resolve to; %s applies them to proxied traffic, but the %s driver mechanism (%s) does not apply allowed_ips to traffic that bypasses the proxy",
					constrained, enforcement.Mechanism, driverEnforcement.Driver, driverEnforcement.Mechanism))
		}
		if constrained := policy.AddressConstrainedAllowances(); constrained > 0 && !enforcement.AppliesAllowedAddresses {
			return reportUndeclaredEnforcement(mode, sandboxID, enforcement, egressGapPartial,
				fmt.Sprintf("%d declared allowance(s) constrain the addresses a name may resolve to, and %s applies the destinations without them", constrained, enforcement.Mechanism))
		}
		if denied := len(policy.Deny); denied > 0 && !enforcement.AppliesDenyEntries {
			return reportUndeclaredEnforcement(mode, sandboxID, enforcement, egressGapPartial,
				fmt.Sprintf("%d declared denial(s) are not applied by %s", denied, enforcement.Mechanism))
		}
		if reason := sandboxUDPGapReason(policy, udp, enforcement.Mechanism); reason != "" {
			return reportUndeclaredEnforcement(mode, sandboxID, enforcement, egressGapPartial, reason)
		}
		// A mediated sandbox can still have its deny domains applied by the
		// driver's own in-guest filter, so the gap exists only when neither
		// mechanism delivers them. No declaration carries deny domains yet, so a
		// project cannot reach this guard today; the admission report in
		// network_policy_report.go reads only the declaration and therefore cannot
		// see them, and has to be extended in the same change that makes them
		// declarable.
		if denied := len(policy.DenyDomains); denied > 0 && !enforcement.AppliesDenyDomains && !driverEnforcement.AppliesDenyDomains {
			return reportUndeclaredEnforcement(mode, sandboxID, enforcement, egressGapPartial,
				fmt.Sprintf("%d declared deny domain(s) are not applied by %s or by the %s driver mechanism (%s)", denied, enforcement.Mechanism, driverEnforcement.Driver, driverEnforcement.Mechanism))
		}
		return nil
	}
	return reportUndeclaredEnforcement(mode, sandboxID, enforcement, egressGapUnrestricted, enforcement.Notes)
}

// sandboxUDPGapReason names the UDP rules or default deny a path cannot apply,
// or returns "" when the path applies UDP or the declaration states nothing
// about UDP. A default-deny declaration with no explicit UDP entries still
// denies UDP, so a path that does not apply UDP leaves that default deny
// unapplied and must report it rather than treating the declaration as fully
// applied.
func sandboxUDPGapReason(policy *SandboxNetworkPolicy, udp SandboxUDPEnforcement, mechanism string) string {
	if udp.applies() {
		return ""
	}
	allowances, denials := countUDPEntries(policy.Allow, policy.Deny)
	reasons := make([]string, 0, 2)
	if total := allowances + denials; total > 0 {
		reasons = append(reasons, fmt.Sprintf("%d declared UDP rule(s) are not applied by %s on this path", total, mechanism))
	}
	if policy.DenyByDefault() {
		reasons = append(reasons, fmt.Sprintf("the default deny over UDP traffic is not applied by %s on this path", mechanism))
	}
	return strings.Join(reasons, "; ")
}

// sandboxInitUDPEnforcement derives the UDP capability of a path that uses
// sandbox init and, when available, the daemon forward proxy. Without init
// enforcement there is no UDP relay. The supervisor/no-NIC mode relays UDP
// through the supervisor to the daemon proxy when the supervisor supports the
// UDP relay operation, and fails closed against an older supervisor.
func sandboxInitUDPEnforcement(daemonConfig *config.Config, vmState VMState) SandboxUDPEnforcement {
	if !sandboxInitEgressRequiresPtrace(daemonConfig) || !SandboxInitEnabledFor(daemonConfig, vmState) {
		return SandboxUDPUnenforced
	}
	return SandboxUDPProxyRelay
}

// egressGap is how much of a declaration the effective mechanism fails to
// apply, so a refusal and a warning state the opening that actually exists
// instead of always claiming the widest one.
type egressGap string

const (
	// egressGapUnrestricted means no part of the declaration is applied and the
	// sandbox would leave with unrestricted egress.
	egressGapUnrestricted egressGap = "unrestricted"
	// egressGapPartial means the mechanism applies the declaration's
	// destinations but not a declared restriction on them, so the resulting
	// egress is narrower than unrestricted even though it is wider than asked.
	egressGapPartial egressGap = "partly applied"
)

// reportUndeclaredEnforcement answers a declaration the effective mechanism does
// not fully apply: refuse when the deployment asked for that, and otherwise
// report the gap and let the sandbox run. Both answers name the same reason, so
// the decision a deployment configured is the decision it can see.
func reportUndeclaredEnforcement(mode config.EgressUnenforceablePolicy, sandboxID string, enforcement SandboxNetworkEnforcement, gap egressGap, reason string) error {
	if mode == config.EgressUnenforceableRefuse {
		return fmt.Errorf("%w: driver %q cannot enforce the declared restricting network policy; refusing to start the sandbox with %s (%s)", ErrSandboxNetworkEnforcementUnavailable, enforcement.Driver, gap, reason)
	}
	slog.Warn("declared network policy is not enforced",
		"sandbox_id", sandboxID,
		"driver", enforcement.Driver,
		"declared_default", "deny-all",
		"egress", string(gap),
		"reason", reason,
	)
	return nil
}
