package config

import "path"

// GuestExecPath includes persistent workspace executables before the guest's
// standard tool directories. workspace must be the resolved guest workspace path.
func GuestExecPath(workspace string) string {
	return path.Join(workspace, "bin") + ":/root/.local/bin:/usr/local/go/bin:/root/.cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
}
