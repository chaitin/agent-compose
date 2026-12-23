package egress

// ResolvedNetworkDeclaration is the network-policy input resolved from one
// sandbox's current agent definition: the agent-declared network policy (nil
// when the agent declared none) and the exact allowances derived from the
// agent's effective remote MCP servers.
//
// DerivedAllowErr records a remote MCP URL that could not be derived. It is
// deferred because the derived layer only applies when the effective policy
// restricts; a deployment that does not restrict egress must keep accepting a
// legacy spec whose remote MCP URL it never needed to interpret. A caller that
// needs the derived layer must fail closed when DerivedAllowErr is non-nil.
type ResolvedNetworkDeclaration struct {
	Declaration     *NetworkDeclaration
	DerivedAllow    []AllowEntry
	DerivedAllowErr error
}
