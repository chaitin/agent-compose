package egress

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// UDPFrameHeaderSize is the length prefix of each UDP-over-CONNECT frame.
	UDPFrameHeaderSize = 4
	// MaxUDPDatagramSize is the largest payload one UDP frame carries: the
	// largest IPv4 UDP payload.
	MaxUDPDatagramSize = 65507
)

// ReadUDPFrame reads one UDP-over-CONNECT frame payload from reader into
// scratch. A frame is a 4-byte big-endian payload length followed by exactly
// that many payload bytes, which are one UDP datagram; a zero length is a
// zero-length datagram. The returned slice aliases scratch. A payload larger
// than MaxUDPDatagramSize or longer than scratch is rejected before its bytes
// are read.
func ReadUDPFrame(reader io.Reader, scratch []byte) ([]byte, error) {
	if len(scratch) < UDPFrameHeaderSize {
		return nil, fmt.Errorf("UDP frame receive buffer of %d bytes is shorter than the %d-byte header", len(scratch), UDPFrameHeaderSize)
	}
	// Reuse the payload scratch buffer for the header instead of allocating a
	// per-frame header that escapes to the reader interface.
	header := scratch[:UDPFrameHeaderSize]
	if _, err := io.ReadFull(reader, header); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, fmt.Errorf("read UDP frame header: %w", err)
	}
	length := binary.BigEndian.Uint32(header)
	if length > uint32(MaxUDPDatagramSize) {
		return nil, fmt.Errorf("UDP frame length %d exceeds the %d-byte limit", length, MaxUDPDatagramSize)
	}
	if int(length) > len(scratch) {
		return nil, fmt.Errorf("UDP frame length %d exceeds the %d-byte receive buffer", length, len(scratch))
	}
	if length > 0 {
		if _, err := io.ReadFull(reader, scratch[:length]); err != nil {
			return nil, fmt.Errorf("read a %d-byte UDP frame payload: %w", length, err)
		}
	}
	return scratch[:length], nil
}

// EncodeUDPFrame writes the 4-byte big-endian length header and payload into
// buffer, reusing its capacity when possible. The returned slice aliases
// buffer, so a caller that reuses a buffer of at least header+datagram writes
// one framed datagram in a single Write.
func EncodeUDPFrame(buffer, payload []byte) ([]byte, error) {
	if len(payload) > MaxUDPDatagramSize {
		return nil, fmt.Errorf("UDP datagram of %d bytes exceeds the %d-byte frame limit", len(payload), MaxUDPDatagramSize)
	}
	need := UDPFrameHeaderSize + len(payload)
	if cap(buffer) < need {
		buffer = make([]byte, need)
	} else {
		buffer = buffer[:need]
	}
	binary.BigEndian.PutUint32(buffer[:UDPFrameHeaderSize], uint32(len(payload)))
	copy(buffer[UDPFrameHeaderSize:], payload)
	return buffer, nil
}

// WriteBufferedUDPFrame fills the reserved 4-byte header in frame with its
// payload length and writes header and payload together, so each datagram
// leaves in one Write instead of splitting the header into its own TCP segment
// under TCP_NODELAY. A frame shorter than UDPFrameHeaderSize or carrying more
// than MaxUDPDatagramSize payload bytes is rejected.
func WriteBufferedUDPFrame(writer io.Writer, frame []byte) error {
	if len(frame) < UDPFrameHeaderSize {
		return fmt.Errorf("UDP frame buffer of %d bytes is shorter than the %d-byte header", len(frame), UDPFrameHeaderSize)
	}
	payloadLen := len(frame) - UDPFrameHeaderSize
	if payloadLen > MaxUDPDatagramSize {
		return fmt.Errorf("UDP datagram of %d bytes exceeds the %d-byte frame limit", payloadLen, MaxUDPDatagramSize)
	}
	binary.BigEndian.PutUint32(frame[:UDPFrameHeaderSize], uint32(payloadLen))
	return WriteAll(writer, frame)
}

// WriteAll writes data to writer, continuing after short writes until every
// byte is written. A Write that makes no progress returns io.ErrShortWrite.
func WriteAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := writer.Write(data)
		if err != nil {
			return err
		}
		if written <= 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}
