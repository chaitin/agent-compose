package proxy

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
	"github.com/chaitin/agent-compose/pkg/llms"
)

// EgressProxyAuthorizer resolves the sandbox a proxy credential belongs to. It
// receives the sandbox name the caller claimed so an implementation can verify
// the credential against that identity rather than trusting either half alone. A
// credential that names no sandbox (unknown, revoked, expired, malformed) is an
// error: the proxy never decides for an unidentified caller.
type EgressProxyAuthorizer interface {
	AuthorizeEgressProxy(ctx context.Context, claimedSandboxID, credential string) (sandboxID string, err error)
}

// EgressProxyPolicySource returns the egress policy that currently governs one
// sandbox. The proxy reads it per request rather than caching it for the life
// of a tunnel, which is what makes a policy change take effect on a sandbox
// that is already running.
type EgressProxyPolicySource interface {
	EgressProxyPolicy(ctx context.Context, sandboxID string) (egress.Policy, error)
}

// EgressProxySessionPolicySource is the optional per-run hook: when a caller
// supplies it, the proxy asks for a policy scoped to the sandbox-init session
// instead of the sandbox-wide policy. A source that has no per-session policy
// returns the sandbox policy unchanged, so implementing this interface does not
// change behavior until a deployment actually stores per-run policies.
type EgressProxySessionPolicySource interface {
	EgressProxyPolicyForSession(ctx context.Context, sandboxID, sessionID, marker string) (egress.Policy, error)
}

// EgressProxyRecorder receives one account of every decision. It is optional: a
// composition without one still enforces, it just does not persist the record.
type EgressProxyRecorder interface {
	RecordEgressDecision(ctx context.Context, record egress.Record)
}

// EgressProxyOptions configures an EgressProxy. Authorizer and Policies are
// required; the remaining fields have production defaults.
type EgressProxyOptions struct {
	Authorizer      EgressProxyAuthorizer
	Policies        EgressProxyPolicySource
	SessionPolicies EgressProxySessionPolicySource
	Recorder        EgressProxyRecorder
	Logger          *slog.Logger
	// LookupIP resolves the destination of a request. It defaults to the
	// process resolver; a test injects one so a decision never depends on real
	// name resolution.
	LookupIP func(ctx context.Context, host string) ([]net.IP, error)
	// DialTimeout bounds the connection this proxy opens on the sandbox's
	// behalf. Zero uses DefaultEgressDialTimeout.
	DialTimeout time.Duration
	// UDPIdleTimeout bounds how long a UDP tunnel may carry no datagram in
	// either direction before the proxy closes it. Zero uses
	// DefaultEgressUDPIdleTimeout.
	UDPIdleTimeout time.Duration
	// UDPMaxTunnelsPerSandbox bounds how many UDP tunnels one sandbox may hold
	// active at once. Zero or negative uses DefaultEgressUDPMaxTunnelsPerSandbox.
	// An over-limit CONNECT is refused with 429 and recorded as a deny under
	// EgressRuleUDPTunnelLimit.
	UDPMaxTunnelsPerSandbox int
	// UDPDatagramRate and UDPDatagramBurst bound the datagrams one UDP tunnel
	// may relay in both directions combined: UDPDatagramRate is the sustained
	// rate per second and UDPDatagramBurst is the token-bucket size. Zero or
	// negative uses DefaultEgressUDPDatagramRate or
	// DefaultEgressUDPDatagramBurst. Over-budget datagrams are dropped without
	// closing the tunnel.
	UDPDatagramRate  int
	UDPDatagramBurst int
	// UDPByteRate and UDPByteBurst bound the payload bytes one UDP tunnel may
	// relay in both directions combined, in bytes per second and token-bucket
	// size. Zero or negative uses DefaultEgressUDPByteRate or
	// DefaultEgressUDPByteBurst. A datagram larger than UDPByteBurst can never
	// pass, so keep the burst above the 65507-byte maximum datagram.
	UDPByteRate  int64
	UDPByteBurst int64
	// Dial opens the upstream connection. It is nil in production, where the
	// proxy uses its own dialer; a test injects one to exercise the decision
	// and forwarding paths without reaching a real network.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	// TLSMITM enables L7 TLS termination for an HTTPS allowance that declares
	// methods or paths. It is opt-in: with it off, such an allowance fails
	// closed rather than being forwarded uninspected.
	TLSMITM bool
	// CACertificatePEM and CAKeyPEM are the CA the proxy signs leaves with. When
	// both are empty and TLSMITM is true, the proxy generates an ephemeral CA.
	CACertificatePEM []byte
	CAKeyPEM         []byte
	// UpstreamTLSConfig is the base TLS configuration for the connection the
	// proxy opens to the real upstream after intercepting. Nil uses the system
	// roots. A test supplies a pool that trusts its local upstream certificate.
	UpstreamTLSConfig *tls.Config
}

// DefaultEgressDialTimeout bounds how long the proxy waits for an upstream
// connection it opened for a sandbox.
const DefaultEgressDialTimeout = 30 * time.Second

