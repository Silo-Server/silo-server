package sections

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The resolved-list cache stores the *shared*, user-agnostic membership and
// ordering of a home rail once per access scope. It sits at the native section
// fetch choke point (FetchOne → fetchSection) and holds presign-free
// []*models.MediaItem only; the per-user overlay (watched flags, play position,
// presigned poster URLs) is always recomputed afterwards in
// SectionHandler.buildSectionsResponse, so a cached entry never leaks one
// profile's state to another.
//
// It is deliberately process-global (package level) rather than per-Fetcher:
// the process builds several independent Fetcher instances (e.g. native API and
// recommendations), and a struct-scoped cache (as editorialCandidateCache is
// today) could never be shared across them.
const (
	// resolvedListTTL is the hard expiry. Past it, a generation-scoped or
	// short-lived entry, or any entry built for a viewer with maturity limits,
	// must be rebuilt synchronously; any other entry is served stale while one
	// background rebuild runs, up to resolvedListMaxStale (see
	// resolvedListEntry.servableUntil and resolvedListStaleBound).
	resolvedListTTL = 15 * time.Minute
	// resolvedListMaxStale bounds how old a generation-independent list may be
	// and still be served past its hard expiry. Such a row (trending, most
	// watched, critically acclaimed, ...) changes slowly, so a reader who
	// returns after the row went idle sees the previous list once instead of
	// waiting on its rebuild. Past this age a read blocks on the rebuild.
	//
	// It is also the bound on a catalog change this node never hears of. Each
	// node keeps its own catalog revision (resolvedListCatalogRevision), so a
	// node that misses another server's event (a Redis disconnect while it was
	// sent) can serve rows built before the change for up to this long instead
	// of resolvedListTTL, and show a title's old name, rating or ranking.
	// Recently Added and admin edits already depend on the same delivery, and
	// the bound is accepted. It never shows a viewer a title outside their
	// libraries: past the hard expiry, a row built for a library-restricted
	// viewer is checked against the current memberships (see
	// staleListLibraryAccessCheck). A revision shared through Postgres,
	// checked before serving stale, would close the gap if it ever matters.
	//
	// Also accepted: a split or merge can add the target to a library whose
	// filtered row (a genre row, say) lists neither item. It evicts only the
	// rows that list one of them, so that row leaves the target out until the
	// membership change's catalog event arrives, and on a server that misses
	// that event for up to this long instead of resolvedListTTL. It never
	// lists a wrong title.
	resolvedListMaxStale = time.Hour
	// resolvedListRefreshLead is how far ahead of expiry a background rebuild is
	// kicked off, so steady traffic is always served a warm entry.
	resolvedListRefreshLead = 10 * time.Minute
	// resolvedListRefreshAfter is the soft threshold (builtAt + 5min): reaching
	// it serves the cached value and triggers one async rebuild.
	resolvedListRefreshAfter = resolvedListTTL - resolvedListRefreshLead
	// resolvedListBuildTimeout bounds every detached loader run — background
	// refreshes and blocking rebuilds alike — so a stuck query can never pin a
	// pool connection indefinitely.
	resolvedListBuildTimeout = 30 * time.Second
	// resolvedListPruneInterval bounds how often expired entries are swept from
	// the map, so keys for scopes that are never requested again cannot linger
	// for the life of the process.
	resolvedListPruneInterval = time.Minute
	// resolvedListInvalidationInterval coalesces scan-complete bursts so file
	// scans cannot keep the recently-added cache permanently cold.
	resolvedListInvalidationInterval = 30 * time.Second
	// A scan starts a refresh immediately on the next read. Keep the prior
	// membership usable only while that bounded refresh runs, never for a
	// full cache TTL or across repeated failed refreshes. Badges and per-user
	// access/playability are still recomputed from current data on every read.
	resolvedListInvalidationGrace = 30 * time.Second
	// resolvedListGenerationPrefix heads every generation-scoped cache key.
	// Keys without it (every non-recently-added section) are generation
	// independent and must never be swept by an invalidation.
	resolvedListGenerationPrefix = "generation="
)

// resolvedListGenerationKeyPrefix returns the key prefix carried by entries
// built under generation.
func resolvedListGenerationKeyPrefix(generation uint64) string {
	return resolvedListGenerationPrefix + strconv.FormatUint(generation, 10) + "|"
}

// resolvedListLoader builds the shared item list for a cache key. It takes a
// context so the async refresh path can run detached from the request that
// triggered it.
type resolvedListLoader func(context.Context) ([]*models.MediaItem, int, error)

type resolvedListEntry struct {
	items          []*models.MediaItem
	total          int
	builtAt        time.Time
	refreshAfter   time.Time
	expiresAt      time.Time
	refreshPending bool // scan invalidation; first reader starts the bounded grace
	// maxStale lets the entry be served past expiresAt, until
	// builtAt+maxStale, while a background rebuild replaces it. 0 serves it
	// only until expiresAt. resolvedListSet sets it only for
	// generation-independent keys with a full TTL, from the stale bound of the
	// viewers the key names (see resolvedListStaleBound).
	maxStale time.Duration
	// revision is resolvedListCatalogRevision when the entry's load started.
	// Any catalog change this node hears of (a scan, a metadata refresh, a
	// match, a membership change) advances it, and from then on the entry is
	// served only until its hard expiry: it may list a title the change
	// removed, or show one it renamed.
	revision uint64
}

