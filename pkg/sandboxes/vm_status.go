package sandboxes

import (
	"fmt"
	"strings"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

var supportedVMStatuses = [...]string{
	domain.VMStatusPending,
	domain.VMStatusRunning,
	domain.VMStatusStopped,
	domain.VMStatusFailed,
	domain.VMStatusDeleting,
}

// SupportedVMStatuses returns the canonical sandbox VM statuses in lifecycle
// order. The returned slice is owned by the caller.
func SupportedVMStatuses() []string {
	return append([]string(nil), supportedVMStatuses[:]...)
}

// NormalizeVMStatus canonicalizes one optional sandbox VM status.
func NormalizeVMStatus(value string) (string, error) {
	status := strings.ToUpper(strings.TrimSpace(value))
	if status == "" {
		return "", nil
	}
	for _, supported := range supportedVMStatuses {
		if status == supported {
			return supported, nil
		}
	}
	return "", domain.ClassifyError(
		domain.ErrInvalidArgument,
		fmt.Sprintf("invalid sandbox status %q: expected %s", strings.TrimSpace(value), vmStatusExpectation()),
		nil,
	)
}

// NormalizeVMStatuses canonicalizes, removes empty entries, and de-duplicates a
// sandbox VM status filter without mutating the input.
func NormalizeVMStatuses(values []string) ([]string, error) {
	normalized := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		status, err := NormalizeVMStatus(value)
		if err != nil {
			return nil, err
		}
		if status == "" {
			continue
		}
		if _, ok := seen[status]; ok {
			continue
		}
		seen[status] = struct{}{}
		normalized = append(normalized, status)
	}
	return normalized, nil
}

func vmStatusExpectation() string {
	names := make([]string, 0, len(supportedVMStatuses))
	for _, status := range supportedVMStatuses {
		names = append(names, strings.ToLower(status))
	}
	return strings.Join(names[:len(names)-1], ", ") + ", or " + names[len(names)-1]
}

// vmStatusEvent identifies a lifecycle event that transitions a sandbox's
// persisted VMStatus.
type vmStatusEvent string

const (
	eventStart       vmStatusEvent = "start"
	eventResume      vmStatusEvent = "resume"
	eventFail        vmStatusEvent = "fail"
	eventStop        vmStatusEvent = "stop"
	eventRuntimeLost vmStatusEvent = "runtime_lost"
	eventDelete      vmStatusEvent = "delete"
)

// vmStatusTransition describes one allowed edge in the sandbox VMStatus
// transition table.
type vmStatusTransition struct {
	From  string
	Event vmStatusEvent
	To    string
}

var allowedVMStatusTransitions = []vmStatusTransition{
	// eventStart: newly created sandbox reaching running state (1 edge).
	{From: domain.VMStatusPending, Event: eventStart, To: domain.VMStatusRunning},

	// eventResume: resuming a pending/stopped/failed sandbox or cold-recovering
	// an unreachable running sandbox (4 edges).
	{From: domain.VMStatusPending, Event: eventResume, To: domain.VMStatusRunning},
	{From: domain.VMStatusStopped, Event: eventResume, To: domain.VMStatusRunning},
	{From: domain.VMStatusFailed, Event: eventResume, To: domain.VMStatusRunning},
	{From: domain.VMStatusRunning, Event: eventResume, To: domain.VMStatusRunning},

	// eventFail: startup/resume/cold-recovery failure or interrupted-startup
	// reconciliation (4 edges; never exits DELETING).
	{From: domain.VMStatusPending, Event: eventFail, To: domain.VMStatusFailed},
	{From: domain.VMStatusStopped, Event: eventFail, To: domain.VMStatusFailed},
	{From: domain.VMStatusFailed, Event: eventFail, To: domain.VMStatusFailed},
	{From: domain.VMStatusRunning, Event: eventFail, To: domain.VMStatusFailed},

	// eventStop: confirmed stop or StartAttemptedAt fence cleanup (4 edges;
	// never exits DELETING).
	{From: domain.VMStatusRunning, Event: eventStop, To: domain.VMStatusStopped},
	{From: domain.VMStatusPending, Event: eventStop, To: domain.VMStatusStopped},
	{From: domain.VMStatusFailed, Event: eventStop, To: domain.VMStatusStopped},
	{From: domain.VMStatusStopped, Event: eventStop, To: domain.VMStatusStopped},

	// eventRuntimeLost: live running runtime discovered unreachable (1 edge).
	{From: domain.VMStatusRunning, Event: eventRuntimeLost, To: domain.VMStatusStopped},

	// eventDelete: marking deletion intent; DELETING -> DELETING is idempotent
	// for journal-less deletion recovery (5 edges).
	{From: domain.VMStatusPending, Event: eventDelete, To: domain.VMStatusDeleting},
	{From: domain.VMStatusRunning, Event: eventDelete, To: domain.VMStatusDeleting},
	{From: domain.VMStatusStopped, Event: eventDelete, To: domain.VMStatusDeleting},
	{From: domain.VMStatusFailed, Event: eventDelete, To: domain.VMStatusDeleting},
	{From: domain.VMStatusDeleting, Event: eventDelete, To: domain.VMStatusDeleting},
}

