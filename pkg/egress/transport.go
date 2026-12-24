package egress

import (
	"fmt"
	"strings"
)

// Transport is the L4 transport a declared network entry, rule, or request
// covers. It is deliberately independent of Protocol, which records the
// application protocol an endpoint or L7 mediator observed: an HTTP or HTTPS
// endpoint still travels over TCP.
//
// The set is closed. An omitted value means TransportTCP, so a declaration
// written before transport existed keeps covering the TCP traffic it covered
// before.
type Transport string

const (
	// TransportTCP covers TCP, including HTTP and HTTPS. It is the value an
	// omitted transport normalizes to.
	TransportTCP Transport = "tcp"
	// TransportUDP covers UDP.
	TransportUDP Transport = "udp"
	// TransportAny covers every transport, so an entry with it is not narrowed
	// to one L4 transport. It is still L4-only: L7 fields require TCP.
	TransportAny Transport = "any"
)

// TransportHeader is the request header a UDP forward-proxy client sets to
// declare the transport of the mediated request. An omitted header means TCP.
const TransportHeader = "X-Agent-Compose-Transport"

// TransportHeaderUDP is the TransportHeader value that negotiates UDP
// forwarding.
const TransportHeaderUDP = "udp"

// ParseTransport normalizes a declared transport value. An empty value means
// TransportTCP: entries that omit the field keep the behavior they had when
// only TCP/HTTP/HTTPS traffic was matched.
func ParseTransport(value string) (Transport, error) {
	switch normalized := Transport(strings.ToLower(strings.TrimSpace(value))); normalized {
	case "", TransportTCP:
		return TransportTCP, nil
	case TransportUDP, TransportAny:
		return normalized, nil
	default:
		return "", fmt.Errorf("transport must be one of %q, %q, or %q",
			TransportTCP, TransportUDP, TransportAny)
	}
}

// TransportCoversUDP reports whether a declared transport applies to UDP.
// Only an explicit "udp" or "any" does: an omitted value means TCP and does
// not enable UDP. A value the engine cannot parse is treated as covering UDP
// so a caller checking a malformed entry fails closed instead of mistaking it
// for a TCP-only entry.
func TransportCoversUDP(transport Transport) bool {
	normalized, err := ParseTransport(string(transport))
	if err != nil {
		return true
	}
	return normalized == TransportUDP || normalized == TransportAny
}

// UDPEnabled reports whether a declaration with these allowances and denials
// explicitly enables UDP by declaring at least one entry whose transport covers
// UDP. Under a default of allow-all a declaration with no such entry keeps UDP
// refused as it was before UDP forwarding existed; under a default of deny-all
// UDP is denied regardless, while explicit UDP allowances can permit it.
func UDPEnabled(allow []AllowEntry, deny []DenyEntry) bool {
	for _, entry := range allow {
		if TransportCoversUDP(entry.Transport) {
			return true
		}
	}
	for _, entry := range deny {
		if TransportCoversUDP(entry.Transport) {
			return true
		}
	}
	return false
}

// TransportForProtocol maps an endpoint's application protocol to the L4
// transport a request for it uses. HTTP, HTTPS, and opaque TCP count as TCP;
// UDP counts as UDP. An unlabeled or any-protocol endpoint defaults to TCP,
// matching the omitted-transport default.
func TransportForProtocol(protocol Protocol) Transport {
	if protocol == ProtocolUDP {
		return TransportUDP
	}
	return TransportTCP
}

// matchesTransport reports whether a rule's transport applies to a request.
// Requests that explicitly name a non-network resource kind (for example an
// LLM model or capability capset) are unaffected: transport is a network-policy
// dimension, so their matching keeps whatever behavior their own rules defined.
// A request with no kind is treated as a network-endpoint request, which is the
// historical shape of endpoint requests.
func (r Rule) matchesTransport(request Request) bool {
	if request.Kind != "" && request.Kind != KindNetworkEndpoint {
		return true
	}
	ruleTransport, err := ParseTransport(string(r.Transport))
	if err != nil {
		return false
	}
	transport, ok := requestTransport(request)
	if !ok {
		return false
	}
	if ruleTransport == TransportAny {
		return true
	}
	return ruleTransport == transport
}

// normalizeRuleTransport returns the canonical form a rule stores. NewPolicy
// cannot fail, so a value it cannot interpret is kept verbatim; matching then
// skips that rule rather than letting a malformed transport widen it.
func normalizeRuleTransport(transport Transport) Transport {
	normalized, err := ParseTransport(string(transport))
	if err != nil {
		return Transport(strings.TrimSpace(string(transport)))
	}
	return normalized
}

// requestTransport reports the transport a request is decided as. A
// non-network request never reaches this filter. For a network-endpoint request
// an explicit Transport wins; otherwise the endpoint protocol in Name decides,
// with an omitted/any protocol counting as TCP. The bool is false for an
// explicit transport the engine cannot interpret, so such a request matches no
// transport-scoped rule instead of being guessed into one.
func requestTransport(request Request) (Transport, bool) {
	if explicit := strings.TrimSpace(string(request.Transport)); explicit != "" {
		normalized, err := ParseTransport(explicit)
		if err != nil {
			return "", false
		}
		return normalized, true
	}
	endpoint, err := ParseEndpoint(request.Name)
	if err != nil {
		return TransportTCP, true
	}
	return TransportForProtocol(endpoint.Protocol), true
}
