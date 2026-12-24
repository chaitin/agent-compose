package egress

import (
	"bufio"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestBuildConnectRequestIncludesHeadersAndSanitizesValues(t *testing.T) {
	raw := string(BuildConnectRequest(ConnectRequest{
		Authority:  "example.com:443",
		AuthHeader: "Basic dXNlcjpwYXNz",
		SandboxID:  "sb-1\r\nInjected: bad",
		SessionID:  "sess-1\x00",
		Marker:     "mark-1",
		PID:        42,
		Binary:     "/usr/bin/curl",
	}))

	wantLines := []string{
		"CONNECT example.com:443 HTTP/1.1",
		"Host: example.com:443",
		"Proxy-Authorization: Basic dXNlcjpwYXNz",
		IdentityHeaderSandbox + ": sb-1Injected: bad",
		IdentityHeaderSession + ": sess-1",
		IdentityHeaderMarker + ": mark-1",
		IdentityHeaderPID + ": 42",
		IdentityHeaderBinary + ": " + base64.StdEncoding.EncodeToString([]byte("/usr/bin/curl")),
	}
	for _, want := range wantLines {
		if !strings.Contains(raw, want+"\r\n") {
			t.Fatalf("CONNECT request missing %q:\n%s", want, raw)
		}
	}
	if !strings.HasSuffix(raw, "\r\n\r\n") {
		t.Fatalf("CONNECT request missing header terminator:\n%q", raw)
	}
	if strings.Contains(raw, TransportHeader) {
		t.Fatalf("TCP CONNECT request unexpectedly carries %s:\n%s", TransportHeader, raw)
	}
}

func TestBuildConnectRequestTransport(t *testing.T) {
	tests := map[string]struct {
		transport Transport
		want      string
	}{
		"empty defaults to TCP": {transport: "", want: ""},
		"explicit TCP":          {transport: TransportTCP, want: ""},
		"UDP":                   {transport: TransportUDP, want: TransportHeaderUDP},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			raw := string(BuildConnectRequest(ConnectRequest{
				Authority:  "example.com:5353",
				AuthHeader: "Basic dXNlcjpwYXNz",
				SandboxID:  "sb-1",
				Transport:  test.transport,
			}))
			if !strings.HasSuffix(raw, "\r\n\r\n") {
				t.Fatalf("CONNECT request missing header terminator:\n%q", raw)
			}
			headerLine := TransportHeader + ": " + test.want
			if test.want == "" {
				if strings.Contains(raw, TransportHeader) {
					t.Fatalf("CONNECT request unexpectedly carries %s:\n%s", TransportHeader, raw)
				}
				return
			}
			if !strings.Contains(raw, headerLine+"\r\n") {
				t.Fatalf("CONNECT request missing %q:\n%s", headerLine, raw)
			}
			if strings.Count(raw, TransportHeader) != 1 {
				t.Fatalf("CONNECT request carries %s %d times, want 1:\n%s", TransportHeader, strings.Count(raw, TransportHeader), raw)
			}
			if !strings.Contains(raw, "CONNECT example.com:5353 HTTP/1.1\r\n") {
				t.Fatalf("CONNECT request lost its request line:\n%s", raw)
			}
		})
	}
}

func TestClassifyConnectResponse(t *testing.T) {
	if err := ClassifyConnectResponse("HTTP/1.1 200 Connection Established\r\nProxy-Agent: test\r\n\r\n"); err != nil {
		t.Fatalf("200 response error = %v, want nil", err)
	}
	for _, status := range []string{"HTTP/1.1 403 Forbidden\r\n", "HTTP/1.1 407 Proxy Authentication Required\r\n"} {
		if err := ClassifyConnectResponse(status); !errors.Is(err, ErrConnectDenied) {
			t.Fatalf("ClassifyConnectResponse(%q) = %v, want ErrConnectDenied", status, err)
		}
	}
	if err := ClassifyConnectResponse("HTTP/1.1 502 Bad Gateway\r\n"); err == nil || errors.Is(err, ErrConnectDenied) {
		t.Fatalf("502 response error = %v, want non-denied error", err)
	}
	if err := ClassifyConnectResponse("bad"); err == nil {
		t.Fatalf("malformed response returned nil error")
	}
}

func TestReadConnectResponseEnforcesHeaderLimit(t *testing.T) {
	okReader := bufio.NewReader(strings.NewReader("HTTP/1.1 200 Connection Established\r\nX-Test: 1\r\n\r\n"))
	if err := ReadConnectResponse(okReader, 1024); err != nil {
		t.Fatalf("ReadConnectResponse() error = %v, want nil", err)
	}

	largeReader := bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\nX-Pad: " + strings.Repeat("a", 64) + "\r\n\r\n"))
	if err := ReadConnectResponse(largeReader, 32); err == nil {
		t.Fatalf("ReadConnectResponse() succeeded past header limit, want error")
	}
}
