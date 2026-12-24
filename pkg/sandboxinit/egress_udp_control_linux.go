//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/chaitin/agent-compose/pkg/egress"
	"golang.org/x/sys/unix"
)

const (
	// egressControlDataLimit bounds the control buffer init is willing to read
	// from a target sendmsg. QUIC ECN + GSO control messages are 48 bytes; the
	// bound stops a workload from forcing a large target-memory read.
	egressControlDataLimit = 4096
	// egressCmsgHeaderSize and egressCmsgAlignment mirror the 64-bit Linux
	// struct cmsghdr: size_t length, int level, int type, eight-byte aligned.
	egressCmsgHeaderSize = 16
	egressCmsgAlignment  = 8
	// egressUDPGSOMaxSegments bounds one GSO send's datagram count. Linux
	// accepts larger batches; QUIC batches stay well below this and the limit
	// prevents a tiny segment size from causing an unbounded write loop.
	egressUDPGSOMaxSegments = 64
)

var (
	errUDPControlTooLarge   = errors.New("sendmsg control data exceeds the mediated limit")
	errUDPControlMalformed  = errors.New("malformed sendmsg control data")
	errUDPControlUnknown    = errors.New("unsupported sendmsg control data")
	errUDPControlECNFamily  = errors.New("ECN control message does not match the socket family")
	errUDPControlInvalidGSO = errors.New("invalid UDP GSO control message")
)

// udpControl is the subset of sendmsg ancillary data init can mediate.
// ECN metadata is validated and dropped because the UDP-over-TCP tunnel
// carries no IP header; GSO is emulated by splitting payloads into datagrams
// over the same flow.
type udpControl struct {
	ecnIPv4 bool
	ecnIPv6 bool
	gsoSize uint16
}

func (c udpControl) hasGSO() bool { return c.gsoSize != 0 }

// readSendmsgControl copies the control buffer of one sendmsg/sendmmsg
// message out of the target. A non-null pointer with a zero length is ignored
// by Linux, while a length without a pointer is malformed.
func readSendmsgControl(pid int, pointer, length uint64) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	if pointer == 0 {
		return nil, errUDPControlMalformed
	}
	if length > egressControlDataLimit {
		return nil, errUDPControlTooLarge
	}
	data, err := readTargetMemoryBytes(pid, pointer, int(length))
	if err != nil {
		return nil, err
	}
	return data, nil
}

// parseUDPControl validates a Linux control buffer. Only ECN (IP_TOS or
// IPV6_TCLASS) and UDP_SEGMENT GSO messages are accepted; every other level,
// type, length, or malformed cmsg is rejected fail-closed.
func parseUDPControl(data []byte) (udpControl, error) {
	var control udpControl
	for offset := 0; offset < len(data); {
		remaining := len(data) - offset
		if remaining < egressCmsgHeaderSize {
			return udpControl{}, errUDPControlMalformed
		}
		header := data[offset : offset+egressCmsgHeaderSize]
		cmsgLen := binary.NativeEndian.Uint64(header[0:8])
		if cmsgLen < egressCmsgHeaderSize || cmsgLen > uint64(remaining) {
			return udpControl{}, errUDPControlMalformed
		}
		level := int32(binary.NativeEndian.Uint32(header[8:12]))
		cmsgType := int32(binary.NativeEndian.Uint32(header[12:16]))
		payload := data[offset+egressCmsgHeaderSize : offset+int(cmsgLen)]
		switch {
		case level == unix.IPPROTO_IP && cmsgType == unix.IP_TOS:
			// Linux accepts IP_TOS as either a one-byte TOS or an int; both
			// quic-go forms must be accepted and dropped.
			if len(payload) != 1 && len(payload) != 4 {
				return udpControl{}, fmt.Errorf("%w: IP_TOS length %d", errUDPControlMalformed, len(payload))
			}
			control.ecnIPv4 = true
		case level == unix.IPPROTO_IPV6 && cmsgType == unix.IPV6_TCLASS:
			if len(payload) != 4 {
				return udpControl{}, fmt.Errorf("%w: IPV6_TCLASS length %d", errUDPControlMalformed, len(payload))
			}
			control.ecnIPv6 = true
		case level == unix.IPPROTO_UDP && cmsgType == unix.UDP_SEGMENT:
			if len(payload) != 2 {
				return udpControl{}, fmt.Errorf("%w: UDP_SEGMENT length %d", errUDPControlMalformed, len(payload))
			}
			size := binary.NativeEndian.Uint16(payload)
			if size == 0 || int(size) > egress.MaxUDPDatagramSize {
				return udpControl{}, fmt.Errorf("%w: segment size %d", errUDPControlInvalidGSO, size)
			}
			control.gsoSize = size
		default:
			return udpControl{}, errUDPControlUnknown
		}
		next := (int(cmsgLen) + egressCmsgAlignment - 1) &^ (egressCmsgAlignment - 1)
		if next >= remaining {
			break
		}
		offset += next
	}
	return control, nil
}