// DefaultEgressUDPIdleTimeout bounds how long a UDP tunnel may carry no
// datagram in either direction before the proxy closes both sides. Sandbox
// init also bounds idle UDP flows; this daemon-side bound prevents an abandoned
// tunnel from pinning a daemon connection and its relay goroutines.
const DefaultEgressUDPIdleTimeout = 2 * time.Minute

// Engine-owned rule IDs. They are stable so a decision record names the rule
// that produced it, and a deny reason never depends on a project's wording.
const (
	// EgressRuleBlockedAddress denies a destination that resolves to an
	// address the engine never forwards to, whatever the policy says. It is
	// what keeps the proxy from becoming a new way to reach the daemon's own
	// loopback services or a cloud metadata endpoint.
	EgressRuleBlockedAddress = "engine.blocked-address"
	// EgressRulePolicyUnavailable denies when the sandbox's policy cannot be
	// read. An unreadable declaration is not an absent one, so the proxy denies
	// rather than forwarding on a policy it could not evaluate.
	EgressRulePolicyUnavailable = "engine.policy-unavailable"
	// EgressRuleUnresolvedAddress denies when the destination does not resolve.
	EgressRuleUnresolvedAddress = "engine.unresolved-address"
	// EgressRuleBlockedPort denies a control-plane port the engine never
	// forwards to, whatever the policy says. A sandbox that could reach a
	// cluster's etcd or kubelet through the proxy would have a path to the
	// credentials and the workloads of the platform hosting it, so the
	// declaration cannot buy that path back.
	EgressRuleBlockedPort = "engine.blocked-port"
	// EgressRuleCredentialUnavailable denies an allowed L7 request whose
	// injected credential could not be resolved from the daemon environment.
	EgressRuleCredentialUnavailable = "engine.credential-unavailable"
	// EgressRuleL7Unavailable denies an HTTPS allowance that declares methods or
	// paths when the proxy cannot inspect the request. A declaration that asked
	// for L7 enforcement is not silently downgraded to a destination-only
	// allowance: either the deployment opts into TLS interception (and the guest
	// trusts the CA) or the connection is refused.
	EgressRuleL7Unavailable = "engine.l7-inspection-unavailable"
	// EgressRuleUDPTunnelLimit refuses a UDP tunnel when the sandbox already
	// holds the daemon's maximum active UDP tunnels. It is an engine resource
	// limit, recorded as a deny even when the declared policy allows the
	// destination, and answered with 429 so the client can retry after a tunnel
	// ends.
	EgressRuleUDPTunnelLimit = "engine.udp-tunnel-limit"
)

// blockedEnginePorts is the set of control-plane ports the proxy refuses
// unconditionally, with the reason recorded in the decision. They are named by
// role rather than by address because the address is often dynamic, which is
// exactly why an allow list cannot be trusted to exclude them.
var blockedEnginePorts = map[int]string{
	2379:  "etcd client",
	2380:  "etcd peer",
	6443:  "Kubernetes API server",
	10250: "kubelet API",
	10255: "kubelet read-only API",
}

// EgressProxy is the daemon-side forward proxy a sandbox's outbound traffic
// passes through. It authenticates the sandbox, decides the destination against
// that sandbox's current policy, and only then opens the connection, so the
// declared policy is enforced by the engine instead of by a driver feature.
//
// It is an HTTP forward proxy: it accepts absolute-form requests and CONNECT
// tunnels. It is not an open proxy — a request without a sandbox credential is
// answered 407 and never decided.
type EgressProxy struct {
	managementPort    int
	authorizer        EgressProxyAuthorizer
	policies          EgressProxyPolicySource
	sessionPolicies   EgressProxySessionPolicySource
	recorder          EgressProxyRecorder
	logger            *slog.Logger
	lookupIP          func(ctx context.Context, host string) ([]net.IP, error)
	dial              func(ctx context.Context, network, address string) (net.Conn, error)
	dialTimeout       time.Duration
	udpIdleTimeout    time.Duration
	udpLimits         udpRateLimits
	udpTunnels        *udpTunnelTable
	udpNow            func() time.Time
	mitm              *egressMITMCA
	upstreamTLSConfig *tls.Config
}

// NewEgressProxy validates the required dependencies and returns the proxy.
func NewEgressProxy(options EgressProxyOptions) (*EgressProxy, error) {
	if options.Authorizer == nil {
		return nil, errors.New("egress proxy requires an authorizer")
	}
	if options.Policies == nil {
		return nil, errors.New("egress proxy requires a policy source")
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}
	lookupIP := options.LookupIP
	if lookupIP == nil {
		lookupIP = lookupHostAddresses
	}
	dialTimeout := options.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultEgressDialTimeout
	}
	udpIdleTimeout := options.UDPIdleTimeout
	if udpIdleTimeout <= 0 {
		udpIdleTimeout = DefaultEgressUDPIdleTimeout
	}
	dial := options.Dial
	if dial == nil {
		dialer := &net.Dialer{Timeout: dialTimeout}
		dial = dialer.DialContext
	}
	udpLimits, udpMaxTunnels := normalizeUDPRateLimits(options)
	proxy := &EgressProxy{
		authorizer:        options.Authorizer,
		policies:          options.Policies,
		sessionPolicies:   options.SessionPolicies,
		recorder:          options.Recorder,
		logger:            logger,
		lookupIP:          lookupIP,
		dial:              dial,
		dialTimeout:       dialTimeout,
		udpIdleTimeout:    udpIdleTimeout,
		udpLimits:         udpLimits,
		udpTunnels:        newUDPTunnelTable(udpMaxTunnels),
		udpNow:            time.Now,
		upstreamTLSConfig: options.UpstreamTLSConfig,
	}
	if options.TLSMITM {
		mitm, err := newEgressMITMCA(options.CACertificatePEM, options.CAKeyPEM)
		if err != nil {
			return nil, fmt.Errorf("configure the egress L7 TLS authority: %w", err)
		}
		proxy.mitm = mitm
		logger.Info("egress L7 TLS interception enabled")
	}
	return proxy, nil
}

