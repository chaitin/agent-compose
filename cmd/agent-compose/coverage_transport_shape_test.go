package main

import "testing"

func TestIntegrationCLINetworkTransportReportWorkflows(t *testing.T) {
	t.Run("compose network policy report transport", TestWriteComposeNetworkPolicyReportShowsTransport)
}

func TestE2ECLINetworkTransportReportWorkflows(t *testing.T) {
	TestIntegrationCLINetworkTransportReportWorkflows(t)
}
