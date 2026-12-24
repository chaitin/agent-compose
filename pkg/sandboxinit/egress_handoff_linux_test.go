//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"io"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func handoffPair(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	created, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	parent := os.NewFile(uintptr(created[0]), "parent")
	child := os.NewFile(uintptr(created[1]), "child")
	if parent == nil || child == nil {
		_ = unix.Close(created[0])
		_ = unix.Close(created[1])
		t.Fatal("wrap handoff socketpair")
	}
	t.Cleanup(func() {
		_ = parent.Close()
		_ = child.Close()
	})
	return parent, child
}

// TestEgressHandoffAuditFallsBackToSCM covers the parent selection and legacy
// SCM_RIGHTS receive path used when pidfd_getfd is unavailable in audit mode.
func TestEgressHandoffAuditFallsBackToSCM(t *testing.T) {
	parent, child := handoffPair(t)
	source, sourceWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = source.Close()
		_ = sourceWriter.Close()
	})
	supervisor := &egressSupervisor{mode: EgressModeAudit}
	sent := make(chan error, 1)
	go func() { sent <- sendListener(child, int(source.Fd())) }()
	listener, err := supervisor.adoptListener(parent, 0)
	if err != nil {
		t.Fatalf("adoptListener() error = %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(listener) })
	if err := <-sent; err != nil {
		t.Fatalf("sendListener() error = %v", err)
	}
	var sourceStat, listenerStat unix.Stat_t
	if err := unix.Fstat(int(source.Fd()), &sourceStat); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fstat(listener, &listenerStat); err != nil {
		t.Fatal(err)
	}
	if sourceStat.Dev != listenerStat.Dev || sourceStat.Ino != listenerStat.Ino {
		t.Fatalf("received listener is not a duplicate of the sent descriptor: %+v vs %+v", listenerStat, sourceStat)
	}
	// The parent must have selected the SCM fallback first.
	var mode [1]byte
	if _, err := io.ReadFull(child, mode[:]); err != nil {
		t.Fatal(err)
	}
	if egressHandoffMode(mode[0]) != egressHandoffSCM {
		t.Fatalf("handoff mode = %q, want %q", mode[0], egressHandoffSCM)
	}
}

// TestEgressHandoffEnforceRequiresPIDFD makes enforce mode fail closed when the
// parent cannot call pidfd_getfd: the trampoline must receive the abort byte and
// not install a filter whose sendmmsg path stays unmediated.
func TestEgressHandoffEnforceRequiresPIDFD(t *testing.T) {
	parent, child := handoffPair(t)
	supervisor := &egressSupervisor{mode: EgressModeEnforce}
	if _, err := supervisor.adoptListener(parent, 0); err == nil {
		t.Fatal("adoptListener() succeeded without pidfd_getfd in enforce mode")
	}
	var mode [1]byte
	if _, err := io.ReadFull(child, mode[:]); err != nil {
		t.Fatalf("read handoff abort: %v", err)
	}
	if egressHandoffMode(mode[0]) != egressHandoffAbort {
		t.Fatalf("handoff mode = %q, want abort %q", mode[0], egressHandoffAbort)
	}
}

func TestEgressDeliverListenerPIDFailureDoesNotProceed(t *testing.T) {
	parent, child := handoffPair(t)
	received := make(chan int, 1)
	go func() {
		var buffer [egressListenerFDSize]byte
		if _, err := io.ReadFull(parent, buffer[:]); err != nil {
			received <- -1
			return
		}
		received <- int(binary.NativeEndian.Uint32(buffer[:]))
		_ = writeHandoffByte(parent, egressHandoffAckFailure)
	}()
	err := deliverListenerPID(child, 7)
	if err == nil || !strings.Contains(err.Error(), "could not duplicate") {
		t.Fatalf("deliverListenerPID() error = %v, want a failed acknowledgement", err)
	}
	if fd := <-received; fd != 7 {
		t.Fatalf("parent received descriptor %d, want 7", fd)
	}
}
