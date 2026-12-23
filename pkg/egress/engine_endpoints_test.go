package egress

import "testing"

func TestEngineEndpointsIncludeCapabilityProxyAndPlatformResources(t *testing.T) {
	endpoints, err := EngineEndpoints(EngineEndpointConfig{
		RuntimeBaseURL:          "http://host.docker.internal:7410",
		TelemetryEndpoint:       "https://otel.example.com",
		CapabilityProxyTarget:   "agent-compose:7420",
		PlatformResourceBaseURL: "http://server:8080",
	})
	if err != nil {
		t.Fatalf("EngineEndpoints returned error: %v", err)
	}
	if len(endpoints) != 4 {
		t.Fatalf("endpoints = %+v, want facade, telemetry, capability proxy, and platform resources", endpoints)
	}
	wants := []struct {
		purpose  EndpointPurpose
		source   string
		endpoint string
	}{
		{purpose: PurposeLLMFacade, source: SourceRuntimeBaseURL, endpoint: "host.docker.internal:7410/http"},
		{purpose: PurposeTelemetry, source: SourceAgentTelemetryOTLPEnd, endpoint: "otel.example.com:443/https"},
		{purpose: PurposeCapabilityProxy, source: SourceCapabilityProxyTarget, endpoint: "agent-compose:7420/any"},
		{purpose: PurposePlatformResources, source: SourceCapabilityGatewayAddr, endpoint: "server:8080/any"},
	}
	for index, want := range wants {
		got := endpoints[index]
		if got.Purpose != want.purpose || got.Source != want.source || got.Endpoint.Name() != want.endpoint {
			t.Fatalf("endpoints[%d] = %+v, want purpose=%q source=%q endpoint=%q", index, got, want.purpose, want.source, want.endpoint)
		}
		if err := got.Validate(); err != nil {
			t.Fatalf("endpoints[%d].Validate() = %v", index, err)
		}
	}
	if endpoints[2].Endpoint.Protocol != ProtocolAny || endpoints[3].Endpoint.Protocol != ProtocolAny {
		t.Fatalf("capability and platform protocols = %q, %q, want any", endpoints[2].Endpoint.Protocol, endpoints[3].Endpoint.Protocol)
	}
}

func TestEngineEndpointsCapabilityProxyTargetForms(t *testing.T) {
	tests := []struct {
		name     string
		target   string
		wantHost string
		wantPort int
		wantErr  bool
	}{
		{name: "bare host and port", target: "agent-compose:7420", wantHost: "agent-compose", wantPort: 7420},
		{name: "bare IPv6 host and port", target: "[2001:db8::1]:7420", wantHost: "2001:db8::1", wantPort: 7420},
		{name: "http URL explicit port", target: "http://cap.example:7420", wantHost: "cap.example", wantPort: 7420},
		{name: "http URL default port", target: "http://cap.example", wantHost: "cap.example", wantPort: 80},
		{name: "https URL default port", target: "https://cap.example", wantHost: "cap.example", wantPort: 443},
		{name: "uppercase URL host", target: "HTTPS://CAP.Example/mcp", wantHost: "cap.example", wantPort: 443},
		{name: "bare host without port", target: "agent-compose", wantErr: true},
		{name: "bare with path", target: "agent-compose:7420/path", wantErr: true},
		{name: "unsupported scheme", target: "ftp://cap.example", wantErr: true},
		{name: "invalid port", target: "agent-compose:99999", wantErr: true},
		{name: "userinfo is rejected for bare form", target: "user@agent-compose:7420", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			endpoints, err := EngineEndpoints(EngineEndpointConfig{CapabilityProxyTarget: test.target})
			if test.wantErr {
				if err == nil {
					t.Fatalf("EngineEndpoints(%q) = %+v, want an error", test.target, endpoints)
				}
				return
			}
			if err != nil {
				t.Fatalf("EngineEndpoints(%q) error = %v", test.target, err)
			}
			if len(endpoints) != 1 {
				t.Fatalf("EngineEndpoints(%q) = %+v, want one endpoint", test.target, endpoints)
			}
			got := endpoints[0]
			if got.Purpose != PurposeCapabilityProxy || got.Source != SourceCapabilityProxyTarget {
				t.Fatalf("endpoint = %+v, want capability proxy with its source", got)
			}
			if got.Endpoint.Host != test.wantHost || got.Endpoint.Port != test.wantPort || got.Endpoint.Protocol != ProtocolAny {
				t.Fatalf("endpoint = %+v, want host=%q port=%d protocol=%q", got.Endpoint, test.wantHost, test.wantPort, ProtocolAny)
			}
		})
	}
}

func TestEngineEndpointsPlatformResourceForms(t *testing.T) {
	tests := []struct {
		name     string
		address  string
		wantHost string
		wantPort int
		wantErr  bool
	}{
		{name: "http origin with port", address: "http://server:8080", wantHost: "server", wantPort: 8080},
		{name: "https origin default port", address: "https://adp.example", wantHost: "adp.example", wantPort: 443},
		{name: "http origin default port", address: "http://adp.example", wantHost: "adp.example", wantPort: 80},
		{name: "invalid scheme", address: "ftp://adp.example", wantErr: true},
		{name: "missing host", address: "http:///path", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			endpoints, err := EngineEndpoints(EngineEndpointConfig{PlatformResourceBaseURL: test.address})
			if test.wantErr {
				if err == nil {
					t.Fatalf("EngineEndpoints(%q) = %+v, want an error", test.address, endpoints)
				}
				return
			}
			if err != nil {
				t.Fatalf("EngineEndpoints(%q) error = %v", test.address, err)
			}
			if len(endpoints) != 1 {
				t.Fatalf("EngineEndpoints(%q) = %+v, want one endpoint", test.address, endpoints)
			}
			got := endpoints[0]
			if got.Purpose != PurposePlatformResources || got.Source != SourceCapabilityGatewayAddr {
				t.Fatalf("endpoint = %+v, want platform resources with its source", got)
			}
			if got.Endpoint.Host != test.wantHost || got.Endpoint.Port != test.wantPort || got.Endpoint.Protocol != ProtocolAny {
				t.Fatalf("endpoint = %+v, want host=%q port=%d protocol=%q", got.Endpoint, test.wantHost, test.wantPort, ProtocolAny)
			}
		})
	}
}

func TestEngineEndpointValidateAcceptsEveryPurposeAndRejectsUnknown(t *testing.T) {
	for _, purpose := range []EndpointPurpose{PurposeLLMFacade, PurposeTelemetry, PurposeCapabilityProxy, PurposePlatformResources} {
		endpoint := EngineEndpoint{
			Purpose:  purpose,
			Endpoint: Endpoint{Host: "engine.example", Port: 7420, Protocol: ProtocolAny},
			Source:   "test",
		}
		if err := endpoint.Validate(); err != nil {
			t.Fatalf("Validate(%q) = %v, want nil", purpose, err)
		}
	}
	unknown := EngineEndpoint{
		Purpose:  EndpointPurpose("other"),
		Endpoint: Endpoint{Host: "engine.example", Port: 7420, Protocol: ProtocolAny},
		Source:   "test",
	}
	if err := unknown.Validate(); err == nil {
		t.Fatal("Validate accepted an unknown engine endpoint purpose")
	}
	unsourced := EngineEndpoint{
		Purpose:  PurposeCapabilityProxy,
		Endpoint: Endpoint{Host: "engine.example", Port: 7420, Protocol: ProtocolAny},
	}
	if err := unsourced.Validate(); err == nil {
		t.Fatal("Validate accepted an engine endpoint with no source")
	}
}
