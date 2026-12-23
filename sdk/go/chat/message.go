package chat

import (
	"encoding/json"
	"time"
)

// Role identifies who produced a [Message].
type Role string

// Message roles.
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is one contribution to a conversation.
type Message struct {
	// ID is stable for a message read back from history and empty for one just
	// streamed.
	ID string
	// Role is who produced the message.
	Role Role
	// Text is the message's content.
	Text string
	// Result carries the agent's structured output when its Agent declares an
	// output schema, and is nil otherwise. Assistant messages only.
	Result json.RawMessage
	// Time is when the daemon recorded the message.
	Time time.Time
	// RunID is the run that recorded the message, for a message read back
	// from history or returned by a completed turn.
	RunID string
	// Turn is the 1-based turn number in the run's log when reported by the
	// daemon. Zero when unavailable.
	Turn uint32
	// StartLogSeq is the first [LogPosition.Seq] belonging to the turn that
	// produced this message (inclusive). Together with LogSeq, it bounds the
	// turn's entries in the run's log. Zero when unavailable.
	StartLogSeq uint64
	// LogSeq is the [LogPosition.Seq] of the entry the message was taken
	// from: a user message's input, or the end of the turn that produced an
	// assistant message. Reading the log with [LogOptions.After] at a user
	// message's LogSeq yields the turn it started; the turn behind an
	// assistant message is the one after the user message before it. It is
	// zero when the run predates run logs, when the daemon does not report
	// it, and for messages from [Conversation.HistoryPage].
	LogSeq uint64
}

// Continuity reports whether a conversation kept the environment its earlier
// turns ran in.
type Continuity string

const (
	// Continuous means the conversation resumed its original environment, so
	// whatever context the agent persisted there is still available.
	Continuous Continuity = "continuous"
	// Restarted means the environment was gone and had to be rebuilt. Earlier
	// turns remain readable through [Conversation.History], but the agent no
	// longer has the context it had accumulated. Products normally tell the
	// user about this.
	Restarted Continuity = "restarted"
)
