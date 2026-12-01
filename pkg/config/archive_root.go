package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func validateSandboxArchiveRoot(sandboxRoot, archiveRoot string) error {
	resolvedSandboxRoot, err := resolveConfigPathFromExistingAncestor(sandboxRoot)
	if err != nil {
		return fmt.Errorf("resolve SANDBOX_ROOT: %w", err)
	}
	resolvedArchiveRoot, err := resolveConfigPathFromExistingAncestor(archiveRoot)
	if err != nil {
		return fmt.Errorf("resolve SANDBOX_ARCHIVE_ROOT: %w", err)
	}
	relative, err := filepath.Rel(resolvedSandboxRoot, resolvedArchiveRoot)
	if err != nil {
		return fmt.Errorf("compare SANDBOX_ARCHIVE_ROOT with SANDBOX_ROOT: %w", err)
	}
	if relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
		return fmt.Errorf("SANDBOX_ARCHIVE_ROOT %q must be outside SANDBOX_ROOT %q", archiveRoot, sandboxRoot)
	}
	return nil
}

// validateRunLogArchiveRoot keeps archived logs out of the directories that
// hold the runs themselves: the archivers walk <data-root>/runs and
// <data-root>/schedulers, and removing a run's history removes its directory
// there.
func validateRunLogArchiveRoot(dataRoot, archiveRoot string) error {
	// Archives are written below archiveRoot/runs and archiveRoot/schedulers,
	// which may themselves be symlinks. Checking only archiveRoot misses both
	// those aliases and DATA_ROOT.
	for _, owner := range []string{"runs", "schedulers"} {
		ownerRoot, err := resolveConfigPathFromExistingAncestor(filepath.Join(dataRoot, owner))
		if err != nil {
			return fmt.Errorf("resolve run log root: %w", err)
		}
		for _, path := range []string{archiveRoot, filepath.Join(archiveRoot, owner)} {
			resolved, err := resolveConfigPathFromExistingAncestor(path)
			if err != nil {
				return fmt.Errorf("resolve RUN_LOG_ARCHIVE_ROOT path %q: %w", path, err)
			}
			relative, err := filepath.Rel(ownerRoot, resolved)
			if err != nil {
				return fmt.Errorf("compare RUN_LOG_ARCHIVE_ROOT with the run log root: %w", err)
			}
			if relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))) {
				return fmt.Errorf("RUN_LOG_ARCHIVE_ROOT %q and its %s directory must be outside %q", archiveRoot, owner, filepath.Join(dataRoot, owner))
			}
		}
	}
	return nil
}

func resolveConfigPathFromExistingAncestor(path string) (string, error) {
	path = filepath.Clean(path)
	current := path
	var missing []string
	for {
		_, err := os.Lstat(current)
		if err == nil {
			resolved, resolveErr := filepath.EvalSymlinks(current)
			if resolveErr != nil {
				return "", resolveErr
			}
			for index := len(missing) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, missing[index])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}
