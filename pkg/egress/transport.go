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
