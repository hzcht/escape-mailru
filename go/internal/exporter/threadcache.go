package exporter

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"mexporter/internal/fsutil"
	"mexporter/internal/mailapi"
)

const (
	threadCacheName         = ".thread-cache.json"
	threadCacheVersion      = 1
	maxThreadCacheEntries   = 100_000
	maxThreadCachePerThread = 5_000
	// threadCacheTouchInterval throttles LRU timestamp updates. A resumed run
	// that learns nothing must not rewrite the whole file.
	threadCacheTouchInterval = 24 * time.Hour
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
	mu      sync.Mutex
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
		entries: map[string]threadCacheEntry{},
		log:     log,
		now:     time.Now,
	}
	if accountDir == "" {
		// No path: save stays a no-op and cannot write into the working dir.
		return c
	}
	c.path = filepath.Join(accountDir, threadCacheName)
	raw, err := os.ReadFile(c.path)
	if err != nil {
		if !os.IsNotExist(err) {
			c.warn("thread cache: read failed", "path", c.path, "err", err)
		}
		return c
	}
	var file threadCacheFile
	if err := json.Unmarshal(raw, &file); err != nil {
		c.warn("thread cache: ignored malformed file", "path", c.path, "err", err)
		return c
	}
	if file.Version != threadCacheVersion {
		c.warn("thread cache: ignored unsupported version", "path", c.path, "version", file.Version)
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

func (c *threadCache) warn(msg string, args ...any) {
	if c.log != nil {
		c.log.Warn(msg, args...)
	}
}

// nowUnix returns the current time in unix seconds. It tolerates a cache built
// without a clock, which only tests do.
func (c *threadCache) nowUnix() int64 {
	if c.now != nil {
		return c.now().Unix()
	}
	return time.Now().Unix()
}

// lookup returns the cached expansion when the thread fingerprint matches.
// Callers must treat the returned slice as read-only.
func (c *threadCache) lookup(t mailapi.Thread) ([]mailapi.Message, bool) {
	if c == nil || t.ID == "" || t.Length <= 1 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[t.ID]
	if !ok || e.Length != t.Length || e.Last != threadLast(t) {
		return nil, false
	}
	// Refresh the LRU timestamp at most once per touch interval: a run that
	// only reuses cached threads should not rewrite the file.
	if now := c.nowUnix(); now-e.Used >= int64(threadCacheTouchInterval/time.Second) {
		e.Used = now
		c.entries[t.ID] = e
		c.dirty = true
	}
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
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[t.ID] = threadCacheEntry{
		Length:   t.Length,
		Last:     threadLast(t),
		Used:     c.nowUnix(),
		Messages: append([]mailapi.Message(nil), msgs...),
	}
	c.dirty = true
}

// save writes the cache atomically. Errors are logged, never returned: losing
// the cache only costs time on the next run.
func (c *threadCache) save() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dirty || c.path == "" {
		return
	}
	c.evictTo(maxThreadCacheEntries)
	raw, err := json.Marshal(threadCacheFile{Version: threadCacheVersion, Entries: c.entries})
	if err != nil {
		c.warn("thread cache: encode failed", "path", c.path, "err", err)
		return
	}
	if err := fsutil.WriteFileAtomic(c.path, raw, 0o644); err != nil {
		c.warn("thread cache: save failed", "path", c.path, "err", err)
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
