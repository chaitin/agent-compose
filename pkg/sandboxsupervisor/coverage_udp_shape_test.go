package sandboxsupervisor

import "testing"

func TestIntegrationSupervisorUDPWorkflows(t *testing.T) {
	t.Run("connects UDP tunnel through proxy", TestServerConnectsUDPTunnelThroughTheDaemonProxy)
	t.Run("ignores direct endpoints", TestServerUDPTunnelIgnoresDirectEndpoints)
	t.Run("fails closed when proxy denies", TestServerUDPFailsClosedWhenProxyDenies)
	t.Run("fails closed when proxy unreachable", TestServerUDPFailsClosedWhenProxyIsUnreachable)
	t.Run("relay closes when proxy ends", TestServerUDPRelayClosesWhenProxyEnds)
	t.Run("relay closes upstream when client ends", TestServerUDPRelayClosesUpstreamWhenClientEnds)
	t.Run("preserves pipelined frame", TestServerUDPRelayPreservesPipelinedClientFrame)
	t.Run("client fails closed against legacy supervisor", TestClientUDPFailsClosedAgainstLegacySupervisor)
	t.Run("server rejects unknown operation", TestServerRejectsUnknownOperation)
}

func TestE2ESupervisorUDPWorkflows(t *testing.T) {
	TestIntegrationSupervisorUDPWorkflows(t)
}
