package sources

import (
	"regexp"
	"strings"
)

var (
	windowsDrivePathPattern = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
	gitRemoteHelperPattern  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*::`)
)

// IsLocalGitURL reports whether a git URL references content on the local
// filesystem rather than a network transport. Local forms are file:// URLs,
// absolute or relative filesystem paths (including ~ paths), and bare paths.
// SCP-like remote syntax such as git@github.com:org/repo.git and URLs with an
// explicit remote scheme (http, https, ssh, git) are not local.
func IsLocalGitURL(raw string) bool {
	value := strings.TrimSpace(raw)
	if value == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(value), "file:") {
		return true
	}
	if windowsDrivePathPattern.MatchString(value) {
		return true
	}
	if gitRemoteHelperPattern.MatchString(value) {
		// Remote helper syntax is not local content; git source validation
		// rejects it separately.
		return false
	}
	if strings.Contains(value, "://") {
		// Any URL with an explicit scheme and authority is a network or
		// transport URL. Only file:// (handled above) names local content;
		// unsupported schemes are rejected by source validation.
		return false
	}
	// Without "://" git interprets a colon before any path separator as
	// SCP-like remote syntax: [user@]host:path. A colon after a slash is part
	// of a local path.
	if colon := strings.IndexByte(value, ':'); colon > 0 {
		if !strings.ContainsAny(value[:colon], `/\`) {
			return false
		}
	}
	return true
}
