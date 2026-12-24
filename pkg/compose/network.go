package compose

import (
	"fmt"
	"slices"
	"strings"

	"github.com/chaitin/agent-compose/pkg/egress"
)

// Sandbox network policy modes. DefaultAllowAll is the value an omitted
// default normalizes to; it is not an engine default, because the whole block
// has to be declared before any of this applies (D3). The "-all" suffix keeps
// the mode distinct from the allow and deny entries inside the block.
const (
	SandboxNetworkDefaultAllowAll = "allow-all"
	SandboxNetworkDefaultDenyAll  = "deny-all"
)

// NormalizeSandboxNetworkSpec validates a declared sandbox network policy and
// returns its normalized form, or nil when the block was not declared. The
// default selects the mode: deny-all is allowlist mode and allow-all is
// denylist mode; a deny entry wins over an allow entry in either mode.
//
// The normalized types stay in pkg/compose so the compose schema owns its own
// declaration; converting to the decision model is a separate, explicit step
// (EgressDeclaration), which is what keeps a single policy representation.
func NormalizeSandboxNetworkSpec(path string, network *SandboxNetworkSpec) (*NormalizedSandboxNetworkSpec, error) {
	if network == nil {
		return nil, nil
	}
	defaultAction, err := normalizeSandboxNetworkDefault(network.Default)
	if err != nil {
		return nil, &ValidationError{Path: path + ".default", Message: err.Error()}
	}
	allow, err := normalizeSandboxNetworkAllow(path+".allow", network.Allow)
	if err != nil {
		return nil, err
	}
	deny, err := normalizeSandboxNetworkDeny(path+".deny", network.Deny)
	if err != nil {
		return nil, err
	}
	return &NormalizedSandboxNetworkSpec{Default: defaultAction, Allow: allow, Deny: deny}, nil
}

// EgressDeclaration expresses the normalized declaration in the single egress
// policy model. It is pure.
//
// The schema and the decision model name the permissive default differently:
// the schema keeps "allow-all" so a declared policy stays visibly distinct from
// the engine's own default (D3), while the decision model only knows allow and
// deny. This method is the one place that translates between the two
// vocabularies, so no caller has to know either one.
//
// The normalized spec a caller decodes from persisted canonical JSON has not
// been re-validated against the schema, so the default is normalized again with
// the schema's own rule and a value the schema does not accept is an error
// instead of a guessed action: guessing could silently widen egress.
func (n *NormalizedSandboxNetworkSpec) EgressDeclaration() (egress.NetworkDeclaration, error) {
	if n == nil {
		return egress.NetworkDeclaration{}, nil
	}
	defaultAction, err := egressActionForSandboxNetworkDefault(n.Default)
	if err != nil {
		return egress.NetworkDeclaration{}, err
	}
	declaration := egress.NetworkDeclaration{Default: defaultAction}
	for _, entry := range n.Allow {
		transport, err := egress.ParseTransport(entry.Transport)
		if err != nil {
			return egress.NetworkDeclaration{}, fmt.Errorf("allow entry %q port %d: %w", entry.Host, entry.Port, err)
		}
		if transport != egress.TransportTCP && (len(entry.Methods) > 0 || len(entry.Paths) > 0 || len(entry.InjectHeaders) > 0) {
			return egress.NetworkDeclaration{}, fmt.Errorf("allow entry %q port %d: methods, paths, and inject_headers require transport %q, got %q",
				entry.Host, entry.Port, egress.TransportTCP, transport)
		}
		l7, err := egress.NormalizeL7Constraint(entry.Methods, entry.Paths)
		if err != nil {
			return egress.NetworkDeclaration{}, fmt.Errorf("allow entry %q port %d: %w", entry.Host, entry.Port, err)
		}
		enforcement, err := egress.ParseEnforcement(entry.Enforcement)
		if err != nil {
			return egress.NetworkDeclaration{}, fmt.Errorf("allow entry %q port %d: %w", entry.Host, entry.Port, err)
		}
		// The default enforcement is left as the zero value so a declaration
		// that does not use L7 produces the same AllowEntry it did before the
		// field existed. CompileNetworkPolicy normalizes it to enforce.
		declaredEnforcement := egress.Enforcement("")
		if enforcement == egress.EnforcementAudit {
			declaredEnforcement = egress.EnforcementAudit
		}
		declaration.Allow = append(declaration.Allow, egress.AllowEntry{
			Host:          entry.Host,
			Port:          entry.Port,
			Protocol:      egress.ProtocolAny,
			Transport:     transport,
			AllowedIPs:    append([]string(nil), entry.AllowedIPs...),
			Binaries:      append([]string(nil), entry.Binaries...),
			L7:            l7,
			InjectHeaders: cloneStringMap(entry.InjectHeaders),
			Enforcement:   declaredEnforcement,
		})
	}
	for _, entry := range n.Deny {
		transport, err := egress.ParseTransport(entry.Transport)
		if err != nil {
			return egress.NetworkDeclaration{}, fmt.Errorf("deny entry %q port %d: %w", entry.Host, entry.Port, err)
		}
		declaration.Deny = append(declaration.Deny, egress.DenyEntry{
			Host:      entry.Host,
			Port:      entry.Port,
			Protocol:  egress.ProtocolAny,
			Transport: transport,
			Binaries:  append([]string(nil), entry.Binaries...),
		})
	}
	return declaration, nil
}

