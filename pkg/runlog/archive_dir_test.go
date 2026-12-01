package runlog

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func writeStepLog(t *testing.T, dir, cellID, output string) []byte {
	t.Helper()
	path := filepath.Join(dir, cellID+cellLogSuffix)
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AppendOutput("stdout", output); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestArchiveLogDirMovesEveryStepLogIntoOneArchive(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cells")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{
		"a" + cellLogSuffix: writeStepLog(t, dir, "a", "first step\n"),
		"b" + cellLogSuffix: writeStepLog(t, dir, "b", "second step\n"),
	}
	// Not a step log: left alone.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "archive", ArchivedCellsFileName)
	now := time.Unix(1000, 0)
	marker, err := ArchiveLogDir(dir, dst, now)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(marker.Files, []string{"a" + cellLogSuffix, "b" + cellLogSuffix}) || marker.Path != dst {
		t.Fatalf("marker = %+v", marker)
	}
	for name := range want {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains: %v", name, err)
		}
		if _, err := ReadEntries(filepath.Join(dir, name), 0); !errors.Is(err, ErrArchived) {
			t.Fatalf("reading archived %s = %v, want ErrArchived", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Fatalf("unrelated file removed: %v", err)
	}
	data, err := ReadArchivedLog(dst)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]byte{}
	reader := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		got[header.Name] = content
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("archive content = %q, want %q", got, want)
	}
	// A second call finds the marker and changes nothing.
	again, err := ArchiveLogDir(dir, dst, now.Add(time.Hour))
	if err != nil || !reflect.DeepEqual(again, marker) {
		t.Fatalf("repeat = %+v, %v", again, err)
	}
}

// An archive that no longer matches its marker never costs the originals.
func TestArchiveLogDirKeepsOriginalsWhenTheArchiveIsDamaged(t *testing.T) {
	dir := t.TempDir()
	original := writeStepLog(t, dir, "a", "step\n")
	dst := filepath.Join(t.TempDir(), ArchivedCellsFileName)
	if _, err := ArchiveLogDir(dir, dst, time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	// An interrupted earlier call left the original behind, and the archive
	// was damaged since.
	path := filepath.Join(dir, "a"+cellLogSuffix)
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ArchiveLogDir(dir, dst, time.Unix(2000, 0)); err == nil {
		t.Fatal("finished an archive that does not match its marker")
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("original = %q, %v", data, err)
	}
}

func TestArchiveLogDirRejectsAnEmptyDirectory(t *testing.T) {
	dir := t.TempDir()
	if _, err := ArchiveLogDir(dir, filepath.Join(t.TempDir(), ArchivedCellsFileName), time.Unix(1000, 0)); err == nil {
		t.Fatal("archived a directory without step logs")
	}
	if _, ok, err := ReadArchiveMarker(dir); ok || err != nil {
		t.Fatalf("marker written for nothing: %v, %v", ok, err)
	}
}
