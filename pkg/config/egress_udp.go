package config

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// Environment variables for the daemon's UDP tunnel resource bounds. The
// defaults are authoritative here: pkg/agentcompose/proxy exposes them as its
// own default constants and applies them to EgressProxyOptions values that are
// zero or negative, while the daemon reads these variables once at startup.
// The budgets count both directions of a tunnel together; over-limit datagrams
// are dropped, and a sandbox above the active-tunnel cap is refused.
const (
	// EgressUDPMaxTunnelsPerSandboxEnv bounds the concurrently active UDP
	// tunnels one sandbox may hold through the forward proxy.
	EgressUDPMaxTunnelsPerSandboxEnv = "EGRESS_UDP_MAX_TUNNELS_PER_SANDBOX"
	// EgressUDPDatagramRateEnv and EgressUDPDatagramBurstEnv bound one UDP
	// tunnel's datagram rate per second and token-bucket burst.
	EgressUDPDatagramRateEnv  = "EGRESS_UDP_DATAGRAM_RATE"
	EgressUDPDatagramBurstEnv = "EGRESS_UDP_DATAGRAM_BURST"
	// EgressUDPByteRateEnv and EgressUDPByteBurstEnv bound one UDP tunnel's
	// payload-byte rate per second and token-bucket burst.
	EgressUDPByteRateEnv  = "EGRESS_UDP_BYTE_RATE"
	EgressUDPByteBurstEnv = "EGRESS_UDP_BYTE_BURST"
)

// Default UDP tunnel resource bounds. They are deliberately generous for
// interactive QUIC/HTTP3 while bounding what one tunnel or one sandbox can pin
// in the daemon:
//
//   - 256 active tunnels per sandbox matches sandbox-init's own connected-UDP
//     stream limit (256), so a legitimate sandbox within that bound is never
//     refused by the daemon, which enforces the cap itself rather than relying
//     on init.
//   - 10,000 datagrams/s with a 20,000-datagram burst is roughly 13 MB/s at a
//     typical 1,350-byte QUIC datagram, and 64 MiB/s with a 64 MiB burst covers
//     large datagrams and handshake or startup bursts.
//
// The 2-minute idle timeout in pkg/agentcompose/proxy is unchanged.
const (
	DefaultEgressUDPMaxTunnelsPerSandbox       = 256
	DefaultEgressUDPDatagramRate               = 10000
	DefaultEgressUDPDatagramBurst              = 20000
	DefaultEgressUDPByteRate             int64 = 64 << 20
	DefaultEgressUDPByteBurst            int64 = 64 << 20
)

// EgressUDPConfig is the daemon's normalized UDP tunnel resource configuration.
// loadEgressUDPConfig always resolves every field to a positive value, from
// the environment when set and valid or from the defaults otherwise.
type EgressUDPConfig struct {
	MaxTunnelsPerSandbox int
	DatagramRate         int
	DatagramBurst        int
	ByteRate             int64
	ByteBurst            int64
}

// loadEgressUDPConfig reads and validates the UDP tunnel bounds. A malformed
// or non-positive value falls back to the default with a warning, matching the
// daemon's other positive-integer environment variables.
func loadEgressUDPConfig(logger *slog.Logger) EgressUDPConfig {
	return EgressUDPConfig{
		MaxTunnelsPerSandbox: positiveIntegerEnv(logger, EgressUDPMaxTunnelsPerSandboxEnv, DefaultEgressUDPMaxTunnelsPerSandbox),
		DatagramRate:         positiveIntegerEnv(logger, EgressUDPDatagramRateEnv, DefaultEgressUDPDatagramRate),
		DatagramBurst:        positiveIntegerEnv(logger, EgressUDPDatagramBurstEnv, DefaultEgressUDPDatagramBurst),
		ByteRate:             positiveInt64EnvStrict(logger, EgressUDPByteRateEnv, DefaultEgressUDPByteRate),
		ByteBurst:            positiveInt64EnvStrict(logger, EgressUDPByteBurstEnv, DefaultEgressUDPByteBurst),
	}
}

// positiveIntegerEnv parses a strictly decimal, positive integer. Unlike the
// older positiveIntEnv helper it rejects trailing characters, so a typo such
// as "12x" keeps the default instead of silently applying 12.
func positiveIntegerEnv(logger *slog.Logger, name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		logger.Warn("failed to parse positive integer environment variable", "name", name, "value", raw, "error", err)
		return fallback
	}
	return parsed
}

func positiveInt64EnvStrict(logger *slog.Logger, name string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || parsed <= 0 {
		logger.Warn("failed to parse positive integer environment variable", "name", name, "value", raw, "error", err)
		return fallback
	}
	return parsed
}
