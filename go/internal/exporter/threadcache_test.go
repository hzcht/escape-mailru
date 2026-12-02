package exporter

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

func TestThreadCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	c := loadThreadCache(dir, nil)
	th := mailapi.Thread{ID: "t1", Length: 2, Last: "m2"}
	msgs := []mailapi.Message{{ID: "m1", Subject: "one"}, {ID: "m2", Subject: "two"}}
	c.store(th, msgs, false)
	if !c.dirty {
		t.Fatal("store did not mark the cache dirty")
	}
	c.save()
	if _, err := os.Stat(filepath.Join(dir, threadCacheName)); err != nil {
		t.Fatalf("cache file: %v", err)
	}

	reloaded := loadThreadCache(dir, nil)
	got, ok := reloaded.lookup(th)
	if !ok || len(got) != 2 || got[1].ID != "m2" {
		t.Fatalf("lookup = %v, %v", got, ok)
	}
	// store must copy the slice: later API-side mutation cannot leak in.
	msgs[0].Subject = "mutated"
	if got[0].Subject != "one" {
		t.Fatalf("cached subject = %q", got[0].Subject)
	}
	if _, ok := reloaded.lookup(mailapi.Thread{ID: "t1", Length: 3, Last: "m2"}); ok {
		t.Fatal("length change must invalidate the entry")
	}
	if _, ok := reloaded.lookup(mailapi.Thread{ID: "t1", Length: 2, Last: "m3"}); ok {
		t.Fatal("last-message change must invalidate the entry")
	}
}

func TestThreadCacheExpandFingerprint(t *testing.T) {
	c := loadThreadCache(t.TempDir(), nil)
	expand := "m3"
	th := mailapi.Thread{ID: "t", Length: 2, Last: "m2", Expand: &expand}
	c.store(th, []mailapi.Message{{ID: "m1"}, {ID: "m3"}}, false)
	if _, ok := c.lookup(th); !ok {
		t.Fatal("expand fingerprint should match")
	}
	other := "m4"
	if _, ok := c.lookup(mailapi.Thread{ID: "t", Length: 2, Last: "m2", Expand: &other}); ok {
		t.Fatal("changed Expand must invalidate the entry")
	}
	// Expand wins over Last when both are present.
	if _, ok := c.lookup(mailapi.Thread{ID: "t", Length: 2, Last: "zzz", Expand: &expand}); !ok {
		t.Fatal("Expand should take precedence over Last")
	}
}

func TestThreadCacheSkipsPartial(t *testing.T) {
	c := loadThreadCache(t.TempDir(), nil)
	th := mailapi.Thread{ID: "t", Length: 3, Last: "m3"}
	c.store(th, []mailapi.Message{{ID: "m1"}}, true)
	if _, ok := c.lookup(th); ok {
		t.Fatal("partial expansions must not be cached")
	}
	c.store(mailapi.Thread{ID: "single", Length: 1, Last: "m1"}, []mailapi.Message{{ID: "m1"}}, false)
	if len(c.entries) != 0 {
		t.Fatalf("single-message threads must not be cached: %v", c.entries)
	}
}

func TestThreadCacheIgnoresBadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, threadCacheName)
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c := loadThreadCache(dir, nil); len(c.entries) != 0 {
		t.Fatalf("malformed cache loaded: %v", c.entries)
	}
	if err := os.WriteFile(path, []byte(`{"version":99,"entries":{"t":{"length":2,"messages":[{"id":"m"}]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if c := loadThreadCache(dir, nil); len(c.entries) != 0 {
		t.Fatalf("future cache version loaded: %v", c.entries)
	}
}

func TestThreadCacheEvictsLRU(t *testing.T) {
	c := &threadCache{entries: map[string]threadCacheEntry{
		"old": {Used: 1},
		"mid": {Used: 2},
		"new": {Used: 3},
	}}
	c.evictTo(2)
	if _, ok := c.entries["old"]; ok {
		t.Fatal("least recently used entry survived eviction")
	}
	if len(c.entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(c.entries))
	}
}

func TestResumeUsesThreadCache(t *testing.T) {
	account := t.TempDir()
	f := newFake()
	f.pages["0"] = map[int][]mailapi.Thread{
		0: {{ID: "t1", Length: 2, Last: "m2", Folder: "0", Subject: "thread", Date: 100}},
	}
	f.threads["t1"] = []mailapi.Message{
		{ID: "m1", Subject: "one", Date: 100, Folder: "0"},
		{ID: "m2", Subject: "two", Date: 200, Folder: "0"},
	}
	f.data["m1"] = []byte(validEml)
	f.data["m2"] = []byte(validEml)
	ctx := context.Background()
	nodes := []*layout.Node{node("0", "Inbox", 2)}

	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	sum, err := New(f, j, Options{AccountDir: account, Workers: 1, PageSize: 2}).Run(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Downloaded != 2 || f.expanded != 1 {
		t.Fatalf("first run: summary=%+v expanded=%d", sum, f.expanded)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	sum2, err := New(f, j2, Options{AccountDir: account, Workers: 1, PageSize: 2}).Run(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Skipped != 2 || sum2.Downloaded != 0 {
		t.Fatalf("resume summary = %+v", sum2)
	}
	if f.expanded != 1 {
		t.Fatalf("resume expanded the thread again: %d", f.expanded)
	}
	if err := j2.Close(); err != nil {
		t.Fatal(err)
	}

	// A new message changes the fingerprint: the thread must be expanded again
	// and only the new message downloaded.
	f.pages["0"][0][0] = mailapi.Thread{ID: "t1", Length: 3, Last: "m3", Folder: "0", Subject: "thread", Date: 100}
	f.threads["t1"] = append(f.threads["t1"], mailapi.Message{ID: "m3", Subject: "three", Date: 300, Folder: "0"})
	f.data["m3"] = []byte(validEml)
	j3, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j3.Close() }()
	sum3, err := New(f, j3, Options{AccountDir: account, Workers: 1, PageSize: 2}).Run(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if sum3.Downloaded != 1 || sum3.Skipped != 2 || f.expanded != 2 {
		t.Fatalf("changed thread: summary=%+v expanded=%d", sum3, f.expanded)
	}
}

func TestDryRunDoesNotSaveThreadCache(t *testing.T) {
	account := t.TempDir()
	f := newFake()
	f.pages["0"] = map[int][]mailapi.Thread{
		0: {{ID: "t1", Length: 2, Last: "m2", Folder: "0", Subject: "thread", Date: 100}},
	}
	f.threads["t1"] = []mailapi.Message{{ID: "m1"}, {ID: "m2"}}
	j, err := journal.Open(filepath.Join(account, "journal"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	s := New(f, j, Options{AccountDir: account, Workers: 1, PageSize: 2, DryRun: true})
	if _, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(account, threadCacheName)); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote thread cache: %v", err)
	}
}
