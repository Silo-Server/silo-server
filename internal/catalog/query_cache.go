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

// queryCacheRefreshWait is how long a get waits for an expired value's
// replacement before it answers with the old value (staleFor).
const queryCacheRefreshWait = time.Second

// queryCacheRefreshRetry is how long an expired value answers at once after
// its replacement failed to load, so that a load that keeps failing does not
// cost every get the wait.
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
	// staleFor is how long past ttl a value still answers a get whose load
	// fails or outlasts queryCacheRefreshWait. Zero turns that off.
	staleFor    time.Duration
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
	// retryAt is when a get may load the value again after a failed refresh.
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
// caches nothing and every waiter gets its error. While staleFor allows, an
// expired value answers instead of an error, once the load outlasts
// queryCacheRefreshWait, and at once for queryCacheRefreshRetry after a failed
// load. A nil cache just loads.
func (c *queryCache[V]) get(ctx context.Context, key string, load func(context.Context) (V, error)) (V, error) {
	var zero V
	if c == nil {
		return load(ctx)
	}
	if v, ok := c.lookup(key); ok {
		return v, nil
	}
	old, hasOld, paused := c.expired(key)
	if paused {
		return old, nil
	}
	flight := c.flights.DoChan(key, func() (any, error) {
		v, err := c.fill(context.WithoutCancel(ctx), key, load)
		if err != nil && hasOld {
			c.pause(key)
			slog.WarnContext(ctx, "refreshing a cached catalog value failed, the old one still answers", "component", "catalog", "error", err)
		}
		return &queryCacheFlight[V]{value: v}, err
	})
	var waited <-chan time.Time
	if hasOld {
		waited = time.After(queryCacheRefreshWait)
	}
	select {
	case res := <-flight:
		if res.Err != nil {
			if hasOld {
				return old, nil
			}
			return zero, res.Err
		}
		f, ok := res.Val.(*queryCacheFlight[V])
		if !ok {
			return zero, fmt.Errorf("query cache load returned %T", res.Val)
		}
		return f.value, nil
	case <-waited:
		return old, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// expired returns key's value while it may stand in for a slow or failed
// refresh. paused says that a refresh failed too recently to try again. An
// empty value never stands in: its library may have been filling up since.
func (c *queryCache[V]) expired(key string) (v V, ok, paused bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.entries[key]
	if !ok || c.weigh(item.value) == 0 {
		return v, false, false
	}
	return item.value, true, c.now().Before(item.retryAt)
}

// pause puts off key's next refresh after a failed one.
func (c *queryCache[V]) pause(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if item, ok := c.entries[key]; ok {
		item.retryAt = c.now().Add(queryCacheRefreshRetry)
	}
}

// lookup returns key's value while it is fresh, and drops it once staleFor has
// passed too. Every get passes through here, so it also runs the sweep of other
// keys' expired entries.
func (c *queryCache[V]) lookup(key string) (V, bool) {
	var zero V
	c.mu.Lock()
	defer c.mu.Unlock()
	// Read the clock once the lock is held, so a lookup that waited for it
	// does not judge freshness by the time it started waiting.
	now := c.now()
	c.pruneExpiredLocked(now)
	item, ok := c.entries[key]
	if !ok {
		return zero, false
	}
	if !now.Before(item.expires.Add(c.staleFor)) {
		c.removeLocked(item)
		return zero, false
	}
	c.unlinkLocked(item)
	c.pushFrontLocked(item)
	if !now.Before(item.expires) {
		return zero, false
	}
	return item.value, true
}

// fill builds key's value in a fill slot and caches it when the load
// succeeds. A panicking load fails the flight instead of the process.
func (c *queryCache[V]) fill(ctx context.Context, key string, load func(context.Context) (V, error)) (v V, err error) {
	// A flight that starts just after another one stored the value finds it
	// here instead of building it again.
	if v, ok := c.lookup(key); ok {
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
	if v, err = load(ctx); err != nil {
		return v, err
	}
	c.mu.Lock()
	c.storeLocked(key, v)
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
	c.storeLocked(key, change(v))
}

func (c *queryCache[V]) storeLocked(key string, v V) {
	weight := max(c.weigh(v), 1)
	if weight > c.budget {
		return
	}
	if old, ok := c.entries[key]; ok {
		c.removeLocked(old)
	}
	item := &queryCacheItem[V]{key: key, value: v, expires: c.now().Add(c.ttl), weight: weight}
	c.pushFrontLocked(item)
	c.entries[key] = item
	c.used += weight
	for c.used > c.budget {
		c.removeLocked(c.lru.prev)
	}
}

// pruneExpiredLocked drops every entry past staleFor, at most once per
// queryCachePruneInterval.
func (c *queryCache[V]) pruneExpiredLocked(now time.Time) {
	if now.Sub(c.lastPrune) < queryCachePruneInterval {
		return
	}
	c.lastPrune = now
	for item := c.lru.prev; item != &c.lru; {
		prev := item.prev
		if !now.Before(item.expires.Add(c.staleFor)) {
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
