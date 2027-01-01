package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// queryCachePruneInterval is the least time between sweeps that drop expired
// entries. Without them a value nobody asks for again would stay until newer
// values pushed it out of the budget. Sweeps run on lookups, so a cache that
// gets none keeps its entries, still within its budget.
const queryCachePruneInterval = time.Minute

// queryCacheRefreshRetry is how long an expired value keeps answering after
// its replacement failed to load before the next request tries again.
const queryCacheRefreshRetry = time.Minute

// queryCache holds values derived from catalog queries in memory, keyed by a
// hash of the exact SQL and arguments that built them (queryCacheKey), so
// every access predicate (libraries, disabled libraries, maturity limits,
// personal sources) is part of the key and two viewers share a value only
// when their SQL is identical. Each node keeps its own cache. Entries expire
// after ttl; the cache evicts least recently used values once their summed
// weight exceeds budget. Concurrent misses for one key run one load, and at
// most cap(fills) loads run at once.
type queryCache[V any] struct {
	ttl time.Duration
	// staleFor is how long past ttl a value that took at least slowLoad to
	// load still answers while one load replaces it. Zero turns that off.
	staleFor time.Duration
	slowLoad time.Duration
	// allowStale, when set, is asked before an expired value answers. When it
	// says no, callers wait for the load.
	allowStale  func(context.Context) bool
	budget      int
	loadTimeout time.Duration
	weigh       func(V) int
	now         func() time.Time
	flights     singleflight.Group
	// fills holds a slot for each value being built.
	fills chan struct{}

	mu      sync.Mutex
	entries map[string]*queryCacheItem[V]
	// lru is the sentinel of a ring of the entries: lru.next is the most
	// recently used, lru.prev the least.
	lru  queryCacheItem[V]
	used int
	// lastPrune is when expired entries were last swept.
	lastPrune time.Time
}

// queryCacheFlight carries a load's value through singleflight, whose results
// are untyped.
type queryCacheFlight[V any] struct{ value V }

type queryCacheItem[V any] struct {
	key     string
	value   V
	expires time.Time
	// staleUntil is when the value stops answering, expires or later.
	staleUntil time.Time
	// retryAt is when a request may start loading the value again after its
	// refresh failed.
	retryAt    time.Time
	weight     int
	prev, next *queryCacheItem[V]
}

func newQueryCache[V any](ttl time.Duration, budget, fillLimit int, loadTimeout time.Duration, weigh func(V) int) *queryCache[V] {
	c := &queryCache[V]{
		ttl:         ttl,
		budget:      budget,
		loadTimeout: loadTimeout,
		weigh:       weigh,
		now:         time.Now,
		fills:       make(chan struct{}, fillLimit),
		entries:     make(map[string]*queryCacheItem[V]),
	}
	c.lru.prev, c.lru.next = &c.lru, &c.lru
	return c
}

