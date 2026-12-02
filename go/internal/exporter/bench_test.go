package exporter

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"mexporter/internal/mailapi"
)

func benchThreadCache(size int) *threadCache {
	c := &threadCache{entries: make(map[string]threadCacheEntry, size), now: time.Now}
	msgs := []mailapi.Message{
		{ID: "m1", Subject: "hello"},
		{ID: "m2", Subject: "re: hello"},
		{ID: "m3", Subject: "re: re: hello"},
	}
	for i := 0; i < size; i++ {
		c.store(mailapi.Thread{ID: fmt.Sprintf("t%d", i), Length: 3, Last: "m3"}, msgs, false)
	}
	return c
}

func BenchmarkThreadCacheLookup(b *testing.B) {
	c := benchThreadCache(10_000)
	th := mailapi.Thread{ID: "t5000", Length: 3, Last: "m3"}
	b.ReportAllocs()
	for b.Loop() {
		if _, ok := c.lookup(th); !ok {
			b.Fatal("cache miss")
		}
	}
}

func BenchmarkThreadCacheEncode(b *testing.B) {
	c := benchThreadCache(10_000)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := json.Marshal(threadCacheFile{Version: threadCacheVersion, Entries: c.entries}); err != nil {
			b.Fatal(err)
		}
	}
}
