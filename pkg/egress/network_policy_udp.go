package egress

import (
	"fmt"
	"maps"
	"slices"
)

// layerDisallowsUDP reports whether one declaration layer refuses UDP
// entirely by itself: under a default of allow, a layer that never names a udp
// or any transport entry denies UDP through the compiler's implicit opt-in
// refusal. A default-deny layer is not reported here because it permits
// explicit UDP allowances unless another layer refuses UDP.
func layerDisallowsUDP(declaration *NetworkDeclaration) bool {
	return declaration != nil && declaration.Default == Allow && !declaration.UDPEnabled()
}

// denyUDPInDeclaration enforces an effective declaration that must refuse UDP
// entirely, which happens when a layering layer with a default of allow did not
// opt into UDP or when a default-allow declaration opted out. The layer that
// refuses UDP may not be widened by the other layer or by engine-derived
// allowances, so:
//
//   - a transport:any entry keeps its TCP half and is narrowed to tcp;
//   - a transport:udp entry is dropped, because the whole transport is refused;
//   - allowances that become the same TCP endpoint and transport are normalized
//     so the result stays valid for the driver boundary. Two different
//     allowances for the same TCP endpoint are folded only when their exact
//     union is representable; otherwise the declaration is rejected rather
//     than silently changing which TCP traffic is permitted or how a matching
//     request is audited or handled.
//
// TCP permissions and denials are otherwise preserved, and the declaration is
// left with no entry that opts UDP back in. Callers pass a declaration they own
// (a clone or a by-value copy) and must validate it before calling.
func denyUDPInDeclaration(declaration *NetworkDeclaration) error {
	allow, err := narrowAllowEntriesForUDPDenied(declaration.Allow)
	if err != nil {
		return err
	}
	derived, err := narrowAllowEntriesForUDPDenied(declaration.DerivedAllow)
	if err != nil {
		return err
	}
	declaration.Allow = allow
	declaration.DerivedAllow = derived
	declaration.Deny = narrowDenyEntriesForUDPDenied(declaration.Deny)
	return nil
}

// narrowAllowEntriesForUDPDenied narrows transport:any allowances to tcp and
// drops udp-only allowances.
func narrowAllowEntriesForUDPDenied(entries []AllowEntry) ([]AllowEntry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	narrowed := make([]AllowEntry, 0, len(entries))
	positions := make(map[string]int, len(entries))
	for _, entry := range entries {
		transport, err := ParseTransport(string(entry.Transport))
		if err != nil {
			// Callers validate declarations before compiling. Keep an entry the
			// engine cannot interpret unchanged so validation still reports it.
			narrowed = append(narrowed, cloneAllowEntry(entry))
			continue
		}
		switch transport {
		case TransportUDP:
			continue
		case TransportAny:
			entry = cloneAllowEntry(entry)
			entry.Transport = TransportTCP
		}
		key := allowEntryEndpointKey(entry)
		position, duplicate := positions[key]
		if !duplicate {
			positions[key] = len(narrowed)
			narrowed = append(narrowed, entry)
			continue
		}
		existing := narrowed[position]
		if sameAllowEntry(existing, entry) {
			continue
		}
		merged, ok := mergeTCPAllowEntries(existing, entry)
		if !ok {
			endpoint := FormatEndpointPattern(entry.Host, entry.Port, entry.Protocol)
			return nil, fmt.Errorf("cannot deny UDP: the TCP allowances for %s declare different constraints and cannot be narrowed into one entry", endpoint)
		}
		narrowed[position] = merged
	}
	if len(narrowed) == 0 {
		return nil, nil
	}
	return narrowed, nil
}

// narrowDenyEntriesForUDPDenied narrows transport:any denials to tcp and drops
// udp-only denials. A UDP denial is already implied by the declaration refusing
// UDP entirely, while narrowing any-transport denials can make two denials name
// the same TCP endpoint; mergeDenyEntries unions their binary scopes instead of
// leaving a duplicate the driver boundary rejects.
func narrowDenyEntriesForUDPDenied(entries []DenyEntry) []DenyEntry {
	if len(entries) == 0 {
		return nil
	}
	narrowed := make([]DenyEntry, 0, len(entries))
	for _, entry := range entries {
		transport, err := ParseTransport(string(entry.Transport))
		if err != nil {
			narrowed = append(narrowed, cloneDenyEntry(entry))
			continue
		}
		switch transport {
		case TransportUDP:
			continue
		case TransportAny:
			entry = cloneDenyEntry(entry)
			entry.Transport = TransportTCP
		}
		narrowed = append(narrowed, entry)
	}
	return mergeDenyEntries(narrowed, nil)
}