// WithManagementPort returns a listener-local copy. Block the management port
// regardless of the hostname or address used to reach the daemon.
func (p EgressProxy) WithManagementPort(port int) *EgressProxy {
	p.managementPort = port
	return &p
}

func (p *EgressProxy) blockedPortRole(port int, transport egress.Transport) string {
	if transport != egress.TransportUDP && port == p.managementPort {
		return "daemon management"
	}
	return blockedEnginePorts[port]
}

// egressDestination is the destination a proxied request asked for, before it
// is resolved or decided.
type egressDestination struct {
	host     string
	port     int
	protocol egress.Protocol
}

// ServeHTTP implements the forward-proxy surface. Every decision it makes —
// including a refusal that comes from the engine rather than from the declared
// policy — is accounted for through the recorder, because a blocked attempt is
// exactly what an operator needs to see.
func (p *EgressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sandboxID, ok := p.authenticate(w, r)
	if !ok {
		return
	}
	identity, err := egressIdentityFromRequest(r, sandboxID)
	if err != nil {
		http.Error(w, "agent-compose egress proxy: "+err.Error(), http.StatusForbidden)
		return
	}
	transport, err := egressTransportFromRequest(r)
	if err != nil {
		http.Error(w, "agent-compose egress proxy: "+err.Error(), http.StatusBadRequest)
		return
	}
	destination, err := egressDestinationFromRequest(r)
	if err != nil {
		http.Error(w, "agent-compose egress proxy: "+err.Error(), http.StatusBadRequest)
		return
	}
	// A UDP negotiation selects UDP explicitly: the destination port must not
	// infer HTTP or HTTPS for a transport the proxy decides as an L4 endpoint.
	if transport == egress.TransportUDP {
		destination.protocol = egress.ProtocolUDP
	}
	endpoint, err := egress.NewEndpoint(destination.host, destination.port, destination.protocol)
	if err != nil {
		http.Error(w, "agent-compose egress proxy: "+err.Error(), http.StatusBadRequest)
		return
	}
	request := egress.NetworkRequest(sandboxID, endpoint)
	request.SessionID = identity.SessionID
	request.Marker = identity.Marker
	request.ProcessID = identity.ProcessID
	request.Binary = identity.Binary
	applyEgressRequestLayer(&request, r)
	if transport == egress.TransportUDP {
		// UDP is an L4-only decision: no method or path is observed, no L7
		// constraint is deferred, and no header can be injected into a
		// datagram. The request still carries the transport that was negotiated
		// so transport-scoped rules decide it.
		request.Transport = egress.TransportUDP
		request.Layer = egress.LayerL4
		request.Method = ""
		request.Path = ""
		request.DeferL7 = false
	} else {
		// An HTTPS allowance that declares methods or paths can only be decided
		// after the request line is visible. When interception is enabled, the
		// CONNECT itself is decided with the L7 check deferred to the terminated
		// requests; when it is not, the deferral is absent and such an allowance does
		// not match the tunnel, so the declaration fails closed.
		request.DeferL7 = r.Method == http.MethodConnect && (destination.protocol != egress.ProtocolHTTPS || p.mitm != nil)
	}

	policy, err := p.egressPolicy(r.Context(), sandboxID, identity)
	if err != nil {
		// The policy could not be read, so nothing may be forwarded: an
		// unreadable declaration is not an absent one.
		p.deny(w, r, egressDenial{sandboxID: sandboxID, destination: destination, request: request, result: egress.Result{
			Action: egress.Deny,
			RuleID: EgressRulePolicyUnavailable,
			Reason: "the sandbox network policy could not be read",
		}})
		p.logger.WarnContext(r.Context(), "egress proxy denied a request because the sandbox policy is unavailable",
			"sandbox_id", sandboxID, "host", destination.host, "port", destination.port, "error", err)
		return
	}

	addresses, err := p.resolve(r.Context(), destination.host)
	if err != nil {
		reason := "the destination name did not resolve"
		rule := EgressRuleUnresolvedAddress
		p.deny(w, r, egressDenial{sandboxID: sandboxID, destination: destination, request: request, result: egress.Result{
			Action:     egress.Deny,
			RuleID:     rule,
			Reason:     reason,
			Generation: policy.Generation(),
		}})
		p.logger.WarnContext(r.Context(), "egress proxy could not resolve a destination",
			"sandbox_id", sandboxID, "host", destination.host, "error", err)
		return
	}
	if role := p.blockedPortRole(destination.port, transport); role != "" {
		p.deny(w, r, egressDenial{sandboxID: sandboxID, destination: destination, request: request, result: egress.Result{
			Action:     egress.Deny,
			RuleID:     EgressRuleBlockedPort,
			Reason:     fmt.Sprintf("port %d is the %s control-plane port, which the engine never forwards to", destination.port, role),
			Generation: policy.Generation(),
		}})
		return
	}
	if blocked := firstBlockedAddress(addresses); blocked != nil {
		p.deny(w, r, egressDenial{sandboxID: sandboxID, destination: destination, request: request, result: egress.Result{
			Action:     egress.Deny,
			RuleID:     EgressRuleBlockedAddress,
			Reason:     fmt.Sprintf("the destination resolves to %s, an address the engine never forwards to", blocked),
			Generation: policy.Generation(),
		}})
		return
	}

	// The addresses are the ones the rule constrains and the ones the proxy will
	// dial, so the decision and the connection cannot disagree about either.
	request.ResolvedIPs = make([]string, 0, len(addresses))
	for _, address := range addresses {
		request.ResolvedIPs = append(request.ResolvedIPs, address.String())
	}
	result := egress.Decide(policy, request)
	if !result.Allowed() {
		if p.l7InspectionUnavailable(policy, request, destination) {
			p.deny(w, r, egressDenial{sandboxID: sandboxID, destination: destination, request: request, result: egress.Result{
				Action:     egress.Deny,
				RuleID:     EgressRuleL7Unavailable,
				Reason:     "the allowance declares L7 methods or paths, but TLS interception is not enabled for this destination; enable EGRESS_L7_TLS_MITM and give the sandbox the CA to trust, or remove the L7 constraint",
				Generation: policy.Generation(),
			}})
			p.logger.WarnContext(r.Context(), "egress proxy denied an L7-constrained HTTPS destination because TLS interception is unavailable",
				"sandbox_id", sandboxID, "host", destination.host, "port", destination.port)
			return
		}
		p.deny(w, r, egressDenial{sandboxID: sandboxID, destination: destination, request: request, result: result})
		return
	}
	// The UDP tunnel carries opaque datagrams, so no header can be injected and
	// a matched rule's templates are deliberately not resolved.
	var injected map[string]string
	if transport != egress.TransportUDP {
		var injectErr error
		injected, injectErr = expandEgressInjectedHeaders(result.InjectHeaders)
		if injectErr != nil {
			denial := egress.Result{
				Action:     egress.Deny,
				RuleID:     EgressRuleCredentialUnavailable,
				Reason:     injectErr.Error(),
				Generation: result.Generation,
			}
			p.deny(w, r, egressDenial{sandboxID: sandboxID, destination: destination, request: request, result: denial})
			return
		}
	}
	if transport == egress.TransportUDP {
		// A UDP tunnel holds daemon resources until it ends, so the daemon
		// bounds the active tunnels per sandbox itself instead of trusting
		// sandbox-init. Admission runs only after the policy allows the
		// tunnel, and the deferred release returns the slot on every exit.
		release, admitted := p.admitUDPTunnel(w, r, udpTunnelAdmission{
			sandboxID: sandboxID, destination: destination, request: request, policy: policy,
		})
		if !admitted {
			return
		}
		defer release()
	}
	p.recordAllowed(r, destination, request, result)
	target := addresses[0]
	if result.L7Deferred {
		if err := p.forwardL7(w, r, sandboxID, identity, destination, target); err != nil {
			p.logger.WarnContext(r.Context(), "egress proxy L7 TLS forward failed",
				"sandbox_id", sandboxID, "host", destination.host, "port", destination.port,
				"address", target.String(), "rule", result.RuleID, "error", err)
		}
		return
	}
	if err := p.forward(w, r, sandboxID, destination, target, injected, request, result); err != nil {
		p.logger.WarnContext(r.Context(), "egress proxy forward failed",
			"sandbox_id", sandboxID, "host", destination.host, "port", destination.port,
			"address", target.String(), "rule", result.RuleID, "error", err)
	}
}

