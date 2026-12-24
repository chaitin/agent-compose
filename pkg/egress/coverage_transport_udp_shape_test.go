package egress

import "testing"

// The transport dimension and the UDP opt-in rules are policy decisions, so
// the broader coverage shapes must exercise them as well as the unit shape.
func TestIntegrationEgressTransportAndUDPWorkflows(t *testing.T) {
	t.Run("parse transport", TestParseTransport)
	t.Run("transport for protocol", TestTransportForProtocol)
	t.Run("transport header constants", TestTransportHeaderConstants)
	t.Run("build connect request transport", TestBuildConnectRequestTransport)
	t.Run("network declaration validates transport", TestNetworkDeclarationValidatesTransport)
	t.Run("compile matches transport", TestCompileNetworkPolicyMatchesTransport)
	t.Run("rule transport defaults", TestRuleTransportDefaultsAndNonNetworkRequests)
	t.Run("policy generation includes transport", TestPolicyHashAndGenerationIncludeTransport)
	t.Run("layer respects transport", TestLayerNetworkDeclarationsRespectsTransport)
	t.Run("report carries transport", TestReportNetworkPolicyCarriesTransport)
	t.Run("unrecognized transport request", TestUnrecognizedTransportRequestMatchesNoTransportRule)
	t.Run("old allow-all refuses UDP", TestCompileNetworkPolicyOldAllowAllRefusesUDP)
	t.Run("explicit UDP opt-in", TestCompileNetworkPolicyExplicitUDPOptIn)
	t.Run("default deny UDP", TestCompileNetworkPolicyDefaultDenyUDP)
	t.Run("transport covers UDP and status", TestTransportCoversUDPAndPolicyStatus)
	t.Run("layered UDP opt-in compatibility", TestLayeredNetworkDeclarationUDPOptInKeepsAllowAllCompatibility)
	t.Run("agent deny-all UDP needs daemon opt-in", TestLayeredNetworkDeclarationAgentDenyAllUDPNeedsDaemonOptIn)
	t.Run("layering UDP intersection", TestLayerNetworkDeclarationsUDPIntersection)
	t.Run("UDP-denied layering normalizes entries", TestLayerNetworkDeclarationsUDPDeniedNormalizesEntries)
	t.Run("UDP-denied layering narrows derived allowances", TestLayerNetworkDeclarationsUDPDeniedNarrowsDerivedAllowances)
	t.Run("compile narrows derived allowances", TestCompileNetworkPolicyDefaultAllowNarrowsDerivedAllowances)
	t.Run("assemble narrows derived allowances", TestAssembleEffectiveNetworkDeclarationNarrowsDerivedAllowancesWhenUDPDisallowed)
	t.Run("pinned legacy policy hashes", TestPinnedLegacyPolicyHashes)
	t.Run("compiled policy hash matches rebuilt", TestCompiledPolicyHashMatchesRebuiltPolicy)
	t.Run("compiled policy rules are canonical", TestCompiledPolicyRulesAreCanonical)
	t.Run("old allow-all hashes UDP opt-in refusal", TestOldAllowAllCompiledPolicyHashesTheUDPOptInRefusal)
	t.Run("UDP frame round trip", TestUDPFrameRoundTrip)
	t.Run("UDP frame invalid and short scratch", TestReadUDPFrameRejectsInvalidFramesAndShortScratch)
	t.Run("UDP frame encode buffer reuse", TestEncodeUDPFrameReusesBufferAndRejectsOversized)
	t.Run("UDP frame buffered single write", TestWriteBufferedUDPFrameWritesOneWritePerFrame)
	t.Run("UDP frame write all short writes", TestWriteAllCompletesShortWrites)
}

func TestE2EEgressTransportAndUDPWorkflows(t *testing.T) {
	TestIntegrationEgressTransportAndUDPWorkflows(t)
}
