package sources

import (
	"fmt"
	"path/filepath"
	"strings"
)

// CleanLocalWorkspacePath validates a workspace path relative to the project root.
// It only checks path syntax, not symlinks.
func CleanLocalWorkspacePath(raw string) (string, error) {
	return cleanLocalWorkspacePath(raw, "project root")
}

// CleanLocalWorkspaceSourcePath validates a workspace path relative to the project source root.
// It only checks path syntax, not symlinks.
func CleanLocalWorkspaceSourcePath(raw string) (string, error) {
	return cleanLocalWorkspacePath(raw, "project source root")
}

func cleanLocalWorkspacePath(raw, rootLabel string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("local workspace path is required")
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("local workspace path %q must be relative", trimmed)
	}
	clean := filepath.Clean(trimmed)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("local workspace path %q escapes %s", trimmed, rootLabel)
	}
	return clean, nil
}
