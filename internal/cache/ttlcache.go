// Package cache provides a generic in-process TTL cache backed by a
// sync.RWMutex-protected map with automatic background expiry sweeping.
package cache

import (
	"maps"
	"strings"
	"sync"
	"time"
)

// Default sweep interval for the background expiry goroutine.
const defaultSweepInterval = 30 * time.Second

// ---- TTLCache -----------------------------------------------------------

// entry holds a cached value together with its expiration timestamp.
type entry[V comparable] struct {
	value     V
	expiresAt time.Time
}

// TTLCache is a generic, concurrency-safe, in-process cache with per-key
// time-to-live semantics. Expired entries are swept lazily on a timer armed
// only while the cache holds entries, so an empty cache runs no timer or
// goroutine. Call Close to stop any active sweep timer when the cache is no
// longer needed.
type TTLCache[V comparable] struct {
	mu      sync.RWMutex
	entries map[string]entry[V]
	// maxEntries caps the entry count when positive; see NewBoundedTTLCache.
	maxEntries int
	// peak is the most entries the current map has held; see shrinkLocked.
	peak          int
	sweepInterval time.Duration
	sweepTimer    *time.Timer
	sweepGen      uint64
	closed        bool
}

// NewTTLCache creates a new TTLCache with the default 30-second sweep
// interval. The sweep timer is armed lazily when entries are added.
func NewTTLCache[V comparable]() *TTLCache[V] {
	return newTTLCacheWithSweepInterval[V](defaultSweepInterval)
}

// NewBoundedTTLCache creates a TTLCache that holds at most maxEntries
// entries. Storing a new key in a full cache first evicts an arbitrary entry,
// so a burst of one-off keys cannot grow memory without limit while the TTL
// still decides how long a hot key stays. A maxEntries of zero or less means
// no limit.
func NewBoundedTTLCache[V comparable](maxEntries int) *TTLCache[V] {
	c := newTTLCacheWithSweepInterval[V](defaultSweepInterval)
	c.maxEntries = maxEntries
	return c
}

// newTTLCacheWithSweepInterval creates a TTLCache with a caller-specified
// sweep interval. This is intentionally unexported; tests use it to speed
// up sweeper assertions.
func newTTLCacheWithSweepInterval[V comparable](interval time.Duration) *TTLCache[V] {
	if interval <= 0 {
		interval = defaultSweepInterval
	}
	return &TTLCache[V]{
		entries:       make(map[string]entry[V]),
		sweepInterval: interval,
	}
}

// Get retrieves the value for key. It returns the value and true on a hit,
// or the zero value of V and false on a miss (including expired entries).
func (c *TTLCache[V]) Get(key string) (V, bool) {
	c.mu.RLock()
	e, exists := c.entries[key]
	c.mu.RUnlock()

	if !exists || time.Now().After(e.expiresAt) {
		var zero V
		return zero, false
	}
	return e.value, true
}

// Set stores value under key with the given TTL. If the key already exists
// it is overwritten and the expiry is reset.
func (c *TTLCache[V]) Set(key string, value V, ttl time.Duration) {
	c.mu.Lock()
	if c.maxEntries > 0 && len(c.entries) >= c.maxEntries {
		if _, exists := c.entries[key]; !exists {
			c.evictOneLocked()
		}
	}
	c.entries[key] = entry[V]{
		value:     value,
		expiresAt: time.Now().Add(ttl),
	}
	c.peak = max(c.peak, len(c.entries))
	c.armSweepLocked()
	c.mu.Unlock()
}

// evictOneLocked removes one entry to make room. Map iteration order is
// randomized, so the victim is arbitrary. The caller holds c.mu.
func (c *TTLCache[V]) evictOneLocked() {
	for k := range c.entries {
		delete(c.entries, k)
		return
	}
}

// Invalidate removes a single key from the cache immediately.
func (c *TTLCache[V]) Invalidate(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	if len(c.entries) == 0 {
		c.shrinkLocked()
		c.stopSweepLocked()
	}
	c.mu.Unlock()
}

// InvalidatePrefix removes every key that starts with prefix.
func (c *TTLCache[V]) InvalidatePrefix(prefix string) {
	c.mu.Lock()
	for k := range c.entries {
		if strings.HasPrefix(k, prefix) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) == 0 {
		c.shrinkLocked()
		c.stopSweepLocked()
	}
	c.mu.Unlock()
}

// Close stops any active sweep timer and prevents future sweeps from being
// scheduled. It is safe to call Close multiple times; only the first call has
// any effect.
func (c *TTLCache[V]) Close() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.stopSweepLocked()
	}
	c.mu.Unlock()
}

// armSweepLocked schedules the sweep timer when the cache holds entries and no
// sweep is currently armed. The caller holds c.mu.
func (c *TTLCache[V]) armSweepLocked() {
	if c.closed || c.sweepTimer != nil || len(c.entries) == 0 {
		return
	}
	gen := c.sweepGen
	c.sweepTimer = time.AfterFunc(c.sweepInterval, func() { c.sweep(gen) })
}

// stopSweepLocked stops any pending sweep timer. The caller holds c.mu.
func (c *TTLCache[V]) stopSweepLocked() {
	if c.sweepTimer != nil {
		c.sweepTimer.Stop()
		c.sweepTimer = nil
		c.sweepGen++
	}
}

// sweep deletes all entries whose expiry time has passed and reschedules only
// while entries remain.
func (c *TTLCache[V]) sweep(gen uint64) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.sweepGen != gen || c.sweepTimer == nil {
		return
	}
	for k, e := range c.entries {
		if now.After(e.expiresAt) {
			delete(c.entries, k)
		}
	}
	c.shrinkLocked()
	if len(c.entries) == 0 {
		if c.peak > 0 {
			c.entries = make(map[string]entry[V])
			c.peak = 0
		}
		c.sweepTimer = nil
		return
	}
	c.sweepTimer.Reset(c.sweepInterval)
}

// minShrinkPeak is the entry count below which a map is too small to be worth
// replacing.
const minShrinkPeak = 1024

// shrinkLocked replaces a map that holds under a quarter of the entries it
// once did. A Go map keeps the space of every entry it ever held at once, so
// a burst of short-lived keys would otherwise stay in memory for good. The
// caller holds c.mu.
func (c *TTLCache[V]) shrinkLocked() {
	if c.peak < minShrinkPeak || len(c.entries) >= c.peak/4 {
		return
	}
	entries := make(map[string]entry[V], len(c.entries))
	maps.Copy(entries, c.entries)
	c.entries, c.peak = entries, len(entries)
}
