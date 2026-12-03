package chat

import (
	"strings"

	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

// runIsLive reports whether a run can still accept an attach.
func runIsLive(run *agentcomposev2.RunSummary) bool {
	switch run.GetStatus() {
	case agentcomposev2.RunStatus_RUN_STATUS_PENDING, agentcomposev2.RunStatus_RUN_STATUS_RUNNING:
		return true
	default:
		return false
	}
}

// messageFromEvent maps one durable run event onto a Message. It returns false
// for events that are not conversational, such as lifecycle transitions.
func messageFromEvent(event *agentcomposev2.RunEvent) (Message, bool) {
	kind := strings.ToUpper(strings.TrimSpace(event.GetKind().String()))
	var role Role
	switch {
	case strings.HasSuffix(kind, "USER_MESSAGE"):
		role = RoleUser
	case strings.HasSuffix(kind, "AGENT_MESSAGE"):
		role = RoleAssistant
	default:
		return Message{}, false
	}
	if strings.TrimSpace(event.GetText()) == "" {
		return Message{}, false
	}
	return Message{
		ID:    event.GetId(),
		Role:  role,
		Text:  event.GetText(),
		Time:  event.GetCreatedAt().AsTime(),
		RunID: event.GetRunId(),
	}, true
}

// messageFromRunMessage maps one conversation message onto a Message. It
// returns false for a role this build does not know and for a message with no
// text, matching what [messageFromEvent] keeps.
func messageFromRunMessage(message *agentcomposev2.RunMessage) (Message, bool) {
	var role Role
	switch message.GetRole() {
	case agentcomposev2.RunMessageRole_RUN_MESSAGE_ROLE_USER:
		role = RoleUser
	case agentcomposev2.RunMessageRole_RUN_MESSAGE_ROLE_AGENT:
		role = RoleAssistant
	default:
		return Message{}, false
	}
	if strings.TrimSpace(message.GetText()) == "" {
		return Message{}, false
	}
	return Message{
		ID:     message.GetId(),
		Role:   role,
		Text:   message.GetText(),
		Time:   message.GetCreatedAt().AsTime(),
		RunID:  message.GetRunId(),
		LogSeq: message.GetLogSeq(),
	}, true
}
