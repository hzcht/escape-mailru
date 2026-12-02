package exporter

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"mexporter/internal/fsutil"
	"mexporter/internal/mailapi"
)

const (
	threadCacheName         = ".thread-cache.json"
	threadCacheVersion      = 1
	maxThreadCacheEntries   = 100_000
	maxThreadCachePerThread = 5_000
)

// threadCacheEntry is one expanded thread. Length and Last form the
// fingerprint: if either changes, the thread gained or lost messages and the
// cached expansion is stale.
type threadCacheEntry struct {
	Length   int               `json:"length"`
	Last     string            `json:"last"`
	Used     int64             `json:"used"`
	Messages []mailapi.Message `json:"messages"`
}

type threadCacheFile struct {
	Version int                         `json:"version"`
	Entries map[string]threadCacheEntry `json:"entries"`
}

// threadCache remembers thread expansions between runs, so a resumed export
// does not re-fetch hundreds of threads that the journal already covers.
//
// The cache is an optimization only: a missing, corrupt or stale file costs an
// extra API call, never correctness. Entries are trusted when the thread
// fingerprint (length + newest message) is unchanged; edits that keep both
// unchanged are not detected.
type threadCache struct {
	path    string
	entries map[string]threadCacheEntry
	dirty   bool
	log     *slog.Logger
	now     func() time.Time
}

// loadThreadCache reads the cache below accountDir. Failures are logged and
// yield an empty cache.
func loadThreadCache(accountDir string, log *slog.Logger) *threadCache {
	c := &threadCache{
		path:    filepath.Join(accountDir, threadCacheName),
		entries: map[string]threadCacheEntry{},
		log:     log,
		now:     time.Now,
	}
	if accountDir == "" {
		return c
	}
	raw, err := os.ReadFile(c.path)
	if err != nil {
		if !os.IsNotExist(err) {
			c.warn("thread cache: read failed", err)
		}
		return c
	}
	var file threadCacheFile
	if err := json.Unmarshal(raw, &file); err != nil {
		c.warn("thread cache: ignored malformed file", err)
		return c
	}
	if file.Version != threadCacheVersion {
		c.warn("thread cache: ignored unsupported version", fmt.Errorf("version %d", file.Version))
		return c
	}
	for id, e := range file.Entries {
		if id == "" || e.Length <= 1 || len(e.Messages) == 0 {
			continue
		}
		c.entries[id] = e
	}
	return c
}

func (c *threadCache) warn(msg string, err error) {
	if c.log != nil {
		c.log.Warn(msg, "path", c.path, "err", err)
	}
}

// lookup returns the cached expansion when the thread fingerprint matches.
// Callers must treat the returned slice as read-only.
func (c *threadCache) lookup(t mailapi.Thread) ([]mailapi.Message, bool) {
	if c == nil || t.ID == "" || t.Length <= 1 {
		return nil, false
	}
	e, ok := c.entries[t.ID]
	if !ok || e.Length != t.Length || e.Last != threadLast(t) {
		return nil, false
	}
	e.Used = c.now().Unix()
	c.entries[t.ID] = e
	c.dirty = true
	return e.Messages, true
}

// store keeps a complete expansion. Partial expansions are not cached so the
// next run retries them.
func (c *threadCache) store(t mailapi.Thread, msgs []mailapi.Message, partial bool) {
	if c == nil || t.ID == "" || t.Length <= 1 || partial || len(msgs) == 0 {
		return
	}
	if len(msgs) > maxThreadCachePerThread {
		return
	}
	c.entries[t.ID] = threadCacheEntry{
		Length:   t.Length,
		Last:     threadLast(t),
		Used:     c.now().Unix(),
		Messages: append([]mailapi.Message(nil), msgs...),
	}
	c.dirty = true
}

// save writes the cache atomically. Errors are logged, never returned: losing
// the cache only costs time on the next run.
func (c *threadCache) save() {
	if c == nil || !c.dirty || c.path == "" {
		return
	}
	c.evictTo(maxThreadCacheEntries)
	raw, err := json.Marshal(threadCacheFile{Version: threadCacheVersion, Entries: c.entries})
	if err != nil {
		c.warn("thread cache: encode failed", err)
		return
	}
	if err := fsutil.WriteFileAtomic(c.path, raw, 0o644); err != nil {
		c.warn("thread cache: save failed", err)
		return
	}
	if c.log != nil {
		c.log.Info("thread cache saved", "threads", len(c.entries), "path", c.path)
	}
}

// evictTo drops the least recently used threads once the cache grows past
// max.
func (c *threadCache) evictTo(max int) {
	if len(c.entries) <= max {
		return
	}
	ids := make([]string, 0, len(c.entries))
	for id := range c.entries {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		ei, ej := c.entries[ids[i]], c.entries[ids[j]]
		if ei.Used != ej.Used {
			return ei.Used < ej.Used
		}
		return ids[i] < ids[j]
	})
	for _, id := range ids[:len(ids)-max] {
		delete(c.entries, id)
	}
}

// threadLast is the newest message marker used for the fingerprint.
func threadLast(t mailapi.Thread) string {
	if t.Expand != nil && *t.Expand != "" {
		return *t.Expand
	}
	return t.Last
}
