package catalog

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The overlay summary cache keeps each card's badge winner per badge scope, so
// a Home load queries only the cards it has not seen, instead of ranking every
// file of every series on every load. It is process-global: each server keeps
// its own copy and evicts from it on catalog.item.changed, which every server
// receives (see notifications.Hub.WatchCatalogItemChanges). Without Redis a
// server sees only the changes it publishes itself, which on a single server
// is all of them.
//
// Every write to a file that changes what a badge shows (insert, delete,
// missing_since, owner, library, probe values and track lists) queues a
// catalog.item.changed for the file's movie or episode through the triggers in
// migrations/sql/20261027195324_catalog_item_change_events.sql, whatever code
// path or SQL made it. The hard TTL backstops what that misses:
//
//   - subtitle-only changes: subtitle_tracks and external_subtitles are not in
//     the trigger, so the subtitle badge can lag until the entry expires;
//   - episode renumbering or scan finalization updates limited to
//     media_files.multi_episode_start/multi_episode_end: both can change which
//     episodes a multi-episode file covers without queuing an event;
//   - episodes whose content ID names no series (an unanchored series), whose
//     change cannot reach the series card;
//   - files of items the outbox skips (books, podcasts);
//   - delivery is at most once: an event lost to a Redis outage or a full
//     subscriber buffer evicts nothing.
//
// A scan's completion does not invalidate it: a scan's file changes arrive
// per item, and dropping every card per scan would keep TV cards cold.
const (
	// overlaySummaryCacheTTL is the hard expiry of a cached card, and so the
	// longest a missed change can show.
	overlaySummaryCacheTTL = 6 * time.Hour
	// overlaySummaryCacheMaxEntries bounds the cache across scopes. Home alone
	// needs a few hundred cards per scope; catalog pages add more.
	overlaySummaryCacheMaxEntries = 100_000
	// overlaySummaryCachePruneInterval bounds how often expired entries are
	// swept, so scopes nobody requests again do not linger.
	overlaySummaryCachePruneInterval = time.Minute
)

// overlayTieMode is how equal-ranked files resolve to one winner. Its name
// keys the cache, since the two modes can pick different files.
type overlayTieMode struct {
	name    string
	columns []string
}

type overlaySummaryCacheEntry struct {
	summary   models.OverlaySummary
	hasBadges bool // false caches that the card has no badge winner
	expiresAt time.Time
}

type overlaySummaryCache struct {
	enabled atomic.Bool
	now     func() time.Time

	mu sync.RWMutex
	// scopes maps a badge scope key to its cards by content ID.
	scopes map[string]map[string]overlaySummaryCacheEntry
	// seriesCards indexes cached episode and season card IDs by the series
	// their ID names, counting the scopes that hold each, so evicting a
	// series reaches its cards in every scope without a full sweep.
	seriesCards map[string]map[string]int
	entries     int
	lastPrune   time.Time
	// epoch advances on every eviction. A load records it before querying and
	// stores its result only if no eviction ran meanwhile, so a query that
	// read a file before a change cannot put the old badge back. Copied from
	// the resolved-list cache in internal/sections/resolvedlistcache.go.
	epoch uint64
}

func newOverlaySummaryCache() *overlaySummaryCache {
	return &overlaySummaryCache{
		now:         time.Now,
		scopes:      make(map[string]map[string]overlaySummaryCacheEntry),
		seriesCards: make(map[string]map[string]int),
	}
}

var overlaySummaries = newOverlaySummaryCache()

// EnableOverlaySummaryCache turns the overlay summary cache on for this
// process. Call it only once every catalog.item.changed this server receives
// reaches EvictOverlaySummaries; until then every read queries the database.
func EnableOverlaySummaryCache() {
	overlaySummaries.enabled.Store(true)
}

// EvictOverlaySummaries drops the cached badges of contentIDs in every scope:
// each ID's own card, the card of the series its ID names, and every cached
// episode or season card of that series, since a multi-episode file badges
// the later episodes it covers too.
func EvictOverlaySummaries(contentIDs ...string) {
	overlaySummaries.evict(contentIDs...)
}

// overlaySummaryScopeKey is every input besides the card that decides its
// badge winner: what mediaFileAccessConditions filters on (allowed libraries,
// disabled libraries, playback-quality ceiling) and the tie mode. The rating
// and other row-level boundaries in WriteAccessScopeCacheKey do not apply to
// files, and keying on them would only split identical entries.
func overlaySummaryScopeKey(filter AccessFilter, ties overlayTieMode) string {
	var b strings.Builder
	b.WriteString("ties=")
	b.WriteString(ties.name)
	b.WriteString("|accessible=")
	writeOptionalSortedIntsKey(&b, filter.AllowedLibraryIDs)
	b.WriteString("|disabled=")
	writeSortedIntsKey(&b, filter.DisabledLibraryIDs)
	b.WriteString("|quality=")
	b.WriteString(access.NormalizePlaybackQuality(filter.MaxPlaybackQuality))
	return b.String()
}

