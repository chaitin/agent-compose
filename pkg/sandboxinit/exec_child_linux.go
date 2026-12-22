//go:build linux

package sandboxinit

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

// egressChildFD is the file descriptor init passes to the trampoline through
// os/exec.ExtraFiles. The trampoline sends its notification listener back over
// this socketpair and then closes it before exec.
const egressChildFD = 3

// RunExecChild is the re-exec entry point between init and the workload. Go has
// no fork hook, so the seccomp filter that must apply to the workload's first
// syscall is installed here, after the fork and immediately before execve. The
// filter survives exec and every descendant inherits it.
//
// The negotiated handoff is best effort in audit mode: a guest that cannot
// install the filter still runs the workload (and reports the miss), because
// observation must never become an availability failure. Enforce mode is
// rejected earlier, so it cannot reach this path.
func RunExecChild(args []string) error {
	if len(args) == 0 {
		return errors.New("sandbox init exec child requires a command")
	}
	egressMode, err := ParseEgressMode(os.Getenv(EgressModeEnvVar))
	if err != nil {
		return err
	}
	landlockMode, err := ParseLandlockMode(os.Getenv(LandlockModeEnvVar))
	if err != nil {
		return err
	}
	// Resolve the command before confinement: a target outside the ruleset must
	// fail with a useful exec error, not be misreported as "not found" after
	// Landlock denies the PATH stat.
	path, err := exec.LookPath(args[0])
	if err != nil {
		return fmt.Errorf("resolve sandbox init exec child command %q: %w", args[0], err)
	}
	runtime.LockOSThread()
	if egressMode == EgressModeAudit || egressMode == EgressModeEnforce {
		if err := installEgressFilterForMode(egressMode); err != nil {
			if egressMode == EgressModeEnforce {
				return err
			}
			// A filter installed without a reachable supervisor makes every
			// later connect fail with ENOSYS, which is worse than a missed
			// audit. Once the listener exists, the handoff is mandatory.
			var handoffErr *egressHandoffError
			if errors.As(err, &handoffErr) {
				return err
			}
			slog.Warn("sandbox init egress audit is unavailable; running the workload unfiltered", "error", err)
		}
	}
	if landlockMode == LandlockModeEnforce {
		// The egress path already set no_new_privs and dropped the bounding
		// set before returning. A Landlock-only trampoline does the same here
		// so the workload cannot regain a capability that weakens confinement.
		if egressMode != EgressModeAudit && egressMode != EgressModeEnforce {
			if err := prepareLandlockOnlyChild(); err != nil {
				return err
			}
		}
		if err := installLandlockFromEnvironment(); err != nil {
			// Enforce never degrades at exec time. Init decided at startup
			// whether the kernel can enforce; a failure here means the
			// resolved policy or kernel state changed under us.
			return err
		}
	}
	identity, err := workloadIdentityFromEnv()
	if err != nil {
		return err
	}
	if err := prepareWorkloadOwnership(identity); err != nil {
		return err
	}
	if err := applyWorkloadIdentity(identity); err != nil {
		return err
	}
	argv := append([]string(nil), args...)
	if err := syscall.Exec(path, argv, os.Environ()); err != nil {
		return fmt.Errorf("exec sandbox init child %q: %w", path, err)
	}
	return nil
}

// prepareLandlockOnlyChild applies the prerequisites a Landlock-only exec
// trampoline needs. The capability drop is best-effort for the same reason as
// the egress audit path: a non-root init cannot drop bounding-set capabilities,
// and no_new_privs already prevents an exec from gaining them.
func prepareLandlockOnlyChild() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs before the Landlock ruleset: %w", err)
	}
	if err := dropEgressUnsafeCapabilities(); err != nil {
		slog.Warn("sandbox init Landlock could not drop workload capabilities", "error", err)
	}
	return nil
}

