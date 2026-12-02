package journal

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// writeBenchJSONL fills a JSONL log with n entries and returns its size.
func writeBenchJSONL(b testing.TB, dir string, n int) int64 {
	b.Helper()
	path := filepath.Join(dir, jsonlName)
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	w := bufio.NewWriter(f)
	for i := 0; i < n; i++ {
		e := Entry{
			MessageID: fmt.Sprintf("m%06d", i),
			Folder:    "Inbox",
			Dest:      fmt.Sprintf("Inbox/%06d.eml", i),
			Status:    StatusDownloaded,
			Size:      1024,
			Date:      "2026-01-01T00:00:00Z",
			SHA256:    "deadbeef",
		}
		raw, err := json.Marshal(&e)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := w.Write(append(raw, '\n')); err != nil {
			b.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	return info.Size()
}

// BenchmarkScan measures loading an existing JSONL log, which happens on every
// start and dominates startup time for a large mailbox.
func BenchmarkScan(b *testing.B) {
	const entries = 20_000
	dir := b.TempDir()
	size := writeBenchJSONL(b, dir, entries)
	path := filepath.Join(dir, jsonlName)
	b.SetBytes(size)
	b.ReportAllocs()
	for b.Loop() {
		file, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		j := &Journal{dir: dir, entries: map[string]Entry{}}
		if _, err := j.scan(file); err != nil {
			_ = file.Close()
			b.Fatal(err)
		}
		if err := file.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkLoadFromSnapshot measures startup when the snapshot covers the log,
// so the JSONL replay is skipped.
func BenchmarkLoadFromSnapshot(b *testing.B) {
	dir := b.TempDir()
	writeBenchJSONL(b, dir, 20_000)
	j, err := Open(dir, "x")
	if err != nil {
		b.Fatal(err)
	}
	if err := j.Close(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		fresh := &Journal{dir: dir, entries: map[string]Entry{}}
		if err := fresh.load(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSnapshotEncode measures the periodic snapshot cost per entry without
// the disk write.
// BenchmarkLoadReplay is the previous startup path: load the snapshot, then
// replay the whole JSONL over it.
func BenchmarkLoadReplay(b *testing.B) {
	dir := b.TempDir()
	writeBenchJSONL(b, dir, 20_000)
	j, err := Open(dir, "x")
	if err != nil {
		b.Fatal(err)
	}
	if err := j.Close(); err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(dir, jsonlName)
	b.ReportAllocs()
	for b.Loop() {
		fresh := &Journal{dir: dir, entries: map[string]Entry{}}
		if _, err := fresh.loadSnapshot(); err != nil {
			b.Fatal(err)
		}
		file, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := fresh.scan(file); err != nil {
			_ = file.Close()
			b.Fatal(err)
		}
		if err := file.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSnapshotEncode(b *testing.B) {
	j, err := Open(filepath.Join(b.TempDir(), "journal"), "user@example.com")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = j.Close() })
	const entries = 20_000
	j.mu.Lock()
	for i := 0; i < entries; i++ {
		e := Entry{
			MessageID: fmt.Sprintf("m%06d", i),
			Folder:    "Inbox",
			Dest:      fmt.Sprintf("Inbox/%06d.eml", i),
			Status:    StatusDownloaded,
			Size:      1024,
			Date:      "2026-01-01T00:00:00Z",
		}
		j.entries[e.MessageID] = e
	}
	j.mu.Unlock()

	b.ReportAllocs()
	for b.Loop() {
		snap := j.snapshotData()
		snapshotStats(&snap)
		if _, err := json.Marshal(&snap); err != nil {
			b.Fatal(err)
		}
	}
}