// vmStatusTransitions returns a caller-owned copy of the allowed sandbox
// VMStatus transition edges.
func vmStatusTransitions() []vmStatusTransition {
	return append([]vmStatusTransition(nil), allowedVMStatusTransitions...)
}

func validVMStatusEvent(event vmStatusEvent) bool {
	switch event {
	case eventStart, eventResume, eventFail, eventStop, eventRuntimeLost, eventDelete:
		return true
	default:
		return false
	}
}

func normalizeRequiredVMStatus(value string) (string, error) {
	status, err := NormalizeVMStatus(value)
	if err != nil {
		return "", err
	}
	if status == "" {
		return "", domain.ClassifyError(
			domain.ErrInvalidArgument,
			fmt.Sprintf("invalid sandbox status %q: expected %s", strings.TrimSpace(value), vmStatusExpectation()),
			nil,
		)
	}
	return status, nil
}

// nextVMStatus validates the (from, event) pair against the sandbox VMStatus
// transition table and returns the resulting canonical VMStatus.
func nextVMStatus(from string, event vmStatusEvent) (string, error) {
	canonicalFrom, err := normalizeRequiredVMStatus(from)
	if err != nil {
		return "", err
	}
	if !validVMStatusEvent(event) {
		return "", fmt.Errorf("%w: unknown sandbox VM status event %q", domain.ErrInvalidArgument, event)
	}
	for _, edge := range allowedVMStatusTransitions {
		if edge.From == canonicalFrom && edge.Event == event {
			return edge.To, nil
		}
	}
	if canonicalFrom == domain.VMStatusDeleting {
		return "", fmt.Errorf("%w: sandbox is being deleted: transition %q via %q is not allowed", domain.ErrConflict, canonicalFrom, event)
	}
	return "", fmt.Errorf("%w: sandbox VM status transition %q via %q is not allowed", domain.ErrFailedPrecondition, canonicalFrom, event)
}

// transitionVMStatus validates and applies a VMStatus transition on sandbox.
func transitionVMStatus(sandbox *domain.Sandbox, event vmStatusEvent) error {
	if sandbox == nil {
		return fmt.Errorf("%w: sandbox is required", domain.ErrInvalidArgument)
	}
	next, err := nextVMStatus(sandbox.Summary.VMStatus, event)
	if err != nil {
		return err
	}
	sandbox.Summary.VMStatus = next
	return nil
}

// rollbackDeletingVMStatus is the sole permitted exit from DELETING, restoring
// a sandbox's persisted VMStatus to one of PENDING, RUNNING, STOPPED, or FAILED.
func rollbackDeletingVMStatus(sandbox *domain.Sandbox, target string) error {
	if sandbox == nil {
		return fmt.Errorf("%w: sandbox is required", domain.ErrInvalidArgument)
	}
	canonicalFrom, err := normalizeRequiredVMStatus(sandbox.Summary.VMStatus)
	if err != nil {
		return err
	}
	if canonicalFrom != domain.VMStatusDeleting {
		return fmt.Errorf("%w: cannot roll back sandbox VM status from %q to %q", domain.ErrFailedPrecondition, canonicalFrom, target)
	}
	canonicalTarget, err := normalizeRequiredVMStatus(target)
	if err != nil {
		return err
	}
	if canonicalTarget == domain.VMStatusDeleting {
		return fmt.Errorf("%w: cannot roll back sandbox VM status to %q", domain.ErrInvalidArgument, canonicalTarget)
	}
	sandbox.Summary.VMStatus = canonicalTarget
	return nil
}