// servableUntil is when the entry stops being served from the cache: its hard
// expiry, or for a stale-servable entry with no catalog change since its load
// started, builtAt+maxStale. A read between the two serves the entry and
// starts one background rebuild.
func (e resolvedListEntry) servableUntil() time.Time {
	if e.maxStale > 0 && e.revision == resolvedListCatalogRevision.Load() {
		if until := e.builtAt.Add(e.maxStale); until.After(e.expiresAt) {
			return until
		}
	}
	return e.expiresAt
}

// resolvedListServesStale reports whether an entry stored under key with ttl
// may be served past its hard expiry. A generation-scoped (Recently Added)
// entry may not: its membership tracks catalog scans, and past expiry a scan
// may have added or removed titles since it was built; such an entry keeps
// only the bounded scan grace. An entry cached for less than the full TTL (an
// empty seasonal row) is short-lived on purpose and may not either. Every
// other key fully names its access scope, collection revision, season or day,
// so a stale entry can only show an older list for the same viewers, never
// another scope's titles.
func resolvedListServesStale(key string, ttl time.Duration) bool {
	return ttl >= resolvedListTTL && !strings.HasPrefix(key, resolvedListGenerationPrefix)
}

// resolvedListStaleBound returns how old a stale-servable entry built for a
// viewer with filter may be when served. The filter is part of the cache key,
// so every reader of the entry has the same bound. A viewer with maturity
// limits gets 0, the hard expiry: a library metadata refresh can raise a
// title's rating without evicting the rows that show it, and only a rebuild
// applies the new rating, so such a viewer must not see a list older than the
// TTL. Such an entry is also swept from memory at its hard expiry.
func resolvedListStaleBound(filter catalog.AccessFilter) time.Duration {
	if filter.Active() {
		return 0
	}
	return resolvedListMaxStale
}

// staleListLibraryAccessCheck returns the check for a row served to a viewer
// with filter past its hard expiry, or nil for a viewer who may see every
// library. The library allowlist is part of the cache key, but a split, merge
// or library change on another server can take a cached title out of the
// viewer's libraries, and a server that missed that event would otherwise
// show the card until the row's stale bound. Maturity limits need no check
// here: a row built for them is never served past its hard expiry (see
// resolvedListStaleBound). Playback quality limits files, not which titles a
// row lists.
func (f *Fetcher) staleListLibraryAccessCheck(filter catalog.AccessFilter) resolvedListStaleCheck {
	if f == nil || f.pool == nil || (filter.AllowedLibraryIDs == nil && len(filter.DisabledLibraryIDs) == 0) {
		return nil
	}
	return func(ctx context.Context, items []*models.MediaItem) ([]*models.MediaItem, error) {
		return f.withoutItemsOutsideLibraryAccess(ctx, items, filter)
	}
}

// withoutItemsOutsideLibraryAccess keeps from items each title, and each
// episode whose series, that the viewer's library access still admits, with
// the same allow/deny predicates as every catalog read
// (catalog.ApplyLibraryAccessFilter). It reads the current memberships in one
// query for the whole list. Every cacheable row lists titles or episodes, so
// an ID that names neither is one a delete or merge removed, and it is
// dropped like a title in no library.
func (f *Fetcher) withoutItemsOutsideLibraryAccess(ctx context.Context, items []*models.MediaItem, filter catalog.AccessFilter) ([]*models.MediaItem, error) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && item.ContentID != "" {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return items, nil
	}
	conditions := make([]string, 0, 3)
	args := []any{ids}
	argIdx := 2
	catalog.ApplyLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)
	if len(conditions) == 0 {
		return items, nil
	}
	query := `SELECT req.content_id
		FROM unnest($1::text[]) AS req(content_id)
		LEFT JOIN episodes e ON e.content_id = req.content_id
		JOIN media_items mi ON mi.content_id = COALESCE(e.series_id, req.content_id)
		WHERE ` + strings.Join(conditions, " AND ")
	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("checking cached row library access: %w", err)
	}
	visible, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("checking cached row library access: %w", err)
	}
	return slices.DeleteFunc(items, func(item *models.MediaItem) bool {
		return item != nil && item.ContentID != "" && !slices.Contains(visible, item.ContentID)
	}), nil
}

var (
	resolvedListCacheMu sync.RWMutex
	resolvedListCache   = make(map[string]resolvedListEntry)
	// resolvedListLastPrune is the last time expired entries were swept; guarded
	// by resolvedListCacheMu.
	resolvedListLastPrune time.Time

	// resolvedListGroup collapses concurrent blocking rebuilds (cold miss /
	// expired) for the same key into a single loader call.
	resolvedListGroup singleflight.Group

	// resolvedListRefreshMu guards resolvedListRefreshing, which tracks the keys
	// with an in-flight async rebuild so only one background goroutine per key is
	// ever spawned.
	resolvedListRefreshMu  sync.Mutex
	resolvedListRefreshing = make(map[string]struct{})
	resolvedListGeneration atomic.Uint64
	// resolvedListCatalogRevision advances on every catalog change this node
	// hears of, with no coalescing. An entry is served past its hard expiry
	// only while the revision its load started under is current. It is one
	// revision for the whole catalog: a change in any library ends stale
	// serving for every row. A revision per library would keep more rows
	// stale-servable on a server that scans or matches often, at the cost of
	// more code; it can follow if measurements show the churn matters.
	resolvedListCatalogRevision atomic.Uint64
	// resolvedListEvictionEpoch advances on every item eviction. A rebuild
	// records it before loading and installs its result only if no eviction
	// ran meanwhile, so a load that read an item before an admin edit cannot
	// put the evicted list back.
	resolvedListEvictionEpoch atomic.Uint64

	resolvedListInvalidationMu       sync.Mutex
	resolvedListLastInvalidation     time.Time
	resolvedListInvalidationPending  bool
	resolvedListInvalidationCancel   func()
	resolvedListInvalidationSequence uint64
	resolvedListNow                  = time.Now
	resolvedListScheduleInvalidation = func(delay time.Duration, callback func()) func() {
		timer := time.AfterFunc(delay, callback)
		return func() { timer.Stop() }
	}
)

