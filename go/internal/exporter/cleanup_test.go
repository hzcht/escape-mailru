package exporter

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCleanupPartFilesIsNotRecursive(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "Inbox")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	rootStale := filepath.Join(root, ".part-root")
	subStale := filepath.Join(sub, ".part-sub")
	keep := filepath.Join(root, "mail.eml")
	for _, p := range []string{rootStale, subStale, keep} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cleanupPartFiles(root)

	if _, err := os.Stat(rootStale); !os.IsNotExist(err) {
		t.Fatalf("stale temp file in the directory survived: %v", err)
	}
	// A nested folder is swept by its own node, not by the account root walk.
	if _, err := os.Stat(subStale); err != nil {
		t.Fatalf("nested temp file must be left alone: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("real file removed: %v", err)
	}
}

func TestEnsureDirCreatesOnce(t *testing.T) {
	s := New(nil, nil, Options{})
	dir := filepath.Join(t.TempDir(), "a", "b")
	if err := s.ensureDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureDir(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("dir: %v, %v", info, err)
	}
}
