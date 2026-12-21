package driver

import "strings"

// maxInitialExecStderrBuffer bounds how long a newline-less stderr head is held
// before it is emitted. It is a memory bound, not a suppression window: the
// buffer exists to reassemble a line the lower layer split across chunks.
const maxInitialExecStderrBuffer = 1024

// Lower-layer isolation failure messages.
//
// These are the libcontainer (youki-style) reports §1.5 of the isolation plan
// calls out: the lower layer tries to set seccomp and no_new_privs, and says so
// on stderr when it cannot. SEC-3 deliberately reconnects them.
//
// BEHAVIOR CHANGE: the filter used to DROP these lines so they never reached a
// user. It now preserves every line and additionally counts the security
// facts, because "reduce noise" must never mean "hide a security fact". The
// four tests in exec_output_filter_test.go used to assert the drop; they now
// assert the report.
const (
	lowerLayerSeccompUnavailableMessage         = "seccomp not available, unable to set seccomp privileges!"
	lowerLayerNoNewPrivilegesUnavailableMessage = "seccomp not available, unable to enforce no_new_privileges!"
)

// ExecSecurityFacts counts the isolation-enforcement failures a lower layer
// reported on one exec's stderr. A nonzero count is engine-measured evidence:
// the engine did not ask a driver whether it was ready, it observed the lower
// layer say it failed. pkg/capmatrix turns these into unsupported capability
// assertions.
type ExecSecurityFacts struct {
	// SeccompUnavailable counts reports that seccomp privileges were not set.
	SeccompUnavailable int `json:"seccomp_unavailable,omitempty"`
	// NoNewPrivilegesUnavailable counts reports that no_new_privileges was not
	// enforced.
	NoNewPrivilegesUnavailable int `json:"no_new_privileges_unavailable,omitempty"`
}

// IsZero reports whether the lower layer reported no isolation failure.
func (f ExecSecurityFacts) IsZero() bool {
	return f.SeccompUnavailable == 0 && f.NoNewPrivilegesUnavailable == 0
}

// Total returns how many isolation failures were observed.
func (f ExecSecurityFacts) Total() int {
	return f.SeccompUnavailable + f.NoNewPrivilegesUnavailable
}

// Merge returns the sum of two observations, so facts gathered across several
// exec calls or several concurrent streams accumulate instead of overwriting.
func (f ExecSecurityFacts) Merge(other ExecSecurityFacts) ExecSecurityFacts {
	return ExecSecurityFacts{
		SeccompUnavailable:         f.SeccompUnavailable + other.SeccompUnavailable,
		NoNewPrivilegesUnavailable: f.NoNewPrivilegesUnavailable + other.NoNewPrivilegesUnavailable,
	}
}

// Pointer returns a pointer to a copy of the facts, or nil when the lower layer
// reported no isolation failure. It keeps the optional field out of a result
// JSON payload when there is nothing to report.
func (f ExecSecurityFacts) Pointer() *ExecSecurityFacts {
	if f.IsZero() {
		return nil
	}
	copy := f
	return &copy
}

// securityFactsObserver is a side-channel scanner that observes streamed exec
// stderr and counts lower-layer isolation failures without buffering or
// delaying output emission. It reassembles stderr lines split across chunks
// (bounded by maxInitialExecStderrBuffer for a newline-less run) so split
// warnings are counted accurately while callers emit every chunk immediately.
type securityFactsObserver struct {
	pendingStderr strings.Builder
	facts         ExecSecurityFacts
}

func newSecurityFactsObserver() *securityFactsObserver {
	return &securityFactsObserver{}
}

// SecurityFacts returns the isolation failures observed so far. The value is a
// snapshot; later observations do not mutate it.
func (o *securityFactsObserver) SecurityFacts() ExecSecurityFacts {
	if o == nil {
		return ExecSecurityFacts{}
	}
	return o.facts
}

// Observe inspects a streamed chunk. Only stderr chunks are scanned; stdout
// chunks are ignored because lower-layer isolation failures are reported on
// stderr.
func (o *securityFactsObserver) Observe(chunk ExecChunk) {
	if o == nil || chunk.Text == "" || NormalizeStdioStream(chunk.Stream) != StdioStderr {
		return
	}
	o.ObserveStderr(chunk.Text)
}

// ObserveStderr scans streamed stderr text without affecting output delivery.
func (o *securityFactsObserver) ObserveStderr(text string) {
	if o == nil || text == "" {
		return
	}
	_, _ = o.pendingStderr.WriteString(text)
	o.scanPending(false)
}

// Finish scans any trailing newline-less stderr buffered in the observer.
func (o *securityFactsObserver) Finish() {
	if o == nil {
		return
	}
	o.scanPending(true)
}

func (o *securityFactsObserver) scanPending(final bool) {
	pending := o.pendingStderr.String()
	if pending == "" {
		return
	}

	for {
		newlineIndex := strings.IndexByte(pending, '\n')
		if newlineIndex < 0 {
			break
		}
		line := pending[:newlineIndex+1]
		pending = pending[newlineIndex+1:]
		o.recordSecurityFact(line)
	}

	if pending != "" && (final || len(pending) >= maxInitialExecStderrBuffer) {
		o.recordSecurityFact(pending)
		pending = ""
	}

	o.pendingStderr.Reset()
	_, _ = o.pendingStderr.WriteString(pending)
}

// recordSecurityFact counts a completed stderr line that reports a lower-layer
// isolation failure. It matches on the message text alone: the exact phrases
// are unambiguous, and requiring a logger prefix could drop a real report.
func (o *securityFactsObserver) recordSecurityFact(line string) {
	o.facts = o.facts.Merge(countExecSecurityFacts(line))
}

// countExecSecurityFacts counts isolation failure reports in an already
// complete stderr body. The non-streaming exec paths never build a filter, so
// they scan their captured stderr with this instead of losing the fact.
//
// It matches the message text alone, so a workload that prints the same phrase
// from inside the sandbox can fabricate a fact. The direction is safe: a
// fabricated fact can only make a dimension look less enforced (fail-closed),
// never more, and the engine reports it rather than using it to grant trust.
func countExecSecurityFacts(text string) ExecSecurityFacts {
	var facts ExecSecurityFacts
	if strings.Contains(text, lowerLayerSeccompUnavailableMessage) {
		facts.SeccompUnavailable = strings.Count(text, lowerLayerSeccompUnavailableMessage)
	}
	if strings.Contains(text, lowerLayerNoNewPrivilegesUnavailableMessage) {
		facts.NoNewPrivilegesUnavailable = strings.Count(text, lowerLayerNoNewPrivilegesUnavailableMessage)
	}
	return facts
}
