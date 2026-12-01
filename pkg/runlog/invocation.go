package runlog

import (
	"encoding/json"
	"fmt"
)

// invocationLog isolates tool IDs, text reconciliation and turns of SDK agent
// invocations that share one command log, including overlapping invocations.
type invocationLog struct {
	merger *Merger
	ended  bool
	// prose is the answer text the invocation streamed, which its final
	// text is reconciled against.
	prose string
}

func (w *Writer) invocation(id string) *invocationLog {
	if w.invocations == nil {
		w.invocations = make(map[string]*invocationLog)
	}
	state := w.invocations[id]
	if state == nil {
		state = &invocationLog{merger: NewMerger(w.opts.ToolOutputHalf)}
		w.invocations[id] = state
	}
	return state
}

// StartInvocation records an SDK agent's prompt independently of the command.
func (w *Writer) StartInvocation(id, prompt string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if id == "" {
		return fmt.Errorf("agent invocation ID is required")
	}
	if _, exists := w.invocations[id]; exists {
		return fmt.Errorf("agent invocation %q already started", id)
	}
	if err := w.selectInvocationLocked(id); err != nil {
		return err
	}
	return w.appendInvocationLocked(id, w.invocation(id).merger.User(prompt))
}

// AppendInvocationEvent applies the same event conversion as an Agent Run.
func (w *Writer) AppendInvocationEvent(id string, raw []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	state := w.invocations[id]
	if state == nil || state.ended {
		return fmt.Errorf("agent invocation %q is not active", id)
	}
	if err := w.selectInvocationLocked(id); err != nil {
		return err
	}
	pending, err := state.merger.Event(raw)
	if err != nil {
		return err
	}
	var event agentEvent
	if json.Unmarshal(raw, &event) == nil && event.Kind == "text_delta" {
		state.prose += event.Text
	}
	return w.appendInvocationLocked(id, pending)
}

// EndInvocation ends the SDK call, never the enclosing shell command.
func (w *Writer) EndInvocation(id, stopReason, finalText string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	state := w.invocations[id]
	if state == nil || state.ended {
		return fmt.Errorf("agent invocation %q is not active", id)
	}
	if err := w.selectInvocationLocked(id); err != nil {
		return err
	}
	// Older guests return only the final result and cannot stream deltas,
	// and a provider may deliver its answer only on the terminal result even
	// after other events. Record the part the call never streamed as prose,
	// as for an Agent Run, so the cell's text view has the answer once.
	if tail := finalText[StreamedFinalTextOverlap(state.prose, finalText):]; tail != "" {
		raw, err := json.Marshal(agentEvent{Kind: "text_delta", Text: tail})
		if err != nil {
			return fmt.Errorf("encode invocation final text: %w", err)
		}
		pending, err := state.merger.Event(raw)
		if err != nil {
			return err
		}
		if err := w.appendInvocationLocked(id, pending); err != nil {
			return err
		}
	}
	if err := w.appendInvocationLocked(id, state.merger.EndTurn(stopReason, finalText)); err != nil {
		return err
	}
	state.ended = true
	// Completed calls keep only a tombstone, not their tool output history.
	state.merger = NewMerger(w.opts.ToolOutputHalf)
	return nil
}

// AppendInvocationError keeps a late process failure associated with the SDK
// call even if its final answer was emitted before the process exited.
func (w *Writer) AppendInvocationError(id, code, message string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.invocations[id] == nil {
		return fmt.Errorf("agent invocation %q has not started", id)
	}
	if err := w.selectInvocationLocked(id); err != nil {
		return err
	}
	state := w.invocations[id]
	if err := w.appendInvocationLocked(id, state.merger.FlushText()); err != nil {
		return err
	}
	return w.appendInvocationLocked(id, []Pending{{
		Entry: Entry{Type: EntryError, Code: code, Text: message}, Essential: true,
	}})
}

// AppendCommandError records a problem of the command cell itself, such as
// SDK agent records that could not be attributed to any invocation.
func (w *Writer) AppendCommandError(code, message string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.selectInvocationLocked(""); err != nil {
		return err
	}
	if err := w.appendAllLocked(w.merger.FlushText()); err != nil {
		return err
	}
	_, err := w.appendLocked(Pending{Entry: Entry{Type: EntryError, Code: code, Text: message}, Essential: true})
	return err
}

func (w *Writer) selectInvocationLocked(id string) error {
	if w.activeInvocation == id {
		return nil
	}
	previous := w.activeInvocation
	merger := w.merger
	if previous != "" {
		merger = w.invocation(previous).merger
	}
	if err := w.appendInvocationLocked(previous, merger.FlushText()); err != nil {
		return err
	}
	w.activeInvocation = id
	return nil
}

func (w *Writer) appendInvocationLocked(id string, pending []Pending) error {
	for _, item := range pending {
		item.Entry.InvocationID = id
		if id != "" {
			item.Entry.Turn = 1
			item.Entry.Initial = item.Entry.Type == EntryUser
		}
		if _, err := w.appendLocked(item); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) recoverInvocation(entry Entry) bool {
	if entry.InvocationID == "" {
		return false
	}
	state := w.invocation(entry.InvocationID)
	state.merger.Recover(entry)
	if entry.Type == EntryText {
		state.prose += entry.Text
	}
	if entry.Type == EntryTurnEnd {
		state.ended = true
		state.merger = NewMerger(w.opts.ToolOutputHalf)
	}
	return true
}
