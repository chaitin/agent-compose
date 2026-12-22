//go:build linux

package sandboxinit

import "testing"

func TestIntegrationSandboxInitUDPWorkflows(t *testing.T) {
	t.Run("DNS eviction prefers DNS mappings", TestDNSEvictionPrefersDNSMappingsOverRelayMappings)
	t.Run("frame protocol", TestUDPTunnelFrameProtocol)
	t.Run("connect request attribution", TestUDPConnectRequestCarriesTransportAndAttribution)
	t.Run("reply mapping matches peer", TestUDPRelayMappingRestoresOnlyMatchingPeer)
	t.Run("connected tunnel allows and restores source", TestInitEgressUDPConnectedTunnelAllowsAndRestoresSource)
	t.Run("connected tunnel denies", TestInitEgressUDPConnectedTunnelDenies)
	t.Run("connected tunnel unreachable", TestInitEgressUDPConnectedTunnelUnreachableFailsClosed)
	t.Run("connected tunnel DNS target", TestInitEgressUDPConnectedTunnelDNSTarget)
	t.Run("connected tunnel sendmmsg", TestInitEgressUDPConnectedTunnelSendmmsg)
	t.Run("connected tunnel IPv6", TestInitEgressUDPConnectedTunnelIPv6)
	t.Run("recvfrom flags and EAGAIN", TestInitEgressUDPRecvfromFlagsAndEAGAIN)
	t.Run("Go UDP client", TestInitEgressUDPGoClient)
	t.Run("concurrent exec sessions", TestInitEgressUDPConcurrentExecSessions)
	t.Run("disconnect cleans relay", TestInitEgressUDPDisconnectCleansRelay)
	t.Run("idle stream cleanup", TestUDPRelayStreamIdleTimeoutCleansUp)
	t.Run("supervisor close stops streams", TestUDPRelaySupervisorCloseStopsStreams)
	t.Run("tunnel close stops both directions", TestUDPRelayTunnelCloseStopsBothDirectionsImmediately)
	t.Run("relay without proxy fails closed", TestUDPRelayWithoutDaemonProxyFailsClosed)
	t.Run("concurrent streams stay independent", TestUDPRelayConcurrentStreamsStayIndependent)
	t.Run("stream limit prunes closed sockets", TestUDPRelayStreamLimitPrunesClosedSockets)
	t.Run("wildcard-bound socket", TestUDPRelaySupportsWildcardBoundSocket)
	t.Run("non-loopback bound socket rejected", TestUDPRelayRejectsNonLoopbackBoundSocket)
	t.Run("stream replacement", TestUDPRelayStreamReplacesAPreviousStream)
	t.Run("unconnected concrete local bind", TestInitEgressUDPUnconnectedConcreteLocalBind)
	t.Run("unconnected IPv6 destinations", TestInitEgressUDPUnconnectedIPv6Destinations)
	t.Run("unconnected sendmmsg reuses flow", TestInitEgressUDPUnconnectedSendmmsgReusesOneFlow)
	t.Run("unconnected supervisor denial", TestInitEgressUDPUnconnectedSupervisorDenialFailsClosed)
	t.Run("connected explicit send reuses relay", TestInitEgressUDPConnectedExplicitSendReusesRelay)
	t.Run("unconnected concurrent sessions", TestInitEgressUDPUnconnectedConcurrentSessions)
	t.Run("flow restores per-destination source", TestUDPUnconnectedFlowRestoresPerDestinationSource)
	t.Run("flow idle timeout and cleanup", TestUDPUnconnectedFlowIdleTimeoutAndCloseCleanup)
	t.Run("flow and stream limits", TestUDPUnconnectedFlowAndStreamLimits)
	t.Run("per-socket flow limit", TestUDPUnconnectedFlowPerSocketLimitAndConcurrentAcquire)
	t.Run("flow source restore stays separate", TestUDPUnconnectedFlowRestoreKeepsFlowsSeparate)
	t.Run("flow bound addresses", TestUDPUnconnectedFlowBoundAddresses)
	t.Run("concurrent flow acquire", TestUDPUnconnectedFlowConcurrentAcquireSameDestination)
	t.Run("control parsing", TestUDPControlParsing)
	t.Run("GSO segmentation", TestUDPGSOSegments)
	t.Run("GSO partial send", TestUDPControlGSOPartialSend)
}

func TestE2ESandboxInitUDPWorkflows(t *testing.T) {
	TestIntegrationSandboxInitUDPWorkflows(t)
}
