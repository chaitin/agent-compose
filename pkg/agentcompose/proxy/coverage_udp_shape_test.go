package proxy

import "testing"

// UDP tunnel policy, framing, rate limiting and per-sandbox admission are
// proxy-boundary behavior, so the broader coverage shapes exercise them too.
func TestIntegrationProxyUDPRelayWorkflows(t *testing.T) {
	t.Run("normalize limits", TestNormalizeUDPRateLimitsAppliesDefaults)
	t.Run("rate limiter budgets", TestUDPTunnelRateLimiterBudgetsAndRefill)
	t.Run("tunnel table concurrency", TestUDPTunnelTableEnforcesCapConcurrently)
	t.Run("tunnels an allowed UDP connect", TestEgressProxyTunnelsAnAllowedUDPConnect)
	t.Run("pipelined UDP datagram", TestEgressProxyTunnelsAUDPDatagramSentWithTheConnectRequest)
	t.Run("large datagram", TestEgressProxyUDPTunnelPreservesLargeDatagram)
	t.Run("denies UDP connect by policy", TestEgressProxyDeniesUDPConnectByPolicy)
	t.Run("reuses destination guards", TestEgressProxyUDPReusesDestinationGuards)
	t.Run("dial failure is 502", TestEgressProxyUDPUpstreamDialFailureReturns502)
	t.Run("client close closes upstream", TestEgressProxyUDPTunnelClosesUpstreamWhenClientCloses)
	t.Run("oversized frame rejected", TestEgressProxyUDPTunnelRejectsOversizedFrame)
	t.Run("context cancellation stops relay", TestRelayUDPFramesStopsOnContextCancellation)
	t.Run("idle tunnel closes", TestEgressProxyUDPTunnelClosesIdleTunnel)
	t.Run("idle timeout error is normal", TestRelayUDPFramesIdleTimeoutReturnsNil)
	t.Run("meaningful error ignores idle deadline", TestMeaningfulRelayErrorIgnoresIdleDeadline)
	t.Run("idle refresh interval", TestUDPIdleRefreshInterval)
	t.Run("single write per frame", TestDatagramsToClientFramesWritesOneWritePerFrame)
	t.Run("short writes", TestDatagramsToClientFramesShortWrites)
	t.Run("oversized upstream datagram rejected", TestDatagramsToClientFramesRejectsOversizedUpstreamDatagram)
	t.Run("rate-limited datagram dropped", TestDatagramsToClientFramesDropsRateLimitedDatagram)
	t.Run("frame encoders agree", TestUDPFrameEncodersAgree)
	t.Run("idle deadline refresh throttled", TestRelayUDPFramesThrottlesIdleDeadlineRefresh)
	t.Run("invalid UDP negotiation rejected", TestEgressProxyRejectsInvalidUDPNegotiation)
	t.Run("caps active tunnels per sandbox", TestEgressProxyCapsActiveUDPTunnelsPerSandbox)
	t.Run("releases slot after dial failure", TestEgressProxyReleasesUDPSlotWhenDialFails)
	t.Run("rate limits datagrams while keeping tunnel", TestEgressProxyRateLimitsUDPDatagramsAndKeepsTunnelOpen)
	t.Run("rate limits bytes across directions", TestEgressProxyRateLimitsUDPBytesAcrossBothDirections)
	t.Run("healthy bidirectional flow under defaults", TestEgressProxyUDPDefaultsCarryAHealthyBidirectionalFlow)
	t.Run("limits do not affect TCP tunnels", TestEgressProxyUDPLimitsDoNotAffectTCPTunnels)
	t.Run("concurrent connects respect cap", TestEgressProxyConcurrentUDPConnectsRespectPerSandboxCap)
}

func TestE2EProxyUDPRelayWorkflows(t *testing.T) {
	TestIntegrationProxyUDPRelayWorkflows(t)
}
