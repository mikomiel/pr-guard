package github

import (
	"bytes"
	"slices"
	"sync"
)

const (
	maxCacheEntries = 64
	maxCacheBytes   = 16 << 20
	maxETagBytes    = 256
)

type cachedReply struct {
	etag, link string
	body       []byte
}

type cacheEntry struct {
	key   string
	reply cachedReply
}

// etagCache is a bounded, concurrency-safe LRU cache keyed by exact request URL.
type etagCache struct {
	mu                               sync.Mutex
	maxEntries, maxBytes, totalBytes int
	items                            []cacheEntry
}

func newETagCache(maxEntries, maxBytes int) *etagCache {
	return &etagCache{maxEntries: maxEntries, maxBytes: maxBytes}
}

func (c *etagCache) get(key string) (cachedReply, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := slices.IndexFunc(c.items, func(e cacheEntry) bool { return e.key == key }); i >= 0 {
		return c.items[i].reply, true
	}
	return cachedReply{}, false
}

func (c *etagCache) touch(key, etag string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := slices.IndexFunc(c.items, func(e cacheEntry) bool { return e.key == key }); i >= 0 && c.items[i].reply.etag == etag {
		e := c.items[i]
		copy(c.items[i:], c.items[i+1:])
		c.items[len(c.items)-1] = e
	}
}

func (c *etagCache) put(key string, reply cachedReply) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteLocked(key)
	if !validETag(reply.etag) || len(reply.body) > c.maxBytes || c.maxEntries <= 0 || c.maxBytes <= 0 {
		return
	}
	stored := cachedReply{etag: reply.etag, link: reply.link, body: bytes.Clone(reply.body)}
	c.items = append(c.items, cacheEntry{key: key, reply: stored})
	c.totalBytes += len(stored.body)
	for len(c.items) > 0 && (len(c.items) > c.maxEntries || c.totalBytes > c.maxBytes) {
		c.totalBytes -= len(c.items[0].reply.body)
		c.items = slices.Delete(c.items, 0, 1)
	}
}

func (c *etagCache) delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteLocked(key)
}

func (c *etagCache) deleteLocked(key string) {
	if i := slices.IndexFunc(c.items, func(e cacheEntry) bool { return e.key == key }); i >= 0 {
		c.totalBytes -= len(c.items[i].reply.body)
		c.items = slices.Delete(c.items, i, i+1)
	}
}

func (c *etagCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.items)
	c.items, c.totalBytes = nil, 0
}

func validETag(s string) bool {
	if s == "" || len(s) > maxETagBytes {
		return false
	}
	nonSpace := false
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
		nonSpace = nonSpace || s[i] != ' '
	}
	return nonSpace
}
