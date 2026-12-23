package driver

import "testing"

func TestIntegrationDriverTransportAndUDPWorkflows(t *testing.T) {
	t.Run("microsandbox protocols", TestMicrosandboxProtocols)
	t.Run("microsandbox compose transport", TestPlanMicrosandboxNetworkFromComposeTransport)
	t.Run("microsandbox network plan", TestPlanMicrosandboxNetwork)
	t.Run("microsandbox empty default matches compiled", TestPlanMicrosandboxNetworkMatchesCompiledPolicyForEmptyDefault)
	t.Run("policy preserves transport", TestSandboxNetworkPolicyPreservesTransport)
	t.Run("policy rejects duplicate transport", TestSandboxNetworkPolicyRejectsDuplicateTransportAndInvalidTransport)
	t.Run("transport feature gate", TestRequireTransportFeature)
	t.Run("deny protocol version gate", TestRequireDenyProtocolVersion)
	t.Run("host legacy transport defaults to TCP", TestSandboxHostLegacyWireTransportDefaultsToTCP)
	t.Run("host without transport feature refuses", TestRemoteSandboxRuntimeRefusesNonTCPTransportOnHostWithoutFeature)
	t.Run("UDP opt-in decision semantics", TestDecideSandboxNetworkEgressUsesUDPOptInSemantics)
	t.Run("sandbox init UDP enforcement", TestSandboxInitUDPEnforcement)
	t.Run("UDP enforcement path mapping", TestSandboxUDPEnforcementForPath)
	t.Run("unapplied UDP rule report", TestRequireSandboxNetworkEnforcementReportsAnUnappliedUDPRule)
	t.Run("implicit default deny gap", TestRequireSandboxNetworkEnforcementOnPathTreatsImplicitUDPDefaultDenyAsGap)
	t.Run("report discloses UDP constraints", TestReportAgentNetworkPolicyDisclosesUDPConstraints)
	t.Run("report UDP opt-in and default deny", TestReportAgentNetworkPolicyUDPOptInAndImplicitDefaultDeny)
}

func TestE2EDriverTransportAndUDPWorkflows(t *testing.T) {
	TestIntegrationDriverTransportAndUDPWorkflows(t)
}
