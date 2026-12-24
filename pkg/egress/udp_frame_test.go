package egress

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestUDPFrameRoundTrip(t *testing.T) {
	payloads := [][]byte{
		nil,
		[]byte("one"),
		bytes.Repeat([]byte{0x5a}, MaxUDPDatagramSize),
	}
	for _, payload := range payloads {
		encoded, err := EncodeUDPFrame(nil, payload)
		if err != nil {
			t.Fatalf("EncodeUDPFrame(%d bytes) error = %v", len(payload), err)
		}
		if len(encoded) != UDPFrameHeaderSize+len(payload) {
			t.Fatalf("EncodeUDPFrame(%d bytes) length = %d, want %d", len(payload), len(encoded), UDPFrameHeaderSize+len(payload))
		}
		if got := binary.BigEndian.Uint32(encoded[:UDPFrameHeaderSize]); int(got) != len(payload) {
			t.Fatalf("EncodeUDPFrame(%d bytes) header = %d, want %d", len(payload), got, len(payload))
		}
		if !bytes.Equal(encoded[UDPFrameHeaderSize:], payload) {
			t.Fatalf("EncodeUDPFrame(%d bytes) payload mismatch", len(payload))
		}

		frame := make([]byte, UDPFrameHeaderSize+len(payload))
		copy(frame[UDPFrameHeaderSize:], payload)
		var buffered bytes.Buffer
		if err := WriteBufferedUDPFrame(&buffered, frame); err != nil {
			t.Fatalf("WriteBufferedUDPFrame(%d bytes) error = %v", len(payload), err)
		}
		if !bytes.Equal(buffered.Bytes(), encoded) {
			t.Fatalf("WriteBufferedUDPFrame(%d bytes) wrote %x, want %x", len(payload), buffered.Bytes(), encoded)
		}

		scratch := make([]byte, MaxUDPDatagramSize)
		decoded, err := ReadUDPFrame(bytes.NewReader(encoded), scratch)
		if err != nil {
			t.Fatalf("ReadUDPFrame(%d bytes) error = %v", len(payload), err)
		}
		if !bytes.Equal(decoded, payload) {
			t.Fatalf("ReadUDPFrame(%d bytes) payload length = %d, want %d", len(payload), len(decoded), len(payload))
		}
		if len(decoded) > 0 && &decoded[0] != &scratch[0] {
			t.Fatalf("ReadUDPFrame(%d bytes) did not reuse the scratch buffer", len(payload))
		}
		if _, err := ReadUDPFrame(bytes.NewReader(nil), scratch); !errors.Is(err, io.EOF) {
			t.Fatalf("ReadUDPFrame() at end error = %v, want io.EOF", err)
		}
	}
}

func TestReadUDPFrameRejectsInvalidFramesAndShortScratch(t *testing.T) {
	header := func(length uint32) []byte {
		var encoded [UDPFrameHeaderSize]byte
		binary.BigEndian.PutUint32(encoded[:], length)
		return encoded[:]
	}

	t.Run("scratch shorter than header", func(t *testing.T) {
		_, err := ReadUDPFrame(bytes.NewReader(header(0)), make([]byte, UDPFrameHeaderSize-1))
		if err == nil || !strings.Contains(err.Error(), "shorter than the 4-byte header") {
			t.Fatalf("ReadUDPFrame() error = %v, want a short-header error", err)
		}
	})

	t.Run("truncated header", func(t *testing.T) {
		_, err := ReadUDPFrame(bytes.NewReader([]byte{0, 0}), make([]byte, MaxUDPDatagramSize))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("ReadUDPFrame() error = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("oversized frame length", func(t *testing.T) {
		_, err := ReadUDPFrame(bytes.NewReader(header(MaxUDPDatagramSize+1)), make([]byte, MaxUDPDatagramSize))
		if err == nil || !strings.Contains(err.Error(), "exceeds the 65507-byte limit") {
			t.Fatalf("ReadUDPFrame() error = %v, want an oversized-frame error", err)
		}
	})

	t.Run("length exceeds scratch", func(t *testing.T) {
		scratch := make([]byte, UDPFrameHeaderSize+4)
		_, err := ReadUDPFrame(bytes.NewReader(append(header(uint32(len(scratch)+1)), make([]byte, len(scratch)+1)...)), scratch)
		if err == nil || !strings.Contains(err.Error(), "receive buffer") {
			t.Fatalf("ReadUDPFrame() error = %v, want a receive-buffer error", err)
		}
	})

	t.Run("truncated payload", func(t *testing.T) {
		wire := append(header(5), []byte("four")...)
		_, err := ReadUDPFrame(bytes.NewReader(wire), make([]byte, MaxUDPDatagramSize))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("ReadUDPFrame() error = %v, want io.ErrUnexpectedEOF", err)
		}
	})
}

