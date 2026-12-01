package runhistory

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chaitin/agent-compose/pkg/identity"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runlog"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

type fakeSchedulerLogArchiveStore map[string]domain.SchedulerRunSummary

func (s fakeSchedulerLogArchiveStore) GetSchedulerRunByID(_ context.Context, id string) (domain.SchedulerRunSummary, error) {
	run, ok := s[id]
	if !ok {
		return domain.SchedulerRunSummary{}, domain.ResourceError(domain.ErrNotFound, "scheduler run", id, "not found", sql.ErrNoRows)
	}
	return run, nil
}

type schedulerArchiveFixture struct {
	dataRoot, archiveRoot string
	schedulerID           string
	store                 fakeSchedulerLogArchiveStore
	cutoff                time.Time
}

func newSchedulerArchiveFixture(t *testing.T) *schedulerArchiveFixture {
	t.Helper()
	root := t.TempDir()
	return &schedulerArchiveFixture{
		dataRoot:    filepath.Join(root, "data"),
		archiveRoot: filepath.Join(root, "data", "archives", "logs"),
		schedulerID: identity.NewID(identity.ResourceScheduler, "archive"),
		store:       fakeSchedulerLogArchiveStore{},
		cutoff:      time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
	}
}

// addRun records a scheduler run with one step log per cell, last written at
// written. With no cells, the run never ran a shell/exec step.
func (f *schedulerArchiveFixture) addRun(t *testing.T, name, status string, completed, written time.Time, cells ...string) (string, []string) {
	t.Helper()
	runID := identity.NewID(identity.ResourceRun, "scheduler", name)
	var paths []string
	for _, cell := range cells {
		path, err := runlog.SchedulerCellPath(f.dataRoot, f.schedulerID, runID, cell)
		if err != nil {
			t.Fatal(err)
		}
		w, err := runlog.Open(path, runlog.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.AppendOutput("stdout", name+" "+cell+"\n"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	if len(cells) == 0 {
		if err := os.MkdirAll(filepath.Join(f.dataRoot, "schedulers", f.schedulerID, "runs", runID), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.store[runID] = domain.SchedulerRunSummary{ID: runID, SchedulerID: f.schedulerID, Status: status, CompletedAt: completed}
	return runID, paths
}

func (f *schedulerArchiveFixture) archiver() *SchedulerLogArchiver {
	return &SchedulerLogArchiver{DataRoot: f.dataRoot, ArchiveRoot: f.archiveRoot, Store: f.store, Now: func() time.Time { return f.cutoff.Add(48 * time.Hour) }}
}

func TestSchedulerLogArchiverArchivesOnlyFinishedRunsPastTheCutoff(t *testing.T) {
	f := newSchedulerArchiveFixture(t)
	old := f.cutoff.Add(-24 * time.Hour)
	recent := f.cutoff.Add(time.Hour)
	due, duePaths := f.addRun(t, "due", domain.SchedulerRunStatusSucceeded, old, old, "cell-a", "cell-b")
	_, recentPaths := f.addRun(t, "recent", domain.SchedulerRunStatusFailed, recent, recent, "cell-a")
	_, runningPaths := f.addRun(t, "running", domain.SchedulerRunStatusRunning, time.Time{}, old, "cell-a")
	// Finished long ago, but a step log was written after the cutoff.
	_, touchedPaths := f.addRun(t, "touched", domain.SchedulerRunStatusSucceeded, old, recent, "cell-a")
	f.addRun(t, "no-steps", domain.SchedulerRunStatusSucceeded, old, old)

	result, err := f.archiver().Clean(context.Background(), f.cutoff)
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if result.Removed != 1 || result.Failed != 0 {
		t.Fatalf("result = %+v, want one archived", result)
	}
	for _, path := range duePaths {
		if _, err := runlog.ReadEntries(path, 0); !errors.Is(err, runlog.ErrArchived) {
			t.Fatalf("due step log read err = %v, want ErrArchived", err)
		}
	}
	if _, err := os.Stat(SchedulerCellsArchivePath(f.archiveRoot, f.schedulerID, due)); err != nil {
		t.Fatalf("archive missing: %v", err)
	}
	for _, paths := range [][]string{recentPaths, runningPaths, touchedPaths} {
		for _, path := range paths {
			if _, err := runlog.ReadEntries(path, 0); err != nil {
				t.Fatalf("%s was touched: %v", path, err)
			}
		}
	}
	again, err := f.archiver().Clean(context.Background(), f.cutoff)
	if err != nil || again.Removed != 0 || again.Failed != 0 {
		t.Fatalf("second Clean = %+v, %v, want nothing left to archive", again, err)
	}
}

func TestSchedulerLogArchiverLeavesAnOrphanRunToPruning(t *testing.T) {
	f := newSchedulerArchiveFixture(t)
	old := f.cutoff.Add(-24 * time.Hour)
	runID, paths := f.addRun(t, "orphan", domain.SchedulerRunStatusSucceeded, old, old, "cell-a")
	delete(f.store, runID)
	result, err := f.archiver().Clean(context.Background(), f.cutoff)
	if err != nil || result.Removed != 0 {
		t.Fatalf("Clean = %+v, %v", result, err)
	}
	if _, err := os.Stat(paths[0]); err != nil {
		t.Fatalf("orphan step log was touched: %v", err)
	}
}

func TestRemovingSchedulerRunHistoryRemovesArchivedStepLogs(t *testing.T) {
	f := newSchedulerArchiveFixture(t)
	old := f.cutoff.Add(-24 * time.Hour)
	runID, _ := f.addRun(t, "archived", domain.SchedulerRunStatusSucceeded, old, old, "cell-a")
	if _, err := f.archiver().Clean(context.Background(), f.cutoff); err != nil {
		t.Fatal(err)
	}
	run := f.store[runID]
	artifacts := FSArtifacts{DataRoot: f.dataRoot, RunLogArchiveRoot: f.archiveRoot}
	if err := artifacts.Remove(context.Background(), Scope{SchedulerRun: &run}); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	for _, path := range []string{
		filepath.Join(f.dataRoot, "schedulers", f.schedulerID, "runs", runID),
		filepath.Dir(SchedulerCellsArchivePath(f.archiveRoot, f.schedulerID, runID)),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains: %v", path, err)
		}
	}
}

func TestPruningSchedulerRunRemovesArchivedStepLogs(t *testing.T) {
	f := newSchedulerArchiveFixture(t)
	old := f.cutoff.Add(-24 * time.Hour)
	runID, _ := f.addRun(t, "pruned", domain.SchedulerRunStatusSucceeded, old, old, "cell-a")
	if _, err := f.archiver().Clean(context.Background(), f.cutoff); err != nil {
		t.Fatal(err)
	}
	pruner := schedulers.FSArtifacts{DataRoot: f.dataRoot, ArchiveRoot: f.archiveRoot}
	if _, err := pruner.RemoveRunArtifacts(f.schedulerID, runID, ""); err != nil {
		t.Fatalf("RemoveRunArtifacts: %v", err)
	}
	for _, path := range []string{
		filepath.Join(f.dataRoot, "schedulers", f.schedulerID, "runs", runID),
		filepath.Dir(SchedulerCellsArchivePath(f.archiveRoot, f.schedulerID, runID)),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains: %v", path, err)
		}
	}
}
