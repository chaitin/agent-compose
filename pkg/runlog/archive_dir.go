package runlog

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ArchivedCellsFileName is the archive of a scheduler run's step logs: its
// cells directory as one tar stream, compressed as one standard zstd stream,
// readable with `zstd -d | tar x`.
const ArchivedCellsFileName = "cells.tar.zst"

// cellLogSuffix names a step log inside a cells directory.
const cellLogSuffix = ".log.jsonl"

// Archived reports, for a log that is missing at path, whether it was moved
// to the archive: an error wrapping ErrArchived when it was, nil otherwise.
func Archived(path string) error {
	return archivedError(path)
}

// ArchiveLogDir moves the finished step logs in dir to dst as one archive and
// leaves an archive marker in dir, so reading any of them then fails with
// ErrArchived. A scheduler run keeps one small log per shell/exec step; one
// archive per run keeps the archive root from filling with tiny files.
//
// Like ArchiveLog, each step is durable before the next, the logs are removed
// only after the archive is verified and the marker committed, and calling it
// again finishes an interrupted call. The logs must no longer be written.
func ArchiveLogDir(dir, dst string, now time.Time) (ArchiveMarker, error) {
	marker, ok, err := ReadArchiveMarker(dir)
	if err != nil {
		return ArchiveMarker{}, err
	}
	if ok {
		return marker, finishDirArchive(dir, marker)
	}
	names, err := DirLogFiles(dir)
	if err != nil {
		return ArchiveMarker{}, err
	}
	if len(names) == 0 {
		return ArchiveMarker{}, fmt.Errorf("no step logs to archive in %s", dir)
	}
	files := make([]*os.File, 0, len(names))
	defer func() {
		for _, file := range files {
			_ = file.Close()
		}
	}()
	sizes := make([]int64, len(names))
	var logBytes int64
	for i, name := range names {
		file, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return ArchiveMarker{}, err
		}
		files = append(files, file)
		if sizes[i], err = committedLogBytes(file); err != nil {
			return ArchiveMarker{}, err
		}
		logBytes += sizes[i]
	}
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := writeLogTar(writer, names, files, sizes, now)
		_ = writer.CloseWithError(err)
		done <- err
	}()
	sourceDigest, archiveDigest, err := writeArchive(reader, dst)
	// Unblock the tar writer if compression stopped early.
	_ = reader.CloseWithError(errors.New("run log archive aborted"))
	if tarErr := <-done; err == nil && tarErr != nil {
		err = tarErr
	}
	if err != nil {
		return ArchiveMarker{}, err
	}
	if err := verifyArchive(dst, sourceDigest); err != nil {
		return ArchiveMarker{}, err
	}
	marker = ArchiveMarker{
		Version: archiveMarkerVersion, Path: dst, ArchivedAt: now.UTC(),
		LogBytes: logBytes, SHA256: archiveDigest, Files: names,
	}
	if err := writeArchiveMarker(dir, marker); err != nil {
		return ArchiveMarker{}, err
	}
	return marker, finishDirArchive(dir, marker)
}

// DirLogFiles lists the step logs in dir by name, in order. A step log that
// is not a regular file is an error rather than something to skip, since
// archiving would then silently leave it behind.
func DirLogFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), cellLogSuffix) {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("step log %s is not a regular file", filepath.Join(dir, entry.Name()))
		}
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names, nil
}

func writeLogTar(out io.Writer, names []string, files []*os.File, sizes []int64, now time.Time) error {
	archive := tar.NewWriter(out)
	for i, name := range names {
		header := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: sizes[i], ModTime: now.UTC(), Format: tar.FormatPAX}
		if info, err := files[i].Stat(); err == nil {
			header.ModTime = info.ModTime().UTC()
		}
		if err := archive.WriteHeader(header); err != nil {
			return fmt.Errorf("archive step log %s: %w", name, err)
		}
		if _, err := io.Copy(archive, io.NewSectionReader(files[i], 0, sizes[i])); err != nil {
			return fmt.Errorf("archive step log %s: %w", name, err)
		}
	}
	return archive.Close()
}

// finishDirArchive removes the logs the marker lists once the archive it
// names is confirmed intact.
func finishDirArchive(dir string, marker ArchiveMarker) error {
	remaining := make([]string, 0, len(marker.Files))
	for _, name := range marker.Files {
		if filepath.Base(name) != name || !strings.HasSuffix(name, cellLogSuffix) {
			return fmt.Errorf("run log archive marker in %s lists an invalid file %q", dir, name)
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			remaining = append(remaining, name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if len(remaining) == 0 {
		return nil
	}
	digest, err := fileDigest(marker.Path)
	if err != nil {
		return fmt.Errorf("verify step log archive before removing the originals: %w", err)
	}
	if digest != marker.SHA256 {
		return fmt.Errorf("step log archive %s does not match its marker; the originals are kept", marker.Path)
	}
	for _, name := range remaining {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove archived step log: %w", err)
		}
	}
	return syncDir(dir)
}
