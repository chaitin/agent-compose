package config

import (
	"strings"
	"testing"
)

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
			t.Setenv("K8S_RUNTIME_BASE_URL", "")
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

func TestSplitRuntimeGuestURLs(t *testing.T) {
	t.Setenv("DATA_ROOT", t.TempDir())
	t.Setenv("HTTP_LISTEN", "127.0.0.1:7410")
	for _, name := range []string{"AGENT_COMPOSE_RUNTIME_BASE_URL", "K8S_RUNTIME_BASE_URL"} {
		for _, tc := range []struct{ base, problem string }{
			{"http://127.0.0.1:7412", "loopback"},
			{"http://127.42.0.5:7412", "loopback"},
			{"http://[::1]:7412", "loopback"},
			{"http://[::ffff:127.0.0.1]:7412", "loopback"},
			{"http://localhost:7412", "loopback"},
			{"http://LOCALHOST.:7412", "loopback"},
			{"https://engine.example:7412", "HTTP"},
			{"http://engine.example:7412/prefix", "path"},
			{"http://engine.example:7412?", "query"},
			{"http://engine.example:7412?option", "query"},
			{"http://engine.example:7412#part", "fragment"},
			{"http://engine.example:7412#", "fragment"},
			{"http://engine.example:7410", "7412"},
			{"http://0.0.0.0:7412", "guest-reachable"},
		} {
			t.Run(name+"/"+tc.base, func(t *testing.T) {
				t.Setenv(RuntimeListenAddrEnvName, "engine.example:7412")
				t.Setenv("AGENT_COMPOSE_RUNTIME_BASE_URL", "")
				t.Setenv("K8S_RUNTIME_BASE_URL", "")
				t.Setenv(name, tc.base)
				_, err := NewConfig(newConfigTestInjector())
				if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), tc.problem) {
					t.Fatalf("expected %s error mentioning %q, got %v", name, tc.problem, err)
				}
				if tc.problem == "7412" && !strings.Contains(err.Error(), tc.base) {
					t.Errorf("port mismatch did not identify the effective URL: %v", err)
				}
			})
		}
	}
}

func TestSplitRuntimePodOverride(t *testing.T) {
	t.Setenv("DATA_ROOT", t.TempDir())
	t.Setenv("HTTP_LISTEN", "")
	t.Setenv(RuntimeListenAddrEnvName, ":80")
	t.Setenv("AGENT_COMPOSE_RUNTIME_BASE_URL", "http://engine.example")
	t.Setenv("K8S_RUNTIME_BASE_URL", "HTTP://pods.example/")
	cfg, err := NewConfig(newConfigTestInjector())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RuntimeBaseURL != "http://engine.example:80" || cfg.K8sRuntimeBaseURL != "http://pods.example:80" {
		t.Errorf("unexpected guest URLs %q and %q", cfg.RuntimeBaseURL, cfg.K8sRuntimeBaseURL)
	}
}

func TestSplitRuntimeDerivedLoopback(t *testing.T) {
	t.Setenv("DATA_ROOT", t.TempDir())
	t.Setenv("HTTP_LISTEN", "")
	t.Setenv("AGENT_COMPOSE_RUNTIME_BASE_URL", "")
	t.Setenv("K8S_RUNTIME_BASE_URL", "")
	for _, listen := range []string{"127.0.0.1:7412", "127.42.0.5:7412", "[::1]:7412", "localhost:7412", "LOCALHOST.:7412"} {
		t.Setenv(RuntimeListenAddrEnvName, listen)
		if _, err := NewConfig(newConfigTestInjector()); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("derived guest address for %s: expected loopback error, got %v", listen, err)
		}
	}
}
