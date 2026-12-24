package sandboxsupervisor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
)

func (s *Server) handleConnect(ctx context.Context, conn net.Conn, reader *bufio.Reader, request Request) {
	s.handleTunnel(ctx, conn, reader, request, egress.TransportTCP)
}

func (s *Server) handleUDP(ctx context.Context, conn net.Conn, reader *bufio.Reader, request Request) {
	s.handleTunnel(ctx, conn, reader, request, egress.TransportUDP)
}

// handleTunnel validates the destination, opens the upstream path for the
// requested transport, answers the handshake, and relays the byte stream. The
// supervisor never parses the payload: for UDP, the daemon proxy owns the
// datagram framing, policy decision, and actual UDP upstream.
func (s *Server) handleTunnel(ctx context.Context, conn net.Conn, reader *bufio.Reader, request Request, transport egress.Transport) {
	destination, err := NormalizeEndpoint(request.Destination)
	if err != nil {
		_ = WriteResponse(conn, Response{Reason: "invalid destination"})
		return
	}
	upstream, upstreamReader, err := s.open(ctx, request, destination, transport)
	if err != nil {
		s.logger.Info("sandbox supervisor denied a destination", "sandbox_id", s.options.SandboxID, "destination", destination, "transport", transport, "error", err)
		reason := "destination unavailable"
		if transport == egress.TransportUDP {
			reason = "UDP tunnel unavailable"
		}
		_ = WriteResponse(conn, Response{Reason: reason})
		return
	}
	defer func() { _ = upstream.Close() }()
	if err := WriteResponse(conn, Response{OK: true}); err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	s.logger.Debug("sandbox supervisor relay started", "sandbox_id", s.options.SandboxID, "destination", destination, "transport", transport)
	relay(conn, reader, upstream, upstreamReader)
}

// open connects the relay to the destination. Engine-owned endpoints are
// connected directly for TCP only; everything else is a CONNECT through the
// daemon proxy, so the daemon remains the policy decision point for ordinary
// egress. UDP tunnels always use the proxy: DirectEndpoints are TCP engine
// endpoints and must never bypass the proxy's UDP policy.
func (s *Server) open(ctx context.Context, request Request, destination string, transport egress.Transport) (net.Conn, *bufio.Reader, error) {
	dialer := &net.Dialer{Timeout: s.timeout}
	if transport == egress.TransportTCP {
		if _, direct := s.direct[destination]; direct {
			conn, err := dialer.DialContext(ctx, "tcp", destination)
			if err != nil {
				return nil, nil, fmt.Errorf("connect engine endpoint: %w", err)
			}
			return conn, bufio.NewReader(conn), nil
		}
	}
	if s.proxy == nil {
		return nil, nil, errors.New("no daemon proxy is configured")
	}
	conn, err := dialer.DialContext(ctx, "tcp", s.proxy.address)
	if err != nil {
		return nil, nil, fmt.Errorf("connect daemon proxy: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(s.timeout)); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	requestBytes := egress.BuildConnectRequest(egress.ConnectRequest{
		Authority:  destination,
		AuthHeader: s.proxy.authHeader,
		SandboxID:  s.options.SandboxID,
		SessionID:  request.SessionID,
		Marker:     request.Marker,
		PID:        request.PID,
		Binary:     request.Binary,
		Transport:  transport,
	})
	if _, err := conn.Write(requestBytes); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("write proxy CONNECT: %w", err)
	}
	reader := bufio.NewReader(conn)
	if err := egress.ReadConnectResponse(reader, proxyHeaderLimit); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, reader, nil
}

// relay copies bytes in both directions until either side closes. Closing
// both connections after the first EOF prevents the second copy goroutine from
// pinning the supervisor after the workload is gone. The readers are preserved
// because the handshake reader may already hold bytes the client pipelined.
func relay(client net.Conn, clientReader io.Reader, upstream net.Conn, upstreamReader io.Reader) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, clientReader)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstreamReader)
		done <- struct{}{}
	}()
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
}
