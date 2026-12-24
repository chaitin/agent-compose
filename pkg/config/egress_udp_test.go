package config

import (
	"io"
	"log/slog"
	"testing"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func clearEgressUDPEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		EgressUDPMaxTunnelsPerSandboxEnv,
		EgressUDPDatagramRateEnv,
		EgressUDPDatagramBurstEnv,
		EgressUDPByteRateEnv,
		EgressUDPByteBurstEnv,
	} {
		t.Setenv(name, "")
	}
}

func TestEgressUDPEnvVarNames(t *testing.T) {
	pairs := map[string]string{
		EgressUDPMaxTunnelsPerSandboxEnv: "EGRESS_UDP_MAX_TUNNELS_PER_SANDBOX",
		EgressUDPDatagramRateEnv:         "EGRESS_UDP_DATAGRAM_RATE",
		EgressUDPDatagramBurstEnv:        "EGRESS_UDP_DATAGRAM_BURST",
		EgressUDPByteRateEnv:             "EGRESS_UDP_BYTE_RATE",
		EgressUDPByteBurstEnv:            "EGRESS_UDP_BYTE_BURST",
	}
	for got, want := range pairs {
		if got != want {
			t.Fatalf("env var constant = %q, want %q", got, want)
		}
	}
}

func TestEgressUDPDefaults(t *testing.T) {
	clearEgressUDPEnv(t)
	got := loadEgressUDPConfig(discardLogger())
	want := EgressUDPConfig{
		MaxTunnelsPerSandbox: 256,
		DatagramRate:         10000,
		DatagramBurst:        20000,
		ByteRate:             64 << 20,
		ByteBurst:            64 << 20,
	}
	if got != want {
		t.Fatalf("loadEgressUDPConfig() = %+v, want %+v", got, want)
	}
}

func TestEgressUDPParsesEnvironmentOverrides(t *testing.T) {
	clearEgressUDPEnv(t)
	t.Setenv(EgressUDPMaxTunnelsPerSandboxEnv, "17")
	t.Setenv(EgressUDPDatagramRateEnv, "2500")
	t.Setenv(EgressUDPDatagramBurstEnv, "4000")
	t.Setenv(EgressUDPByteRateEnv, "1048576")
	t.Setenv(EgressUDPByteBurstEnv, "2097152")
	got := loadEgressUDPConfig(discardLogger())
	want := EgressUDPConfig{
		MaxTunnelsPerSandbox: 17,
		DatagramRate:         2500,
		DatagramBurst:        4000,
		ByteRate:             1048576,
		ByteBurst:            2097152,
	}
	if got != want {
		t.Fatalf("loadEgressUDPConfig() = %+v, want %+v", got, want)
	}
}

func TestEgressUDPRejectsInvalidValuesByKeepingDefaults(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "not a number", value: "many"},
		{name: "zero", value: "0"},
		{name: "negative", value: "-4"},
		{name: "trailing garbage", value: "12x"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clearEgressUDPEnv(t)
			for _, name := range []string{
				EgressUDPMaxTunnelsPerSandboxEnv,
				EgressUDPDatagramRateEnv,
				EgressUDPDatagramBurstEnv,
				EgressUDPByteRateEnv,
				EgressUDPByteBurstEnv,
			} {
				t.Setenv(name, test.value)
			}
			got := loadEgressUDPConfig(discardLogger())
			if got != (EgressUDPConfig{
				MaxTunnelsPerSandbox: DefaultEgressUDPMaxTunnelsPerSandbox,
				DatagramRate:         DefaultEgressUDPDatagramRate,
				DatagramBurst:        DefaultEgressUDPDatagramBurst,
				ByteRate:             DefaultEgressUDPByteRate,
				ByteBurst:            DefaultEgressUDPByteBurst,
			}) {
				t.Fatalf("loadEgressUDPConfig() = %+v, want every invalid value to keep its default", got)
			}
		})
	}
}