func destinationIsIPv4(destination EgressAuditEvent) bool {
	ip := net.ParseIP(destination.Host)
	return ip != nil && ip.To4() != nil
}

// validateUDPControlForDestination rejects ECN metadata that does not match
// the socket and destination. A dual-stack AF_INET6 socket (net.ListenUDP with
// a nil address on Linux) sends IP_TOS to an IPv4-mapped destination; that is
// what quic-go does with its default packet connection, and the kernel accepts
// it. GSO is family-independent.
func validateUDPControlForDestination(control udpControl, domain int, destination EgressAuditEvent) error {
	if control.ecnIPv6 && domain != unix.AF_INET6 {
		return errUDPControlECNFamily
	}
	if control.ecnIPv4 && domain != unix.AF_INET &&
		(domain != unix.AF_INET6 || !destinationIsIPv4(destination)) {
		return errUDPControlECNFamily
	}
	return nil
}

func validateUDPGSO(payloadLength int, gsoSize uint16) error {
	if gsoSize == 0 || int(gsoSize) > egress.MaxUDPDatagramSize {
		return fmt.Errorf("%w: segment size %d", errUDPControlInvalidGSO, gsoSize)
	}
	count := 1
	if payloadLength > 0 {
		count = (payloadLength + int(gsoSize) - 1) / int(gsoSize)
	}
	if count > egressUDPGSOMaxSegments {
		return fmt.Errorf("%w: %d segments exceed limit %d", errUDPControlInvalidGSO, count, egressUDPGSOMaxSegments)
	}
	return nil
}

func udpGSOSegments(payload []byte, gsoSize uint16) ([][]byte, error) {
	if err := validateUDPGSO(len(payload), gsoSize); err != nil {
		return nil, err
	}
	if len(payload) == 0 {
		return [][]byte{payload}, nil
	}
	size := int(gsoSize)
	count := (len(payload) + size - 1) / size
	segments := make([][]byte, 0, count)
	for offset := 0; offset < len(payload); offset += size {
		end := min(offset+size, len(payload))
		segments = append(segments, payload[offset:end])
	}
	return segments, nil
}

// sendUDPControlPayload sends one datagram or, for a GSO control message,
// each segment over flow. It returns the number of payload bytes successfully
// sent so a partial failure reports the exact prefix committed to the tunnel.
func sendUDPControlPayload(flow *udpFlow, payload []byte, control udpControl, timeout time.Duration) (int, error) {
	if !control.hasGSO() {
		if err := flow.stream.send(payload, timeout); err != nil {
			return 0, err
		}
		return len(payload), nil
	}
	segments, err := udpGSOSegments(payload, control.gsoSize)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, segment := range segments {
		if err := flow.stream.send(segment, timeout); err != nil {
			return sent, err
		}
		sent += len(segment)
	}
	return sent, nil
}

// sendUDPControlToFD mirrors sendUDPControlPayload for the connected relay
// path, which writes datagrams to the existing loopback relay peer.
func sendUDPControlToFD(fd int, peer, payload []byte, control udpControl, timeout time.Duration) (int, error) {
	if !control.hasGSO() {
		if errno := sendDatagram(fd, payload, peer, timeout); errno != 0 {
			return 0, errno
		}
		return len(payload), nil
	}
	segments, err := udpGSOSegments(payload, control.gsoSize)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, segment := range segments {
		if errno := sendDatagram(fd, segment, peer, timeout); errno != 0 {
			return sent, errno
		}
		sent += len(segment)
	}
	return sent, nil
}
