package runs

import "testing"

func TestIntegrationRunsNetworkDeclarationWorkflows(t *testing.T) {
	t.Run("accepts deprecated sandbox key", TestResolveNetworkDeclarationAcceptsDeprecatedSandboxKey)
	t.Run("rejects removed protocol", TestResolveNetworkDeclarationRejectsRemovedProtocolInPersistedSpec)
	t.Run("accepts any protocol", TestResolveNetworkDeclarationAcceptsAnyProtocolInPersistedSpec)
	t.Run("scans past any protocol", TestResolveNetworkDeclarationScansPastAnyProtocolInPersistedSpec)
}

func TestE2ERunsNetworkDeclarationWorkflows(t *testing.T) {
	TestIntegrationRunsNetworkDeclarationWorkflows(t)
}
