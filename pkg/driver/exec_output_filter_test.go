package driver

import (
	"testing"
)

// BEHAVIOR CHANGE under test: lower-layer seccomp/no_new_privileges failure
// lines are never dropped. securityFactsObserver is a pure side-channel scanner
// that reassembles split stderr lines to count isolation facts while callers
// emit every chunk immediately.

const testSeccompWarning = "\x1b[2m2026-05-05T15:49:43.862984Z\x1b[0m \x1b[33m WARN\x1b[0m \x1b[2mlibcontainer::process::init::process\x1b[0m\x1b[2m:\x1b[0m seccomp not available, unable to set seccomp privileges!\n"

func TestExecOutputFilterReportsKnownSeccompWarning(t *testing.T) {
	observer := newSecurityFactsObserver()
	observeChunks(observer,
		ExecChunk{Text: testSeccompWarning, Stream: StdioStderr},
		ExecChunk{Text: "ok\n", Stream: StdioStdout},
	)

	if facts := observer.SecurityFacts(); facts.SeccompUnavailable != 1 || facts.NoNewPrivilegesUnavailable != 0 {
		t.Fatalf("SecurityFacts() = %+v, want one seccomp report", facts)
	}

	// A warning that appears on stdout is not an engine-observed sandbox
	// report; it is never counted.
	stdoutObserver := newSecurityFactsObserver()
	observeChunks(stdoutObserver, ExecChunk{Text: testSeccompWarning})
	if facts := stdoutObserver.SecurityFacts(); !facts.IsZero() {
		t.Fatalf("SecurityFacts() = %+v, want no facts from stdout", facts)
	}
}

func TestExecOutputFilterHandlesSplitWarning(t *testing.T) {
	observer := newSecurityFactsObserver()
	observeChunks(observer,
		ExecChunk{Text: "\x1b[2m2026-05-05T15:49:43.862984Z\x1b[0m \x1b[33m WARN\x1b[0m \x1b[2mlibcontainer::process::init::process", Stream: StdioStderr},
		ExecChunk{Text: "interleaved stdout\n", Stream: StdioStdout},
		ExecChunk{Text: "\x1b[0m\x1b[2m:\x1b[0m seccomp not available, unable to set seccomp privileges!\n", Stream: StdioStderr},
		ExecChunk{Text: "done\n", Stream: StdioStdout},
	)

	if facts := observer.SecurityFacts(); facts.SeccompUnavailable != 1 {
		t.Fatalf("SecurityFacts() = %+v, want exactly one seccomp report for a split warning", facts)
	}
}

func TestExecOutputFilterPreservesRealStderr(t *testing.T) {
	observer := newSecurityFactsObserver()
	observeChunks(observer,
		ExecChunk{Text: "real error", Stream: StdioStderr},
		ExecChunk{Text: "stdout\n", Stream: StdioStdout},
	)

	if facts := observer.SecurityFacts(); !facts.IsZero() {
		t.Fatalf("SecurityFacts() = %+v, want no facts for real stderr", facts)
	}
}

func TestExecOutputFilterKeepsStderrAfterWarning(t *testing.T) {
	observer := newSecurityFactsObserver()
	warning := "2026-05-05T15:49:43Z WARN libcontainer::process::init::process: seccomp not available, unable to set seccomp privileges!\n"
	observeChunks(observer,
		ExecChunk{Text: warning, Stream: StdioStderr},
		ExecChunk{Text: "boom\n", Stream: StdioStderr},
	)

	if facts := observer.SecurityFacts(); facts.SeccompUnavailable != 1 {
		t.Fatalf("SecurityFacts() = %+v, want one seccomp report", facts)
	}
}

// TestExecOutputFilterReportsNoNewPrivilegesWarning covers the second silenced
// message, which has no logger prefix and must still be counted.
func TestExecOutputFilterReportsNoNewPrivilegesWarning(t *testing.T) {
	observer := newSecurityFactsObserver()
	observeChunks(observer,
		ExecChunk{Text: "seccomp not available, unable to enforce no_new_privileges!\n", Stream: StdioStderr},
	)

	facts := observer.SecurityFacts()
	if facts.NoNewPrivilegesUnavailable != 1 || facts.SeccompUnavailable != 0 {
		t.Fatalf("SecurityFacts() = %+v, want one no_new_privileges report", facts)
	}
	if facts.Total() != 1 {
		t.Fatalf("Total() = %d, want 1", facts.Total())
	}
}

func TestExecSecurityFactsMergeAccumulates(t *testing.T) {
	merged := ExecSecurityFacts{SeccompUnavailable: 1}.Merge(ExecSecurityFacts{SeccompUnavailable: 2, NoNewPrivilegesUnavailable: 1})
	if merged.SeccompUnavailable != 3 || merged.NoNewPrivilegesUnavailable != 1 {
		t.Fatalf("Merge() = %+v, want accumulated counts", merged)
	}
	if merged.IsZero() {
		t.Fatal("IsZero() = true for a non-empty fact set")
	}
	if merged.Pointer() == nil {
		t.Fatal("Pointer() = nil for a non-empty fact set")
	}
	if (ExecSecurityFacts{}).Pointer() != nil {
		t.Fatal("Pointer() != nil for an empty fact set")
	}
}

func observeChunks(observer *securityFactsObserver, input ...ExecChunk) {
	for _, chunk := range input {
		observer.Observe(chunk)
	}
	observer.Finish()
}
