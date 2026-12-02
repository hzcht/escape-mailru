// Package fsutil provides small filesystem helpers shared by the exporter,
// journal, session and config code. All write helpers are crash-safe: data
// lands in a temp sibling in the same directory, is fsynced, renamed onto the
// target, and the directory entry is fsynced (best-effort).
package fsutil

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"time"
)

// WriteFileAtomic writes data to path atomically. It creates a temporary
// sibling file in the same directory, applies perm, writes and fsyncs the
// file, closes it, renames it onto path, and fsyncs the directory
// (best-effort: directory fsync is not supported everywhere, e.g. Windows).
// If anything fails before the rename, the temp file is removed.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	SyncDir(dir)
	return nil
}

// WriteStreamAtomic writes a file atomically from a stream: the callback writes
// into a temp sibling in the same directory, which is fsynced, renamed onto
// path, and followed by a best-effort directory sync. A callback error removes
// the temp file, so a rejected payload never replaces the destination.
func WriteStreamAtomic(path string, perm os.FileMode, write func(io.Writer) error) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := write(tmp); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	SyncDir(dir)
	return nil
}

// SyncDir flushes a directory entry after a rename. Best-effort: not every
// platform supports directory fsync.
func SyncDir(dir string) {
	d, err := os.Open(dir) // #nosec G304 -- dir is an application-owned directory to fsync.
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// SleepCtx waits for d or until ctx is done, whichever comes first.
func SleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
