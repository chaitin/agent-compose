package runhistory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chaitin/agent-compose/pkg/cleanup"
	"github.com/chaitin/agent-compose/pkg/identity"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
)

// SchedulerLogArchiveStore reads what the archiver needs to know about a
// scheduler run before it moves the run's step logs.
type SchedulerLogArchiveStore interface {
	GetSchedulerRunByID(context.Context, string) (domain.SchedulerRunSummary, error)
}

// SchedulerLogArchiver applies RUN_LOG_RETENTION_TTL to the step logs of
// scheduler runs, as LogArchiver does to Agent Run logs. Step logs no longer
// live in the sandbox that ran them, so nothing else bounds them while their
// scheduler run is kept. The scheduler run keeps its events and directory;
// its cells directory keeps an archive marker, and reading a step log then
// fails with runlog.ErrArchived.
type SchedulerLogArchiver struct {
	DataRoot    string
	ArchiveRoot string
	Store       SchedulerLogArchiveStore
	Now         func() time.Time
}

func (a *SchedulerLogArchiver) Name() string { return "scheduler-step-log-archive" }

// SchedulerCellsArchivePath is where a scheduler run's step logs are archived
// under archiveRoot: the run directory's own path relative to the data root.
func SchedulerCellsArchivePath(archiveRoot, schedulerID, runID string) string {
	return filepath.Join(archiveRoot, "schedulers", schedulerID, "runs", runID, runlog.ArchivedCellsFileName)
}

func (a *SchedulerLogArchiver) Clean(ctx context.Context, cutoff time.Time) (cleanup.Result, error) {
	if a == nil || a.Store == nil || strings.TrimSpace(a.DataRoot) == "" || strings.TrimSpace(a.ArchiveRoot) == "" {
		return cleanup.Result{}, fmt.Errorf("scheduler step log archiver is not configured")
	}
	schedulers, err := readIDDirs(filepath.Join(a.DataRoot, "schedulers"))
	if err != nil {
		return cleanup.Result{}, fmt.Errorf("list scheduler directories: %w", err)
	}
	result := cleanup.Result{}
	var joined error
	for _, schedulerID := range schedulers {
		runs, err := readIDDirs(filepath.Join(a.DataRoot, "schedulers", schedulerID, "runs"))
		if err != nil {
			result.Failed++
			joined = errors.Join(joined, fmt.Errorf("list runs of scheduler %s: %w", schedulerID, err))
			continue
		}
		for _, runID := range runs {
			if err := ctx.Err(); err != nil {
				return result, errors.Join(joined, err)
			}
			matched, err := a.archiveRun(ctx, schedulerID, runID, cutoff)
			switch {
			case err != nil:
				if matched {
					result.Matched++
				}
				result.Failed++
				joined = errors.Join(joined, fmt.Errorf("archive step logs of scheduler run %s: %w", runID, err))
			case matched:
				result.Matched++
				result.Removed++
			default:
				result.Skipped++
			}
		}
	}
	return result, joined
}

// readIDDirs lists the resource-id directories in dir. Symlinks and other
// names, including history removal's directories being removed, are skipped.
func readIDDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && identity.IsID(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// archiveRun archives one scheduler run's step logs when they are due. It
// reports whether the run matched, so a failure can be told apart from a run
// left alone.
func (a *SchedulerLogArchiver) archiveRun(ctx context.Context, schedulerID, runID string, cutoff time.Time) (bool, error) {
	cellsDir := filepath.Join(a.DataRoot, "schedulers", schedulerID, "runs", runID, "cells")
	info, err := os.Lstat(cellsDir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil // Most scheduler runs never ran a shell/exec step.
	case err != nil:
		return false, err
	case !info.IsDir():
		return false, fmt.Errorf("step log directory %s is not a directory", cellsDir)
	}
	_, archived, err := runlog.ReadArchiveMarker(cellsDir)
	if err != nil {
		return false, err
	}
	names, err := runlog.DirLogFiles(cellsDir)
	if err != nil {
		return false, err
	}
	if len(names) == 0 {
		return false, nil // Archived earlier, or nothing was logged.
	}
	if !archived {
		for _, name := range names {
			logInfo, err := os.Lstat(filepath.Join(cellsDir, name))
			if err != nil {
				return false, err
			}
			if logInfo.ModTime().After(cutoff) {
				// Written after the cutoff, so the run cannot have finished before it.
				return false, nil
			}
		}
		due, err := a.runIsDue(ctx, schedulerID, runID, cutoff)
		if err != nil || !due {
			return false, err
		}
	}
	now := time.Now()
	if a.Now != nil {
		now = a.Now()
	}
	_, err = runlog.ArchiveLogDir(cellsDir, SchedulerCellsArchivePath(a.ArchiveRoot, schedulerID, runID), now)
	return true, err
}

// runIsDue reports whether the scheduler run finished before cutoff, so no
// step can still write its log, and the directory is the run's own.
func (a *SchedulerLogArchiver) runIsDue(ctx context.Context, schedulerID, runID string, cutoff time.Time) (bool, error) {
	run, err := a.Store.GetSchedulerRunByID(ctx, runID)
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		// No run owns the directory; pruning or history removal decides its fate.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if run.SchedulerID != schedulerID {
		return false, nil
	}
	if !schedulerRunTerminal(run.Status) || run.CompletedAt.IsZero() || run.CompletedAt.After(cutoff) {
		return false, nil
	}
	return true, nil
}

func schedulerRunTerminal(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case domain.SchedulerRunStatusSucceeded, domain.SchedulerRunStatusFailed, domain.SchedulerRunStatusCanceled, domain.SchedulerRunStatusSkipped:
		return true
	default:
		return false
	}
}