// get returns the cached value for key, or waits for the one load that
// builds it for every concurrent caller of the key. The load runs apart
// from the callers' contexts, bounded by loadTimeout, because the next
// request usually needs the same value: a typeahead keystroke or the next
// page of a jump. A caller whose context ends stops waiting; a failed load
// caches nothing and every waiter gets its error. An expired value that may
// still answer (staleFor) is returned at once and the load runs behind it. A
// nil cache just loads.
func (c *queryCache[V]) get(ctx context.Context, key string, load func(context.Context) (V, error)) (V, error) {
	var zero V
	if c == nil {
		return load(ctx)
	}
	stale, fresh, ok := c.lookup(key)
	if fresh {
		return stale, nil
	}
	ok = ok && (c.allowStale == nil || c.allowStale(ctx))
	if ok && c.retryLater(key) {
		return stale, nil
	}
	flight := c.flights.DoChan(key, func() (any, error) {
		v, err := c.fill(context.WithoutCancel(ctx), key, load)
		if err != nil {
			c.postpone(key)
			if ok {
				slog.WarnContext(ctx, "refreshing a cached catalog list failed, still answering from the old one", "component", "catalog", "err", err)
			}
		}
		return &queryCacheFlight[V]{value: v}, err
	})
	if ok {
		return stale, nil
	}
	select {
	case res := <-flight:
		if res.Err != nil {
			return zero, res.Err
		}
		f, ok := res.Val.(*queryCacheFlight[V])
		if !ok {
			return zero, fmt.Errorf("query cache load returned %T", res.Val)
		}
		return f.value, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// postpone keeps requests that key's expired value can answer from loading it
// again for queryCacheRefreshRetry.
func (c *queryCache[V]) postpone(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if item, ok := c.entries[key]; ok {
		item.retryAt = c.now().Add(queryCacheRefreshRetry)
	}
}

// retryLater reports that key's last refresh failed too recently to try again.
func (c *queryCache[V]) retryLater(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.entries[key]
	return ok && c.now().Before(item.retryAt)
}

// lookup returns key's value while it may answer, dropping it after that.
// fresh reports a value within its ttl, which needs no load. Every get passes
// through here, so it also runs the sweep of other keys' expired entries.
func (c *queryCache[V]) lookup(key string) (v V, fresh, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Read the clock once the lock is held, so a lookup that waited for it
	// does not judge freshness by the time it started waiting.
	now := c.now()
	c.pruneExpiredLocked(now)
	item, ok := c.entries[key]
	if !ok {
		return v, false, false
	}
	if !now.Before(item.staleUntil) {
		c.removeLocked(item)
		return v, false, false
	}
	c.unlinkLocked(item)
	c.pushFrontLocked(item)
	return item.value, now.Before(item.expires), true
}

// fill builds key's value in a fill slot and caches it when the load
// succeeds. A panicking load fails the flight instead of the process.
func (c *queryCache[V]) fill(ctx context.Context, key string, load func(context.Context) (V, error)) (v V, err error) {
	// A flight that starts just after another one stored the value finds it
	// here instead of building it again.
	if v, fresh, _ := c.lookup(key); fresh {
		return v, nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.loadTimeout)
	defer cancel()
	select {
	case c.fills <- struct{}{}:
	case <-ctx.Done():
		return v, ctx.Err()
	}
	defer func() { <-c.fills }()
	defer func() {
		if r := recover(); r != nil {
			var zero V
			v, err = zero, fmt.Errorf("query cache load panicked: %v", r)
		}
	}()
	started := c.now()
	if v, err = load(ctx); err != nil {
		return v, err
	}
	c.mu.Lock()
	c.storeLocked(key, v, c.now().Sub(started))
	c.mu.Unlock()
	return v, nil
}

// update stores what change makes of key's value, or of the zero value when key
// has no fresh one.
func (c *queryCache[V]) update(key string, change func(V) V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var v V
	if item, ok := c.entries[key]; ok && c.now().Before(item.expires) {
		v = item.value
	}
	c.storeLocked(key, change(v), 0)
}

func (c *queryCache[V]) storeLocked(key string, v V, took time.Duration) {
	weight := max(c.weigh(v), 1)
	if weight > c.budget {
		return
	}
	if old, ok := c.entries[key]; ok {
		c.removeLocked(old)
	}
	expires := c.now().Add(c.ttl)
	staleUntil := expires
	if took >= c.slowLoad {
		staleUntil = expires.Add(c.staleFor)
	}
	item := &queryCacheItem[V]{key: key, value: v, expires: expires, staleUntil: staleUntil, weight: weight}
	c.pushFrontLocked(item)
	c.entries[key] = item
	c.used += weight
	for c.used > c.budget {
		c.removeLocked(c.lru.prev)
	}
}

// pruneExpiredLocked drops every expired entry, at most once per
// queryCachePruneInterval.
func (c *queryCache[V]) pruneExpiredLocked(now time.Time) {
	if now.Sub(c.lastPrune) < queryCachePruneInterval {
		return
	}
	c.lastPrune = now
	for item := c.lru.prev; item != &c.lru; {
		prev := item.prev
		if !now.Before(item.staleUntil) {
			c.removeLocked(item)
		}
		item = prev
	}
}

func (c *queryCache[V]) removeLocked(item *queryCacheItem[V]) {
	c.unlinkLocked(item)
	delete(c.entries, item.key)
	c.used -= item.weight
}

func (c *queryCache[V]) unlinkLocked(item *queryCacheItem[V]) {
	item.prev.next, item.next.prev = item.next, item.prev
}

func (c *queryCache[V]) pushFrontLocked(item *queryCacheItem[V]) {
	item.prev, item.next = &c.lru, c.lru.next
	c.lru.next.prev = item
	c.lru.next = item
}

// IDListCache shares immutable catalog ID lists across identical queries.
// Callers must still apply current access rules when loading the items.
type IDListCache struct {
	lists *queryCache[[]string]
}

// NewIDListCache limits the cache by the number of IDs held across all lists.
func NewIDListCache(ttl time.Duration, maxIDs int) *IDListCache {
	return &IDListCache{lists: newQueryCache(ttl, maxIDs, 4, 30*time.Second, func(ids []string) int {
		if len(ids) == 0 {
			// An empty catalog may still be importing its first titles.
			return maxIDs + 1
		}
		return len(ids)
	})}
}

// Get uses the SQL and all its arguments, including access predicates, as the key.
func (c *IDListCache) Get(ctx context.Context, query string, args []any, load func(context.Context) ([]string, error)) ([]string, error) {
	key, ok := queryCacheKey(query, args)
	if !ok {
		return load(ctx)
	}
	return c.lists.get(ctx, key, load)
}

// queryCacheKey hashes a query and its arguments. Arguments that do not
// encode to JSON make the query uncacheable rather than risk two scopes
// sharing a key.
func queryCacheKey(query string, args []any) (string, bool) {
	encoded, err := json.Marshal(args)
	if err != nil {
		return "", false
	}
	sum := sha256.New()
	sum.Write([]byte(query))
	sum.Write([]byte{0})
	sum.Write(encoded)
	return string(sum.Sum(nil)), true
}
