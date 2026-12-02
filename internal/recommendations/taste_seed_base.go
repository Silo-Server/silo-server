package recommendations

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/logredact"
)

// tasteSeedBaseTTL is how long a server reuses one access scope's picker
// base. The base follows the catalog and the server's viewing over 180
// days, which change slowly, and reading it counts every profile's recent
// viewing and ranks every title the scope admits, which takes seconds on a
// large server.
const tasteSeedBaseTTL = 10 * time.Minute

// tasteSeedBaseRetry is how long a scope whose refresh failed keeps its last
// base before reading again, so a read that keeps failing does not run back
// to back.
const tasteSeedBaseRetry = time.Minute

// tasteSeedShortBaseTTL is how long a base shorter than
// tasteSeedGenreRoundRobinBase is kept. The scope then has fewer eligible
// titles than the picker reads, as on a server still matching its first
// library, so titles that arrive must reach the picker soon.
const tasteSeedShortBaseTTL = time.Minute

// tasteSeedBaseTimeout bounds a shared read, which runs detached from the
// request that started it so the others waiting on it are not canceled with
// that request.
const tasteSeedBaseTimeout = 30 * time.Second

// tasteSeedBaseCacheMax bounds the scopes held, each up to
// tasteSeedGenreRoundRobinBase IDs; a full cache starts over.
const tasteSeedBaseCacheMax = 256

// tasteSeedBaseCache holds, per access scope, the taste-seed picker's base:
// its best tasteSeedGenreRoundRobinBase candidates, interleaved by genre.
// The base depends on the scope alone, never on who is viewing, so one read
// serves every viewer the scope covers. Each server keeps its own. The zero
// value is ready to use.
type tasteSeedBaseCache struct {
	mu      sync.Mutex
	entries map[string]tasteSeedBaseEntry
	// loading runs one read per scope at a time; reads that miss while it
	// runs wait for its result rather than each ranking the catalog.
	loading singleflight.Group
}

type tasteSeedBaseEntry struct {
	ids     []string
	expires time.Time
}

// get returns filter's base, which load reads:
//   - a fresh base is returned as it is;
//   - an expired base is returned at once while a read refreshes it in the
//     background, and a failed refresh keeps it for tasteSeedBaseRetry;
//   - with no base yet, the request waits for a read, or until its context
//     ends, and a failed read is its error.
//
// An empty base is not kept and a short one is kept for only
// tasteSeedShortBaseTTL, so a server still matching its first library offers
// its titles as they arrive.
func (c *tasteSeedBaseCache) get(ctx context.Context, filter catalog.AccessFilter, load func(context.Context) ([]string, error)) ([]string, error) {
	key := tasteSeedBaseKey(filter)
	ids, fresh, ok := c.lookup(key)
	if fresh {
		return ids, nil
	}
	result := c.loading.DoChan(key, func() (any, error) {
		// A read that finished between the lookup above and this call
		// already stored its result.
		if ids, fresh, _ := c.lookup(key); fresh {
			return ids, nil
		}
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tasteSeedBaseTimeout)
		defer cancel()
		ids, err := loadRecovering(loadCtx, load)
		if err != nil {
			if last, _, ok := c.lookup(key); ok {
				slog.WarnContext(loadCtx, "reading the taste-seed picker failed; reusing its last candidates", "component", "recommendations", "error", err)
				c.store(key, last, tasteSeedBaseRetry)
			}
			return nil, err
		}
		ttl := tasteSeedBaseTTL
		if len(ids) < tasteSeedGenreRoundRobinBase {
			ttl = tasteSeedShortBaseTTL
		}
		c.store(key, ids, ttl)
		return ids, nil
	})
	if ok {
		// The expired base serves this request; the read above refreshes it.
		return ids, nil
	}
	select {
	case res := <-result:
		ids, _ := res.Val.([]string)
		return ids, res.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// loadRecovering runs load for get's shared read, which runs on
// singleflight's goroutine, out of reach of the request's panic recovery, so
// a panic becomes the read's error.
func loadRecovering(ctx context.Context, load func(context.Context) ([]string, error)) (ids []string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.ErrorContext(ctx, "taste-seed picker read panicked", "component", "recommendations",
				"panic", logredact.SanitizeText(fmt.Sprint(rec)), "stack", string(debug.Stack()))
			ids, err = nil, errors.New("taste-seed picker read panicked")
		}
	}()
	return load(ctx)
}

// lookup returns key's base, whether it is fresh, and whether there is one.
func (c *tasteSeedBaseCache) lookup(key string) (ids []string, fresh, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	return entry.ids, ok && time.Now().Before(entry.expires), ok
}

// store keeps ids for key until ttl passes, or drops key's base when ids is
// empty.
func (c *tasteSeedBaseCache) store(key string, ids []string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(ids) == 0 {
		delete(c.entries, key)
		return
	}
	if c.entries == nil {
		c.entries = map[string]tasteSeedBaseEntry{}
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= tasteSeedBaseCacheMax {
		clear(c.entries)
	}
	c.entries[key] = tasteSeedBaseEntry{ids: ids, expires: time.Now().Add(ttl)}
}

// tasteSeedBaseKey identifies the titles filter admits, through the shared
// access-scope key, which covers every field tasteSeedCandidates reads.
func tasteSeedBaseKey(filter catalog.AccessFilter) string {
	var b strings.Builder
	filter.WriteAccessScopeCacheKey(&b)
	return b.String()
}
