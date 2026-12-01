package execution

import (
	"strings"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestCommandAgentDecoderSeparatesMarkedFramesAcrossEverySplit(t *testing.T) {
	const frame = `{"v":1,"seq":0,"invocationId":"a1","type":"started","prompt":"你好"}`
	plain := `{"type":"result","v":1,"text":"ordinary JSON"}`
	wire := "no newline你好" + CommandAgentPrefix + frame + "\n" + plain
	for split := 0; split <= len(wire); split++ {
		var decoder CommandAgentDecoder
		var output strings.Builder
		var frames []CommandAgentFrame
		emit := func(item CommandAgentOutput) error {
			if item.Frame != nil {
				frames = append(frames, *item.Frame)
			} else {
				output.WriteString(item.Chunk.Text)
			}
			return nil
		}
		for _, part := range []string{wire[:split], wire[split:]} {
			if err := decoder.Push(domain.ExecChunk{Stream: domain.StdioStderr, Text: part}, emit); err != nil {
				t.Fatalf("split %d: %v", split, err)
			}
		}
		if err := decoder.Flush(emit); err != nil {
			t.Fatal(err)
		}
		if output.String() != "no newline你好"+plain || len(frames) != 1 || frames[0].Prompt != "你好" {
			t.Fatalf("split %d: output %q, frames %#v", split, output.String(), frames)
		}
	}
}

func TestCommandAgentDecoderLeavesStdoutUntouched(t *testing.T) {
	var decoder CommandAgentDecoder
	wire := CommandAgentPrefix + "not protocol on stdout\n"
	var got string
	if err := decoder.Push(domain.ExecChunk{Text: wire}, func(out CommandAgentOutput) error {
		if out.Frame != nil {
			t.Fatal("stdout classified as protocol")
		}
		got += out.Chunk.Text
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got != wire {
		t.Fatalf("stdout = %q", got)
	}
}

// Damaged records are dropped and reported, never exposed as output and never
// an error: the command's outcome does not depend on them.
func TestCommandAgentDecoderDropsInvalidOrTornRecords(t *testing.T) {
	for _, payload := range []string{
		`{"v":2,"seq":0,"invocationId":"a","type":"started"}` + "\n",
		`{"v":1,"seq":0,"type":"started"}` + "\n",
		`{"v":1,"invocationId":"a","type":"started"}` + "\n",
		"not-json\n", `{"v":1`, strings.Repeat("x", maxCommandAgentFrameBytes+1),
		strings.Repeat("x", maxCommandAgentFrameBytes+1) + "\n",
	} {
		var decoder CommandAgentDecoder
		var invalid int
		emit := func(out CommandAgentOutput) error {
			switch {
			case out.Invalid != "":
				invalid++
			case out.Frame != nil:
				t.Fatalf("decoded invalid record of length %d", len(payload))
			case out.Chunk.Text != "":
				t.Fatalf("damaged record leaked as output: %.40q", out.Chunk.Text)
			}
			return nil
		}
		if err := decoder.Push(domain.ExecChunk{Stream: domain.StdioStderr, Text: CommandAgentPrefix + payload}, emit); err != nil {
			t.Fatal(err)
		}
		if err := decoder.Flush(emit); err != nil {
			t.Fatal(err)
		}
		if invalid != 1 {
			t.Fatalf("payload of length %d reported %d times", len(payload), invalid)
		}
	}
}

// Two processes writing large records to one stderr can interleave. The
// damaged record is dropped; the one whose marker appears inside it survives,
// and output after the decoder recovers is ordinary text again.
func TestCommandAgentDecoderRecoversFromInterleavedRecords(t *testing.T) {
	a := CommandAgentPrefix + `{"v":1,"seq":1,"invocationId":"a","type":"agent_event","event":{"kind":"text_delta","text":"aaaa`
	b := CommandAgentPrefix + `{"v":1,"seq":1,"invocationId":"b","type":"agent_event","event":{"kind":"text_delta","text":"bbbb"}}` + "\n"
	wire := a + b + `aaaa"}}` + "\n" + "plain\n"
	var decoder CommandAgentDecoder
	var frames []string
	var invalid int
	var output strings.Builder
	emit := func(out CommandAgentOutput) error {
		switch {
		case out.Invalid != "":
			invalid++
		case out.Frame != nil:
			frames = append(frames, out.Frame.InvocationID)
		default:
			output.WriteString(out.Chunk.Text)
		}
		return nil
	}
	if err := decoder.Push(domain.ExecChunk{Stream: domain.StdioStderr, Text: wire}, emit); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Flush(emit); err != nil {
		t.Fatal(err)
	}
	if invalid != 1 || len(frames) != 1 || frames[0] != "b" || output.String() != `aaaa"}}`+"\n"+"plain\n" {
		t.Fatalf("invalid %d, frames %v, output %q", invalid, frames, output.String())
	}
}

// A stderr stream may end with bytes that only look like the start of the
// marker, e.g. a trailing record separator. They are output, not protocol.
func TestCommandAgentDecoderFlushesAMarkerPrefixAsOutput(t *testing.T) {
	for _, tail := range []string{"\x1e", CommandAgentPrefix[:len(CommandAgentPrefix)-1]} {
		var decoder CommandAgentDecoder
		var got []domain.ExecChunk
		emit := func(out CommandAgentOutput) error {
			if out.Frame != nil {
				t.Fatal("prefix classified as protocol")
			}
			got = append(got, out.Chunk)
			return nil
		}
		if err := decoder.Push(domain.ExecChunk{Stream: domain.StdioStderr, Text: "x" + tail}, emit); err != nil {
			t.Fatal(err)
		}
		if err := decoder.Flush(emit); err != nil {
			t.Fatalf("tail %q: %v", tail, err)
		}
		var text strings.Builder
		for _, chunk := range got {
			if domain.NormalizeStdioStream(chunk.Stream) != domain.StdioStderr {
				t.Fatalf("chunk stream = %q", chunk.Stream)
			}
			text.WriteString(chunk.Text)
		}
		if text.String() != "x"+tail {
			t.Fatalf("output = %q, want %q", text.String(), "x"+tail)
		}
	}
}
