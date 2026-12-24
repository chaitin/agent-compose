package egress

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ErrConnectDenied reports that the egress proxy rejected a CONNECT request
// with HTTP 403 or 407.
var ErrConnectDenied = errors.New("proxy denied CONNECT destination")

// ConnectRequest carries the destination authority, proxy authorization, and
// sandbox attribution headers for a mediated HTTP CONNECT handshake.
type ConnectRequest struct {
	Authority  string
	AuthHeader string
	SandboxID  string
	SessionID  string
	Marker     string
	PID        int
	Binary     string
	// Transport optionally negotiates a non-TCP tunnel. Empty and
	// TransportTCP keep the historical TCP CONNECT request unchanged; UDP adds
	// the TransportHeader so the proxy opens a UDP tunnel.
	Transport Transport
}

// BuildConnectRequest renders an HTTP/1.1 CONNECT request with sanitized
// attribution headers and an optional transport negotiation header.
func BuildConnectRequest(req ConnectRequest) []byte {
	var builder strings.Builder
	builder.WriteString("CONNECT ")
	builder.WriteString(req.Authority)
	builder.WriteString(" HTTP/1.1\r\nHost: ")
	builder.WriteString(req.Authority)
	builder.WriteString("\r\n")
	if req.AuthHeader != "" {
		builder.WriteString("Proxy-Authorization: ")
		builder.WriteString(req.AuthHeader)
		builder.WriteString("\r\n")
	}
	writeConnectHeader(&builder, IdentityHeaderSandbox, req.SandboxID)
	writeConnectHeader(&builder, IdentityHeaderSession, req.SessionID)
	writeConnectHeader(&builder, IdentityHeaderMarker, req.Marker)
	if req.PID > 0 {
		writeConnectHeader(&builder, IdentityHeaderPID, strconv.Itoa(req.PID))
	}
	if req.Binary != "" {
		// Base64 keeps an arbitrary executable path from breaking the request
		// line or injecting another header. The proxy validates the decoded
		// value as an absolute executable path.
		writeConnectHeader(&builder, IdentityHeaderBinary, base64.StdEncoding.EncodeToString([]byte(req.Binary)))
	}
	if transport := strings.TrimSpace(string(req.Transport)); transport != "" && !strings.EqualFold(transport, string(TransportTCP)) {
		writeConnectHeader(&builder, TransportHeader, transport)
	}
	builder.WriteString("\r\n")
	return []byte(builder.String())
}

func writeConnectHeader(builder *strings.Builder, name, value string) {
	value = strings.Map(func(character rune) rune {
		if character == '\r' || character == '\n' || character == '\x00' {
			return -1
		}
		return character
	}, strings.TrimSpace(value))
	if value == "" {
		return
	}
	builder.WriteString(name)
	builder.WriteString(": ")
	builder.WriteString(value)
	builder.WriteString("\r\n")
}

// ClassifyConnectResponse classifies the HTTP status line of a proxy CONNECT
// response header.
func ClassifyConnectResponse(header string) error {
	statusLine := header
	if index := strings.IndexByte(statusLine, '\n'); index >= 0 {
		statusLine = statusLine[:index]
	}
	statusLine = strings.TrimRight(statusLine, "\r\n")
	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		return fmt.Errorf("malformed proxy CONNECT response %q", statusLine)
	}
	switch fields[1] {
	case "200":
		return nil
	case "403", "407":
		return ErrConnectDenied
	default:
		return fmt.Errorf("proxy CONNECT answered %s", fields[1])
	}
}

// ReadConnectResponse reads a proxy CONNECT response header from reader,
// bounding the total header size by maxHeaderBytes, and classifies the status.
func ReadConnectResponse(reader *bufio.Reader, maxHeaderBytes int) error {
	status := ""
	total := 0
	for {
		line, err := reader.ReadString('\n')
		total += len(line)
		if err != nil {
			return fmt.Errorf("read proxy CONNECT response: %w", err)
		}
		if maxHeaderBytes > 0 && total > maxHeaderBytes {
			return errors.New("proxy CONNECT response header is too large")
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			return ClassifyConnectResponse(status)
		}
		if status == "" {
			status = trimmed
		}
	}
}