// installLandlockFromEnvironment applies the policy init resolved at startup.
// A missing or invalid policy is fatal: enforce mode must not exec an
// unrestricted workload because init and the trampoline disagreed.
func installLandlockFromEnvironment() error {
	policy, err := decodeLandlockPolicy(os.Getenv(landlockPolicyEnvVar))
	if err != nil {
		return fmt.Errorf("resolve sandbox init Landlock policy: %w", err)
	}
	if err := applyLandlockPolicy(policy); err != nil {
		return fmt.Errorf("apply sandbox init Landlock policy: %w", err)
	}
	return nil
}

// installEgressFilterForMode installs the connect filter, hands the listener to
// init, drops the capabilities that would let the workload tamper with init or
// regain a mediated syscall surface, and installs the hardening filter. It must
// run on the thread that will exec the workload: seccomp filters are per-thread.
//
// The handshake runs before the capability drop: when init duplicates the
// listener with pidfd_getfd, the trampoline must still have the listener open
// and init must be able to pass its ptrace check.
func installEgressFilterForMode(mode EgressMode) error {
	sock := os.NewFile(egressChildFD, "sandbox-init-egress")
	if sock == nil {
		return errors.New("sandbox init egress handoff descriptor is missing")
	}
	defer func() { _ = sock.Close() }()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs before the egress filter: %w", err)
	}
	handoff, err := beginEgressHandoff(sock)
	if err != nil {
		return err
	}
	if handoff == egressHandoffAbort {
		return errors.New("sandbox init parent could not adopt the egress listener")
	}
	listenerFD, err := installEgressFilter(handoff == egressHandoffPIDFD)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(listenerFD) }()
	var handoffErr error
	if handoff == egressHandoffPIDFD {
		handoffErr = deliverListenerPID(sock, listenerFD)
	} else {
		handoffErr = sendListener(sock, listenerFD)
	}
	if handoffErr != nil {
		return &egressHandoffError{err: handoffErr}
	}
	if err := dropEgressUnsafeCapabilities(); err != nil {
		if mode == EgressModeEnforce {
			return fmt.Errorf("drop workload capabilities before mediated egress: %w", err)
		}
		slog.Warn("sandbox init egress audit could not drop workload capabilities", "error", err)
	}
	if mode == EgressModeEnforce {
		// The deny list is listener-less and stacks on top of the notification
		// filter. It is installed after the handoff so no handoff syscall can
		// hit it.
		if err := installHardeningFilter(); err != nil {
			return err
		}
	}
	return nil
}

// egressUnsafeCapabilities are removed from the workload's bounding set. A
// sandbox root process that kept CAP_SYS_PTRACE could read init's memory or
// escape the mediated socket path; NET_ADMIN/NET_RAW/BPF/io_uring-adjacent
// capabilities would let it build a second egress path.
var egressUnsafeCapabilities = []uintptr{
	unix.CAP_SYS_PTRACE,
	unix.CAP_SYS_ADMIN,
	unix.CAP_NET_ADMIN,
	unix.CAP_NET_RAW,
	unix.CAP_BPF,
	unix.CAP_PERFMON,
	unix.CAP_SYS_MODULE,
}

// dropEgressUnsafeCapabilities lowers the bounding set, which is what a root
// exec regains its permitted capabilities from. EINVAL means this kernel does
// not know the capability, so there is nothing to drop.
func dropEgressUnsafeCapabilities() error {
	var firstErr error
	for _, capability := range egressUnsafeCapabilities {
		err := unix.Prctl(unix.PR_CAPBSET_DROP, capability, 0, 0, 0)
		if err == nil || errors.Is(err, unix.EINVAL) {
			continue
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// egressHandoffError reports a failure after the filter was installed. The
// trampoline must not exec the workload in that state: its connects would have
// no supervisor and fail with ENOSYS.
type egressHandoffError struct {
	err error
}

func (e *egressHandoffError) Error() string {
	return fmt.Sprintf("hand the sandbox init egress listener to init: %v", e.err)
}

func (e *egressHandoffError) Unwrap() error {
	return e.err
}
