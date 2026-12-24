//go:build linux

package sandboxinit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// egressHandoffMode is the first byte init sends to the exec trampoline over
// the handoff socketpair. It selects how the trampoline delivers its seccomp
// notification listener:
//
//   - pidfd: init duplicates the listener with pidfd_getfd, so the trampoline
//     never calls sendmmsg or sendmsg for the handoff. The installed filter can
//     then notify sendmmsg itself and the supervisor mediates it.
//   - scm: the pre-existing SCM_RIGHTS handoff for audit mode when init cannot
//     call pidfd_getfd. The filter leaves sendmmsg unnotified because the
//     handoff itself uses sendmmsg; audit keeps its previous behavior.
//   - abort: init cannot adopt a listener. The trampoline must not install the
//     filter or exec the workload.
type egressHandoffMode byte

const (
	egressHandoffPIDFD egressHandoffMode = 'p'
	egressHandoffSCM   egressHandoffMode = 's'
	egressHandoffAbort egressHandoffMode = 'a'

	egressHandoffAckSuccess byte = 1
	egressHandoffAckFailure byte = 0

	egressListenerFDSize = 4
)

// adoptListener negotiates the handoff and returns init's duplicate of the
// notification listener. The mode byte must reach the trampoline before it
// installs its filter, because the filter shape depends on whether sendmmsg can
// be notified.
//
// Enforce mode requires the pidfd handoff: the parent already needs
// CAP_SYS_PTRACE to duplicate workload sockets, and failing closed here is
// safer than silently keeping the sendmmsg bypass. Audit mode keeps the
// SCM_RIGHTS fallback so an unprivileged init retains its previous behavior.
func (s *egressSupervisor) adoptListener(sock *os.File, pid int) (int, error) {
	pidfd := -1
	pidfdErr := errors.New("sandbox init has no child pid for egress handoff")
	if pid > 0 {
		opened, err := unix.PidfdOpen(pid, 0)
		if err == nil {
			// Probe the handoff socket descriptor before the trampoline installs
			// any filter. This proves pidfd_getfd works for this child without
			// depending on the listener descriptor number.
			probe, probeErr := unix.PidfdGetfd(opened, egressChildFD, 0)
			if probeErr == nil {
				_ = unix.Close(probe)
				pidfd = opened
			} else {
				pidfdErr = probeErr
				_ = unix.Close(opened)
			}
		} else {
			pidfdErr = err
		}
	}
	if pidfd >= 0 {
		defer func() { _ = unix.Close(pidfd) }()
	}
	if pidfd < 0 && s.mode == EgressModeEnforce {
		_ = writeHandoffByte(sock, byte(egressHandoffAbort))
		return -1, fmt.Errorf("pidfd listener handoff is required in enforce mode: %w", pidfdErr)
	}
	mode := egressHandoffSCM
	if pidfd >= 0 {
		mode = egressHandoffPIDFD
	}
	if err := writeHandoffByte(sock, byte(mode)); err != nil {
		return -1, fmt.Errorf("select sandbox init egress handoff: %w", err)
	}
	if mode == egressHandoffPIDFD {
		return receiveListenerPIDFD(sock, pidfd)
	}
	return receiveListener(sock)
}

// beginEgressHandoff reads the parent's selected mode before the trampoline
// installs its filter. An abort is not a handoff failure yet because no filter
// exists; callers decide how to report it.
func beginEgressHandoff(sock *os.File) (egressHandoffMode, error) {
	var value [1]byte
	if _, err := io.ReadFull(sock, value[:]); err != nil {
		return 0, fmt.Errorf("read sandbox init egress handoff mode: %w", err)
	}
	mode := egressHandoffMode(value[0])
	switch mode {
	case egressHandoffPIDFD, egressHandoffSCM, egressHandoffAbort:
		return mode, nil
	default:
		return 0, fmt.Errorf("unknown sandbox init egress handoff mode %q", value[0])
	}
}

func writeHandoffByte(sock *os.File, value byte) error {
	buffer := [1]byte{value}
	_, err := sock.Write(buffer[:])
	return err
}

// deliverListenerPID sends the listener descriptor number to init and waits for
// init's acknowledgement. The trampoline must keep its own listener open until
// the acknowledgement arrives because init duplicates it from the live child.
func deliverListenerPID(sock *os.File, listenerFD int) error {
	var buffer [egressListenerFDSize]byte
	binary.NativeEndian.PutUint32(buffer[:], uint32(listenerFD))
	if _, err := sock.Write(buffer[:]); err != nil {
		return fmt.Errorf("send sandbox init egress listener descriptor: %w", err)
	}
	var acknowledgement [1]byte
	if _, err := io.ReadFull(sock, acknowledgement[:]); err != nil {
		return fmt.Errorf("wait for sandbox init to adopt the egress listener: %w", err)
	}
	if acknowledgement[0] != egressHandoffAckSuccess {
		return errors.New("sandbox init could not duplicate the egress listener")
	}
	return nil
}

