package config

import "testing"

func TestRuntimeListenerConfig(t *testing.T) {
	for _, tc := range []struct {
		name, listen, base, want string
		wantErr                  bool
	}{
		{name: "shared by default"},
		{name: "existing external URL", base: "http://engine.example:7411/", want: "http://engine.example:7411"},
		{name: "concrete host", listen: "engine.example:7411", want: "http://engine.example:7411"},
		{name: "IPv6", listen: "[2001:db8::1]:7411", want: "http://[2001:db8::1]:7411"},
		{name: "explicit guest address", listen: ":7411", base: "http://engine.example:7411/", want: "http://engine.example:7411"},
		{name: "uppercase HTTP scheme normalized", listen: ":7411", base: "HTTP://engine.example:7411/", want: "http://engine.example:7411"},
		{name: "default HTTP port", listen: ":80", base: "http://engine.example", want: "http://engine.example:80"},
		{name: "invalid address", listen: "engine.example", wantErr: true},
		{name: "dynamic port", listen: ":0", wantErr: true},
		{name: "overlapping port", listen: "engine.example:7410", wantErr: true},
		{name: "wildcard without guest address", listen: "[::]:7411", wantErr: true},
		{name: "stale management URL", listen: ":7411", base: "http://engine.example:7410", wantErr: true},
		{name: "unspecified guest address", listen: ":7411", base: "http://[::]:7411", wantErr: true},
		{name: "wrong scheme", listen: ":7411", base: "tcp://engine.example:7411", wantErr: true},
		{name: "https scheme rejected", listen: ":7411", base: "https://engine.example:7411", wantErr: true},
		{name: "path rejected", listen: ":7411", base: "http://engine.example:7411/prefix", wantErr: true},
		{name: "query", listen: ":7411", base: "http://engine.example:7411/?v=1", wantErr: true},
		{name: "wildcard guest host", listen: ":7411", base: "http://*.example:7411", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DATA_ROOT", t.TempDir())
			t.Setenv("HTTP_LISTEN", "127.0.0.1:7410")
			t.Setenv("AGENT_COMPOSE_RUNTIME_LISTEN_ADDR", tc.listen)
			t.Setenv("AGENT_COMPOSE_RUNTIME_BASE_URL", tc.base)
			cfg, err := NewConfig(newConfigTestInjector())
			if (err != nil) != tc.wantErr {
				t.Fatalf("NewConfig error = %v, want error %t", err, tc.wantErr)
			}
			if err == nil && (cfg.RuntimeListenAddr != tc.listen || cfg.RuntimeBaseURL != tc.want) {
				t.Fatalf("listener = %q, base URL = %q, want %q and %q", cfg.RuntimeListenAddr, cfg.RuntimeBaseURL, tc.listen, tc.want)
			}
		})
	}
}