// InvalidateResolvedListCache advances the cache namespace and requests an
// immediate refresh, allowing a bounded grace period for existing membership. In-flight refreshes remain under the old
// generation and therefore cannot repopulate reads after a catalog scan
// completes. Scan-complete bursts are coalesced so large batches advance the
// namespace at most once per 30 seconds.
func InvalidateResolvedListCache() {
	NoteResolvedListCatalogChange()
	resolvedListInvalidationMu.Lock()
	defer resolvedListInvalidationMu.Unlock()

	now := resolvedListNow()
	deadline := resolvedListLastInvalidation.Add(resolvedListInvalidationInterval)
	if !resolvedListLastInvalidation.IsZero() && now.Before(deadline) {
		resolvedListInvalidationPending = true
		if resolvedListInvalidationCancel == nil {
			resolvedListInvalidationSequence++
			sequence := resolvedListInvalidationSequence
			resolvedListInvalidationCancel = resolvedListScheduleInvalidation(deadline.Sub(now), func() {
				resolvedListInvalidationMu.Lock()
				defer resolvedListInvalidationMu.Unlock()
				if sequence != resolvedListInvalidationSequence || !resolvedListInvalidationPending {
					return
				}
				resolvedListInvalidationPending = false
				resolvedListInvalidationCancel = nil
				resolvedListLastInvalidation = deadline
				dropSupersededResolvedListEntries(resolvedListGeneration.Add(1))
			})
		}
		return
	}
	if resolvedListInvalidationCancel != nil {
		resolvedListInvalidationSequence++
		resolvedListInvalidationCancel()
		resolvedListInvalidationCancel = nil
	}
	resolvedListInvalidationPending = false
	resolvedListLastInvalidation = now
	dropSupersededResolvedListEntries(resolvedListGeneration.Add(1))
}

// NoteResolvedListCatalogChange ends stale serving for every cached list
// loaded before now: each is served only until its hard expiry, as it may hold
// a title a scan removed or an old name a metadata refresh replaced. Unlike
// InvalidateResolvedListCache it takes effect at once, even inside the
// coalescing window, and leaves Recently Added's namespace alone, so it is
// safe to call for every catalog event, and more than once for one event.
func NoteResolvedListCatalogChange() {
	resolvedListCatalogRevision.Add(1)
}

// WatchCatalogEvents calls NoteResolvedListCatalogChange for every catalog
// event hub carries, from this server or another. Several catalog changes
// reach only clients and never the cache bus: a match or merge the background
// match worker commits, a membership or file change from the item change
// outbox (including one from a job that later fails), and each item of a
// library metadata refresh. It subscribes before returning and stops when ctx
// ends.
//
// The hub drops an envelope for a subscriber whose buffer is full and counts
// the drop per channel. A full buffer still holds envelopes published before
// the drop, so a catalog drop count that moved since the last read also
// advances the revision.
func WatchCatalogEvents(ctx context.Context, hub *evt.Hub) {
	if hub == nil {
		return
	}
	events, unsubscribe := hub.Subscribe()
	dropped := hub.Dropped(evt.ChannelCatalog)
	go func() {
		defer unsubscribe()
		for {
			select {
			case <-ctx.Done():
				return
			case env, ok := <-events:
				if !ok {
					return
				}
				droppedNow := hub.Dropped(evt.ChannelCatalog)
				if env.Channel == evt.ChannelCatalog || droppedNow != dropped {
					NoteResolvedListCatalogChange()
				}
				dropped = droppedNow
			}
		}
	}()
}