func TestEncodeUDPFrameReusesBufferAndRejectsOversized(t *testing.T) {
	payload := []byte("payload")
	buffer := make([]byte, UDPFrameHeaderSize+len(payload), UDPFrameHeaderSize+len(payload)+8)
	reused, err := EncodeUDPFrame(buffer, payload)
	if err != nil {
		t.Fatalf("EncodeUDPFrame() error = %v", err)
	}
	if &reused[0] != &buffer[0] {
		t.Fatal("EncodeUDPFrame() allocated instead of reusing the buffer")
	}
	if _, err := EncodeUDPFrame(buffer[:0], payload); err != nil {
		t.Fatalf("EncodeUDPFrame() with an empty view of the buffer error = %v", err)
	}

	if _, err := EncodeUDPFrame(nil, make([]byte, MaxUDPDatagramSize)); err != nil {
		t.Fatalf("EncodeUDPFrame(%d bytes) error = %v", MaxUDPDatagramSize, err)
	}
	if _, err := EncodeUDPFrame(nil, make([]byte, MaxUDPDatagramSize+1)); err == nil {
		t.Fatal("EncodeUDPFrame() accepted an oversized datagram")
	}
}

func TestWriteBufferedUDPFrameWritesOneWritePerFrame(t *testing.T) {
	for _, payload := range [][]byte{nil, []byte("payload"), bytes.Repeat([]byte{0x7f}, MaxUDPDatagramSize)} {
		frame := make([]byte, UDPFrameHeaderSize+len(payload))
		copy(frame[UDPFrameHeaderSize:], payload)
		writer := &singleWriteRecorder{}
		if err := WriteBufferedUDPFrame(writer, frame); err != nil {
			t.Fatalf("WriteBufferedUDPFrame(%d bytes) error = %v", len(payload), err)
		}
		if writer.writes != 1 {
			t.Fatalf("WriteBufferedUDPFrame(%d bytes) made %d Write calls, want 1", len(payload), writer.writes)
		}
		if got := binary.BigEndian.Uint32(writer.written[:UDPFrameHeaderSize]); int(got) != len(payload) {
			t.Fatalf("WriteBufferedUDPFrame(%d bytes) wrote header %d", len(payload), got)
		}
		if !bytes.Equal(writer.written[UDPFrameHeaderSize:], payload) {
			t.Fatalf("WriteBufferedUDPFrame(%d bytes) payload mismatch", len(payload))
		}
	}

	var sink bytes.Buffer
	if err := WriteBufferedUDPFrame(&sink, make([]byte, UDPFrameHeaderSize-1)); err == nil || !strings.Contains(err.Error(), "shorter than the 4-byte header") {
		t.Fatalf("WriteBufferedUDPFrame() error = %v, want a short-frame error", err)
	}
	if err := WriteBufferedUDPFrame(&sink, make([]byte, UDPFrameHeaderSize+MaxUDPDatagramSize+1)); err == nil || !strings.Contains(err.Error(), "exceeds the 65507-byte frame limit") {
		t.Fatalf("WriteBufferedUDPFrame() error = %v, want an oversized-frame error", err)
	}
}

func TestWriteAllCompletesShortWrites(t *testing.T) {
	data := []byte("short writes complete")
	writer := &chunkedWriter{max: 2}
	if err := WriteAll(writer, data); err != nil {
		t.Fatalf("WriteAll() error = %v", err)
	}
	if !bytes.Equal(writer.written.Bytes(), data) {
		t.Fatalf("WriteAll() wrote %q, want %q", writer.written.Bytes(), data)
	}
	if writer.calls <= 1 {
		t.Fatalf("WriteAll() made %d Write calls, want the data split across writes", writer.calls)
	}

	if err := WriteAll(&noProgressWriter{}, data); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("WriteAll() error = %v, want io.ErrShortWrite", err)
	}
	sentinel := errors.New("write failed")
	if err := WriteAll(&failingWriter{err: sentinel}, data); !errors.Is(err, sentinel) {
		t.Fatalf("WriteAll() error = %v, want the write error", err)
	}
	if err := WriteAll(&noProgressWriter{}, nil); err != nil {
		t.Fatalf("WriteAll() with empty data error = %v, want nil", err)
	}
}

type singleWriteRecorder struct {
	writes  int
	written []byte
}

func (w *singleWriteRecorder) Write(data []byte) (int, error) {
	w.writes++
	w.written = append(w.written, data...)
	return len(data), nil
}

type chunkedWriter struct {
	max     int
	calls   int
	written bytes.Buffer
}

func (w *chunkedWriter) Write(data []byte) (int, error) {
	w.calls++
	if len(data) > w.max {
		data = data[:w.max]
	}
	return w.written.Write(data)
}

type noProgressWriter struct {
	calls int
}

func (w *noProgressWriter) Write([]byte) (int, error) {
	w.calls++
	return 0, nil
}

type failingWriter struct {
	err error
}

func (w *failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}