// recordAllowed records an allowed egress decision and, when the matched
// allowance is in audit mode, logs that the request was only observed. A
// WebSocket upgrade records its status when the upgrade finishes instead, and
// a UDP tunnel records its allowed decision once when it is set up.
func (p *EgressProxy) recordAllowed(r *http.Request, destination egressDestination, request egress.Request, result egress.Result) {
	if request.Transport == egress.TransportUDP || !isWebSocketUpgrade(r) {
		p.record(r.Context(), request, result, http.StatusOK)
	}
	if result.Audit {
		// The decision is an observation, not an enforcement: the request is
		// still forwarded, and the record and log both state the distinct
		// reason so an audit allowance cannot be mistaken for an enforced one.
		p.logger.InfoContext(r.Context(), "egress proxy allowed a request in audit mode",
			"sandbox_id", request.Consumer, "host", destination.host, "port", destination.port,
			"protocol", string(destination.protocol), "rule", result.RuleID, "reason", result.Reason)
	}
}

// applyEgressRequestLayer records how much of the request the proxy observed. A
// CONNECT is an L4 decision; an absolute-form request carries its method and
// path, so it is decided at L7 even when the policy has no L7 constraint. Path
// is the escaped path without the query string, which is what the policy
// matches.
func applyEgressRequestLayer(request *egress.Request, r *http.Request) {
	if r.Method == http.MethodConnect {
		request.Layer = egress.LayerL4
		return
	}
	request.Layer = egress.LayerL7
	request.Method = r.Method
	request.Path = egressRequestPath(r)
}