// dropSupersededResolvedListEntries moves the immediately preceding generation's
// still-usable membership into the new namespace, marked for immediate refresh.
// On the first read, readers can use that membership for one build timeout while a single
// refresh runs. Repeated invalidations never extend its existing deadline, and
// a late loader from an older generation cannot overwrite the current entry.
// Only the generation prefix changes: library and access scope stay identical.
//
// The caller holds resolvedListInvalidationMu. Refresh and cache locks are taken
// separately; no cache path acquires resolvedListInvalidationMu.
func dropSupersededResolvedListEntries(generation uint64) {
	current := resolvedListGenerationKeyPrefix(generation)
	previous := resolvedListGenerationKeyPrefix(generation - 1)
	now := resolvedListNow()

	resolvedListRefreshMu.Lock()
	refreshing := make(map[string]struct{}, len(resolvedListRefreshing))
	for key := range resolvedListRefreshing {
		refreshing[key] = struct{}{}
	}
	resolvedListRefreshMu.Unlock()

	resolvedListCacheMu.Lock()
	for key, entry := range resolvedListCache {
		if !strings.HasPrefix(key, resolvedListGenerationPrefix) || strings.HasPrefix(key, current) {
			continue
		}
		if suffix, ok := strings.CutPrefix(key, previous); ok && now.Before(entry.expiresAt) {
			entry.refreshAfter = now
			entry.refreshPending = true
			entry.maxStale = 0 // generation keys never serve stale
			// The generation was published before taking the cache lock. A
			// request may already have completed a fresh load in that namespace.
			if _, loaded := resolvedListCache[current+suffix]; !loaded {
				resolvedListCache[current+suffix] = entry
			}
		}
		if _, inflight := refreshing[key]; inflight {
			continue
		}
		delete(resolvedListCache, key)
	}
	resolvedListCacheMu.Unlock()
}

// getOrRefresh returns the shared item list for key, implementing serve /
// refresh-ahead / block-only-when-dead:
//
//   - now < refreshAfter                  → return cached, do nothing.
//   - refreshAfter <= now < servableUntil → return cached AND trigger one async
//     rebuild. servableUntil is the hard expiry, or for a generation-independent
//     entry builtAt+maxStale, so an idle row's next reader gets the previous
//     list instead of waiting on the rebuild. maxStale comes from
//     resolvedListStaleBound and is stored with each entry this call builds;
//     0 keeps the hard expiry.
//   - now >= servableUntil (or cold miss) → block on the build (singleflight
//     collapses concurrent blockers into one).
//
// Returned slices are defensive copies so a caller mutating the result can never
// corrupt the cached entry. An empty list is cached for emptyTTL (see
// resolvedListEmptyTTL); with 0 it is rebuilt on every read.
func getOrRefresh(ctx context.Context, key string, now time.Time, emptyTTL, maxStale time.Duration, loader resolvedListLoader) ([]*models.MediaItem, int, error) {
	return getOrRefreshChecked(ctx, key, now, emptyTTL, maxStale, loader, nil)
}

// resolvedListStaleCheck returns the items of a list served past its hard
// expiry that the viewer may still see, in order. It runs once per such read,
// so it must cost one query for the whole list, never one per item.
type resolvedListStaleCheck func(context.Context, []*models.MediaItem) ([]*models.MediaItem, error)

// getOrRefreshChecked is getOrRefresh with a check for an entry served past
// its hard expiry. Such an entry may predate a catalog event this node never
// received: another server's split, merge or library change that took a title
// out of a library the viewer may not see. Until the hard expiry the list is
// served as it is, as before stale serving; past it, check (when not nil)
// drops the items the viewer can no longer see. A check that fails blocks on
// the rebuild instead.
func getOrRefreshChecked(ctx context.Context, key string, now time.Time, emptyTTL, maxStale time.Duration, loader resolvedListLoader, check resolvedListStaleCheck) ([]*models.MediaItem, int, error) {
	if entry, ok := resolvedListRead(key, now); ok {
		if now.Before(entry.refreshAfter) {
			return cloneMediaItems(entry.items), entry.total, nil
		}
		if now.Before(entry.servableUntil()) {
			if check == nil || now.Before(entry.expiresAt) {
				scheduleResolvedListRefresh(key, now, emptyTTL, maxStale, loader)
				return cloneMediaItems(entry.items), entry.total, nil
			}
			kept, err := check(ctx, cloneMediaItems(entry.items))
			if err == nil {
				// Only a list that is served starts the background rebuild:
				// after a failed check the blocking rebuild below is the one
				// load, so two loads stamped with the same now never race.
				scheduleResolvedListRefresh(key, now, emptyTTL, maxStale, loader)
				// total counts the row's matches beyond the cached page too;
				// only the dropped cards are known to have left it.
				return kept, max(entry.total-(len(entry.items)-len(kept)), len(kept)), nil
			}
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "resolved list cache stale access check failed", "key_hash", resolvedListLogKey(key), "error", err)
			}
		}
		// Past every serving deadline: fall through to the blocking rebuild.
	}
	return blockingResolvedListRebuild(ctx, key, now, emptyTTL, maxStale, loader)
}

// blockingResolvedListRebuild rebuilds the entry for key, using singleflight so
// concurrent cold/expired callers collapse into a single loader call. The
// build is shared, so it runs detached from the request that started it; each
// caller still stops waiting, with its context's error, when its own context
// ends, and the build carries on for the others and fills the cache.
func blockingResolvedListRebuild(ctx context.Context, key string, now time.Time, emptyTTL, maxStale time.Duration, loader resolvedListLoader) ([]*models.MediaItem, int, error) {
	// A caller whose context is already done starts no detached build.
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	// A caller that arrives after an item eviction can join a flight whose load
	// started before it and so may still hold the evicted item's old values.
	// Such a caller runs another flight instead of using that result. This
	// ends: any flight that starts after callerEpoch was read is new enough.
	callerEpoch := resolvedListEvictionEpoch.Load()
	for {
		flight := resolvedListGroup.DoChan(key, func() (value any, err error) {
			defer func() {
				// The build runs on its own goroutine, out of reach of the
				// request's panic recovery.
				if rec := recover(); rec != nil {
					slog.ErrorContext(ctx, "resolved list cache rebuild panicked", "key_hash", resolvedListLogKey(key),
						"panic", logredact.SanitizeText(fmt.Sprint(rec)), "stack", string(debug.Stack()))
					err = errors.New("resolved list cache rebuild panicked")
				}
			}()
			return buildResolvedList(ctx, key, now, emptyTTL, maxStale, loader)
		})
		var outcome singleflight.Result
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case outcome = <-flight:
		}
		if outcome.Err != nil {
			return nil, 0, outcome.Err
		}
		res, ok := outcome.Val.(resolvedListBuild)
		if !ok {
			return nil, 0, fmt.Errorf("resolved list rebuild returned %T", outcome.Val)
		}
		if res.epoch < callerEpoch {
			continue
		}
		return cloneMediaItems(res.items), res.total, nil
	}
}