// egressActionForSandboxNetworkDefault translates the schema's default value
// into the decision model's action. It reuses the schema normalizer, so the
// omitted default and the accepted spellings are defined in exactly one place;
// a value the schema does not accept is an error rather than a guessed action.
func egressActionForSandboxNetworkDefault(value string) (egress.Action, error) {
	normalized, err := normalizeSandboxNetworkDefault(value)
	if err != nil {
		return "", err
	}
	if normalized == SandboxNetworkDefaultDenyAll {
		return egress.Deny, nil
	}
	return egress.Allow, nil
}

func normalizeSandboxNetworkDefault(value string) (string, error) {
	switch normalized := strings.ToLower(strings.TrimSpace(value)); normalized {
	case "":
		return SandboxNetworkDefaultAllowAll, nil
	case SandboxNetworkDefaultAllowAll:
		return normalized, nil
	case SandboxNetworkDefaultDenyAll:
		return SandboxNetworkDefaultDenyAll, nil
	case "deny":
		// The old spelling is kept as a migration diagnostic rather than falling
		// through to the generic message: it is a real, previously accepted value
		// and an operator upgrading an existing file needs the replacement, not a
		// list of accepted values to decode.
		return "", fmt.Errorf("network default %q is no longer supported; use %q", value, SandboxNetworkDefaultDenyAll)
	default:
		return "", fmt.Errorf("network default must be %q or %q", SandboxNetworkDefaultAllowAll, SandboxNetworkDefaultDenyAll)
	}
}

// Bounds on one declared allow or deny list and its port expansion. Every entry
// and every allowed address is validated, deduplicated, and compiled before the
// declaration can be refused, so an unbounded list is work a request makes the
// daemon do. The limits are far above any real declaration and exist only to
// bound that work; a ports list is capped by the same entry limit.
const (
	maxSandboxNetworkAllowEntries    = 256
	maxSandboxNetworkAllowAllowedIPs = 256
	maxSandboxNetworkDenyEntries     = 256
)

