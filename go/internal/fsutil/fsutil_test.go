package fsutil

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestWriteFileAtomicReplacesTarget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := WriteFileAtomic(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("content = %q", got)
	}
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "file.txt" {
		t.Fatalf("unexpected dir contents: %v", entries)
	}
}

func TestWriteFileAtomicAppliesPerm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "perm.txt")
	if err := WriteFileAtomic(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	got := info.Mode().Perm()
	if runtime.GOOS != "windows" && got != 0o600 {
		t.Fatalf("perm = %o", got)
	}
}

func TestWriteFileAtomicMissingDir(t *testing.T) {
	dir := t.TempDir()
	err := WriteFileAtomic(filepath.Join(dir, "missing", "file.txt"), []byte("x"), 0o644)
	if err == nil {
		t.Fatal("expected error for missing directory")
	}
	if entries := dirEntries(t, dir); len(entries) != 0 {
		t.Fatalf("unexpected leftovers: %v", entries)
	}
}

func TestWriteFileAtomicRenameErrorRemovesTemp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(target, []byte("x"), 0o644); err == nil {
		t.Fatal("rename over a non-empty directory should fail")
	}
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "target" {
		t.Fatalf("temp file left behind: %v", entries)
	}
}

func TestWriteStreamAtomicWritesAndReplaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stream.txt")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteStreamAtomic(path, 0o640, func(w io.Writer) error {
		_, err := io.WriteString(w, "new content")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new content" {
		t.Fatalf("content = %q", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o640 {
		t.Fatalf("perm = %o", info.Mode().Perm())
	}
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "stream.txt" {
		t.Fatalf("unexpected dir contents: %v", entries)
	}
}

func TestWriteStreamAtomicCallbackErrorKeepsTarget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stream.txt")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := WriteStreamAtomic(path, 0o640, func(w io.Writer) error {
		_, _ = io.WriteString(w, "partial")
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "old" {
		t.Fatalf("target was modified: %q", got)
	}
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "stream.txt" {
		t.Fatalf("temp file left behind: %v", entries)
	}
}

func TestWriteStreamAtomicMissingDir(t *testing.T) {
	dir := t.TempDir()
	err := WriteStreamAtomic(filepath.Join(dir, "missing", "file.txt"), 0o644, func(io.Writer) error { return nil })
	if err == nil {
		t.Fatal("expected error for missing directory")
	}
	if entries := dirEntries(t, dir); len(entries) != 0 {
		t.Fatalf("unexpected leftovers: %v", entries)
	}
}

func TestWriteStreamAtomicRenameErrorRemovesTemp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteStreamAtomic(target, 0o644, func(w io.Writer) error {
		_, err := io.WriteString(w, "x")
		return err
	}); err == nil {
		t.Fatal("rename over a non-empty directory should fail")
	}
	if entries := dirEntries(t, dir); len(entries) != 1 || entries[0] != "target" {
		t.Fatalf("temp file left behind: %v", entries)
	}
}

func TestSyncDirDoesNotError(t *testing.T) {
	SyncDir(t.TempDir())
	SyncDir(filepath.Join(t.TempDir(), "missing"))
}

func TestSleepCtxRespectsDuration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	start := time.Now()
	if err := SleepCtx(ctx, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Fatalf("returned too early: %v", time.Since(start))
	}
}

func TestSleepCtxReturnsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if err := SleepCtx(ctx, time.Hour); err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("did not return on cancel: %v", time.Since(start))
	}
}

func TestSleepCtxZeroDuration(t *testing.T) {
	if err := SleepCtx(context.Background(), 0); err != nil {
		t.Fatalf("err = %v", err)
	}
}

type fakeTemp struct {
	name      string
	chmodErr  error
	writeErr  error
	syncErr   error
	closeErr  error
	closeSeen bool
}

func (f *fakeTemp) Name() string            { return f.name }
func (f *fakeTemp) Chmod(os.FileMode) error { return f.chmodErr }
func (f *fakeTemp) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return len(p), nil
}

func (f *fakeTemp) Sync() error {
	return f.syncErr
}

func (f *fakeTemp) Close() error {
	f.closeSeen = true
	return f.closeErr
}

func withCreateTemp(t *testing.T, fn func(dir, pattern string) (tempFile, error)) {
	t.Helper()
	prev := createTemp
	createTemp = fn
	t.Cleanup(func() { createTemp = prev })
}

func TestWriteStreamAtomicTempLifecycleErrors(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		temp *fakeTemp
		want string
	}{
		{name: "chmod", temp: &fakeTemp{chmodErr: errors.New("chmod")}, want: "chmod"},
		{name: "sync", temp: &fakeTemp{syncErr: errors.New("sync")}, want: "sync"},
		{name: "close", temp: &fakeTemp{closeErr: errors.New("close")}, want: "close"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := filepath.Join(dir, ".part-"+tc.name)
			if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.temp.name = name
			withCreateTemp(t, func(string, string) (tempFile, error) { return tc.temp, nil })
			err := WriteStreamAtomic(filepath.Join(dir, "target"), 0o644, func(w io.Writer) error {
				_, err := io.WriteString(w, "data")
				return err
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if _, statErr := os.Stat(name); !os.IsNotExist(statErr) {
				t.Fatalf("temp file was not removed: %v", statErr)
			}
			if !tc.temp.closeSeen && tc.name != "close" {
				t.Fatal("temp file was not closed")
			}
		})
	}
}

func TestWriteFileAtomicWriteError(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, ".part-write")
	if err := os.WriteFile(name, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	temp := &fakeTemp{name: name, writeErr: errors.New("write")}
	withCreateTemp(t, func(string, string) (tempFile, error) { return temp, nil })
	if err := WriteFileAtomic(filepath.Join(dir, "target"), []byte("x"), 0o644); err == nil {
		t.Fatal("expected write error")
	}
	if _, statErr := os.Stat(name); !os.IsNotExist(statErr) {
		t.Fatalf("temp file was not removed: %v", statErr)
	}
}

func TestWriteStreamAtomicCreateTempError(t *testing.T) {
	withCreateTemp(t, func(string, string) (tempFile, error) { return nil, errors.New("no temp") })
	if err := WriteStreamAtomic(filepath.Join(t.TempDir(), "target"), 0o644, func(io.Writer) error { return nil }); err == nil {
		t.Fatal("expected createTemp error")
	}
}
