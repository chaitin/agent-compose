package compose

import "testing"

func TestIntegrationComposeTransportWorkflows(t *testing.T) {
	t.Run("normalize network transport", TestNormalizeSandboxNetworkTransport)
	t.Run("reject invalid transport and L7", TestNormalizeSandboxNetworkTransportRejectsInvalidAndL7)
	t.Run("accept L4-only fields", TestNormalizeSandboxNetworkTransportAcceptsL4OnlyFields)
	t.Run("dedupe and ordering", TestNormalizeSandboxNetworkTransportDedupeAndOrdering)
	t.Run("egress declaration transport", TestEgressDeclarationCarriesTransportAndRejectsTamperedL7)
	t.Run("canonical JSON round trip", TestCanonicalJSONRoundTripPreservesTransport)
	t.Run("removed protocol alongside transport", TestRemovedProtocolStillRejectedAlongsideTransport)
}

func TestE2EComposeTransportWorkflows(t *testing.T) {
	TestIntegrationComposeTransportWorkflows(t)
}