func normalizeSandboxNetworkDeny(path string, values []SandboxNetworkDenySpec) ([]NormalizedSandboxNetworkDenySpec, error) {
	if len(values) == 0 {
		return nil, nil
	}
	if len(values) > maxSandboxNetworkDenyEntries {
		return nil, &ValidationError{Path: path, Message: fmt.Sprintf("at most %d deny entries are supported, got %d", maxSandboxNetworkDenyEntries, len(values))}
	}
	normalized := make([]NormalizedSandboxNetworkDenySpec, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for index, value := range values {
		entryPath := fmt.Sprintf("%s[%d]", path, index)
		host, err := egress.NormalizeHost(value.Host)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".host", Message: err.Error()}
		}
		transport, err := egress.ParseTransport(value.Transport)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".transport", Message: err.Error()}
		}
		normalizedTransport := normalizedNetworkTransport(transport)
		ports, err := normalizeSandboxNetworkPorts(entryPath, value.Port, value.Ports, maxSandboxNetworkDenyEntries)
		if err != nil {
			return nil, err
		}
		binaries, err := egress.NormalizeBinaries(value.Binaries)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".binaries", Message: err.Error()}
		}
		for _, port := range ports {
			dedupeKey := fmt.Sprintf("%s\x00%d\x00%s", host, port, normalizedTransport)
			if _, duplicate := seen[dedupeKey]; duplicate {
				return nil, &ValidationError{Path: entryPath, Message: fmt.Sprintf("duplicate deny entry for %q port %d", host, port)}
			}
			seen[dedupeKey] = struct{}{}
			normalized = append(normalized, NormalizedSandboxNetworkDenySpec{
				Host:      host,
				Port:      port,
				Transport: normalizedTransport,
				Binaries:  append([]string(nil), binaries...),
			})
		}
		if len(normalized) > maxSandboxNetworkDenyEntries {
			return nil, &ValidationError{Path: path, Message: fmt.Sprintf("at most %d deny entries are supported after expanding ports", maxSandboxNetworkDenyEntries)}
		}
	}
	// Deny entries are a set like allowances: declaration order carries no
	// meaning because any matching denial refuses the destination.
	slices.SortFunc(normalized, func(a, b NormalizedSandboxNetworkDenySpec) int {
		if a.Host != b.Host {
			return strings.Compare(a.Host, b.Host)
		}
		if a.Port != b.Port {
			return a.Port - b.Port
		}
		return strings.Compare(a.Transport, b.Transport)
	})
	return normalized, nil
}

func normalizeSandboxNetworkAllow(path string, values []SandboxNetworkAllowSpec) ([]NormalizedSandboxNetworkAllowSpec, error) {
	if len(values) == 0 {
		return nil, nil
	}
	if len(values) > maxSandboxNetworkAllowEntries {
		return nil, &ValidationError{Path: path, Message: fmt.Sprintf("at most %d allow entries are supported, got %d", maxSandboxNetworkAllowEntries, len(values))}
	}
	normalized := make([]NormalizedSandboxNetworkAllowSpec, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for index, value := range values {
		entryPath := fmt.Sprintf("%s[%d]", path, index)
		host, err := egress.NormalizeHost(value.Host)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".host", Message: err.Error()}
		}
		transport, err := egress.ParseTransport(value.Transport)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".transport", Message: err.Error()}
		}
		switch {
		case transport != egress.TransportTCP && len(value.Methods) > 0:
			return nil, &ValidationError{Path: entryPath + ".methods", Message: fmt.Sprintf("methods require transport %q, got %q", egress.TransportTCP, transport)}
		case transport != egress.TransportTCP && len(value.Paths) > 0:
			return nil, &ValidationError{Path: entryPath + ".paths", Message: fmt.Sprintf("paths require transport %q, got %q", egress.TransportTCP, transport)}
		case transport != egress.TransportTCP && len(value.InjectHeaders) > 0:
			return nil, &ValidationError{Path: entryPath + ".inject_headers", Message: fmt.Sprintf("inject_headers require transport %q, got %q", egress.TransportTCP, transport)}
		}
		normalizedTransport := normalizedNetworkTransport(transport)
		if len(value.AllowedIPs) > maxSandboxNetworkAllowAllowedIPs {
			return nil, &ValidationError{Path: entryPath + ".allowed_ips", Message: fmt.Sprintf("at most %d allowed addresses are supported per entry, got %d", maxSandboxNetworkAllowAllowedIPs, len(value.AllowedIPs))}
		}
		allowedIPs, err := egress.NormalizeAllowedIPs(value.AllowedIPs)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".allowed_ips", Message: err.Error()}
		}
		l7, err := egress.NormalizeL7Constraint(value.Methods, value.Paths)
		if err != nil {
			// The error names the invalid list, so the path prefix tells an
			// operator which entry and field to fix.
			return nil, &ValidationError{Path: entryPath, Message: err.Error()}
		}
		injectHeaders, err := egress.NormalizeInjectHeaders(value.InjectHeaders)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".inject_headers", Message: err.Error()}
		}
		if len(injectHeaders) > 0 && l7.Empty() {
			return nil, &ValidationError{Path: entryPath + ".inject_headers", Message: "injected headers require methods or paths"}
		}
		enforcement, err := egress.ParseEnforcement(value.Enforcement)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".enforcement", Message: err.Error()}
		}
		normalizedEnforcement := ""
		if enforcement == egress.EnforcementAudit {
			// The default is omitted so an existing declaration that does not
			// use L7 keeps its canonical JSON and spec hash byte-identical.
			normalizedEnforcement = string(egress.EnforcementAudit)
		}
		ports, err := normalizeSandboxNetworkPorts(entryPath, value.Port, value.Ports, maxSandboxNetworkAllowEntries)
		if err != nil {
			return nil, err
		}
		binaries, err := egress.NormalizeBinaries(value.Binaries)
		if err != nil {
			return nil, &ValidationError{Path: entryPath + ".binaries", Message: err.Error()}
		}
		for _, port := range ports {
			dedupeKey := fmt.Sprintf("%s\x00%d\x00%s", host, port, normalizedTransport)
			if _, duplicate := seen[dedupeKey]; duplicate {
				return nil, &ValidationError{Path: entryPath, Message: fmt.Sprintf("duplicate allow entry for %q port %d", host, port)}
			}
			seen[dedupeKey] = struct{}{}
			normalized = append(normalized, NormalizedSandboxNetworkAllowSpec{
				Host:          host,
				Port:          port,
				Transport:     normalizedTransport,
				AllowedIPs:    append([]string(nil), allowedIPs...),
				Binaries:      append([]string(nil), binaries...),
				Methods:       append([]string(nil), l7.Methods...),
				Paths:         append([]string(nil), l7.Paths...),
				InjectHeaders: cloneStringMap(injectHeaders),
				Enforcement:   normalizedEnforcement,
			})
		}
		if len(normalized) > maxSandboxNetworkAllowEntries {
			return nil, &ValidationError{Path: path, Message: fmt.Sprintf("at most %d allow entries are supported after expanding ports", maxSandboxNetworkAllowEntries)}
		}
	}
	// Order in the source carries no meaning because every entry allows, so
	// sort for a declaration-order-independent canonical JSON and hash.
	slices.SortFunc(normalized, func(a, b NormalizedSandboxNetworkAllowSpec) int {
		if a.Host != b.Host {
			return strings.Compare(a.Host, b.Host)
		}
		if a.Port != b.Port {
			return a.Port - b.Port
		}
		return strings.Compare(a.Transport, b.Transport)
	})
	return normalized, nil
}