// receiveListenerPIDFD duplicates the listener from the trampoline with
// pidfd_getfd and tells the trampoline whether the handoff succeeded.
func receiveListenerPIDFD(sock *os.File, pidfd int) (int, error) {
	var buffer [egressListenerFDSize]byte
	if _, err := io.ReadFull(sock, buffer[:]); err != nil {
		return -1, fmt.Errorf("receive sandbox init egress listener descriptor: %w", err)
	}
	targetFD := int(binary.NativeEndian.Uint32(buffer[:]))
	listenerFD, err := unix.PidfdGetfd(pidfd, targetFD, 0)
	if err != nil {
		_ = writeHandoffByte(sock, egressHandoffAckFailure)
		return -1, fmt.Errorf("duplicate sandbox init egress listener %d with pidfd_getfd: %w", targetFD, err)
	}
	unix.CloseOnExec(listenerFD)
	if err := writeHandoffByte(sock, egressHandoffAckSuccess); err != nil {
		_ = unix.Close(listenerFD)
		return -1, fmt.Errorf("acknowledge sandbox init egress listener handoff: %w", err)
	}
	return listenerFD, nil
}

// rawMsghdr and rawMmsghdr mirror the kernel's sendmmsg ABI for the legacy
// SCM_RIGHTS handoff. That handoff uses sendmmsg rather than sendmsg because
// the installed filter notifies sendmsg: using sendmsg would make the
// trampoline wait for a supervisor that cannot exist until the listener
// arrives.
type rawMsghdr struct {
	Name       uint64
	Namelen    uint32
	_          uint32
	Iov        uint64
	Iovlen     uint64
	Control    uint64
	Controllen uint64
	Flags      int32
	_          int32
}

type rawMmsghdr struct {
	Msg    rawMsghdr
	Msglen uint32
	_      uint32
}

// sendListener sends the notification listener over the socketpair created by
// init with SCM_RIGHTS. It is the audit-mode fallback when pidfd_getfd is not
// usable; the filter for this path must not notify sendmmsg. The trampoline
// must not exec the workload if this fails: a filter whose listener never
// reaches the supervisor answers connect with ENOSYS.
func sendListener(sock *os.File, listenerFD int) error {
	payload := []byte{1}
	control := make([]byte, unix.CmsgSpace(4))
	binary.NativeEndian.PutUint64(control[0:8], uint64(unix.CmsgLen(4)))
	binary.NativeEndian.PutUint32(control[8:12], uint32(unix.SOL_SOCKET))
	binary.NativeEndian.PutUint32(control[12:16], uint32(unix.SCM_RIGHTS))
	binary.NativeEndian.PutUint32(control[16:20], uint32(listenerFD))
	iov := []unix.Iovec{{Base: &payload[0], Len: 1}}
	messages := []rawMmsghdr{{
		Msg: rawMsghdr{
			Iov:        uint64(uintptr(unsafe.Pointer(&iov[0]))),
			Iovlen:     1,
			Control:    uint64(uintptr(unsafe.Pointer(&control[0]))),
			Controllen: uint64(len(control)),
		},
	}}
	sent, _, errno := unix.Syscall6(unix.SYS_SENDMMSG, sock.Fd(), uintptr(unsafe.Pointer(&messages[0])), 1, 0, 0, 0)
	if errno != 0 {
		return fmt.Errorf("send sandbox init egress listener: %w", errno)
	}
	if sent != 1 {
		return fmt.Errorf("send sandbox init egress listener: sent %d messages, want 1", sent)
	}
	return nil
}

// receiveListener receives the trampoline's notification listener over the
// legacy SCM_RIGHTS handoff.
func receiveListener(sock *os.File) (int, error) {
	data := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	_, oobn, _, _, err := unix.Recvmsg(int(sock.Fd()), data, oob, 0)
	if err != nil {
		return -1, fmt.Errorf("receive sandbox init egress listener: %w", err)
	}
	if oobn == 0 {
		return -1, errors.New("sandbox init trampoline exited without an egress listener")
	}
	messages, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return -1, fmt.Errorf("parse sandbox init egress listener message: %w", err)
	}
	if len(messages) != 1 {
		return -1, fmt.Errorf("sandbox init egress listener message carried %d control blocks, want 1", len(messages))
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil {
		return -1, fmt.Errorf("parse sandbox init egress listener rights: %w", err)
	}
	if len(fds) != 1 {
		return -1, fmt.Errorf("sandbox init egress listener message carried %d descriptors, want 1", len(fds))
	}
	unix.CloseOnExec(fds[0])
	return fds[0], nil
}
