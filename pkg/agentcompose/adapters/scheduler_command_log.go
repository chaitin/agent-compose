package adapters

import (
	"fmt"
	"slices"
	"sync"

	"github.com/chaitin/agent-compose/pkg/execution"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
)

const (
	// commandAgentEventsLost marks an invocation, or the cell, whose SDK agent
	// records were damaged or out of order, so its history is incomplete.
	commandAgentEventsLost = "agent_events_lost"
)

type commandAgentState struct {
	seq    uint64
	ended  bool
	broken bool
}

// schedulerCommandLog owns protocol decoding and per-invocation validation;
// command completion remains exclusively owned by the executor.
//
// Nothing here fails the command. Several processes sharing one stderr can
// interleave SDK records; before agent events existed that only mixed text,
// so a damaged or out-of-order record now costs that invocation its history,
// recorded as such, and never the command's outcome. Likewise the cell log is
// history: failing to write it is reported through problem and stops further
// invocation entries.
type schedulerCommandLog struct {
	mu       sync.Mutex
	decoder  execution.CommandAgentDecoder
	writer   *runlog.Writer
	writeErr error
	// cellCorrupt is set once a record could not be attributed to an
	// invocation; the cell records that only once.
	cellCorrupt bool
	// problem reports a write failure or damaged records, for operators.
	problem func(message string, err error)
	active  map[string]commandAgentState
	visible func(domain.ExecChunk)
}

func (l *schedulerCommandLog) push(chunk domain.ExecChunk) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.decoder.Push(chunk, l.accept)
}

func (l *schedulerCommandLog) finish() {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.decoder.Flush(l.accept)
	// A shell may catch an SDK failure and continue. A missing terminal frame
	// is recorded as an interrupted invocation without changing its exit code.
	ids := make([]string, 0, len(l.active))
	for id := range l.active {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		state := l.active[id]
		if !state.ended {
			l.write(func(w *runlog.Writer) error { return w.EndInvocation(id, "interrupted", "") })
			state.ended = true
			l.active[id] = state
		}
	}
}

// write applies one log entry. After the first failure the writer's
// invocation state may no longer match the protocol, so later entries are
// skipped rather than reported again.
func (l *schedulerCommandLog) write(apply func(*runlog.Writer) error) {
	if l.writer == nil || l.writeErr != nil {
		return
	}
	if err := apply(l.writer); err != nil {
		l.writeErr = err
		l.report("scheduler cell log write failed", err)
	}
}

func (l *schedulerCommandLog) report(message string, err error) {
	if l.problem != nil {
		l.problem(message, err)
	}
}

// corruptCell records records that belong to no known invocation.
func (l *schedulerCommandLog) corruptCell(reason string) {
	if l.cellCorrupt {
		return
	}
	l.cellCorrupt = true
	l.report("scheduler command agent records dropped", fmt.Errorf("%s", reason))
	l.write(func(w *runlog.Writer) error {
		return w.AppendCommandError(commandAgentEventsLost, "agent event records were damaged; some agent history is missing: "+reason)
	})
}

// breakInvocation stops recording an invocation whose records were lost,
// closing it as interrupted so readers know its history is incomplete.
func (l *schedulerCommandLog) breakInvocation(id string, state commandAgentState, reason string) {
	if !state.ended {
		l.report("scheduler command agent invocation lost records", fmt.Errorf("invocation %s: %s", id, reason))
		l.write(func(w *runlog.Writer) error {
			if err := w.AppendInvocationError(id, commandAgentEventsLost, "agent event records were lost: "+reason); err != nil {
				return err
			}
			return w.EndInvocation(id, "interrupted", "")
		})
	}
	state.ended, state.broken = true, true
	l.active[id] = state
}

func (l *schedulerCommandLog) accept(output execution.CommandAgentOutput) error {
	if output.Invalid != "" {
		l.corruptCell(output.Invalid)
		return nil
	}
	if output.Frame == nil {
		l.visible(output.Chunk)
		return nil
	}
	frame := output.Frame
	if l.active == nil {
		l.active = make(map[string]commandAgentState)
	}
	state, exists := l.active[frame.InvocationID]
	if state.broken {
		return nil
	}
	if frame.Type == "started" {
		switch {
		case exists:
			l.breakInvocation(frame.InvocationID, state, "duplicate start")
		case frame.Seq != 0:
			l.active[frame.InvocationID] = commandAgentState{ended: true, broken: true}
			l.corruptCell(fmt.Sprintf("invocation %s started at sequence %d", frame.InvocationID, frame.Seq))
		default:
			l.active[frame.InvocationID] = state
			l.write(func(w *runlog.Writer) error { return w.StartInvocation(frame.InvocationID, frame.Prompt) })
		}
		return nil
	}
	if !exists {
		// Its start was lost, so there is no invocation to attach entries to.
		l.active[frame.InvocationID] = commandAgentState{ended: true, broken: true}
		l.corruptCell(fmt.Sprintf("records of invocation %s arrived without its start", frame.InvocationID))
		return nil
	}
	if frame.Seq != state.seq+1 {
		l.breakInvocation(frame.InvocationID, state, fmt.Sprintf("expected sequence %d, got %d", state.seq+1, frame.Seq))
		return nil
	}
	if state.ended && frame.Type != "error" {
		l.breakInvocation(frame.InvocationID, state, "record after completion")
		return nil
	}
	state.seq = frame.Seq
	switch frame.Type {
	case "agent_event":
		l.write(func(w *runlog.Writer) error { return w.AppendInvocationEvent(frame.InvocationID, frame.Event) })
	case "agent_turn_completed":
		state.ended = true
		l.write(func(w *runlog.Writer) error {
			return w.EndInvocation(frame.InvocationID, frame.StopReason, frame.FinalText)
		})
	case "error":
		wasEnded := state.ended
		state.ended = true
		l.write(func(w *runlog.Writer) error {
			if err := w.AppendInvocationError(frame.InvocationID, frame.Code, frame.Message); err != nil {
				return err
			}
			if wasEnded {
				return nil
			}
			return w.EndInvocation(frame.InvocationID, "failed", "")
		})
	}
	l.active[frame.InvocationID] = state
	return nil
}