// resolvedListBuild is one shared rebuild result. epoch is the eviction epoch
// read before the result's data was loaded.
type resolvedListBuild struct {
	items []*models.MediaItem
	total int
	epoch uint64
}

func buildResolvedList(ctx context.Context, key string, now time.Time, emptyTTL, maxStale time.Duration, loader resolvedListLoader) (resolvedListBuild, error) {
	epoch := resolvedListEvictionEpoch.Load()
	revision := resolvedListCatalogRevision.Load()
	// A concurrent async refresh may have installed a still-usable entry
	// between the outer read and acquiring the flight; reuse it rather than
	// hitting the database again. An eviction after this epoch read drops
	// the entry, so it is no older than epoch.
	if entry, ok := resolvedListGet(key); ok && now.Before(entry.expiresAt) {
		return resolvedListBuild{items: entry.items, total: entry.total, epoch: epoch}, nil
	}
	// Run the loader detached from the leader's request cancellation:
	// singleflight shares this one build across every collapsed waiter, so
	// the leader's client disconnecting (or its deadline firing) must not
	// fail all the other requests riding on the flight. WithoutCancel keeps
	// the leader's context values (tracing, logging) while dropping its
	// cancellation; the timeout re-bounds the detached work.
	loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolvedListBuildTimeout)
	defer cancel()
	items, total, err := loader(loadCtx)
	if err != nil {
		return resolvedListBuild{}, err
	}
	// An empty membership is cached only for emptyTTL, which is 0 for most
	// rows: some builders (trending, most-watched, new-to-library) can be
	// transiently empty mid-refresh, and freezing an empty rail for the full
	// TTL would starve it. Such a row serves the empty result for this
	// request and keeps rebuilding until it has content. Its zero-TTL entry is
	// never served; it only records this build's time, so an older background
	// refresh still in flight cannot reinstall the list this build replaced.
	switch {
	case len(items) > 0:
		resolvedListSet(key, items, total, now, resolvedListTTL, maxStale, epoch, revision)
	default:
		resolvedListSet(key, items, total, now, emptyTTL, maxStale, epoch, revision)
	}
	return resolvedListBuild{items: items, total: total, epoch: epoch}, nil
}

// scheduleResolvedListRefresh kicks off at most one background rebuild per key.
// The rebuild runs on a detached context so it survives the request that
// triggered it; a loader error or panic keeps the existing (stale-but-usable)
// entry rather than taking down the process.
func scheduleResolvedListRefresh(key string, now time.Time, emptyTTL, maxStale time.Duration, loader resolvedListLoader) {
	resolvedListRefreshMu.Lock()
	if _, inflight := resolvedListRefreshing[key]; inflight {
		resolvedListRefreshMu.Unlock()
		return
	}
	resolvedListRefreshing[key] = struct{}{}
	resolvedListRefreshMu.Unlock()

	go func() {
		defer func() {
			resolvedListRefreshMu.Lock()
			delete(resolvedListRefreshing, key)
			resolvedListRefreshMu.Unlock()
		}()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("resolved list cache refresh panicked", "key_hash", resolvedListLogKey(key), "panic", r)
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), resolvedListBuildTimeout)
		defer cancel()

		epoch := resolvedListEvictionEpoch.Load()
		revision := resolvedListCatalogRevision.Load()
		items, total, err := loader(ctx)
		if err != nil {
			slog.Warn("resolved list cache refresh failed", "key_hash", resolvedListLogKey(key), "error", err)
			return
		}
		// An empty refresh keeps the existing entry before hard expiry; past
		// it, the empty result replaces the entry for emptyTTL, as a blocking
		// rebuild would cache it. Expiry is checked at completion too: a
		// refresh that started just before it may finish after it.
		if len(items) == 0 {
			entry, ok := resolvedListGet(key)
			if ok && now.Before(entry.expiresAt) && resolvedListNow().Before(entry.expiresAt) {
				return
			}
			// An empty list holds no item an eviction could have changed, so
			// an eviction during the load doesn't void it; the build-order
			// check still applies.
			resolvedListSet(key, items, total, now, emptyTTL, maxStale, resolvedListEvictionEpoch.Load(), revision)
			return
		}
		resolvedListSet(key, items, total, now, resolvedListTTL, maxStale, epoch, revision)
	}()
}