func egressRequestPath(r *http.Request) string {
	if r.URL == nil {
		return "/"
	}
	if path := r.URL.EscapedPath(); path != "" {
		return path
	}
	return "/"
}

// l7InspectionUnavailable reports whether the denial is only because the
// allowance's L7 constraint could not be evaluated. It decides the same request
// again with the check deferred: if that would have allowed it through an
// L7-constrained rule, the refusal is the engine's missing interception rather
// than the declaration's destination rule, and it is named as such.
func (p *EgressProxy) l7InspectionUnavailable(policy egress.Policy, request egress.Request, destination egressDestination) bool {
	if p.mitm != nil || request.Layer != egress.LayerL4 || destination.protocol != egress.ProtocolHTTPS {
		return false
	}
	deferred := request
	deferred.DeferL7 = true
	candidate := egress.Decide(policy, deferred)
	return candidate.Allowed() && candidate.L7Deferred
}

// egressIdentity is the sandbox-init attribution carried on a mediated
// CONNECT. It is advisory: only the sandbox header is checked, because the
// credential already authenticated the caller provides the authorization. The
// session, marker, pid, and binary are attribution data, but the binary is
// validated strictly because a policy may scope an allowance or denial to it.
type egressIdentity struct {
	SessionID string
	Marker    string
	ProcessID int
	Binary    string
}

const egressIdentityHeaderLimit = 256

func egressIdentityFromRequest(r *http.Request, sandboxID string) (egressIdentity, error) {
	claimed := strings.TrimSpace(r.Header.Get(egress.IdentityHeaderSandbox))
	if claimed != "" && claimed != sandboxID {
		return egressIdentity{}, errors.New("the sandbox identity header disagrees with the proxy credential")
	}
	identity := egressIdentity{
		SessionID: truncateIdentity(r.Header.Get(egress.IdentityHeaderSession)),
		Marker:    truncateIdentity(r.Header.Get(egress.IdentityHeaderMarker)),
	}
	if raw := strings.TrimSpace(r.Header.Get(egress.IdentityHeaderPID)); raw != "" {
		processID, err := strconv.Atoi(raw)
		if err != nil || processID <= 0 {
			return egressIdentity{}, errors.New("the process identity header is not a positive integer")
		}
		identity.ProcessID = processID
	}
	binary, err := egressBinaryFromHeader(r.Header.Get(egress.IdentityHeaderBinary))
	if err != nil {
		return egressIdentity{}, err
	}
	identity.Binary = binary
	return identity, nil
}

// egressBinaryFromHeader decodes the sandbox-init executable attribution. The
// header is base64 so an arbitrary executable path cannot break the CONNECT
// request line or inject another header. A value that is not canonical base64, a
// path that is not an absolute canonical executable path, and a path containing
// a control character are errors: a malformed attribution must not be silently
// treated as an absent one, because a policy that scopes a rule to a binary
// would then evaluate a request the caller did not describe.
func egressBinaryFromHeader(value string) (string, error) {
	encoded := strings.TrimSpace(value)
	if encoded == "" {
		return "", nil
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return "", errors.New("the binary identity header is not valid base64")
	}
	binary, err := egress.NormalizeBinaryPath(string(decoded))
	if err != nil {
		return "", fmt.Errorf("the binary identity header is invalid: %w", err)
	}
	return binary, nil
}

func truncateIdentity(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= egressIdentityHeaderLimit {
		return value
	}
	return value[:egressIdentityHeaderLimit]
}

// egressPolicy resolves the policy for one request. The per-session hook, when
// installed, may return a stricter policy for a scheduled or interactive run;
// the default path reads the sandbox-wide declaration.
func (p *EgressProxy) egressPolicy(ctx context.Context, sandboxID string, identity egressIdentity) (egress.Policy, error) {
	if p.sessionPolicies != nil {
		return p.sessionPolicies.EgressProxyPolicyForSession(ctx, sandboxID, identity.SessionID, identity.Marker)
	}
	return p.policies.EgressProxyPolicy(ctx, sandboxID)
}

