package plugins

import (
	"bytes"
	"sync"
)

// Bounds of the repository index cache. An index larger than
// maxCachedRepositoryIndexBytes is read without being cached.
const (
	maxCachedRepositoryIndexes    = 64
	maxCachedRepositoryIndexBytes = 1 << 20
	maxRepositoryIndexCacheBytes  = 4 << 20
)

type cachedRepositoryIndex struct {
	etag string
	raw  []byte
}

// repositoryIndexCache keeps the last body and ETag of each repository index,
// so a catalog poll can send If-None-Match and reuse the body on 304. The
// zero value is ready to use.
type repositoryIndexCache struct {
	mu      sync.Mutex
	entries map[string]cachedRepositoryIndex
	bytes   int
}

func (c *repositoryIndexCache) get(url string) (cachedRepositoryIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[url]
	return entry, ok
}

// refreshETag records the ETag a 304 answered with, unless a newer body
// replaced the entry the request was made for.
func (c *repositoryIndexCache) refreshETag(url, requestETag, etag string) {
	if etag == "" || etag == requestETag {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[url]; ok && entry.etag == requestETag {
		entry.etag = etag
		c.entries[url] = entry
	}
}

// store replaces url's entry with raw under etag, evicting other entries to
// stay within the bounds. Without an ETag, or when raw is over the per-index
// bound, it only drops url's stale entry.
func (c *repositoryIndexCache) store(url, etag string, raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[url]; ok {
		c.bytes -= len(old.raw)
		delete(c.entries, url)
	}
	if etag == "" || len(raw) > maxCachedRepositoryIndexBytes {
		return
	}
	for other, entry := range c.entries {
		if len(c.entries) < maxCachedRepositoryIndexes && c.bytes+len(raw) <= maxRepositoryIndexCacheBytes {
			break
		}
		c.bytes -= len(entry.raw)
		delete(c.entries, other)
	}
	if c.entries == nil {
		c.entries = make(map[string]cachedRepositoryIndex)
	}
	c.entries[url] = cachedRepositoryIndex{etag: etag, raw: bytes.Clone(raw)}
	c.bytes += len(raw)
}
