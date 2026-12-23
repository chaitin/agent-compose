package app

import "testing"

func TestIntegrationAppTransportAndUDPReportWorkflows(t *testing.T) {
	t.Run("sources distinguish transport", TestNetworkPolicySourcesDistinguishTransport)
	t.Run("transport provenance stays separate", TestAgentNetworkPolicyReportsKeepTransportProvenanceSeparate)
	t.Run("init required for seccomp", TestAgentNetworkPolicyReportsRequireInitEnabledForSeccompMediation)
	t.Run("derive UDP enforcement", TestAgentNetworkPolicyReportsDeriveUDPEnforcement)
	t.Run("supervisor UDP opt-in and default deny", TestAgentNetworkPolicyReportsSupervisorUDPOptInAndDefaultDeny)
	t.Run("implicit UDP default deny", TestAgentNetworkPolicyReportsImplicitUDPDefaultDeny)
	t.Run("BoxLite init UDP relay", TestAgentNetworkPolicyReportsBoxLiteInitUDPRelay)
	t.Run("project sandbox UDP enforcement", TestProjectSandboxUDPEnforcement)
}

func TestE2EAppTransportAndUDPReportWorkflows(t *testing.T) {
	TestIntegrationAppTransportAndUDPReportWorkflows(t)
}