// resolvedListRead starts scan grace when a reader actually requests the
// refresh. An idle scope keeps its original hard expiry, rather than becoming
// cold simply because nobody requested it within 30 seconds of a scan. The
// deadline is set under the cache lock and can only move earlier, so concurrent
// readers and repeated invalidations cannot prolong an active grace period.
func resolvedListRead(key string, now time.Time) (resolvedListEntry, bool) {
	entry, ok := resolvedListGet(key)
	if !ok || !entry.refreshPending {
		return entry, ok
	}
	resolvedListCacheMu.Lock()
	defer resolvedListCacheMu.Unlock()
	entry, ok = resolvedListCache[key]
	if ok && entry.refreshPending {
		entry.refreshPending = false
		if deadline := now.Add(resolvedListInvalidationGrace); deadline.Before(entry.expiresAt) {
			entry.expiresAt = deadline
		}
		resolvedListCache[key] = entry
	}
	return entry, ok
}

func resolvedListGet(key string) (resolvedListEntry, bool) {
	resolvedListCacheMu.RLock()
	entry, ok := resolvedListCache[key]
	resolvedListCacheMu.RUnlock()
	return entry, ok
}

// resolvedListSet installs a loaded list until now+ttl unless an item eviction
// ran after the load started (epoch is resolvedListEvictionEpoch read before the
// load). The epoch is checked under the cache lock that EvictResolvedListItems
// also takes, so an eviction either sees this entry and drops it or makes this
// call skip. An entry kept for less than resolvedListRefreshAfter has no
// background refresh: the first read after it expires rebuilds it. An entry
// kept for the full TTL under a generation-independent key may also be served
// stale past it, up to builtAt+maxStale (see resolvedListServesStale), while
// revision, the catalog revision read before the load like epoch, is still
// current. A load never replaces an entry built after it started: a background
// refresh and a blocking rebuild of the same key can overlap, and the older one
// may finish last.
func resolvedListSet(key string, items []*models.MediaItem, total int, now time.Time, ttl, maxStale time.Duration, epoch, revision uint64) {
	resolvedListCacheMu.Lock()
	if resolvedListEvictionEpoch.Load() != epoch {
		resolvedListCacheMu.Unlock()
		return
	}
	if current, ok := resolvedListCache[key]; ok && current.builtAt.After(now) {
		resolvedListCacheMu.Unlock()
		return
	}
	pruneExpiredResolvedListEntriesLocked(now)
	entry := resolvedListEntry{
		items:        cloneMediaItems(items),
		total:        total,
		builtAt:      now,
		refreshAfter: now.Add(min(resolvedListRefreshAfter, ttl)),
		expiresAt:    now.Add(ttl),
		revision:     revision,
	}
	if resolvedListServesStale(key, ttl) {
		entry.maxStale = maxStale
	}
	resolvedListCache[key] = entry
	resolvedListCacheMu.Unlock()
}