// lookup returns the cached summaries of contentIDs in scope, the IDs it
// holds no live entry for, and the eviction epoch to pass to store.
func (c *overlaySummaryCache) lookup(scope string, contentIDs []string) (map[string]*models.OverlaySummary, []string, uint64) {
	now := c.now()
	summaries := make(map[string]*models.OverlaySummary, len(contentIDs))
	var misses []string
	seen := make(map[string]struct{}, len(contentIDs))
	c.mu.RLock()
	defer c.mu.RUnlock()
	cards := c.scopes[scope]
	for _, id := range contentIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		entry, ok := cards[id]
		if !ok || !now.Before(entry.expiresAt) {
			misses = append(misses, id)
			continue
		}
		if entry.hasBadges {
			summary := entry.summary
			summaries[id] = &summary
		}
	}
	return summaries, misses, c.epoch
}

// store caches the loaded summaries of contentIDs, and the absence of one for
// each ID loaded has none, unless an eviction ran since epoch was read.
func (c *overlaySummaryCache) store(scope string, contentIDs []string, loaded map[string]*models.OverlaySummary, epoch uint64) {
	if len(contentIDs) == 0 || len(contentIDs) > overlaySummaryCacheMaxEntries {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return
	}
	c.pruneLocked(now)
	if c.entries+len(contentIDs) > overlaySummaryCacheMaxEntries {
		c.dropArbitraryLocked(c.entries + len(contentIDs) - overlaySummaryCacheMaxEntries)
	}
	cards := c.scopes[scope]
	if cards == nil {
		cards = make(map[string]overlaySummaryCacheEntry, len(contentIDs))
		c.scopes[scope] = cards
	}
	expiresAt := now.Add(overlaySummaryCacheTTL)
	for _, id := range contentIDs {
		entry := overlaySummaryCacheEntry{expiresAt: expiresAt}
		if summary := loaded[id]; summary != nil {
			entry.summary, entry.hasBadges = *summary, true
		}
		if _, ok := cards[id]; !ok {
			c.entries++
			c.indexSeriesCardLocked(id)
		}
		cards[id] = entry
	}
}

func (c *overlaySummaryCache) evict(contentIDs ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	evicted := false
	for _, id := range contentIDs {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		evicted = true
		targets := []string{id}
		if seriesID, ok := contentid.SeriesIDFromContentID(id); ok && seriesID != id {
			targets = append(targets, seriesID)
		}
		for _, target := range targets {
			c.deleteCardLocked(target)
			for card := range c.seriesCards[target] {
				c.deleteCardLocked(card)
			}
		}
	}
	if evicted {
		c.epoch++
	}
}

// indexSeriesCardLocked counts one more scope holding the card id under the
// series its ID names.
func (c *overlaySummaryCache) indexSeriesCardLocked(id string) {
	seriesID, ok := contentid.SeriesIDFromContentID(id)
	if !ok || seriesID == id {
		return
	}
	cards := c.seriesCards[seriesID]
	if cards == nil {
		cards = make(map[string]int)
		c.seriesCards[seriesID] = cards
	}
	cards[id]++
}

// deleteCardLocked drops id from every scope.
func (c *overlaySummaryCache) deleteCardLocked(id string) {
	for scope, cards := range c.scopes {
		if _, ok := cards[id]; ok {
			c.removeCardLocked(scope, cards, id)
		}
	}
}

// removeCardLocked drops one scope's entry for id.
func (c *overlaySummaryCache) removeCardLocked(scope string, cards map[string]overlaySummaryCacheEntry, id string) {
	delete(cards, id)
	c.entries--
	if len(cards) == 0 {
		delete(c.scopes, scope)
	}
	seriesID, ok := contentid.SeriesIDFromContentID(id)
	if !ok || seriesID == id {
		return
	}
	if indexed := c.seriesCards[seriesID]; indexed != nil {
		if indexed[id]--; indexed[id] <= 0 {
			delete(indexed, id)
		}
		if len(indexed) == 0 {
			delete(c.seriesCards, seriesID)
		}
	}
}

// pruneLocked sweeps expired entries at most once per prune interval.
func (c *overlaySummaryCache) pruneLocked(now time.Time) {
	if !c.lastPrune.IsZero() && now.Sub(c.lastPrune) < overlaySummaryCachePruneInterval {
		return
	}
	c.lastPrune = now
	for scope, cards := range c.scopes {
		for id, entry := range cards {
			if !now.Before(entry.expiresAt) {
				c.removeCardLocked(scope, cards, id)
			}
		}
	}
}

// dropArbitraryLocked frees n entries in map order. Only a cache past its
// bound gets here; any entry it drops is just queried again.
func (c *overlaySummaryCache) dropArbitraryLocked(n int) {
	for scope, cards := range c.scopes {
		for id := range cards {
			if n <= 0 {
				return
			}
			c.removeCardLocked(scope, cards, id)
			n--
		}
	}
}