// sameAllowEntry reports whether two allowances for the same endpoint and
// transport permit exactly the same TCP traffic, comparing canonical forms so
// equivalent spellings collapse.
func sameAllowEntry(first, second AllowEntry) bool {
	if !sameAllowRuleShape(first, second) {
		return false
	}
	firstIPs, firstErr := NormalizeAllowedIPs(first.AllowedIPs)
	secondIPs, secondErr := NormalizeAllowedIPs(second.AllowedIPs)
	firstBinaries, firstBinaryErr := NormalizeBinaries(first.Binaries)
	secondBinaries, secondBinaryErr := NormalizeBinaries(second.Binaries)
	if firstErr != nil || secondErr != nil || firstBinaryErr != nil || secondBinaryErr != nil {
		return false
	}
	return slices.Equal(firstIPs, secondIPs) && slices.Equal(firstBinaries, secondBinaries)
}

// sameAllowRuleShape compares the allowance fields other than address and
// executable constraints: the L7 constraint, injected headers, and enforcement
// determine what a matching request records and what the proxy adds.
func sameAllowRuleShape(first, second AllowEntry) bool {
	firstL7, firstErr := NormalizeL7Constraint(first.L7.Methods, first.L7.Paths)
	secondL7, secondErr := NormalizeL7Constraint(second.L7.Methods, second.L7.Paths)
	if firstErr != nil || secondErr != nil {
		return false
	}
	if !slices.Equal(firstL7.Methods, secondL7.Methods) || !slices.Equal(firstL7.Paths, secondL7.Paths) {
		return false
	}
	firstHeaders, firstErr := NormalizeInjectHeaders(first.InjectHeaders)
	secondHeaders, secondErr := NormalizeInjectHeaders(second.InjectHeaders)
	if firstErr != nil || secondErr != nil || !maps.Equal(firstHeaders, secondHeaders) {
		return false
	}
	firstEnforcement, firstErr := ParseEnforcement(string(first.Enforcement))
	secondEnforcement, secondErr := ParseEnforcement(string(second.Enforcement))
	return firstErr == nil && secondErr == nil && firstEnforcement == secondEnforcement
}

// mergeTCPAllowEntries folds two TCP allowances for the same endpoint into one
// entry only when the union of what they permit is exactly representable. The
// shape (L7, headers, enforcement) must be identical, and either one constraint
// dimension is identical or one entry's constraints cover the other's. An
// unscoped executable list may only fold with another unscoped one: merging an
// unscoped allowance over a binary-scoped one would remove the policy-wide
// unknown-binary guard, so that case is rejected instead.
func mergeTCPAllowEntries(first, second AllowEntry) (AllowEntry, bool) {
	if !sameAllowRuleShape(first, second) {
		return AllowEntry{}, false
	}
	firstIPs, firstErr := NormalizeAllowedIPs(first.AllowedIPs)
	secondIPs, secondErr := NormalizeAllowedIPs(second.AllowedIPs)
	firstBinaries, firstBinaryErr := NormalizeBinaries(first.Binaries)
	secondBinaries, secondBinaryErr := NormalizeBinaries(second.Binaries)
	if firstErr != nil || secondErr != nil || firstBinaryErr != nil || secondBinaryErr != nil {
		return AllowEntry{}, false
	}
	if (len(firstBinaries) == 0) != (len(secondBinaries) == 0) {
		return AllowEntry{}, false
	}
	switch {
	case slices.Equal(firstIPs, secondIPs):
		merged := cloneAllowEntry(first)
		merged.Binaries = unionSortedStrings(firstBinaries, secondBinaries)
		return merged, true
	case slices.Equal(firstBinaries, secondBinaries):
		merged := cloneAllowEntry(first)
		merged.AllowedIPs = unionSortedStrings(firstIPs, secondIPs)
		return merged, true
	}
	switch {
	case allowConstraintsCover(firstIPs, firstBinaries, secondIPs, secondBinaries):
		return cloneAllowEntry(first), true
	case allowConstraintsCover(secondIPs, secondBinaries, firstIPs, firstBinaries):
		return cloneAllowEntry(second), true
	}
	return AllowEntry{}, false
}

// allowConstraintsCover reports whether every address and executable the inner
// constraints admit is also admitted by the outer constraints. An empty list is
// unconstrained, so it covers every list.
func allowConstraintsCover(outerIPs, outerBinaries, innerIPs, innerBinaries []string) bool {
	if len(outerIPs) > 0 && (len(innerIPs) == 0 || !cidrsSubset(innerIPs, outerIPs)) {
		return false
	}
	if len(outerBinaries) == 0 {
		return true
	}
	if len(innerBinaries) == 0 {
		return false
	}
	for _, binary := range innerBinaries {
		if !slices.Contains(outerBinaries, binary) {
			return false
		}
	}
	return true
}

// unionSortedStrings unions two canonical sorted lists; an empty list means
// unconstrained, so its union with anything is unconstrained.
func unionSortedStrings(first, second []string) []string {
	if len(first) == 0 || len(second) == 0 {
		return nil
	}
	merged := append(append([]string(nil), first...), second...)
	slices.Sort(merged)
	return slices.Compact(merged)
}
