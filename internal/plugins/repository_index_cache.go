package plugins

import (
	"bytes"
	"sync"
)

// Bounds of the repository index cache. An entry's size counts its key, ETag
// and URL with its body. An entry over maxCachedRepositoryIndexBytes, or with
// an ETag over maxCachedRepositoryIndexETagBytes, is not cached.
const (
	maxCachedRepositoryIndexes        = 64
	maxCachedRepositoryIndexBytes     = 1 << 20
	maxCachedRepositoryIndexETagBytes = 1 << 10
	maxRepositoryIndexCacheBytes      = 4 << 20
)

type cachedRepositoryIndex struct {
	validator packageResourceValidator
	raw       []byte
}

func (e cachedRepositoryIndex) size(key string) int {
	return len(key) + len(e.validator.etag) + len(e.validator.url) + len(e.raw)
}

// repositoryIndexCache keeps the last body and validator of each repository
// index, keyed by repository URL, so a catalog poll can send If-None-Match and
// reuse the body on 304. The zero value is ready to use.
type repositoryIndexCache struct {
	mu      sync.Mutex
	entries map[string]cachedRepositoryIndex
	bytes   int
}

func (c *repositoryIndexCache) get(key string) (cachedRepositoryIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	return entry, ok
}

// refreshETag records the ETag a 304 answered with, unless a newer body
// replaced the entry the request was made for.
func (c *repositoryIndexCache) refreshETag(key string, request packageResourceValidator, etag string) {
	if etag == "" || etag == request.etag {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[key]; ok && entry.validator == request {
		entry.validator.etag = etag
		c.put(key, entry)
	}
}

// store replaces key's entry with raw under validator. Without an ETag, or
// when the entry is over its bounds, it only drops key's stale entry.
func (c *repositoryIndexCache) store(key string, validator packageResourceValidator, raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.put(key, cachedRepositoryIndex{validator: validator, raw: raw})
}

// retain drops every entry whose key keep rejects.
func (c *repositoryIndexCache) retain(keep func(key string) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if !keep(key) {
			c.remove(key, entry)
		}
	}
}

// put is store with c.mu held. It evicts other entries to stay within the
// total bounds.
func (c *repositoryIndexCache) put(key string, entry cachedRepositoryIndex) {
	if old, ok := c.entries[key]; ok {
		c.remove(key, old)
	}
	size := entry.size(key)
	if entry.validator.etag == "" || len(entry.validator.etag) > maxCachedRepositoryIndexETagBytes || size > maxCachedRepositoryIndexBytes {
		return
	}
	for other, old := range c.entries {
		if len(c.entries) < maxCachedRepositoryIndexes && c.bytes+size <= maxRepositoryIndexCacheBytes {
			break
		}
		c.remove(other, old)
	}
	if c.entries == nil {
		c.entries = make(map[string]cachedRepositoryIndex)
	}
	entry.raw = bytes.Clone(entry.raw) // drop the read buffer's spare capacity
	c.entries[key] = entry
	c.bytes += size
}

func (c *repositoryIndexCache) remove(key string, entry cachedRepositoryIndex) {
	c.bytes -= entry.size(key)
	delete(c.entries, key)
}