// normalizedNetworkTransport returns the persisted spelling of a transport.
// The TCP default is stored empty so a declaration that omits transport keeps
// its canonical JSON and spec hash byte-identical; "udp" and "any" are stored
// explicitly so the decision model can match them.
func normalizedNetworkTransport(transport egress.Transport) string {
	if transport == egress.TransportTCP {
		return ""
	}
	return string(transport)
}

// normalizeSandboxNetworkPorts resolves the single-port and multi-port forms
// into the list normalization expands. Exactly one form may be used; a port
// list is deduplicated and bounded before any entry is emitted.
func normalizeSandboxNetworkPorts(path string, port int, ports []int, max int) ([]int, error) {
	if port != 0 && len(ports) > 0 {
		return nil, &ValidationError{Path: path, Message: "specify port or ports, not both"}
	}
	if len(ports) == 0 {
		if port == 0 {
			return nil, &ValidationError{Path: path + ".port", Message: "port must be between 1 and 65535, got 0"}
		}
		if port < 1 || port > 65535 {
			return nil, &ValidationError{Path: path + ".port", Message: fmt.Sprintf("port must be between 1 and 65535, got %d", port)}
		}
		return []int{port}, nil
	}
	if len(ports) > max {
		return nil, &ValidationError{Path: path + ".ports", Message: fmt.Sprintf("at most %d ports are supported per entry, got %d", max, len(ports))}
	}
	normalized := make([]int, 0, len(ports))
	seen := make(map[int]struct{}, len(ports))
	for index, candidate := range ports {
		if candidate < 1 || candidate > 65535 {
			return nil, &ValidationError{Path: fmt.Sprintf("%s.ports[%d]", path, index), Message: fmt.Sprintf("port must be between 1 and 65535, got %d", candidate)}
		}
		if _, duplicate := seen[candidate]; duplicate {
			return nil, &ValidationError{Path: path + ".ports", Message: fmt.Sprintf("duplicate port %d", candidate)}
		}
		seen[candidate] = struct{}{}
		normalized = append(normalized, candidate)
	}
	return normalized, nil
}