// authenticate resolves the calling sandbox from the proxy credential. It
// writes the response and reports false when the caller is not an authenticated
// sandbox. The user part of Basic credentials names the sandbox and is checked
// against the resolved identity, so a credential cannot be replayed under
// another sandbox's name.
func (p *EgressProxy) authenticate(w http.ResponseWriter, r *http.Request) (string, bool) {
	claimed, credential, ok := parseProxyCredential(r.Header.Get("Proxy-Authorization"))
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="agent-compose-egress"`)
		http.Error(w, "agent-compose egress proxy: a sandbox credential is required", http.StatusProxyAuthRequired)
		return "", false
	}
	sandboxID, err := p.authorizer.AuthorizeEgressProxy(r.Context(), claimed, credential)
	if err != nil || strings.TrimSpace(sandboxID) == "" {
		w.Header().Set("Proxy-Authenticate", `Basic realm="agent-compose-egress"`)
		http.Error(w, "agent-compose egress proxy: the sandbox credential is not valid", http.StatusProxyAuthRequired)
		if err != nil {
			p.logger.WarnContext(r.Context(), "egress proxy rejected a credential", "error", err)
		}
		return "", false
	}
	if claimed != "" && subtle.ConstantTimeCompare([]byte(claimed), []byte(sandboxID)) != 1 {
		http.Error(w, "agent-compose egress proxy: the credential does not belong to the named sandbox", http.StatusForbidden)
		return "", false
	}
	return sandboxID, true
}

// resolve returns every address a destination has, IPv4 and IPv6 alike. The
// proxy records all of them for policy matching and dials the first one, with
// IPv4 answers placed first: a dual-stack name keeps the pre-IPv6 behavior when
// IPv4 is available, while an IPv6-only destination is reachable wherever the
// runtime network supports it instead of being rejected for lacking an IPv4
// answer.
func (p *EgressProxy) resolve(ctx context.Context, host string) ([]net.IP, error) {
	if literal := net.ParseIP(strings.Trim(host, "[]")); literal != nil {
		return []net.IP{literal}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, p.dialTimeout)
	defer cancel()
	ips, err := p.lookupIP(ctx, host)
	if err != nil {
		return nil, err
	}
	ipv4 := make([]net.IP, 0, len(ips))
	ipv6 := make([]net.IP, 0, len(ips))
	for _, address := range ips {
		if address == nil {
			continue
		}
		if four := address.To4(); four != nil {
			ipv4 = append(ipv4, four)
			continue
		}
		ipv6 = append(ipv6, address)
	}
	addresses := append(ipv4, ipv6...)
	if len(addresses) == 0 {
		return nil, fmt.Errorf("no address for %q", host)
	}
	return addresses, nil
}

// lookupHostAddresses is the production resolver: the process resolver, read
// through the same shape tests inject.
func lookupHostAddresses(ctx context.Context, host string) ([]net.IP, error) {
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addresses))
	for _, address := range addresses {
		ips = append(ips, address.IP)
	}
	return ips, nil
}

// egressDenial is one refused attempt: who asked, for what, and the decision
// that refused it. It is bundled because a refusal and its record are one fact,
// and every refusal path must produce both.
type egressDenial struct {
	sandboxID   string
	destination egressDestination
	request     egress.Request
	result      egress.Result
}

// deny writes the refusal and records the decision behind it.
func (p *EgressProxy) deny(w http.ResponseWriter, r *http.Request, denial egressDenial) {
	p.denyWithStatus(w, r, denial, http.StatusForbidden)
}

// denyWithStatus writes a refusal with the status the refusing boundary
// chose and records the decision. A policy refusal is 403; an engine resource
// limit is 429. Every refusal sets the rule and reason headers and keeps
// credentials out of the response and log.
func (p *EgressProxy) denyWithStatus(w http.ResponseWriter, r *http.Request, denial egressDenial, status int) {
	p.record(r.Context(), denial.request, denial.result, status)
	reason := strings.TrimSpace(denial.result.Reason)
	if reason == "" {
		reason = "the sandbox network policy does not allow this destination"
	}
	w.Header().Set("X-Agent-Compose-Egress-Rule", denial.result.RuleID)
	w.Header().Set("X-Agent-Compose-Egress-Reason", reason)
	http.Error(w, fmt.Sprintf("agent-compose egress proxy: %s (rule %s)", reason, denial.result.RuleID), status)
	p.logger.InfoContext(r.Context(), "egress proxy denied a request",
		"sandbox_id", denial.sandboxID, "host", denial.destination.host, "port", denial.destination.port,
		"protocol", string(denial.destination.protocol), "rule", denial.result.RuleID, "reason", reason)
}

// udpTunnelAdmission carries an already-allowed UDP request into the
// daemon-side tunnel cap check.
type udpTunnelAdmission struct {
	sandboxID   string
	destination egressDestination
	request     egress.Request
	policy      egress.Policy
}

// admitUDPTunnel enforces the active UDP tunnel cap after the policy has
// allowed the tunnel. It returns a release callback when admitted; when the
// sandbox already holds its cap it writes and records a 429 refusal and
// reports false. The caller defers release so every exit path returns the
// slot.
func (p *EgressProxy) admitUDPTunnel(w http.ResponseWriter, r *http.Request, admission udpTunnelAdmission) (func(), bool) {
	release, admitted := p.udpTunnels.acquire(admission.sandboxID)
	if admitted {
		return release, true
	}
	p.denyWithStatus(w, r, egressDenial{
		sandboxID:   admission.sandboxID,
		destination: admission.destination,
		request:     admission.request,
		result: egress.Result{
			Action:     egress.Deny,
			RuleID:     EgressRuleUDPTunnelLimit,
			Reason:     fmt.Sprintf("the sandbox already holds %d active UDP tunnels, the engine per-sandbox limit", p.udpTunnels.limit),
			Generation: admission.policy.Generation(),
		},
	}, http.StatusTooManyRequests)
	return nil, false
}

func (p *EgressProxy) record(ctx context.Context, request egress.Request, result egress.Result, status int) {
	if p.recorder == nil {
		return
	}
	p.recorder.RecordEgressDecision(ctx, egress.NewRecord(request, result).WithStatus(status))
}

// forward delivers an allowed request. A CONNECT tunnel is established against
// the address the proxy resolved, so the sandbox cannot re-resolve the name to
// a different address after the decision; an absolute-form HTTP request is
// forwarded over a connection pinned the same way.
//
//nolint:revive // the relay threads the request identity and decision through the call boundary
func (p *EgressProxy) forward(w http.ResponseWriter, r *http.Request, sandboxID string, destination egressDestination, target net.IP, injected map[string]string, networkRequest egress.Request, decision egress.Result) error {
	if r.Method == http.MethodConnect {
		if destination.protocol == egress.ProtocolUDP {
			return p.forwardUDP(w, r, sandboxID, destination, target)
		}
		return p.tunnel(w, r, destination, target)
	}
	return p.forwardHTTP(w, r, destination, target, injected, networkRequest, decision)
}

func (p *EgressProxy) tunnel(w http.ResponseWriter, r *http.Request, destination egressDestination, target net.IP) error {
	if r.ProtoMajor != 1 {
		http.Error(w, "agent-compose egress proxy: CONNECT requires HTTP/1.1", http.StatusHTTPVersionNotSupported)
		return nil
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "agent-compose egress proxy: this listener cannot tunnel", http.StatusInternalServerError)
		return errors.New("response writer does not support hijacking")
	}
	upstream, err := p.dial(r.Context(), "tcp", net.JoinHostPort(target.String(), fmt.Sprint(destination.port)))
	if err != nil {
		http.Error(w, "agent-compose egress proxy: upstream connection failed", http.StatusBadGateway)
		return err
	}
	client, buffer, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return fmt.Errorf("hijack client connection: %w", err)
	}
	defer func() { _ = client.Close() }()
	defer func() { _ = upstream.Close() }()
	if _, err := buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return fmt.Errorf("write tunnel response: %w", err)
	}
	if err := buffer.Flush(); err != nil {
		return fmt.Errorf("flush tunnel response: %w", err)
	}
	copyDone := make(chan struct{}, 2)
	copyOne := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, src)
		copyDone <- struct{}{}
	}
	// The client-to-upstream direction reads through the hijacked buffer, not
	// the bare connection: bytes the HTTP server already read into its bufio
	// reader would otherwise be skipped, stalling a client that sends data
	// immediately after CONNECT.
	go copyOne(upstream, buffer)
	go copyOne(client, upstream)
	<-copyDone
	return nil
}

// forwardHTTP relays one absolute-form request. The connection is pinned to the
// resolved address, and the transport never consults the environment's proxy
// settings, so a proxied request cannot loop back into this proxy.
//
//nolint:revive // the relay threads the request identity and decision through the call boundary
func (p *EgressProxy) forwardHTTP(w http.ResponseWriter, r *http.Request, destination egressDestination, target net.IP, injected map[string]string, networkRequest egress.Request, decision egress.Result) error {
	if isWebSocketUpgrade(r) {
		return p.forwardHTTPUpgrade(w, r, destination, target, injected, networkRequest, decision)
	}
	outbound := r.Clone(r.Context())
	outbound.RequestURI = ""
	outbound.Header = r.Header.Clone()
	outbound.Header.Del("Proxy-Authorization")
	outbound.Header.Del("Proxy-Connection")
	for name, value := range injected {
		outbound.Header.Del(name)
		outbound.Header.Set(name, value)
	}
	removeHopByHopHeaders(outbound.Header)
	address := net.JoinHostPort(target.String(), fmt.Sprint(destination.port))
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return p.dial(ctx, network, address)
		},
		// The dial bound only covers connecting. An upstream that accepts the
		// connection and then never answers would pin this handler goroutine, and
		// its daemon connection, for as long as the guest keeps the request open,
		// so the response has its own bound derived from the same dial budget.
		ResponseHeaderTimeout: p.dialTimeout,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()
	response, err := transport.RoundTrip(outbound)
	if err != nil {
		http.Error(w, "agent-compose egress proxy: upstream request failed", http.StatusBadGateway)
		return err
	}
	defer func() { _ = response.Body.Close() }()
	copyHeader(w.Header(), response.Header)
	removeHopByHopHeaders(w.Header())
	w.WriteHeader(response.StatusCode)
	// Clients that ignore host:port in NO_PROXY may stream facade responses here.
	return llms.CopyRuntimeResponseBody(w, response)
}

// forwardHTTPUpgrade relays one plain-HTTP WebSocket handshake. HTTPS upgrade
// traffic reaches the same relay through the terminated CONNECT path.
//
//nolint:revive // the relay threads the request identity and decision through the call boundary
func (p *EgressProxy) forwardHTTPUpgrade(w http.ResponseWriter, r *http.Request, destination egressDestination, target net.IP, injected map[string]string, networkRequest egress.Request, decision egress.Result) error {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "agent-compose egress proxy: this listener cannot upgrade", http.StatusInternalServerError)
		return errors.New("response writer does not support hijacking")
	}
	client, buffer, err := hijacker.Hijack()
	if err != nil {
		return fmt.Errorf("hijack upgrade client: %w", err)
	}
	conn := &egressBufferedConn{Conn: client, reader: buffer.Reader}
	_, err = p.relayUpgrade(r.Context(), conn, r, destination, target, "http", injected, func(status int) {
		p.record(r.Context(), networkRequest, decision, status)
	})
	return err
}

// egressDestinationFromRequest extracts the destination of a forward-proxy
// request. The default protocol follows the port, so a tunnel to :443 is
// decided as https and one to :80 as http; any other port is decided as tcp.
func egressDestinationFromRequest(r *http.Request) (egressDestination, error) {
	host := r.URL.Host
	if r.Method == http.MethodConnect {
		host = r.Host
	}
	if strings.TrimSpace(host) == "" {
		return egressDestination{}, errors.New("the request names no destination")
	}
	hostname := host
	port := 0
	portPresent := false
	if parsedHost, parsedPort, err := net.SplitHostPort(host); err == nil {
		hostname = parsedHost
		port, err = parsePort(parsedPort)
		if err != nil {
			return egressDestination{}, err
		}
		portPresent = true
	}
	hostname = strings.ToLower(strings.Trim(strings.TrimSpace(hostname), "[]"))
	if hostname == "" {
		return egressDestination{}, errors.New("the request names no destination host")
	}
	// Every branch below assigns the protocol or returns, so it is declared
	// without a default rather than initialized and immediately overwritten.
	var protocol egress.Protocol
	switch {
	case r.Method == http.MethodConnect:
		protocol = egress.ProtocolTCP
		switch port {
		case 443:
			protocol = egress.ProtocolHTTPS
		case 80:
			protocol = egress.ProtocolHTTP
		}
	case r.URL == nil || strings.EqualFold(r.URL.Scheme, "http"):
		protocol = egress.ProtocolHTTP
	case strings.EqualFold(r.URL.Scheme, "https"):
		// An absolute-form request names its scheme, and ignoring it would dial
		// an https request to :80 in plaintext and record it under a protocol the
		// declaration never named.
		protocol = egress.ProtocolHTTPS
	default:
		return egressDestination{}, fmt.Errorf("the request names unsupported scheme %q", r.URL.Scheme)
	}
	// A port that was present is honored even when it is invalid, so an explicit
	// :0 reaches endpoint validation and is refused instead of silently
	// becoming the protocol's default port.
	if !portPresent {
		switch protocol {
		case egress.ProtocolHTTP:
			port = 80
		case egress.ProtocolHTTPS:
			port = 443
		default:
			return egressDestination{}, errors.New("the request names no destination port")
		}
	}
	return egressDestination{host: hostname, port: port, protocol: protocol}, nil
}

func parsePort(raw string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("destination port %q is not a number", raw)
	}
	return port, nil
}

// parseProxyCredential reads a Basic proxy credential as "sandbox:secret". The
// claimed sandbox may be empty, in which case only the secret identifies the
// caller.
func parseProxyCredential(header string) (claimed, credential string, ok bool) {
	const prefix = "Basic "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header[len(prefix):]))
	if err != nil {
		return "", "", false
	}
	user, secret, found := strings.Cut(string(decoded), ":")
	if !found || secret == "" {
		return "", "", false
	}
	return strings.TrimSpace(user), secret, true
}

// firstBlockedAddress returns the first address the engine never forwards to.
// Loopback, link-local (which includes the cloud metadata address), and
// unspecified or multicast destinations are refused whatever the policy says,
// because the proxy would otherwise be a new path from a sandbox to the
// daemon's own services and to instance metadata.
func firstBlockedAddress(addresses []net.IP) net.IP {
	for _, address := range addresses {
		if address == nil {
			continue
		}
		switch {
		case address.IsLoopback(),
			address.IsLinkLocalUnicast(),
			address.IsLinkLocalMulticast(),
			address.IsInterfaceLocalMulticast(),
			address.IsMulticast(),
			address.IsUnspecified():
			return address
		}
	}
	return nil
}

var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func removeHopByHopHeaders(header http.Header) {
	for _, name := range hopByHopHeaders {
		header.Del(name)
	}
}

func copyHeader(destination, source http.Header) {
	for name, values := range source {
		for _, value := range values {
			destination.Add(name, value)
		}
	}
}
