package sources

import (
	"fmt"
	"path/filepath"
	"strings"
)

// CleanLocalWorkspacePath validates a project-relative workspace source path.
// rootLabel names the owning boundary in errors; this only checks path syntax, not symlinks.
func CleanLocalWorkspacePath(raw, rootLabel string) (string, error) {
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