// EvictResolvedListItems drops every cached list, in any generation or scope,
// that contains one of contentIDs, so the next read of those rails rebuilds
// from the database instead of serving the item's old title, artwork or
// content ID. Unlike InvalidateResolvedListCache it keeps no grace copy and
// leaves lists without those items alone: an admin edit changes what one item
// shows, not which items a rail holds. Membership changes, such as a new
// release date, still follow the normal refresh.
func EvictResolvedListItems(contentIDs ...string) {
	ids := make(map[string]struct{}, len(contentIDs))
	for _, id := range contentIDs {
		if id = strings.TrimSpace(id); id != "" {
			ids[id] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return
	}
	resolvedListCacheMu.Lock()
	defer resolvedListCacheMu.Unlock()
	resolvedListEvictionEpoch.Add(1)
	for key, entry := range resolvedListCache {
		for _, item := range entry.items {
			if resolvedListItemChanged(ids, item.ContentID) {
				delete(resolvedListCache, key)
				break
			}
		}
	}
}

// resolvedListItemChanged reports whether a cached card shows one of ids. An
// episode card in Recently Added also shows its season's and series' artwork,
// so a change to the series reaches it. Provider-anchored season and episode
// IDs embed their series ID. A generated episode ID (an unanchored series, or
// a new episode whose composed ID a renumbered one holds) names no series,
// and the cached card carries no series ID, so a series change leaves such a
// card until the list's normal refresh.
func resolvedListItemChanged(ids map[string]struct{}, contentID string) bool {
	if _, ok := ids[contentID]; ok {
		return true
	}
	seriesID, ok := contentid.SeriesIDFromContentID(contentID)
	if !ok {
		return false
	}
	_, ok = ids[seriesID]
	return ok
}

// pruneExpiredResolvedListEntriesLocked sweeps entries that can no longer be
// served at most once per resolvedListPruneInterval. The caller must hold
// resolvedListCacheMu. Keys for scopes that are never looked up again would
// otherwise remain forever, so this bounds the map to roughly the set of
// scopes seen within one resolvedListMaxStale window; an entry built for a
// viewer with maturity limits leaves at its hard expiry. An entry whose key has
// a background refresh in flight is kept even past its serving deadline: its
// build time is what stops that refresh, if it started earlier, from replacing
// it (see resolvedListSet). Blocking rebuilds of one key never overlap, so a
// background refresh is the only earlier load that can still publish. Lock
// order: resolvedListRefreshMu is taken inside resolvedListCacheMu, never the
// reverse.
func pruneExpiredResolvedListEntriesLocked(now time.Time) {
	if !resolvedListLastPrune.IsZero() && now.Sub(resolvedListLastPrune) < resolvedListPruneInterval {
		return
	}
	resolvedListRefreshMu.Lock()
	defer resolvedListRefreshMu.Unlock()
	for k, entry := range resolvedListCache {
		if _, inflight := resolvedListRefreshing[k]; inflight {
			continue
		}
		if !now.Before(entry.servableUntil()) {
			delete(resolvedListCache, k)
		}
	}
	resolvedListLastPrune = now
}

// cloneMediaItems returns a shallow copy of the slice: it protects the cached
// entry against reordering/appending/truncating (which the diversity and
// seasonal filters do), but NOT against in-place mutation of a pointed-to
// *models.MediaItem. That is safe because the native overlay
// (buildSectionsResponse) only reads item fields — presign/user-state/images
// land in separate maps. Any future consumer that mutates item fields in place
// must instead take a deep struct copy here.
func cloneMediaItems(items []*models.MediaItem) []*models.MediaItem {
	if items == nil {
		return nil
	}
	return append([]*models.MediaItem(nil), items...)
}

// resolvedListCacheKey builds the access-scope cache key. It is security
// critical: it must capture every access boundary and nothing that is per-user.
//
// Keying is identity-independent: an entry is keyed by what fully determines the
// shared membership and ordering — the section TYPE, its CONFIG (hashed), the
// requested ItemLimit, and the full access scope (library scope + rating +
// excluded types + content allow-list + name prefix). It deliberately EXCLUDES
// resolved.ID. Every cacheable section type derives its membership purely from
// TYPE + CONFIG + limit + scope: none of the cacheable fetch helpers
// (recently_added / recently_released, genre / custom_filter,
// critically_acclaimed, award_winners, format_showcase, seasonal_themed,
// mood_collection, trending_on_server, new_to_library, most_watched,
// trending_discover, admin_curated_list, or the library-collection path) reads
// the section's own ID to determine which items it contains — the sole s.ID read
// lives in the non-cacheable user-collection branch. Dropping the arbitrary ID
// lets two sections that share type+config+limit+scope collapse to ONE shared
// entry. Compatibility behavior flags that change membership are included.
//
// userID/profileID are still excluded so entries are shared across everyone with
// the same access; the per-user overlay is always recomputed downstream, so a
// cached entry never leaks one profile's state to another.
func resolvedListCacheKey(resolved ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) string {
	var b strings.Builder
	if resolved.SectionType == SectionRecentlyAdded {
		b.WriteString(resolvedListGenerationKeyPrefix(resolvedListGeneration.Load()))
	}
	b.WriteString("type=")
	b.WriteString(string(resolved.SectionType))
	if resolved.SectionType == SectionRecentlyAdded {
		b.WriteString("|disable_tv_event_grouping=")
		b.WriteString(strconv.FormatBool(resolved.DisableTVEventGrouping))
		// TV arrival events count only episodes within the viewer's playback
		// quality ceiling (catalog.RecentTVQuery), so rows differ per ceiling.
		b.WriteString("|quality=")
		b.WriteString(access.NormalizePlaybackQuality(filter.MaxPlaybackQuality))
	}

	b.WriteString("|config=")
	b.WriteString(hashSectionConfig(resolved.Config))

	b.WriteString("|limit=")
	b.WriteString(strconv.Itoa(resolved.ItemLimit))

	b.WriteString("|library=")
	if libraryID == nil {
		b.WriteString("all")
	} else {
		b.WriteString(strconv.Itoa(*libraryID))
	}

	b.WriteString("|libraries=")
	writeOptionalSortedInts(&b, libraryIDs)

	// Every access boundary (library scope, rating, excluded types, content
	// allow-list, name prefix) is serialized by the shared catalog helper so
	// this cache can never drift from the other access-scoped caches when
	// AccessFilter grows a new boundary field.
	filter.WriteAccessScopeCacheKey(&b)

	return b.String()
}

// resolvedListKey is resolvedListCacheKey plus, for a library collection row,
// the collection's stored revision. Every write to the collection, its items,
// or its libraries advances that revision in the database, so an edit made on
// any node changes the key on every node and the next read rebuilds the row
// instead of serving it until the entry expires. A seasonal row's key carries
// the list in season, so the row changes with the season rather than showing
// the last season's titles until the entry expires. An anniversaries row's key
// carries the month its titles were picked for, for the same reason.
func (f *Fetcher) resolvedListKey(ctx context.Context, resolved ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) (string, error) {
	key := resolvedListCacheKey(resolved, libraryID, libraryIDs, filter)
	if dailyMixSectionTypes[resolved.SectionType] {
		key += "|day=" + strconv.FormatInt(dailyMixDay(f.now()), 10)
	}
	if resolved.SectionType == SectionSeasonalThemed {
		pick, _ := f.activeSeasonalPick(resolved.Config)
		key += "|seasonal=" + pick.ListURL
	}
	if resolved.SectionType == SectionAnniversaries {
		key += "|month=" + f.now().Format("2006-01")
	}
	if resolved.SectionType != SectionCollection || f.CollectionRepo == nil {
		return key, nil
	}
	collectionID := strings.TrimSpace(ParseCollectionConfig(resolved.Config).LibraryCollectionID)
	if collectionID == "" {
		return key, nil
	}
	revision, err := f.CollectionRepo.CollectionRevision(ctx, collectionID)
	if err != nil {
		return "", fmt.Errorf("loading library collection revision: %w", err)
	}
	return key + "|collection_revision=" + strconv.FormatInt(revision, 10), nil
}

func hashSectionConfig(config json.RawMessage) string {
	if len(config) == 0 {
		return "none"
	}
	// Canonicalize before hashing so semantically identical configs that differ
	// only in whitespace or field order share a cache entry (the whole point of
	// keying native and jellycompat fetches to the same rail). Fall back to the
	// raw bytes when the config isn't valid JSON.
	if canonical, err := canonicalJSON(config); err == nil {
		config = canonical
	}
	sum := sha256.Sum256(config)
	return hex.EncodeToString(sum[:])
}

// canonicalJSON returns a stable encoding of raw by decoding and re-marshaling
// it, so object key order and insignificant whitespace no longer affect the
// bytes. encoding/json marshals map keys in sorted order, giving a deterministic
// form.
func canonicalJSON(raw json.RawMessage) (json.RawMessage, error) {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	return json.Marshal(decoded)
}

// resolvedListLogKey returns a short digest of a cache key for logging. The raw
// key embeds user-controlled access-scope fields (e.g. NamePrefix), so only the
// digest is emitted to logs, not the raw input.
func resolvedListLogKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// isCacheableSectionType reports whether a resolved section's shared item list
// may be cached. Cacheability is derived from userAgnosticSectionFetcher — the
// same table fetchSection dispatches through — so the "may this row be shared
// across profiles?" decision lives in exactly one place and cannot drift from
// the fetch implementation. Random is excluded from that table so its
// per-request shuffle is preserved; per-user rows (continue watching, next-up,
// recommendations, hidden gems, forgotten favorites, activity feed) have no
// shared base; user collections are profile-scoped and excluded via the
// UserCollectionID check.
func (f *Fetcher) isCacheableSectionType(resolved ResolvedSection) bool {
	if f.userAgnosticSectionFetcher(resolved.SectionType) != nil {
		return true
	}
	switch resolved.SectionType {
	case SectionGenre, SectionCustomFilter:
		// These route through fetchFiltered → ParseQueryDefinition, whose
		// user-supplied QueryDefinition can carry personalized (per-profile)
		// rules/sorts (watched, favorited, in_watchlist, in_progress,
		// last_watched; sorts progress/date_viewed/plays) that inject
		// EXISTS(... user_id/profile_id ...) predicates. Such a rail's
		// membership differs per profile and must never be served from the
		// user-agnostic shared cache, whose key excludes userID/profileID.
		// Non-personalized definitions stay cacheable. Use the same parser
		// fetchFiltered uses so cacheability tracks execution exactly.
		def, err := ParseQueryDefinition(resolved.Config)
		if err != nil {
			// Unparseable config: fetchFiltered would also fail (nothing gets
			// cached), so stay off the cache path to be safe.
			return false
		}
		return !def.IsPersonalized()
	case SectionCollection:
		// Only library collections are shared; user collections are
		// profile-scoped and must never be served across profiles.
		cfg := ParseCollectionConfig(resolved.Config)
		return strings.TrimSpace(cfg.UserCollectionID) == ""
	default:
		return false
	}
}

// seasonalEmptyRowTTL is how long an empty seasonal row is cached. It bounds
// how late the row shows a title that becomes visible to the scope, or the
// list of a row saved moments ago.
const seasonalEmptyRowTTL = time.Minute

// resolvedListEmptyTTL returns how long an empty list of a section type is
// cached; 0 means it is rebuilt on every read. A seasonal row is empty for
// every viewer whose access hides all the titles of the in-season list, and it
// stays empty: a list refresh keeps the last good entries, so the row is not
// transiently empty the way trending or most-watched rows can be. Rebuilding
// it looks up every list entry by external ID, which such a viewer would
// otherwise pay on every Home load.
func resolvedListEmptyTTL(sectionType SectionType) time.Duration {
	if sectionType == SectionSeasonalThemed {
		return seasonalEmptyRowTTL
	}
	return 0
}

// resetResolvedListCacheForTest clears all process-global cache state. Tests
// call it between cases so entries and in-flight refreshes never leak across.
func resetResolvedListCacheForTest() {
	resolvedListInvalidationMu.Lock()
	if resolvedListInvalidationCancel != nil {
		resolvedListInvalidationCancel()
	}
	resolvedListGeneration.Store(0)
	resolvedListLastInvalidation = time.Time{}
	resolvedListInvalidationPending = false
	resolvedListInvalidationCancel = nil
	resolvedListInvalidationSequence++
	resolvedListNow = time.Now
	resolvedListScheduleInvalidation = func(delay time.Duration, callback func()) func() {
		timer := time.AfterFunc(delay, callback)
		return func() { timer.Stop() }
	}
	resolvedListInvalidationMu.Unlock()
	resolvedListCacheMu.Lock()
	resolvedListCache = make(map[string]resolvedListEntry)
	resolvedListLastPrune = time.Time{}
	resolvedListCacheMu.Unlock()

	resolvedListRefreshMu.Lock()
	resolvedListRefreshing = make(map[string]struct{})
	resolvedListRefreshMu.Unlock()
}
