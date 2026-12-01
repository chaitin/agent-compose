package execution

import (
	"encoding/json"
	"fmt"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

// CommandAgentPrefix reserves a control record on stderr. The record separator
// allows a frame after ordinary output without inserting a visible newline.
const CommandAgentPrefix = "\x1e__AC_AGENT_FRAME__"

const maxCommandAgentFrameBytes = 8 << 20

// CommandAgentFrame is a single SDK invocation's frame, not a command result.
type CommandAgentFrame struct {
	AgentFrame
	InvocationID string `json:"invocationId"`
	Prompt       string `json:"prompt,omitempty"`
}

// CommandAgentOutput separates marked SDK records from ordinary command I/O.
// Invalid reports a marked record that could not be decoded and was dropped.
type CommandAgentOutput struct {
	Frame   *CommandAgentFrame
	Chunk   domain.ExecChunk
	Invalid string
}

// CommandAgentDecoder retains only partial marked records. Callers serialize
// Push and Flush; stdout, including JSON and agent-looking types, is untouched.
//
// A damaged record is dropped and reported as Invalid rather than failing the
// command: records from several processes sharing one stderr can interleave,
// and before agent events existed such a script only produced mixed text.
type CommandAgentDecoder struct {
	pending string
	stream  domain.StdioStream
	inFrame bool
	// discard skips the rest of an oversized record up to its newline.
	discard bool
}

func (d *CommandAgentDecoder) Push(chunk domain.ExecChunk, emit func(CommandAgentOutput) error) error {
	if domain.NormalizeStdioStream(chunk.Stream) != domain.StdioStderr {
		return emit(CommandAgentOutput{Chunk: chunk})
	}
	d.pending += chunk.Text
	d.stream = chunk.Stream
	for d.pending != "" {
		if d.inFrame {
			line, rest, complete := strings.Cut(d.pending, "\n")
			if !complete {
				if !d.discard && len(line) > maxCommandAgentFrameBytes {
					d.discard = true
					if err := emit(CommandAgentOutput{Invalid: "command agent frame exceeds size limit"}); err != nil {
						return err
					}
				}
				if d.discard {
					d.pending = ""
				}
				return nil
			}
			if d.discard {
				d.pending, d.inFrame, d.discard = rest, false, false
				continue
			}
			// Another record's marker inside this line means two writers
			// interleaved: drop the damaged head and decode from that marker.
			if inner := strings.Index(line, CommandAgentPrefix); inner >= 0 {
				d.pending, d.inFrame = d.pending[inner:], false
				if err := emit(CommandAgentOutput{Invalid: "interleaved command agent frame"}); err != nil {
					return err
				}
				continue
			}
			d.pending, d.inFrame = rest, false
			output := CommandAgentOutput{}
			if len(line) > maxCommandAgentFrameBytes {
				output.Invalid = "command agent frame exceeds size limit"
			} else if frame, err := decodeCommandAgentFrame(line); err != nil {
				output.Invalid = err.Error()
			} else {
				output.Frame = &frame
			}
			if err := emit(output); err != nil {
				return err
			}
			continue
		}
		if start := strings.Index(d.pending, CommandAgentPrefix); start >= 0 {
			if start > 0 {
				if err := emit(CommandAgentOutput{Chunk: domain.ExecChunk{Stream: chunk.Stream, Text: d.pending[:start]}}); err != nil {
					return err
				}
			}
			d.pending, d.inFrame = d.pending[start+len(CommandAgentPrefix):], true
			continue
		}
		held := min(len(d.pending), len(CommandAgentPrefix)-1)
		for held > 0 && !strings.HasSuffix(d.pending, CommandAgentPrefix[:held]) {
			held--
		}
		plain := len(d.pending) - held
		if plain > 0 {
			if err := emit(CommandAgentOutput{Chunk: domain.ExecChunk{Stream: chunk.Stream, Text: d.pending[:plain]}}); err != nil {
				return err
			}
		}
		d.pending = d.pending[plain:]
		return nil
	}
	return nil
}

// Flush drops a torn control record rather than exposing protocol as output.
// Bytes held only because they might begin the marker are ordinary stderr.
func (d *CommandAgentDecoder) Flush(emit func(CommandAgentOutput) error) error {
	if d.inFrame {
		reported := d.discard
		d.pending, d.inFrame, d.discard = "", false, false
		if reported {
			return nil
		}
		return emit(CommandAgentOutput{Invalid: "incomplete command agent frame"})
	}
	if d.pending == "" {
		return nil
	}
	held := domain.ExecChunk{Stream: d.stream, Text: d.pending}
	d.pending = ""
	return emit(CommandAgentOutput{Chunk: held})
}

func decodeCommandAgentFrame(line string) (CommandAgentFrame, error) {
	var frame CommandAgentFrame
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		return frame, fmt.Errorf("decode command agent frame: %w", err)
	}
	var fields struct {
		Seq *uint64 `json:"seq"`
	}
	if err := json.Unmarshal([]byte(line), &fields); err != nil {
		return frame, fmt.Errorf("decode command agent sequence: %w", err)
	}
	if frame.Version == nil || *frame.Version != 1 || fields.Seq == nil ||
		strings.TrimSpace(frame.InvocationID) == "" || len(frame.InvocationID) > 128 {
		return frame, fmt.Errorf("invalid command agent version, invocation ID or sequence")
	}
	switch frame.Type {
	case "started", "agent_turn_completed", "error":
	case "agent_event":
		var event map[string]json.RawMessage
		if json.Unmarshal(frame.Event, &event) != nil || event == nil {
			return frame, fmt.Errorf("command agent event requires an event object")
		}
	default:
		return frame, fmt.Errorf("unsupported command agent frame type %q", frame.Type)
	}
	return frame, nil
}

// SanitizeCommandAgentResult prevents control records leaking through error
// recovery, where a driver may return raw process output without a command
// result payload. Stdout is not the SDK control channel and stays untouched.
func SanitizeCommandAgentResult(result domain.ExecResult) domain.ExecResult {
	result.Stderr = stripCommandAgentRecords(result.Stderr)
	result.Output = stripCommandAgentRecords(result.Output)
	return result
}

func stripCommandAgentRecords(text string) string {
	var plain strings.Builder
	for {
		start := strings.Index(text, CommandAgentPrefix)
		if start < 0 {
			plain.WriteString(text)
			return plain.String()
		}
		plain.WriteString(text[:start])
		_, rest, complete := strings.Cut(text[start+len(CommandAgentPrefix):], "\n")
		if !complete {
			return plain.String()
		}
		text = rest
	}
}
