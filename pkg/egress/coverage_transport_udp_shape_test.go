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
}

func TestE2EEgressTransportAndUDPWorkflows(t *testing.T) {
	TestIntegrationEgressTransportAndUDPWorkflows(t)
}
