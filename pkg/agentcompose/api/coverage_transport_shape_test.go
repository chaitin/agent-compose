package api

import "testing"

func TestIntegrationAPITransportWorkflows(t *testing.T) {
	t.Run("sandbox network transport round trip", TestSandboxNetworkTransportRoundTripsThroughProto)
	t.Run("network policy report transport", TestNetworkPolicyReportsToProtoCarriesTransport)
}

func TestE2EAPITransportWorkflows(t *testing.T) {
	TestIntegrationAPITransportWorkflows(t)
}
