package sections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/database/readtx"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// SectionWithItems is a resolved section populated with query results.
type SectionWithItems struct {
	ResolvedSection
	Items      []*models.MediaItem `json:"items"`
	TotalCount int                 `json:"total_count"`
	ItemMeta   map[string]SectionItemMeta
	// Collections are the cards of a row of collections
	// (SectionCollectionPosters), which has no Items.
	Collections []CollectionCard `json:"-"`
}

// SectionItemMeta carries optional per-item metadata for richer section UIs.
type SectionItemMeta struct {
	// Raw still path, before image sizing or signing; nil means unavailable metadata.
	EpisodeStillPath *string
	// ParentArtwork is the episode's season and series artwork, raw paths
	// before sizing or signing; nil means unavailable metadata.
	ParentArtwork *models.EpisodeParentArtwork
	// EpisodeAirDate (YYYY-MM-DD) and RatingTMDB reach the v2 episode card
	// only. They stay off the item because frozen v1 responses serialize it
	// (the admin section preview) or its rating_tmdb (section cards).
	EpisodeAirDate  *string
	RatingTMDB      *float64
	SeriesID        *string
	SeriesTitle     string
	SeasonNumber    *int
	EpisodeNumber   *int
	Badges          []string
	PositionSeconds *float64
	DurationSeconds *float64
	// LastFileID and FilePositionSeconds are the part last played and the
	// position inside it, for the Jellyfin layer (see userstore.WatchProgress).
	LastFileID          *int
	FilePositionSeconds *float64
	ProgressUpdatedAt   *string
	ItemSource          string    // "in_progress" or "next_up"
	SortTimestamp       time.Time // orders Continue Watching: progress time, or a next-up row's catalog.NextUpResult.ActivityAt
}

const (
	recentSeasonPremiereBadgeWindowDays = 14
	editorialCandidateCacheTTL          = 24 * time.Hour
	editorialCandidateCacheMaxEntries   = 512
)

// fetchAllMaxConcurrency bounds how many sections FetchAll resolves in parallel.
// Each concurrent section holds a pgxpool connection, so this is also per-request
// pool pressure: with the default pool of 20 conns (database.max_connections),
// N concurrent home requests can hold up to N*fetchAllMaxConcurrency connections.
// Raised from 4 to 6 to cut the wave count for large home layouts (e.g. 32
// sections: 8 waves → 6) while keeping headroom for a few concurrent home loads
// before the pool saturates. Do not raise further without widening the pool or
// load-testing pool contention.
const fetchAllMaxConcurrency = 6
const slowSectionFetchThreshold = 500 * time.Millisecond
const slowAggregateFetchThreshold = time.Second

// recommendationReader reads the recommendation rows sections show. Each
// read returns the row's whole cached pool; the fetcher scopes it to the
// section's libraries and trims it to the section's item limit.
// SectionForYouFill is read only when a library leaves the For You row short.
type recommendationReader interface {
	SectionForYouMain(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter) (*recommendations.ForYouRow, error)
	SectionForYouFill(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error)
	SectionBecauseYouWatched(ctx context.Context, userID int, profileID, sourceItemID string, libraryIDs []int, filter catalog.AccessFilter) ([]recommendations.ScoredItem, string, error)
	SectionSimilarUsersLiked(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error)
	SectionTasteMatchRow(ctx context.Context, userID int, profileID, genre string, filter catalog.AccessFilter) (*recommendations.ForYouRow, error)
}

// trendingSnapshotGetter is the read side of the trending snapshot table.
// Satisfied by *TrendingSnapshotRepository.
type trendingSnapshotGetter interface {
	Get(ctx context.Context, source, window string) (TrendingSnapshot, bool, error)
}

// seasonalListGetter is the read side of the seasonal list snapshots.
// Satisfied by *SeasonalListRepository.
type seasonalListGetter interface {
	Get(ctx context.Context, listURL string) (SeasonalListSnapshot, bool, error)
}

// seasonalNeighborFinder finds library titles near a seasonal list's theme.
// Satisfied by *recommendations.Repo.
type seasonalNeighborFinder interface {
	ThemeNeighbors(ctx context.Context, seedIDs []string, limit int, filter catalog.AccessFilter) ([]recommendations.ScoredItem, error)
}

// Fetcher runs section queries against the database.
type Fetcher struct {
	pool                 *pgxpool.Pool
	progressFilter       *catalog.ContinueWatchingProgressFilter
	watchlistVisibility  *catalog.WatchlistVisibility
	StoreProvider        userstore.UserStoreProvider
	CollectionRepo       *catalog.LibraryCollectionRepository
	RecommendationRepo   *recommendations.Repo // retained for non-reader call sites
	RecommendationReader recommendationReader
	NextUpRepo           *catalog.NextUpRepository
	AudiobookNextRepo    *catalog.AudiobookNextRepository

	// TrendingSnapshots reads the persisted external-trending snapshots that
	// back the trending_discover section. Nil renders that section empty.
	// Snapshots are produced out-of-band by TrendingRefresher, so the read path
	// never calls the upstream provider.
	TrendingSnapshots trendingSnapshotGetter

	// WatchlistPromoter moves the profile's entries for titles the library
	// now has onto the library watchlist before the watchlist section reads
	// it. Nil skips promotion.
	WatchlistPromoter catalog.WatchlistPromoter

	// RequestedTitles lists the requested titles the request rows show. Nil
	// renders those rows empty.
	RequestedTitles RequestedTitlesReader

	// AdminDefaults supplies the administrator's defaults for the Next Up
	// settings when a request carries no resolved access scope (the node's
	// shared *config.AdminDefaults). Nil uses the contract defaults.
	AdminDefaults settingsresolve.ServerSettings

	// CollectionOwners limits a row of another profile's shared personal
	// collection to its owner's access. Without it such a row fails.
	CollectionOwners catalog.PersonalCollectionAccess

	// CollectionCards builds the cards of a row of collections. Nil shows
	// such rows empty.
	CollectionCards CollectionCardSource

	// RatingSources tells which optional ratings clients are shown, so a row
	// skips a default or own sort by a hidden one. Nil shows only IMDb and TMDB.
	RatingSources *ratingsources.Policy

	candidateCacheMu sync.Mutex
	candidateCache   *editorialCandidateCache
	candidateGroup   singleflight.Group

	// SeasonalLists reads the stored MDBList lists behind seasonal rows. Nil
	// renders seasonal rows empty.
	SeasonalLists seasonalListGetter
	// SeasonalResolver matches seasonal list entries to library titles.
	SeasonalResolver externalIDResolver
	// SeasonalNeighbors fills a seasonal row from the library's closest
	// matches by recommendation embedding. Nil shows list titles only.
	SeasonalNeighbors seasonalNeighborFinder

	// Clock returns the current time. Defaults to recipes.RealClock{}.
	// Clock controls time-based seasonal and editorial resolution.
	Clock recipes.Clock
}

// NewFetcher creates a new section Fetcher.
func NewFetcher(pool *pgxpool.Pool) *Fetcher {
	return &Fetcher{
		pool:                pool,
		progressFilter:      catalog.NewContinueWatchingProgressFilter(pool),
		watchlistVisibility: catalog.NewWatchlistVisibilityFromRepos(catalog.NewItemRepository(pool), catalog.NewEpisodeRepository(pool)),
		SeasonalResolver:    catalog.NewItemRepository(pool),
		Clock:               recipes.RealClock{},
	}
}

// ResolvePlayableTargets resolves profile-aware direct-play targets after
// section cache lookup. The result stays separate from cached MediaItem
// pointers so profile-specific playback state cannot enter the shared cache.
func (f *Fetcher) ResolvePlayableTargets(ctx context.Context, query catalog.PlayableTargetQuery) (map[string]string, error) {
	if f == nil {
		return map[string]string{}, nil
	}
	return catalog.NewPlayableTargetResolver(f.pool).Resolve(ctx, query)
}

type editorialCandidateLoader func(context.Context, string, *int, []int, catalog.AccessFilter) ([]string, error)

type editorialCandidateCache struct {
	maxEntries int
	now        func() time.Time

	mu      sync.Mutex
	entries map[string]editorialCandidateCacheEntry
	expiry  *time.Timer
	gen     uint64
}

type editorialCandidateCacheEntry struct {
	candidates    []string
	expiresAt     time.Time
	lastUsed      time.Time
	wallExpiresAt time.Time
}

func newEditorialCandidateCache() *editorialCandidateCache {
	return newEditorialCandidateCacheWithMaxEntries(editorialCandidateCacheMaxEntries)
}

func newEditorialCandidateCacheWithMaxEntries(maxEntries int) *editorialCandidateCache {
	return &editorialCandidateCache{
		maxEntries: maxEntries,
		now:        time.Now,
		entries:    make(map[string]editorialCandidateCacheEntry),
	}
}

func (c *editorialCandidateCache) stopExpiryLocked() {
	if c.expiry != nil {
		c.expiry.Stop()
		c.expiry = nil
		c.gen++
	}
}

func (c *editorialCandidateCache) sweepExpiredLocked(now time.Time) {
	for k, e := range c.entries {
		if !now.Before(e.expiresAt) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) == 0 {
		c.entries = make(map[string]editorialCandidateCacheEntry)
		c.stopExpiryLocked()
	}
}

func (c *editorialCandidateCache) expire(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen || c.expiry == nil {
		return
	}
	wallNow := c.now()
	var next time.Duration
	for k, e := range c.entries {
		left := e.wallExpiresAt.Sub(wallNow)
		if left <= 0 {
			delete(c.entries, k)
			continue
		}
		if next == 0 || left < next {
			next = left
		}
	}
	if len(c.entries) == 0 {
		c.entries = make(map[string]editorialCandidateCacheEntry)
		c.expiry = nil
		return
	}
	c.expiry.Reset(next)
}

func (c *editorialCandidateCache) get(key string, now time.Time) ([]string, bool) {
	if c == nil {
		return nil, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expiresAt) {
		c.sweepExpiredLocked(now)
		return nil, false
	}
	entry.lastUsed = c.now()
	c.entries[key] = entry
	return append([]string(nil), entry.candidates...), true
}

func (c *editorialCandidateCache) set(key string, candidates []string, now time.Time, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepExpiredLocked(now)
	if c.maxEntries > 0 && len(c.entries) >= c.maxEntries {
		if _, exists := c.entries[key]; !exists {
			oldestKey := ""
			var oldestTime time.Time
			for k, e := range c.entries {
				if oldestKey == "" || e.lastUsed.Before(oldestTime) {
					oldestKey, oldestTime = k, e.lastUsed
				}
			}
			if oldestKey != "" {
				delete(c.entries, oldestKey)
			}
		}
	}
	wallNow := c.now()
	c.entries[key] = editorialCandidateCacheEntry{
		candidates:    append([]string(nil), candidates...),
		expiresAt:     now.Add(ttl),
		lastUsed:      wallNow,
		wallExpiresAt: wallNow.Add(ttl),
	}
	if c.expiry == nil {
		gen := c.gen
		c.expiry = time.AfterFunc(ttl, func() { c.expire(gen) })
	}
}

func (f *Fetcher) ensureEditorialCandidateCache() *editorialCandidateCache {
	f.candidateCacheMu.Lock()
	defer f.candidateCacheMu.Unlock()
	if f.candidateCache == nil {
		f.candidateCache = newEditorialCandidateCache()
	}
	return f.candidateCache
}

func (f *Fetcher) now() time.Time {
	if f != nil && f.Clock != nil {
		return f.Clock.Now()
	}
	return time.Now()
}

func (f *Fetcher) cachedEditorialCandidates(ctx context.Context, subjectType string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, ttl time.Duration, loader editorialCandidateLoader) ([]string, error) {
	if ttl <= 0 {
		return loader(ctx, subjectType, libraryID, libraryIDs, filter)
	}

	cache := f.ensureEditorialCandidateCache()
	key := editorialCandidateCacheKey(subjectType, libraryID, libraryIDs, filter)
	now := f.now()
	if candidates, ok := cache.get(key, now); ok {
		return candidates, nil
	}

	// A caller whose context is already done starts no detached load.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Every request for this scope shares the load, so it runs detached from
	// the one that started it, as blockingResolvedListRebuild does. Each
	// caller still stops waiting when its own context ends.
	flight := f.candidateGroup.DoChan(key, func() (value any, err error) {
		defer func() {
			// The load runs on its own goroutine, out of reach of the
			// request's panic recovery.
			if rec := recover(); rec != nil {
				slog.ErrorContext(ctx, "editorial candidate load panicked", "component", "sections", "subject_type", subjectType,
					"panic", logredact.SanitizeText(fmt.Sprint(rec)), "stack", string(debug.Stack()))
				err = errors.New("editorial candidate load panicked")
			}
		}()
		now := f.now()
		if candidates, ok := cache.get(key, now); ok {
			return candidates, nil
		}
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resolvedListBuildTimeout)
		defer cancel()
		candidates, err := loader(loadCtx, subjectType, libraryID, libraryIDs, filter)
		if err != nil {
			return nil, err
		}
		// An empty set is not cached: it usually means the metadata a row
		// needs (such as TMDB vote counts) has not arrived yet, and a refresh
		// does not invalidate this cache.
		if len(candidates) > 0 {
			cache.set(key, candidates, now, ttl)
		}
		return append([]string(nil), candidates...), nil
	})
	var outcome singleflight.Result
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case outcome = <-flight:
	}
	if outcome.Err != nil {
		return nil, outcome.Err
	}
	candidates, _ := outcome.Val.([]string)
	return append([]string(nil), candidates...), nil
}

func editorialCandidateCacheKey(subjectType string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) string {
	var b strings.Builder
	b.WriteString("subject=")
	b.WriteString(strings.ToLower(strings.TrimSpace(subjectType)))

	b.WriteString("|library=")
	if libraryID == nil {
		b.WriteString("all")
	} else {
		b.WriteString(strconv.Itoa(*libraryID))
	}

	b.WriteString("|libraries=")
	writeOptionalSortedInts(&b, libraryIDs)

	// Serialize the full access scope through the shared catalog helper. The
	// candidate loaders push rating AND excluded media types (via
	// ApplySectionAccessFilter) into their SQL, so the key must capture every
	// boundary; the shared helper guarantees it stays in sync with the other
	// access-scoped caches when AccessFilter grows.
	filter.WriteAccessScopeCacheKey(&b)
	return b.String()
}

func writeOptionalSortedInts(b *strings.Builder, values []int) {
	if values == nil {
		b.WriteString("<nil>")
		return
	}
	if len(values) == 0 {
		b.WriteString("<empty>")
		return
	}
	writeSortedInts(b, values)
}

func writeSortedInts(b *strings.Builder, values []int) {
	if len(values) == 0 {
		return
	}
	sorted := append([]int(nil), values...)
	sort.Ints(sorted)
	for i, value := range sorted {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(value))
	}
}

// FetchOne runs one section query and returns it with items. Continue
// Watching and its Next Up read the profile's dropped series once between
// them, or once for the whole request when the caller installed
// catalog.WithDroppedSeriesMemo.
func (f *Fetcher) FetchOne(ctx context.Context, resolved ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) (SectionWithItems, error) {
	ctx = catalog.WithDroppedSeriesMemo(ctx)
	result, err := f.fetchOne(ctx, resolved, libraryID, libraryIDs, userID, profileID, filter)
	keepTitleKeyForOwnTitle(resolved, &result)
	return result, err
}

func (f *Fetcher) fetchOne(ctx context.Context, resolved ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) (SectionWithItems, error) {
	start := time.Now()
	var result SectionWithItems
	var err error
	defer func() {
		f.logSlowSectionFetch(resolved, libraryID, libraryIDs, result, time.Since(start), err)
	}()

	if f.RecommendationReader != nil {
		switch resolved.SectionType {
		case SectionBecauseYouWatched:
			result, err = f.fetchBecauseWatchedWithTitle(ctx, resolved, libraryID, libraryIDs, userID, profileID, filter, f.RecommendationReader)
			return result, err
		case SectionRecommendedForYou, SectionTasteMatch:
			result, err = f.fetchRecommendationRowWithTitle(ctx, resolved, libraryID, libraryIDs, userID, profileID, filter, f.RecommendationReader)
			return result, err
		}
	}
	if HoldsCollections(resolved.SectionType) {
		result, err = f.fetchCollectionPosters(ctx, resolved, libraryID, userID, profileID, filter)
		return result, err
	}
	if resolved.SectionType == SectionContinueWatching {
		result, err = f.fetchContinueWatchingSection(ctx, resolved, libraryID, libraryIDs, userID, profileID, filter)
		return result, err
	}
	if resolved.SectionType == SectionNextUp {
		result, err = f.fetchNextUpSection(ctx, resolved, libraryID, libraryIDs, userID, profileID, filter)
		return result, err
	}
	if resolved.SectionType == SectionNextInSeries {
		result, err = f.fetchNextInSeriesSection(ctx, resolved, libraryID, libraryIDs, userID, profileID, filter)
		return result, err
	}
	if resolved.SectionType == SectionEditorialSpotlight || resolved.SectionType == SectionGenreRoulette {
		var items []*models.MediaItem
		var total int
		var title string
		if resolved.SectionType == SectionEditorialSpotlight {
			items, total, title, err = f.fetchEditorialSpotlightWithTitle(ctx, resolved, libraryID, libraryIDs, filter)
		} else {
			items, total, title, err = f.fetchGenreRouletteWithTitle(ctx, resolved, libraryID, libraryIDs, filter)
		}
		if err == nil {
			items, total = f.withoutNotInterested(ctx, resolved, userID, profileID, items, total)
		}
		if err != nil {
			return SectionWithItems{}, err
		}
		if title != "" {
			resolved.Title = title
		}
		result = SectionWithItems{
			ResolvedSection: resolved,
			Items:           items,
			TotalCount:      total,
		}
		return result, nil
	}

	var items []*models.MediaItem
	var total int
	var key string
	shared := false
	if f.isCacheableSectionType(resolved) {
		// User-agnostic rows share one process-global entry per access scope.
		// getOrRefreshChecked returns a defensive slice copy, so reordering or
		// truncating result.Items below (or in a caller) cannot corrupt the
		// cached entry; the pointed-to *MediaItem must not be mutated in place
		// (see cloneMediaItems). The per-user overlay still runs fresh in
		// buildSectionsResponse.
		key, shared, err = f.resolvedListKey(ctx, resolved, libraryID, libraryIDs, filter)
		if err != nil {
			return SectionWithItems{}, err
		}
	}
	if shared {
		// A shared entry is built without the viewer, so nothing read from
		// one profile's state (a collection that turned hide_watched on after
		// the key was read) can reach another profile through the cache.
		// Some row queries take their library list separately from the filter.
		// Use the same scope for the membership check and the rebuild.
		libraryIDs = effectiveFetchLibraryIDs(libraryIDs, filter)
		items, total, err = getOrRefreshChecked(ctx, key, f.now(), resolvedListEmptyTTL(resolved.SectionType), resolvedListStaleBound(resolved.SectionType, filter), func(loadCtx context.Context) ([]*models.MediaItem, int, error) {
			return f.fetchSection(loadCtx, resolved, libraryID, libraryIDs, 0, "", filter)
		}, f.staleListLibraryAccessCheck(resolved, libraryID, libraryIDs, filter))
	} else {
		items, total, err = f.fetchSection(ctx, resolved, libraryID, libraryIDs, userID, profileID, filter)
	}
	if err == nil && HidesNotInterested(resolved.SectionType) {
		// Marks are per profile, so they leave the row after the shared cache.
		items, total = f.withoutNotInterested(ctx, resolved, userID, profileID, items, total)
	}
	if err != nil {
		return SectionWithItems{}, err
	}

	// A seasonal row takes the in-season title of what it shows (a custom
	// title, else the vibe's). Done here rather than inside
	// fetchSeasonalThemed so the section's stored Title stays the fallback for
	// callers that bypass SectionWithItems construction.
	if resolved.SectionType == SectionSeasonalThemed && len(items) > 0 {
		if pick, ok := f.activeSeasonalPick(resolved.Config); ok && pick.Title != "" {
			resolved.Title, resolved.TitleKey, resolved.TitleArgs = pick.Title, pick.TitleKey, nil
		}
	}

	result = SectionWithItems{
		ResolvedSection: resolved,
		Items:           items,
		TotalCount:      total,
	}
	return result, nil
}

func (f *Fetcher) logSlowSectionFetch(resolved ResolvedSection, libraryID *int, libraryIDs []int, result SectionWithItems, duration time.Duration, err error) {
	if duration < slowSectionFetchThreshold {
		return
	}
	attrs := []any{
		"section_id", resolved.ID,
		"type", resolved.SectionType,
		"title", resolved.Title,
		"item_count", len(result.Items),
		"total_count", result.TotalCount,
		"duration_ms", duration.Milliseconds(),
	}
	if libraryID != nil {
		attrs = append(attrs, "library_id", *libraryID)
	}
	if libraryIDs != nil {
		attrs = append(attrs, "library_ids", append([]int(nil), libraryIDs...))
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	slog.Warn("slow section fetch", attrs...)
}

// activeSeasonalPick returns what a seasonal row with this config shows now.
func (f *Fetcher) activeSeasonalPick(config json.RawMessage) (recipes.SeasonalPick, bool) {
	var p recipes.SeasonalThemedParams
	if len(config) > 0 && json.Unmarshal(config, &p) != nil {
		return recipes.SeasonalPick{}, false
	}
	return recipes.ActiveSeasonalPick(p, f.now())
}

func (f *Fetcher) fetchContinueWatchingSection(ctx context.Context, resolved ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) (SectionWithItems, error) {
	if f.StoreProvider == nil || userID <= 0 || profileID == "" {
		return SectionWithItems{
			ResolvedSection: resolved,
			Items:           []*models.MediaItem{},
			TotalCount:      0,
			ItemMeta:        map[string]SectionItemMeta{},
		}, nil
	}

	store, err := f.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return SectionWithItems{}, fmt.Errorf("getting user store: %w", err)
	}

	limit := resolved.ItemLimit
	if limit <= 0 {
		limit = 20
	}
	scope := continueProgressScope{kind: ContinueTypeFromConfig(resolved.Config), itemTypes: resolved.ResumeItemTypes}

	cfgFilters := ParseConfigFilters(resolved.Config)
	configLibraryIDs := cfgFilters.LibraryIDs()

	effectiveLibID := libraryID
	effectiveLibraryIDs := libraryIDs
	if effectiveLibID == nil && len(configLibraryIDs) > 0 {
		effectiveLibraryIDs = configLibraryIDs
	}

	dismissals := f.listContinueWatchingDismissals(ctx, store, profileID)
	orderedItems := make([]*models.MediaItem, 0, limit)
	itemMeta := make(map[string]SectionItemMeta)

	// One completed-history walk shared by every in-progress page below. The
	// pages ask for progressively older cutoffs, so the walks nest; the cache
	// reads each completed row once for the whole request instead of once per
	// page.
	completedCache := catalog.NewCompletedProgressCache()

	// Ebook resume points live in ebook_reader_progress rather than the
	// watch-progress store, so reading sections pull from that table and skip
	// the next-up handling below. In-progress chapters of one manga collapse
	// to one card while paging, as episodes do.
	if scope.kind == ContinueTypeReading {
		orderedItems, err = f.collectContinueProgressItems(ctx, store, profileID, dismissals, catalog.DroppedSeriesSet{}, scope, effectiveLibID, effectiveLibraryIDs, filter, limit, true, orderedItems, itemMeta, completedCache,
			func(pageLimit, offset int) ([]userstore.WatchProgress, error) {
				entries, err := f.listEbookContinueWatchingProgress(ctx, userID, profileID, pageLimit, offset)
				if err != nil {
					return nil, fmt.Errorf("listing ebook reader progress: %w", err)
				}
				return entries, nil
			})
		if err != nil {
			return SectionWithItems{}, err
		}
		return SectionWithItems{
			ResolvedSection: resolved,
			Items:           orderedItems,
			TotalCount:      len(orderedItems),
			ItemMeta:        itemMeta,
		}, nil
	}

	combined := ContinueTypeAllowsNextUp(scope.kind) && !resolved.SuppressNextUp &&
		NextUpMode(ctx, store, f.AdminDefaults, profileID) == NextUpModeCombined

	// Home rows show one card per series, separate or combined with next up.
	// Callers that suppress next up want every resume point instead.
	collapseSeries := !resolved.SuppressNextUp
	// Only an episode belongs to a dropped series, so a row that never shows
	// episodes (Continue Listening) skips reading the drops.
	var dropped catalog.DroppedSeriesSet
	if scope.matches("episode") {
		dropped = f.activeDroppedSeries(ctx, userID, profileID)
	}
	orderedItems, err = f.collectContinueProgressItems(ctx, store, profileID, dismissals, dropped, scope, effectiveLibID, effectiveLibraryIDs, filter, limit, collapseSeries, orderedItems, itemMeta, completedCache,
		func(pageLimit, offset int) ([]userstore.WatchProgress, error) {
			entries, err := store.ListProgress(ctx, profileID, "in_progress", pageLimit, offset)
			if err != nil {
				return nil, fmt.Errorf("listing progress: %w", err)
			}
			return entries, nil
		})
	if err != nil {
		return SectionWithItems{}, err
	}

	// Combined mode merges next-up cards into the row and keeps the newest
	// limit cards of the two. A next-up card normally sorts by when its
	// previous episode was completed, so once the in-progress cards fill the
	// row the lookup only needs series completed since the oldest of them.
	// With new releases first, a series finished before all of them still
	// leads the row when its next episode was just released, so the lookup is
	// not bounded.
	if combined {
		newReleasesFirst := NextUpNewReleasesFirst(ctx, store, f.AdminDefaults, profileID)
		var since *time.Time
		if !newReleasesFirst {
			since = continueNextUpCutoff(orderedItems, itemMeta, limit)
		}
		nextUpItems, nextUpMeta, nextUpErr := f.fetchNextUpItems(ctx, userID, profileID, effectiveLibID, effectiveLibraryIDs, filter, limit, since, newReleasesFirst)
		if nextUpErr != nil {
			slog.ErrorContext(ctx, "fetching next-up items", "component", "sections", "error", nextUpErr)
		} else {
			orderedItems = append(orderedItems, nextUpItems...)
			maps.Copy(itemMeta, nextUpMeta)
		}
		orderedItems = collapseContinueWatchingSeriesCandidates(orderedItems, itemMeta)
		sort.SliceStable(orderedItems, func(i, j int) bool {
			left := itemMeta[orderedItems[i].ContentID].SortTimestamp
			right := itemMeta[orderedItems[j].ContentID].SortTimestamp
			return left.After(right)
		})
		if len(orderedItems) > limit {
			orderedItems = orderedItems[:limit]
		}
	}

	if orderedItems == nil {
		orderedItems = []*models.MediaItem{}
	}

	return SectionWithItems{
		ResolvedSection: resolved,
		Items:           orderedItems,
		TotalCount:      len(orderedItems),
		ItemMeta:        itemMeta,
	}, nil
}

type continueProgressScope struct {
	kind      ContinueType
	itemTypes map[string]bool
}

func (s continueProgressScope) matches(itemType string) bool {
	return ContinueTypeMatchesItem(s.kind, itemType) && (len(s.itemTypes) == 0 || s.itemTypes[itemType])
}

// collectContinueProgressItems pages through in-progress entries from
// listPage, drops dismissed entries and episodes of dropped series, resolves
// the remainder to media items,
// and appends them to orderedItems until limit is reached, the source is
// exhausted, or continueProgressMaxScanned entries have been scanned. Paging
// past the requested limit matters because dismissal filtering and
// library/access scoping happen after the source query: trimming at the
// source LIMIT would under-fill the section whenever dismissals exist. With
// collapseSeries, a series' in-progress episodes count as one card.
func (f *Fetcher) collectContinueProgressItems(
	ctx context.Context,
	store userstore.UserStore,
	profileID string,
	dismissals catalog.HomeDismissalIndex,
	dropped catalog.DroppedSeriesSet,
	scope continueProgressScope,
	libraryID *int,
	libraryIDs []int,
	filter catalog.AccessFilter,
	limit int,
	collapseSeries bool,
	orderedItems []*models.MediaItem,
	itemMeta map[string]SectionItemMeta,
	completedCache *catalog.CompletedProgressCache,
	listPage func(pageLimit, offset int) ([]userstore.WatchProgress, error),
) ([]*models.MediaItem, error) {
	// LIMIT/OFFSET pages over a live, updated_at-ordered source: a progress
	// write between page fetches shifts rows across page boundaries, so the
	// same content_id can be returned on two consecutive pages. Track what has
	// already been appended so a card never appears twice in one section.
	seen := make(map[string]struct{}, limit)
	for _, item := range orderedItems {
		seen[item.ContentID] = struct{}{}
	}
	for offset := 0; len(orderedItems) < limit && offset < continueProgressMaxScanned; offset += continueProgressPageSize {
		pageLimit := continueProgressPageSize
		if remaining := continueProgressMaxScanned - offset; remaining < pageLimit {
			pageLimit = remaining
		}
		progressEntries, err := listPage(pageLimit, offset)
		if err != nil {
			return nil, err
		}
		if len(progressEntries) == 0 {
			break
		}
		rawProgressCount := len(progressEntries)
		progressEntries = dismissals.FilterProgress(progressEntries)
		if filtered, err := dropped.FilterProgress(ctx, progressEntries); err != nil {
			slog.ErrorContext(ctx, "filtering dropped series from continue watching", "component", "sections", "profile_id", profileID, "error", err)
		} else {
			progressEntries = filtered
		}

		pageItems, pageMeta, err := f.fetchContinueProgressItems(ctx, store, profileID, progressEntries, scope, libraryID, libraryIDs, filter, completedCache)
		if err != nil {
			return nil, err
		}
		maps.Copy(itemMeta, pageMeta)
		if scope.kind == ContinueTypeReading {
			// Manga chapters are ebooks; link each to its series so the
			// collapse below groups them like a series' episodes.
			f.applyMangaChapterSeriesMeta(ctx, pageItems, itemMeta)
		}
		orderedItems = appendContinuePage(orderedItems, pageItems, itemMeta, seen, limit, collapseSeries)
		if rawProgressCount < pageLimit {
			break
		}
	}
	return orderedItems, nil
}

// appendContinuePage appends one page of cards to orderedItems, skipping
// content IDs already recorded in seen and recording every appended ID, then
// with collapseSeries keeps one card per series, and trims the row to limit.
// Pages come from a live LIMIT/OFFSET scan, so without the seen guard an item
// shifted across a page boundary by a concurrent progress write would surface
// twice in the same section. The whole page goes in before the trim because
// collapsing can shrink the row: trimming first would drop this page's later
// cards while the next page's older ones took their places.
func appendContinuePage(orderedItems, pageItems []*models.MediaItem, meta map[string]SectionItemMeta, seen map[string]struct{}, limit int, collapseSeries bool) []*models.MediaItem {
	for _, item := range pageItems {
		if _, dup := seen[item.ContentID]; dup {
			continue
		}
		seen[item.ContentID] = struct{}{}
		orderedItems = append(orderedItems, item)
	}
	if collapseSeries {
		orderedItems = collapseContinueWatchingSeriesCandidates(orderedItems, meta)
	}
	if len(orderedItems) > limit {
		orderedItems = orderedItems[:limit]
	}
	return orderedItems
}

// continueNextUpCutoff bounds the next-up lookup of a combined row. When the
// in-progress cards fill the row on their own, a next-up card older than all
// of them sorts below limit cards and cannot make the row, so the lookup only
// needs series completed at or after the oldest in-progress card. Nil when
// the row is not full or a card has no timestamp to sort by.
func continueNextUpCutoff(items []*models.MediaItem, meta map[string]SectionItemMeta, limit int) *time.Time {
	if len(items) < limit {
		return nil
	}
	var oldest time.Time
	for i, item := range items {
		ts := meta[item.ContentID].SortTimestamp
		if ts.IsZero() {
			return nil
		}
		if i == 0 || ts.Before(oldest) {
			oldest = ts
		}
	}
	return &oldest
}

// ebookContinueWatchingProgressQuery lists in-progress ebook resume points for
// Continue Reading. Like the video path (pgstore ListProgress "in_progress"),
// rows the user hid via user_history_hidden_items are excluded while reading
// activity after hidden_before counts again.
var ebookContinueWatchingProgressQuery = fmt.Sprintf(`
	SELECT content_id, progress::double precision, updated_at
	FROM ebook_reader_progress
	WHERE user_id = $1
		AND profile_id = $2
		AND progress > 0
		AND progress < %s
		AND NOT EXISTS (
			SELECT 1
			FROM user_history_hidden_items hhi
			WHERE hhi.user_id = ebook_reader_progress.user_id
				AND hhi.profile_id = ebook_reader_progress.profile_id
				AND hhi.media_item_id = ebook_reader_progress.content_id
				AND ebook_reader_progress.updated_at <= hhi.hidden_before
		)
	ORDER BY updated_at DESC, content_id ASC
	LIMIT $3 OFFSET $4
`, catalog.EbookFinishedProgressThresholdSQL)

func (f *Fetcher) listEbookContinueWatchingProgress(ctx context.Context, userID int, profileID string, limit, offset int) ([]userstore.WatchProgress, error) {
	if f.pool == nil || userID <= 0 || profileID == "" || limit <= 0 {
		return nil, nil
	}

	rows, err := f.pool.Query(ctx, ebookContinueWatchingProgressQuery, userID, profileID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := make([]userstore.WatchProgress, 0)
	for rows.Next() {
		var contentID string
		var progress float64
		var updatedAt time.Time
		if err := rows.Scan(&contentID, &progress, &updatedAt); err != nil {
			return nil, err
		}
		entries = append(entries, userstore.WatchProgress{
			MediaItemID:     contentID,
			PositionSeconds: progress,
			DurationSeconds: 1,
			UpdatedAt:       updatedAt.UTC().Format(time.RFC3339),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

const (
	continueProgressPageSize   = 100
	continueProgressMaxScanned = 1000
)

func (f *Fetcher) fetchContinueProgressItems(ctx context.Context, store userstore.UserStore, profileID string, entries []userstore.WatchProgress, scope continueProgressScope, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, completedCache *catalog.CompletedProgressCache) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	if len(entries) == 0 {
		return nil, map[string]SectionItemMeta{}, nil
	}

	contentIDs := make([]string, 0, len(entries))
	for _, entry := range entries {
		contentIDs = append(contentIDs, entry.MediaItemID)
	}

	mediaItems, err := f.fetchItemsByContentIDs(ctx, contentIDs, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, nil, err
	}

	episodeItems, episodeMeta, err := f.fetchPresentEpisodeTargets(ctx, contentIDs, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, nil, err
	}

	itemByID := make(map[string]*models.MediaItem, len(mediaItems)+len(episodeItems))
	for _, item := range mediaItems {
		itemByID[item.ContentID] = item
	}
	for _, item := range episodeItems {
		itemByID[item.ContentID] = item
	}

	matchingEntries := make([]userstore.WatchProgress, 0, len(entries))
	hasEpisodeEntries := false
	for _, entry := range entries {
		item, ok := itemByID[entry.MediaItemID]
		if !ok || !scope.matches(item.Type) {
			continue
		}
		if item.Type == "episode" {
			hasEpisodeEntries = true
		}
		matchingEntries = append(matchingEntries, entry)
	}
	if ContinueTypeAllowsNextUp(scope.kind) && hasEpisodeEntries {
		supersededEpisodeProgress, err := f.progressFilter.SupersededEpisodeProgressIDsCached(ctx, store, profileID, matchingEntries, completedCache)
		if err != nil {
			return nil, nil, err
		}
		matchingEntries = catalog.FilterSupersededProgress(matchingEntries, supersededEpisodeProgress)
	}

	itemMeta := make(map[string]SectionItemMeta, len(matchingEntries))
	orderedItems := make([]*models.MediaItem, 0, len(matchingEntries))
	for _, entry := range matchingEntries {
		item, ok := itemByID[entry.MediaItemID]
		if !ok {
			continue
		}
		meta := episodeMeta[entry.MediaItemID]
		position := entry.PositionSeconds
		duration := entry.DurationSeconds
		meta.PositionSeconds = &position
		meta.DurationSeconds = &duration
		meta.LastFileID, meta.FilePositionSeconds = entry.LastFileID, entry.FilePositionSeconds
		progressUpdatedAt := entry.UpdatedAt
		meta.ProgressUpdatedAt = &progressUpdatedAt
		meta.ItemSource = "in_progress"
		if updatedAt, parseErr := time.Parse(time.RFC3339, entry.UpdatedAt); parseErr == nil {
			meta.SortTimestamp = updatedAt
		}
		itemMeta[entry.MediaItemID] = meta
		orderedItems = append(orderedItems, item)
	}

	return orderedItems, itemMeta, nil
}

func (f *Fetcher) fetchNextUpSection(ctx context.Context, resolved ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) (SectionWithItems, error) {
	emptyResult := SectionWithItems{
		ResolvedSection: resolved,
		Items:           []*models.MediaItem{},
		TotalCount:      0,
		ItemMeta:        map[string]SectionItemMeta{},
	}

	if f.StoreProvider == nil || userID <= 0 || profileID == "" {
		return emptyResult, nil
	}

	store, err := f.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return SectionWithItems{}, fmt.Errorf("getting user store: %w", err)
	}

	// Only resolve if the profile's preference is "separate"
	if NextUpMode(ctx, store, f.AdminDefaults, profileID) != NextUpModeSeparate {
		return emptyResult, nil
	}

	limit := resolved.ItemLimit
	if limit <= 0 {
		limit = 20
	}

	items, meta, err := f.fetchNextUpItems(ctx, userID, profileID, libraryID, libraryIDs, filter, limit, nil, NextUpNewReleasesFirst(ctx, store, f.AdminDefaults, profileID))
	if err != nil {
		return SectionWithItems{}, err
	}
	if items == nil {
		items = []*models.MediaItem{}
	}
	if meta == nil {
		meta = map[string]SectionItemMeta{}
	}

	return SectionWithItems{
		ResolvedSection: resolved,
		Items:           items,
		TotalCount:      len(items),
		ItemMeta:        meta,
	}, nil
}

// FetchNextUpItems returns the next unwatched episode per series for the given user profile.
// It delegates to NextUpRepository for the optimized LATERAL JOIN query, then resolves
// the full MediaItem objects via fetchEpisodeTargetsByContentIDs.
// The order follows the profile's ui.next_up_new_releases_first.
func (f *Fetcher) FetchNextUpItems(ctx context.Context, userID int, profileID string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, limit int) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	if f.NextUpRepo == nil || f.StoreProvider == nil {
		return nil, nil, nil
	}
	store, err := f.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, nil, fmt.Errorf("getting user store: %w", err)
	}
	return f.fetchNextUpItems(ctx, userID, profileID, libraryID, libraryIDs, filter, limit, nil, NextUpNewReleasesFirst(ctx, store, f.AdminDefaults, profileID))
}

// fetchNextUpItems is FetchNextUpItems with the profile's new-releases-first
// preference already resolved, limited when since is set to series whose
// newest completed episode is at or after since.
func (f *Fetcher) fetchNextUpItems(ctx context.Context, userID int, profileID string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, limit int, since *time.Time, newReleasesFirst bool) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	if f.NextUpRepo == nil {
		return nil, nil, nil
	}

	results, err := f.NextUpRepo.ListNextUp(ctx, catalog.NextUpQuery{
		UserID:        userID,
		ProfileID:     profileID,
		LibraryID:     libraryID,
		LibraryIDs:    libraryIDs,
		AccessFilter:  filter,
		Limit:         limit,
		DateCutoff:    since,
		RankByRelease: newReleasesFirst,
		// Excluded in the query, not afterwards, so dismissals never leave
		// the row short while more series are eligible.
		ExcludeEpisodeIDs: f.nextUpDismissedEpisodeIDs(ctx, userID, profileID),
	})
	if err != nil {
		return nil, nil, err
	}
	if len(results) == 0 {
		return nil, nil, nil
	}

	contentIDs := make([]string, len(results))
	resultByID := make(map[string]catalog.NextUpResult, len(results))
	for i, res := range results {
		contentIDs[i] = res.ContentID
		resultByID[res.ContentID] = res
	}

	episodeItems, episodeMeta, err := f.fetchEpisodeTargetsByContentIDs(ctx, contentIDs, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching episode targets for next-up: %w", err)
	}

	itemByID := make(map[string]*models.MediaItem, len(episodeItems))
	for _, item := range episodeItems {
		itemByID[item.ContentID] = item
	}

	meta := make(map[string]SectionItemMeta, len(results))
	orderedItems := make([]*models.MediaItem, 0, len(results))
	for _, res := range results {
		m, ok := episodeMeta[res.ContentID]
		if !ok {
			continue
		}
		m.ItemSource = "next_up"
		m.SortTimestamp = res.ActivityAt
		meta[res.ContentID] = m

		item, ok := itemByID[res.ContentID]
		if !ok {
			continue
		}
		orderedItems = append(orderedItems, item)
	}

	return orderedItems, meta, nil
}

// fetchNextInSeriesSection surfaces the next unstarted audiobook per series
// the profile has finished a book of. Candidates come from AudiobookNextRepo
// with library scoping pushed into the SQL — otherwise finished series whose
// next book lives in another library would consume the candidate limit and
// starve a library-scoped section. Content-rating access filtering happens
// while resolving candidate IDs to items, so the candidate query still
// over-fetches to compensate for that post-resolution trim.
func (f *Fetcher) fetchNextInSeriesSection(ctx context.Context, resolved ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) (SectionWithItems, error) {
	emptyResult := SectionWithItems{
		ResolvedSection: resolved,
		Items:           []*models.MediaItem{},
		TotalCount:      0,
		ItemMeta:        map[string]SectionItemMeta{},
	}

	if f.AudiobookNextRepo == nil || userID <= 0 || profileID == "" {
		return emptyResult, nil
	}

	limit := resolved.ItemLimit
	if limit <= 0 {
		limit = 20
	}
	candidateLimit := limit * 3
	if candidateLimit > 100 {
		candidateLimit = 100
	}

	results, err := f.AudiobookNextRepo.ListNextInSeries(ctx, catalog.NextInSeriesQuery{
		UserID:             userID,
		ProfileID:          profileID,
		Limit:              candidateLimit,
		LibraryID:          libraryID,
		LibraryIDs:         effectiveFetchLibraryIDs(libraryIDs, filter),
		DisabledLibraryIDs: filter.DisabledLibraryIDs,
	})
	if err != nil {
		return SectionWithItems{}, err
	}
	if len(results) == 0 {
		return emptyResult, nil
	}

	contentIDs := make([]string, len(results))
	for i, res := range results {
		contentIDs[i] = res.ContentID
	}

	items, err := f.fetchItemsByContentIDs(ctx, contentIDs, libraryID, libraryIDs, filter)
	if err != nil {
		return SectionWithItems{}, fmt.Errorf("fetching next-in-series items: %w", err)
	}

	itemByID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		itemByID[item.ContentID] = item
	}

	meta := make(map[string]SectionItemMeta, len(results))
	ordered := make([]*models.MediaItem, 0, limit)
	for _, res := range results {
		if len(ordered) >= limit {
			break
		}
		item, ok := itemByID[res.ContentID]
		if !ok {
			continue
		}
		m := SectionItemMeta{
			SeriesTitle:   res.SeriesName,
			ItemSource:    "next_in_series",
			SortTimestamp: res.LastFinishedAt,
		}
		if res.SeriesIndex != nil {
			if n := int(*res.SeriesIndex); float64(n) == *res.SeriesIndex {
				m.Badges = append(m.Badges, fmt.Sprintf("Book %d", n))
			}
		}
		meta[res.ContentID] = m
		ordered = append(ordered, item)
	}

	return SectionWithItems{
		ResolvedSection: resolved,
		Items:           ordered,
		TotalCount:      len(ordered),
		ItemMeta:        meta,
	}, nil
}

func collapseContinueWatchingSeriesCandidates(items []*models.MediaItem, meta map[string]SectionItemMeta) []*models.MediaItem {
	selectedBySeries := make(map[string]int)
	result := make([]*models.MediaItem, 0, len(items))

	for _, item := range items {
		if item == nil {
			continue
		}

		itemMeta := meta[item.ContentID]
		if itemMeta.SeriesID == nil || *itemMeta.SeriesID == "" {
			result = append(result, item)
			continue
		}

		seriesID := *itemMeta.SeriesID
		selectedIndex, ok := selectedBySeries[seriesID]
		if !ok {
			selectedBySeries[seriesID] = len(result)
			result = append(result, item)
			continue
		}

		current := result[selectedIndex]
		if continueWatchingCandidatePreferred(itemMeta, meta[current.ContentID]) {
			result[selectedIndex] = item
		}
	}

	return result
}

func continueWatchingCandidatePreferred(candidate, current SectionItemMeta) bool {
	candidateInProgress := candidate.ItemSource == "in_progress"
	currentInProgress := current.ItemSource == "in_progress"
	if candidateInProgress != currentInProgress {
		return candidateInProgress
	}

	if candidateInProgress {
		if !candidate.SortTimestamp.Equal(current.SortTimestamp) {
			return candidate.SortTimestamp.After(current.SortTimestamp)
		}
		return episodeOrdinal(candidate) > episodeOrdinal(current)
	}

	return candidate.SortTimestamp.After(current.SortTimestamp)
}

func episodeOrdinal(meta SectionItemMeta) int {
	season := 0
	if meta.SeasonNumber != nil {
		season = *meta.SeasonNumber
	}
	episode := 0
	if meta.EpisodeNumber != nil {
		episode = *meta.EpisodeNumber
	}
	return season*100000 + episode
}

func (f *Fetcher) listContinueWatchingDismissals(ctx context.Context, store userstore.UserStore, profileID string) catalog.HomeDismissalIndex {
	dismissals, err := store.ListHomeDismissals(ctx, profileID, userstore.HomeSurfaceContinueWatching)
	if err != nil {
		slog.ErrorContext(ctx, "listing continue watching dismissals", "component", "sections", "profile_id", profileID, "error", err)
		return catalog.HomeDismissalIndex{}
	}
	return catalog.NewHomeDismissalIndex(dismissals)
}

// activeDroppedSeries loads the profile's dropped series for filtering
// Continue Watching. A failure leaves the section unfiltered, like dismissals.
func (f *Fetcher) activeDroppedSeries(ctx context.Context, userID int, profileID string) catalog.DroppedSeriesSet {
	dropped, err := f.progressFilter.ActiveDroppedSeries(ctx, userID, profileID)
	if err != nil {
		slog.ErrorContext(ctx, "listing dropped series", "component", "sections", "profile_id", profileID, "error", err)
		return catalog.DroppedSeriesSet{}
	}
	return dropped
}

// FilterDroppedProgress removes in-progress entries whose series the profile
// dropped, for surfaces that list progress outside the sections fetcher.
func (f *Fetcher) FilterDroppedProgress(ctx context.Context, userID int, profileID string, entries []userstore.WatchProgress) ([]userstore.WatchProgress, error) {
	return f.progressFilter.FilterDroppedProgress(ctx, userID, profileID, entries)
}

// nextUpDismissedEpisodeIDs lists the episodes the profile dismissed from
// Home's Next Up, read through the user store so either backend's dismissals
// apply. A failure leaves Next Up unfiltered, like Continue Watching.
func (f *Fetcher) nextUpDismissedEpisodeIDs(ctx context.Context, userID int, profileID string) []string {
	if f.StoreProvider == nil || userID <= 0 || profileID == "" {
		return nil
	}
	store, err := f.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		slog.ErrorContext(ctx, "getting user store for next-up dismissals", "component", "sections", "profile_id", profileID, "error", err)
		return nil
	}
	dismissals, err := store.ListHomeDismissals(ctx, profileID, userstore.HomeSurfaceNextUp)
	if err != nil {
		slog.ErrorContext(ctx, "listing next-up dismissals", "component", "sections", "profile_id", profileID, "error", err)
		return nil
	}
	ids := make([]string, len(dismissals))
	for i, dismissal := range dismissals {
		ids[i] = dismissal.MediaItemID
	}
	return ids
}

// FetchAll runs all section queries in parallel and returns sections with items.
// Sections that need the full watched set share one read. Continue Watching
// and Next Up also share the profile's dropped series.
func (f *Fetcher) FetchAll(ctx context.Context, resolved []ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) []SectionWithItems {
	start := time.Now()
	ctx = WithCollectionCardGate(recommendations.WithSignalMemo(catalog.WithDroppedSeriesMemo(ctx)))
	results := fetchAllWithRunner(ctx, resolved, fetchAllMaxConcurrency, func(ctx context.Context, sec ResolvedSection) (SectionWithItems, error) {
		return f.FetchOne(ctx, sec, libraryID, libraryIDs, userID, profileID, filter)
	})
	duration := time.Since(start)
	if duration >= slowAggregateFetchThreshold {
		attrs := []any{
			"section_count", len(resolved),
			"duration_ms", duration.Milliseconds(),
		}
		if libraryID != nil {
			attrs = append(attrs, "library_id", *libraryID)
		}
		if libraryIDs != nil {
			attrs = append(attrs, "library_ids", append([]int(nil), libraryIDs...))
		}
		slog.WarnContext(ctx, "slow aggregate section fetch", append([]any{"component", "sections"}, attrs...)...)
	}
	return results
}

// LogFetchError records a section that failed to load and is shown empty. A
// row whose server or personal collection was deleted is expected to stay on
// a layout until someone removes it, so it logs at debug instead of error.
// So does a fetch that failed only because the caller went away.
func LogFetchError(ctx context.Context, component string, sec ResolvedSection, err error) {
	if IsMissingCollection(err) {
		slog.DebugContext(ctx, "section collection no longer exists", "component", component, "section_id", sec.ID, "type", sec.SectionType, "error", err)
		return
	}
	slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "fetching section items", "component", component, "section_id", sec.ID, "type", sec.SectionType, "error", err)
}

// IsMissingCollection reports whether a fetch failed only because the
// section's collection no longer exists. Such a section shows an empty row
// rather than failing the read.
func IsMissingCollection(err error) bool {
	return errors.Is(err, catalog.ErrLibraryCollectionNotFound) || errors.Is(err, userstore.ErrCollectionNotFound)
}

type sectionFetchRunner func(context.Context, ResolvedSection) (SectionWithItems, error)

func fetchAllWithRunner(ctx context.Context, resolved []ResolvedSection, maxConcurrency int, runner sectionFetchRunner) []SectionWithItems {
	if maxConcurrency <= 0 {
		maxConcurrency = 1
	}

	results := make([]SectionWithItems, len(resolved))
	sem := make(chan struct{}, maxConcurrency)
	var wg sync.WaitGroup

	for i, sec := range resolved {
		i, sec := i, sec
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			result, err := runSectionFetch(ctx, sec, runner)
			if err != nil {
				LogFetchError(ctx, "sections", sec, err)
				result = SectionWithItems{
					ResolvedSection: sec,
					Items:           []*models.MediaItem{},
				}
			}
			results[i] = result
		}()
	}

	wg.Wait()
	return results
}

// runSectionFetch runs runner for one section of fetchAllWithRunner. It runs
// on its own goroutine, out of reach of the request's panic recovery, so a
// panic becomes the section's error.
func runSectionFetch(ctx context.Context, sec ResolvedSection, runner sectionFetchRunner) (result SectionWithItems, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.ErrorContext(ctx, "section fetch panicked", "component", "sections", "section_id", sec.ID, "type", sec.SectionType,
				"panic", logredact.SanitizeText(fmt.Sprint(rec)), "stack", string(debug.Stack()))
			result, err = SectionWithItems{}, errors.New("section fetch panicked")
		}
	}()
	return runner(ctx, sec)
}

// FetchItemsByContentIDs resolves content IDs to full MediaItem objects,
// applying the provided access filter across libraries.
func (f *Fetcher) FetchItemsByContentIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) ([]*models.MediaItem, error) {
	return f.fetchItemsByContentIDs(ctx, contentIDs, nil, nil, filter)
}

// FetchEpisodesByContentIDs resolves episode content IDs to MediaItem objects
// with their parent series metadata. Returns the items and per-episode metadata
// (series title, season/episode numbers). Non-episode content IDs are silently ignored.
func (f *Fetcher) FetchEpisodesByContentIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	return f.fetchEpisodeTargetsByContentIDs(ctx, contentIDs, nil, nil, filter)
}

// FetchPresentEpisodesByContentIDs resolves Watch Tonight picks only when a
// file serving the episode is still present in a library the viewer can use.
func (f *Fetcher) FetchPresentEpisodesByContentIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	return f.fetchPresentEpisodeTargets(ctx, contentIDs, nil, nil, filter)
}

// userAgnosticSectionFetch is the signature shared by every fetch helper whose
// membership is identical for all profiles with the same access scope: no
// userID, no profileID. The signature is the enforcement mechanism for the
// shared resolved-list cache — a helper cannot start reading per-profile state
// without changing its signature, dropping out of userAgnosticSectionFetcher,
// and forcing an explicit new cacheability decision at compile time.
type userAgnosticSectionFetch func(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error)

// userAgnosticSectionFetcher returns the fetch function for section types whose
// shared item list may be cached across profiles, or nil for every other type.
// It is the single source of truth for that decision: fetchSection dispatches
// through it AND isCacheableSectionType derives cache eligibility from it, so
// the two can never disagree.
//
// Deliberately absent despite having the user-agnostic signature:
//   - SectionRandom — user-agnostic but must reshuffle per request;
//   - SectionEditorialSpotlight — has its own candidate cache + rotation and a
//     dedicated FetchOne branch;
//   - SectionGenre / SectionCustomFilter — fetchFiltered shares the signature,
//     but a user-supplied QueryDefinition can carry personalized rules, so
//     cacheability needs the dynamic IsPersonalized check in
//     isCacheableSectionType (dispatch stays in fetchSection's switch);
//   - SectionCollection — user vs library collections are decided by config,
//     handled dynamically in isCacheableSectionType.
func (f *Fetcher) userAgnosticSectionFetcher(t SectionType) userAgnosticSectionFetch {
	switch t {
	case SectionRecentlyAdded:
		return f.fetchRecentlyAdded
	case SectionRecentlyReleased:
		return f.fetchRecentlyReleased
	case SectionCriticallyAcclaimed:
		return f.fetchCriticallyAcclaimed
	case SectionAwardWinners:
		// fetchAwardWinners derives everything from the section config; adapt
		// it to the shared signature.
		return func(ctx context.Context, s ResolvedSection, _ *int, _ []int, _ catalog.AccessFilter) ([]*models.MediaItem, int, error) {
			return f.fetchAwardWinners(ctx, s)
		}
	case SectionFormatShowcase:
		return f.fetchFormatShowcase
	case SectionSeasonalThemed:
		return f.fetchSeasonalThemed
	case SectionMoodCollection:
		return f.fetchMoodCollection
	case SectionTrendingOnServer:
		return f.fetchTrending
	case SectionNewToLibrary:
		return f.fetchNewToLibrary
	case SectionMostWatched:
		return f.fetchMostWatched
	case SectionTrendingDiscover:
		return f.fetchTrendingDiscover
	case SectionAdminCuratedList:
		return f.fetchAdminCuratedList
	case SectionShortWatches:
		return f.fetchShortWatches
	case SectionAnniversaries:
		return f.fetchAnniversaries
	default:
		return nil
	}
}

func (f *Fetcher) fetchSection(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if fetch := f.userAgnosticSectionFetcher(s.SectionType); fetch != nil {
		return fetch(ctx, s, libraryID, libraryIDs, filter)
	}
	switch s.SectionType {
	case SectionGenre, SectionCustomFilter:
		return f.fetchFiltered(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	case SectionRandom:
		return f.fetchRandom(ctx, s, libraryID, libraryIDs, filter)
	case SectionCollection:
		return f.fetchCollection(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	case SectionRecommendedForYou, SectionBecauseYouWatched, SectionSimilarUsersLiked, SectionTasteMatch:
		return f.fetchRecommendationSection(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	case SectionHiddenGems:
		return f.fetchHiddenGems(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	case SectionForgottenFavorites:
		return f.fetchForgottenFavorites(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	case SectionEditorialSpotlight:
		return f.fetchEditorialSpotlight(ctx, s, libraryID, libraryIDs, filter)
	case SectionGenreRoulette:
		return f.fetchGenreRoulette(ctx, s, libraryID, libraryIDs, filter)
	case SectionReturningShows:
		return f.fetchReturningShows(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	case SectionProfileActivityFeed:
		return f.fetchProfileActivityFeed(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	case SectionWatchlist, SectionFavorites:
		return f.fetchPersonalListSection(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	case SectionRequestedByYou, SectionRecentlyRequested:
		return f.fetchRequestedSection(ctx, s, libraryID, libraryIDs, userID, profileID, filter)
	default:
		return nil, 0, fmt.Errorf("unsupported section type: %s", s.SectionType)
	}
}

func (f *Fetcher) fetchCollection(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	cfg := ParseCollectionConfig(s.Config)

	// User collection path: resolve from the user's personal store.
	if userCollID := strings.TrimSpace(cfg.UserCollectionID); userCollID != "" {
		return f.fetchUserCollection(ctx, s, libraryID, libraryIDs, userID, profileID, filter, userCollID)
	}

	// Library collection path (existing behaviour).
	if f.CollectionRepo == nil {
		return nil, 0, fmt.Errorf("collection sections require a collection repository")
	}

	if strings.TrimSpace(cfg.LibraryCollectionID) == "" {
		return []*models.MediaItem{}, 0, nil
	}

	collection, err := f.CollectionRepo.GetByID(ctx, cfg.LibraryCollectionID)
	if err != nil {
		return nil, 0, fmt.Errorf("loading library collection: %w", err)
	}

	// Library collection rails are shared across profiles (see
	// isCacheableSectionType), so only the creator's user-agnostic default
	// sort applies here — a viewer's personal override is honored on the
	// collection's own browse page. One that hides watched titles is read
	// per profile instead, but still in that default sort.
	queryAccess := collectionRailQueryAccess(filter, libraryID, libraryIDs)
	membership, err := catalog.ResolveLibraryCollectionMembership(collection, queryAccess, catalog.LibraryCollectionRatingSelection(ctx, f.RatingSources, collection))
	if err != nil {
		// The stored query no longer parses or validates, e.g. a legacy
		// per-profile rule. Like jellycompat, list nothing rather than fail
		// every request that shows the row; the collection's page reports it.
		slog.DebugContext(ctx, "library collection query is unusable", "component", "sections",
			"collection_id", collection.ID, "error", err)
		return []*models.MediaItem{}, 0, nil
	}
	// A collection that hides watched titles reads the viewer's watch state,
	// so resolvedListKey keeps its row out of the shared cache.
	viewerAccess := queryAccess
	viewerAccess.UserID, viewerAccess.ProfileID = userID, profileID
	display := catalog.LibraryCollectionDisplayFor(collection, viewerAccess)
	if membership.Live {
		return catalog.PreviewLiveLibraryCollection(ctx, f.pool, membership, viewerAccess, display, s.ItemLimit)
	}

	collectionItems, err := f.CollectionRepo.ListItems(ctx, cfg.LibraryCollectionID)
	if err != nil {
		return nil, 0, fmt.Errorf("listing collection items: %w", err)
	}
	if len(collectionItems) == 0 {
		return []*models.MediaItem{}, 0, nil
	}

	contentIDs := make([]string, 0, len(collectionItems))
	for _, item := range collectionItems {
		contentIDs = append(contentIDs, item.MediaItemID)
	}
	if membership.Sort.Field != "" {
		sortAccess := queryAccess
		if display != "" {
			sortAccess = viewerAccess
		}
		items, total, err := catalog.QueryCollectionItemsBySort(ctx, f.pool, contentIDs, membership.Sort, sortAccess, s.ItemLimit, display)
		if err != nil {
			return nil, 0, err
		}
		return items, total, nil
	}

	// Filter before limiting, as the sorted and live branches do: limiting
	// first let the access filter empty the row when the first members sit
	// in libraries the viewer can't open.
	if display != "" {
		// Only the members the viewer has not watched are read in full.
		contentIDs, err = unwatchedContentIDs(ctx, f.pool, contentIDs, display, viewerAccess)
		if err != nil {
			return nil, 0, err
		}
	}
	items, err := f.fetchItemsInListOrder(ctx, contentIDs, s.ItemLimit, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, 0, err
	}
	// The total of an unsorted rail is the number of cards it shows, not the
	// collection's membership.
	return items, len(items), nil
}

// unwatchedContentIDs keeps, in order, the content IDs display admits for the
// viewer in access.
func unwatchedContentIDs(ctx context.Context, pool *pgxpool.Pool, contentIDs []string, display string, access catalog.AccessFilter) ([]string, error) {
	members := make([]*models.MediaItem, len(contentIDs))
	for i, id := range contentIDs {
		members[i] = &models.MediaItem{ContentID: id}
	}
	kept, err := catalog.FilterCollectionItemsByDisplayQuery(ctx, pool, members, display, access)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(kept))
	for i, item := range kept {
		ids[i] = item.ContentID
	}
	return ids, nil
}

// fetchUserCollection resolves a personal (profile-scoped) user collection.
// For smart collections it delegates to fetchFiltered; for manual ones it
// fetches the stored item list and looks up the media items by content ID.
func (f *Fetcher) fetchUserCollection(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter, collectionID string) ([]*models.MediaItem, int, error) {
	if f.StoreProvider == nil || userID <= 0 || profileID == "" {
		return []*models.MediaItem{}, 0, nil
	}

	store, err := f.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("getting user store for collection: %w", err)
	}

	collection, err := store.GetCollection(ctx, collectionID)
	if err != nil {
		return nil, 0, fmt.Errorf("loading user collection: %w", err)
	}

	// Verify the requesting profile can access this collection.
	if !collection.VisibleTo(profileID) {
		return []*models.MediaItem{}, 0, nil
	}
	// Another profile's collection shows only what its owner can access too.
	filter, err = catalog.PersonalCollectionFilter(ctx, f.CollectionOwners, filter, userID, profileID, collection.CreatorProfileID)
	if err != nil {
		return nil, 0, err
	}

	// Smart / live-query collection: parse the query definition and use the
	// filtered fetch path, mirroring resolveUserCollectionSource in catalog_resolver.
	isSmartType := strings.EqualFold(strings.TrimSpace(collection.CollectionType), "smart")
	if isSmartType {
		var qd catalog.QueryDefinition
		if err := json.Unmarshal([]byte(collection.QueryDefinition), &qd); err != nil {
			return nil, 0, fmt.Errorf("parsing user collection query_definition: %w", err)
		}
		if strings.TrimSpace(collection.DisplayQueryDefinition) == "" {
			// The collection's limit, or the default cap, selects its members:
			// a row sorted by a hidden rating keeps those members and lists
			// them by date added.
			qd = catalog.ApplySmartCollectionItemLimit(qd.Normalize())
			// Build a synthetic resolved section with the query definition as config.
			cfgBytes, _ := json.Marshal(qd)
			// A shown sort takes the row's size as its limit, so a collection
			// limit below the row size has to cap the row itself.
			itemLimit := min(s.ItemLimit, *qd.Limit)
			synth := ResolvedSection{
				ID:          s.ID,
				SectionType: SectionCustomFilter,
				Title:       s.Title,
				Featured:    s.Featured,
				ItemLimit:   itemLimit,
				Config:      cfgBytes,
				Position:    s.Position,
			}
			return f.fetchFiltered(ctx, synth, libraryID, libraryIDs, userID, profileID, filter)
		}

		qd, ok := applySectionLibraryScopeToQuery(qd.Normalize(), libraryID, libraryIDs)
		if !ok {
			return []*models.MediaItem{}, 0, nil
		}
		qd = catalog.ApplySmartCollectionItemLimit(qd)
		limit := catalog.DefaultSmartCollectionItemLimit
		if qd.Limit != nil && *qd.Limit > 0 {
			limit = *qd.Limit
		}
		// Both queries read the viewer's own state, as fetchFiltered does for
		// the collection without a display filter.
		viewerAccess := filter
		viewerAccess.UserID = userID
		viewerAccess.ProfileID = profileID
		baseAccess := filter
		if qd.IsPersonalized() {
			baseAccess = viewerAccess
		}
		executor := &catalog.QueryExecutor{Pool: f.pool}
		items, _, err := executor.Preview(ctx, qd, baseAccess, limit)
		if err != nil {
			return nil, 0, err
		}

		items, err = catalog.FilterCollectionItemsByDisplayQuery(ctx, f.pool, items, collection.DisplayQueryDefinition, viewerAccess)
		if err != nil {
			return nil, 0, err
		}

		// The query's own sort picked the members above. When it is by a rating
		// clients are not shown, the row lists them by date added, as the
		// collection's page does.
		if ownOrder, ok := catalog.CollectionOwnOrder(catalog.RatingSelection(ctx, f.RatingSources, qd.Sort), qd.Sort, true); ok {
			items, err = catalog.OrderCollectionItemsBySort(ctx, f.pool, items, ownOrder, viewerAccess)
			if err != nil {
				return nil, 0, err
			}
		}

		items, total := limitUserCollectionSectionItems(items, s.ItemLimit)
		return items, total, nil
	}

	// Exact collection: fetch stored items. The lookups below prefer the
	// section's library scope over filter.AllowedLibraryIDs, so limit that
	// scope to the owner-narrowed filter first.
	libraryIDs = narrowLibraryScope(libraryIDs, filter.AllowedLibraryIDs)
	collectionItems, err := store.ListCollectionItems(ctx, collectionID)
	if err != nil {
		return nil, 0, fmt.Errorf("listing user collection items: %w", err)
	}
	if len(collectionItems) == 0 {
		return []*models.MediaItem{}, 0, nil
	}

	contentIDs := make([]string, 0, len(collectionItems))
	for _, item := range collectionItems {
		contentIDs = append(contentIDs, item.MediaItemID)
	}

	displayAccess := collectionRailQueryAccess(filter, libraryID, libraryIDs)
	displayAccess.UserID = userID
	displayAccess.ProfileID = profileID

	// A configured default is executed together with the display filter and
	// rail limit. Querying before hydration avoids loading an entire large
	// collection merely to render a bounded home rail.
	defaultSort, hasDefault := catalog.ParseCollectionDefaultSort([]byte(collection.SortConfig), true)
	if qs, ok := catalog.CollectionDefaultOrder(catalog.RatingSelection(ctx, f.RatingSources, defaultSort), defaultSort, hasDefault, catalog.QuerySort{}, false); ok {
		items, total, err := catalog.QueryCollectionItemsBySort(
			ctx,
			f.pool,
			contentIDs,
			qs,
			displayAccess,
			s.ItemLimit,
			collection.DisplayQueryDefinition,
		)
		if err != nil {
			return nil, 0, err
		}
		return items, total, nil
	}

	items, err := f.fetchItemsByContentIDs(ctx, contentIDs, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, 0, err
	}

	itemByID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		itemByID[item.ContentID] = item
	}

	orderedItems := make([]*models.MediaItem, 0, len(contentIDs))
	for _, contentID := range contentIDs {
		item, ok := itemByID[contentID]
		if !ok {
			continue
		}
		orderedItems = append(orderedItems, item)
	}

	orderedItems, err = catalog.FilterCollectionItemsByDisplayQuery(ctx, f.pool, orderedItems, collection.DisplayQueryDefinition, displayAccess)
	if err != nil {
		return nil, 0, err
	}

	orderedItems, total := limitUserCollectionSectionItems(orderedItems, s.ItemLimit)

	return orderedItems, total, nil
}

// personalListFetchLimit bounds how many watchlist/favorites entries are
// pulled from the user store when resolving a section; it mirrors the cap the
// catalog resolver uses for personal sources.
const personalListFetchLimit = 10000

type skipWatchlistPromotionKey struct{}

// WithoutWatchlistPromotion marks a fetch as a read that must not change the
// profile's watchlist: a watchlist row then lists the watchlist as stored,
// without first moving titles the library has since gained onto it. An
// administrator previewing another profile's row uses it. It travels on the
// context because a recipe row reaches the fetcher again through the recipe
// bridge, which builds its own ResolvedSection.
func WithoutWatchlistPromotion(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipWatchlistPromotionKey{}, true)
}

func watchlistPromotionAllowed(ctx context.Context) bool {
	skip, _ := ctx.Value(skipWatchlistPromotionKey{}).(bool)
	return !skip
}

// RequestedTitlesReader lists the library content IDs of requested titles
// that are available, newest request first: the ones profileID made on
// account userID, or every account's when both are empty.
type RequestedTitlesReader interface {
	AvailableRequestedContentIDs(ctx context.Context, userID int, profileID string) ([]string, error)
}

// fetchRequestedSection resolves the request rows: Your Requests from the
// viewing profile's requests, Recently Requested from every account's. The
// viewer's access applies before the row's limit, so a title the viewer
// cannot open never takes a card.
func (f *Fetcher) fetchRequestedSection(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if f.RequestedTitles == nil {
		return []*models.MediaItem{}, 0, nil
	}
	requesterID, requesterProfile := 0, ""
	if s.SectionType == SectionRequestedByYou {
		if userID <= 0 || profileID == "" {
			return []*models.MediaItem{}, 0, nil
		}
		requesterID, requesterProfile = userID, profileID
	}
	contentIDs, err := f.RequestedTitles.AvailableRequestedContentIDs(ctx, requesterID, requesterProfile)
	if err != nil {
		return nil, 0, fmt.Errorf("listing requested titles for %s section: %w", s.SectionType, err)
	}
	items, err := f.fetchItemsInListOrder(ctx, contentIDs, 0, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, 0, err
	}
	items, total := limitUserCollectionSectionItems(items, s.ItemLimit)
	return items, total, nil
}

// fetchPersonalListSection resolves watchlist and favorites sections from the
// profile's user store, preserving the stored list order and honoring the
// section's optional filter_type / library filters.
func (f *Fetcher) fetchPersonalListSection(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if f.StoreProvider == nil || userID <= 0 || profileID == "" {
		return []*models.MediaItem{}, 0, nil
	}

	store, err := f.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("getting user store for %s section: %w", s.SectionType, err)
	}

	var listed []catalog.PersonalListEntry
	switch s.SectionType {
	case SectionWatchlist:
		if f.WatchlistPromoter != nil && watchlistPromotionAllowed(ctx) {
			promoteAccess := filter
			promoteAccess.UserID, promoteAccess.ProfileID = userID, profileID
			f.WatchlistPromoter.PromoteWatchlist(ctx, promoteAccess)
		}
		entries, err := store.ListWatchlist(ctx, profileID, personalListFetchLimit, 0)
		if err != nil {
			return nil, 0, fmt.Errorf("listing watchlist: %w", err)
		}
		entryIDs := make([]string, 0, len(entries))
		for _, entry := range entries {
			entryIDs = append(entryIDs, entry.MediaItemID)
		}
		hidden, err := f.watchlistVisibility.HiddenSeriesIDs(ctx, store, profileID, entryIDs)
		if err != nil {
			return nil, 0, fmt.Errorf("filtering watched watchlist series: %w", err)
		}
		listed = make([]catalog.PersonalListEntry, 0, len(entries))
		for _, entry := range entries {
			if _, ok := hidden[entry.MediaItemID]; ok {
				continue
			}
			listed = append(listed, catalog.PersonalListEntry{ID: entry.MediaItemID, AddedAt: entry.AddedAt})
		}
	case SectionFavorites:
		entries, err := store.ListFavorites(ctx, profileID, personalListFetchLimit, 0)
		if err != nil {
			return nil, 0, fmt.Errorf("listing favorites: %w", err)
		}
		listed = make([]catalog.PersonalListEntry, 0, len(entries))
		for _, entry := range entries {
			listed = append(listed, catalog.PersonalListEntry{ID: entry.MediaItemID, AddedAt: entry.AddedAt})
		}
	default:
		return nil, 0, fmt.Errorf("unsupported personal list section type: %s", s.SectionType)
	}
	if len(listed) == 0 {
		return []*models.MediaItem{}, 0, nil
	}

	// added_at (date added to the list) reorders the entry IDs; the metadata
	// sorts are applied to the resolved items further down.
	qs, hasSort := catalog.NormalizePersonalListSort(parsePersonalListSort(s.Config))
	contentIDs := catalog.OrderPersonalListIDs(listed, qs)

	items, err := f.fetchPersonalListItems(ctx, contentIDs, libraryID, libraryIDs, ParseConfigFilters(s.Config), filter)
	if err != nil {
		return nil, 0, err
	}

	itemByID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		itemByID[item.ContentID] = item
	}
	ordered := make([]*models.MediaItem, 0, len(items))
	for _, contentID := range contentIDs {
		if item, ok := itemByID[contentID]; ok {
			ordered = append(ordered, item)
		}
	}

	if hasSort && qs.Field != "added_at" {
		sortPersonalListItems(ordered, qs)
	}

	ordered, total := limitUserCollectionSectionItems(ordered, s.ItemLimit)
	return ordered, total, nil
}

// parsePersonalListSort extracts the optional flat sort/order keys from a
// watchlist/favorites section config.
func parsePersonalListSort(config json.RawMessage) (string, string) {
	var cfg struct {
		Sort  string `json:"sort"`
		Order string `json:"order"`
	}
	if len(config) > 0 {
		_ = json.Unmarshal(config, &cfg)
	}
	return cfg.Sort, cfg.Order
}

// sortPersonalListItems reorders a personal list rail by the configured sort.
// Items missing the sort field's value go last regardless of direction.
func sortPersonalListItems(items []*models.MediaItem, qs catalog.QuerySort) {
	desc := qs.Order == "desc"
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		switch qs.Field {
		case "title":
			at, bt := personalListTitleKey(a), personalListTitleKey(b)
			if desc {
				return at > bt
			}
			return at < bt
		case "release_date":
			return personalListLess(personalListReleaseKey(a), personalListReleaseKey(b), desc)
		case "year":
			return personalListLess(personalListYearKey(a), personalListYearKey(b), desc)
		case "rating_imdb":
			return personalListLess(personalListRatingKey(a), personalListRatingKey(b), desc)
		default:
			return false
		}
	})
}

func personalListTitleKey(item *models.MediaItem) string {
	if title := strings.TrimSpace(item.SortTitle); title != "" {
		return strings.ToLower(title)
	}
	return strings.ToLower(strings.TrimSpace(item.Title))
}

// personalListReleaseKey returns an ISO date string (lexicographically
// ordered), preferring release_date and falling back to a series' first air
// date. Empty means unknown.
func personalListReleaseKey(item *models.MediaItem) string {
	if item.ReleaseDate != nil && strings.TrimSpace(*item.ReleaseDate) != "" {
		return strings.TrimSpace(*item.ReleaseDate)
	}
	if item.FirstAirDate != nil {
		return strings.TrimSpace(*item.FirstAirDate)
	}
	return ""
}

func personalListYearKey(item *models.MediaItem) string {
	if item.Year <= 0 {
		return ""
	}
	return fmt.Sprintf("%04d", item.Year)
}

func personalListRatingKey(item *models.MediaItem) string {
	if item.RatingIMDB == nil {
		return ""
	}
	return fmt.Sprintf("%08.3f", *item.RatingIMDB)
}

// personalListLess compares string sort keys where "" means the item has no
// value for the field; missing values always sort last.
func personalListLess(a, b string, desc bool) bool {
	if (a == "") != (b == "") {
		return a != ""
	}
	if a == b {
		return false
	}
	if desc {
		return a > b
	}
	return a < b
}

func limitUserCollectionSectionItems(items []*models.MediaItem, limit int) ([]*models.MediaItem, int) {
	total := len(items)
	if limit > 0 && limit < len(items) {
		return items[:limit], total
	}
	return items, total
}

// fetchRecommendationSection reads the row's whole cached pool, scopes it to
// the section's libraries, then trims it to the section's item limit, so a
// library's row fills from every cached candidate in that library rather than
// only those in the row's first page. Because You Watched, For You and taste
// match take a FetchOne branch whenever a reader is wired, which titles the
// section after the row it serves.
func (f *Fetcher) fetchRecommendationSection(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if f.RecommendationReader == nil || s.SectionType != SectionSimilarUsersLiked {
		return []*models.MediaItem{}, 0, nil // graceful degradation
	}
	scoredItems, err := f.RecommendationReader.SectionSimilarUsersLiked(ctx, userID, profileID, filter)
	if err != nil {
		return []*models.MediaItem{}, 0, err
	}

	orderedItems, err := f.scopeRecommendationItems(ctx, scoredItems, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, 0, err
	}
	orderedItems = limitRecommendationItems(orderedItems, s.ItemLimit)
	return orderedItems, len(orderedItems), nil
}

// scopeRecommendationItems loads the scored items that are in the section's
// library scope, keeping their order.
func (f *Fetcher) scopeRecommendationItems(ctx context.Context, scored []recommendations.ScoredItem, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, error) {
	if len(scored) == 0 {
		return []*models.MediaItem{}, nil
	}
	ids := make([]string, len(scored))
	for i, item := range scored {
		ids[i] = item.MediaItemID
	}
	items, err := f.fetchItemsByContentIDs(ctx, ids, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, err
	}
	return orderMediaItems(items, ids), nil
}

// limitRecommendationItems cuts a recommendation row to the section's row
// size (see recommendationSectionLimit).
func limitRecommendationItems(items []*models.MediaItem, itemLimit int) []*models.MediaItem {
	itemLimit = recommendationSectionLimit(itemLimit)
	if len(items) > itemLimit {
		return items[:itemLimit]
	}
	return items
}

// recommendationSectionLimit is a recommendation section's row size: its
// item limit, or defaultRecommendationSectionLimit when it sets none.
func recommendationSectionLimit(itemLimit int) int {
	if itemLimit <= 0 {
		return defaultRecommendationSectionLimit
	}
	return itemLimit
}

// defaultRecommendationSectionLimit is the row size of a recommendation
// section that sets no item limit, the size the reader's public reads use.
const defaultRecommendationSectionLimit = 20

func (f *Fetcher) fetchHiddenGems(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.HiddenGemsParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	if p.MinRating == 0 {
		p.MinRating = 7.5
	}

	// Require a valid user/profile to exclude watched items.
	if userID <= 0 || profileID == "" {
		return []*models.MediaItem{}, 0, nil
	}

	limit, pool := discoveryLimits(s)
	repo := catalog.NewDiscoveryRepository(f.pool)
	items, err := repo.ListUnplayedHighRated(ctx, catalog.UnplayedFilter{
		MinRating:  p.MinRating,
		MinVotes:   recipes.DiscoveryMinVotes,
		MaxPlays:   p.MaxPlayCount,
		Limit:      pool,
		UserID:     userID,
		ProfileID:  profileID,
		LibraryID:  libraryID,
		LibraryIDs: libraryIDs,
		Filter:     filter,
	})
	if err != nil {
		return nil, 0, err
	}
	items = dailyBestOf(items, limit, string(s.SectionType), f.now())
	return items, len(items), nil
}

func (f *Fetcher) fetchCriticallyAcclaimed(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.CriticallyAcclaimedParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	if p.MinScore == 0 {
		p.MinScore = 8.0
	}

	limit, pool := discoveryLimits(s)
	repo := catalog.NewDiscoveryRepository(f.pool)
	items, err := repo.ListByRatingThreshold(ctx, catalog.RatingFilter{
		Min:        p.MinScore,
		MinVotes:   recipes.AcclaimedMinVotes,
		Limit:      pool,
		LibraryID:  libraryID,
		LibraryIDs: libraryIDs,
		Filter:     filter,
	})
	if err != nil {
		return nil, 0, err
	}
	items = dailyBestOf(items, limit, string(s.SectionType), f.now())
	return items, len(items), nil
}

func (f *Fetcher) fetchAwardWinners(_ context.Context, s ResolvedSection) ([]*models.MediaItem, int, error) {
	// TODO(awards-data): wire up once award metadata exists
	return []*models.MediaItem{}, 0, nil
}

func (f *Fetcher) fetchForgottenFavorites(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.ForgottenFavoritesParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	if p.LookbackDays <= 0 {
		p.LookbackDays = 365
	}

	// Require a valid user/profile to check watch history.
	if userID <= 0 || profileID == "" {
		return []*models.MediaItem{}, 0, nil
	}

	limit, pool := discoveryLimits(s)
	repo := catalog.NewDiscoveryRepository(f.pool)
	items, err := repo.ListForgottenFavorites(ctx, catalog.ForgottenFavoritesFilter{
		LookbackDays: p.LookbackDays,
		MinVotes:     recipes.DiscoveryMinVotes,
		Limit:        pool,
		UserID:       userID,
		ProfileID:    profileID,
		LibraryID:    libraryID,
		LibraryIDs:   libraryIDs,
		Filter:       filter,
	})
	if err != nil {
		return nil, 0, err
	}
	items = dailyBestOf(items, limit, string(s.SectionType), f.now())
	return items, len(items), nil
}

// fetchFormatShowcase returns items that have at least one media file matching the
// requested stream format.  Filtering is done against media_files columns:
//   - 4k:           resolution IN ('4k','uhd','2160p')
//   - dolby_vision:  EXISTS a video_tracks element with a non-empty dolby_vision field
//   - hdr:           hdr = true
//
// When no format is supplied all items with any of the above formats are returned.
func (f *Fetcher) fetchFormatShowcase(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.FormatShowcaseParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}

	// Build the per-format EXISTS subquery condition against media_files.
	var formatCond string
	switch p.Format {
	case "4k":
		formatCond = `EXISTS (
			SELECT 1 FROM media_files mf
			WHERE (mf.content_id = mi.content_id OR mf.episode_id = mi.content_id)
			  AND mf.missing_since IS NULL
			  AND LOWER(mf.resolution) IN ('4k','uhd','2160p')
		)`
	case "dolby_vision":
		formatCond = `EXISTS (
			SELECT 1 FROM media_files mf
			WHERE (mf.content_id = mi.content_id OR mf.episode_id = mi.content_id)
			  AND mf.missing_since IS NULL
			  AND EXISTS (
				SELECT 1 FROM jsonb_array_elements(COALESCE(mf.video_tracks, '[]'::jsonb)) AS vt
				WHERE vt->>'dolby_vision' IS NOT NULL AND vt->>'dolby_vision' != ''
			  )
		)`
	case "hdr":
		formatCond = `EXISTS (
			SELECT 1 FROM media_files mf
			WHERE (mf.content_id = mi.content_id OR mf.episode_id = mi.content_id)
			  AND mf.missing_since IS NULL
			  AND mf.hdr = true
		)`
	default:
		// No format specified: return items matching any of the above formats.
		formatCond = `EXISTS (
			SELECT 1 FROM media_files mf
			WHERE (mf.content_id = mi.content_id OR mf.episode_id = mi.content_id)
			  AND mf.missing_since IS NULL
			  AND (
				LOWER(mf.resolution) IN ('4k','uhd','2160p')
				OR mf.hdr = true
				OR EXISTS (
					SELECT 1 FROM jsonb_array_elements(COALESCE(mf.video_tracks, '[]'::jsonb)) AS vt
					WHERE vt->>'dolby_vision' IS NOT NULL AND vt->>'dolby_vision' != ''
				)
			  )
		)`
	}

	var conditions []string
	var args []any
	argIdx := 1

	conditions = append(conditions, formatCond)

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	conditions = append(conditions, catalog.MangaChapterExclusionWhere("mi"))

	whereClause := "WHERE " + strings.Join(conditions, " AND ")

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}

	orderBy := catalog.RatedOrder
	if p.Sort == "recent" {
		orderBy = "mi.created_at DESC, mi.content_id ASC"
	}

	query := fmt.Sprintf(
		`SELECT %s FROM %s %s ORDER BY %s LIMIT $%d`,
		itemColumns("mi"), fromClause, whereClause, orderBy, argIdx,
	)
	args = append(args, limit)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("fetching format showcase: %w", err)
	}
	defer rows.Close()

	items, err := scanMediaItems(rows)
	if err != nil {
		return nil, 0, err
	}
	return items, len(items), nil
}

func (f *Fetcher) fetchAdminCuratedList(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.AdminCuratedListParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	if len(p.ItemIDs) == 0 {
		return []*models.MediaItem{}, 0, nil
	}

	// Build conditions: content_id IN curated set + library scope + access filter.
	var conditions []string
	var args []any
	argIdx := 1

	conditions = append(conditions, fmt.Sprintf("mi.content_id = ANY($%d)", argIdx))
	args = append(args, p.ItemIDs)
	argIdx++

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	whereClause := "WHERE " + strings.Join(conditions, " AND ")

	// Order by position in the curated array. Reuse the item-IDs parameter
	// index (1) for array_position; do NOT pass the slice twice.
	query := fmt.Sprintf(
		`SELECT %s FROM %s %s ORDER BY array_position($1::text[], mi.content_id)`,
		itemColumns("mi"), fromClause, whereClause,
	)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("fetching admin curated list: %w", err)
	}
	defer rows.Close()

	items, err := scanMediaItems(rows)
	if err != nil {
		return nil, 0, err
	}
	return items, len(items), nil
}

// fetchEditorialSpotlight returns items for an editorial_spotlight section.
// When auto_rotate is true it selects a subject from a candidate list using a
// deterministic ISO-week hash; otherwise it uses the configured subject directly.
func (f *Fetcher) fetchEditorialSpotlight(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	items, total, _, err := f.fetchEditorialSpotlightWithTitle(ctx, s, libraryID, libraryIDs, filter)
	return items, total, err
}

func (f *Fetcher) fetchEditorialSpotlightWithTitle(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, string, error) {
	var p recipes.EditorialSpotlightParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	if p.SubjectType == "" {
		return []*models.MediaItem{}, 0, "", nil
	}

	subject := p.Subject
	if p.AutoRotate {
		cands, err := f.cachedEditorialCandidates(ctx, p.SubjectType, libraryID, libraryIDs, filter, editorialCandidateCacheTTL, f.editorialCandidates)
		if err != nil {
			return nil, 0, "", fmt.Errorf("editorial_spotlight candidates: %w", err)
		}
		if len(cands) == 0 {
			return []*models.MediaItem{}, 0, "", nil
		}
		days := editorialCadenceDays(p.RotationCadence)
		// Build a value-based rotation key. Using `%v` on the *int would print
		// the pointer address, which changes on every process restart and
		// would break the deterministic-rotation contract.
		libKey := "all"
		if libraryID != nil {
			libKey = strconv.Itoa(*libraryID)
		}
		key := fmt.Sprintf("%s|%s", p.SubjectType, libKey)
		idx := recipes.RotationIndex(f.now(), key, len(cands), days)
		subject = cands[idx]
	}

	if subject == "" {
		return []*models.MediaItem{}, 0, "", nil
	}

	// Build a QueryDefinition with the subject filter and run it via the executor.
	def, err := editorialBuildQueryDef(p.SubjectType, subject)
	if err != nil {
		return nil, 0, "", fmt.Errorf("editorial_spotlight build query: %w", err)
	}

	def, ok := applySectionLibraryScopeToQuery(def, libraryID, libraryIDs)
	if !ok {
		return []*models.MediaItem{}, 0, "", nil
	}

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}
	def.Limit = &limit

	executor := &catalog.QueryExecutor{Pool: f.pool}
	items, _, _, err := executor.PreviewPage(ctx, def, filter, limit, 0, false)
	if err != nil {
		return nil, 0, "", fmt.Errorf("editorial_spotlight query: %w", err)
	}
	return items, len(items), editorialSpotlightDisplayTitle(s.Title, subject), nil
}

func editorialSpotlightDisplayTitle(baseTitle, subject string) string {
	baseTitle = strings.TrimSpace(baseTitle)
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return baseTitle
	}
	if baseTitle == "" || strings.EqualFold(baseTitle, subject) {
		return subject
	}
	suffix := " - " + subject
	if strings.HasSuffix(baseTitle, suffix) {
		return baseTitle
	}
	return baseTitle + suffix
}

// editorialCadenceDays converts a RotationCadence to a number of days for RotationIndex.
func editorialCadenceDays(c recipes.RotationCadence) int {
	switch c {
	case recipes.CadenceDaily:
		return 1
	case recipes.CadenceMonthly:
		return 30
	default: // weekly or empty
		return 7
	}
}

// editorialBuildQueryDef builds a QueryDefinition for the given subject type and subject value.
func editorialBuildQueryDef(subjectType, subject string) (catalog.QueryDefinition, error) {
	var rule catalog.QueryRule
	switch subjectType {
	case "director":
		rule = catalog.QueryRule{Field: "director", Op: "is", Value: subject}
	case "actor":
		rule = catalog.QueryRule{Field: "actor", Op: "is", Value: subject}
	case "studio":
		rule = catalog.QueryRule{Field: "studio", Op: "is", Value: subject}
	case "era":
		startYear, endYear, err := eraToYearRange(subject)
		if err != nil {
			return catalog.QueryDefinition{}, err
		}
		// release_date between uses string dates ("YYYY-01-01", "YYYY-12-31").
		startISO := fmt.Sprintf("%d-01-01", startYear)
		endISO := fmt.Sprintf("%d-12-31", endYear)
		rule = catalog.QueryRule{Field: "release_date", Op: "between", Value: []any{startISO, endISO}}
	default:
		return catalog.QueryDefinition{}, fmt.Errorf("editorial_spotlight: unsupported subject_type %q", subjectType)
	}

	def := catalog.QueryDefinition{
		Match: "all",
		Groups: []catalog.QueryGroup{
			{Match: "all", Rules: []catalog.QueryRule{rule}},
		},
	}
	return def.Normalize(), nil
}

// eraToYearRange converts an era label like "1980s" to its start and end years.
func eraToYearRange(era string) (int, int, error) {
	switch era {
	case "1970s":
		return 1970, 1979, nil
	case "1980s":
		return 1980, 1989, nil
	case "1990s":
		return 1990, 1999, nil
	case "2000s":
		return 2000, 2009, nil
	case "2010s":
		return 2010, 2019, nil
	case "2020s":
		return 2020, 2029, nil
	default:
		return 0, 0, fmt.Errorf("editorial_spotlight: unknown era %q", era)
	}
}

// editorialCandidates returns the top subject names for auto-rotation, applying
// library scope and access filter so results are scoped to the user's libraries.
func (f *Fetcher) editorialCandidates(ctx context.Context, subjectType string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]string, error) {
	switch subjectType {
	case "director":
		return f.topPersonCandidates(ctx, 2 /* PersonKindDirector */, libraryID, libraryIDs, filter)
	case "actor":
		return f.topPersonCandidates(ctx, 1 /* PersonKindActor */, libraryID, libraryIDs, filter)
	case "studio":
		return f.topStudioCandidates(ctx, libraryID, libraryIDs, filter)
	case "era":
		// Auto-rotate excludes the current decade — incomplete data + stylistic skew.
		// "2020s" is still accepted as a manually-pinned subject via eraToYearRange.
		return []string{"1970s", "1980s", "1990s", "2000s", "2010s"}, nil
	default:
		return nil, fmt.Errorf("editorial_spotlight: unsupported subject_type %q", subjectType)
	}
}

const editorialCandidateLimit = 50

// topPersonCandidates returns the top N person names by item count for the given kind.
func (f *Fetcher) topPersonCandidates(ctx context.Context, kind int, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]string, error) {
	var conditions []string
	var args []any
	argIdx := 1

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	whereClause := "WHERE 1=1"
	if len(conditions) > 0 {
		whereClause += " AND " + strings.Join(conditions, " AND ")
	}

	args = append(args, kind, editorialCandidateLimit)
	// Weighted billing: SUM(1/(sort_order+1)) favors top-billed credits
	// (TMDB convention: 0 = lead). HAVING MIN(sort_order) <= 5 excludes
	// people who only ever appear in deep supporting roles.
	query := fmt.Sprintf(`
		SELECT p.name
		FROM people p
		JOIN item_people ip ON ip.person_id = p.id AND ip.kind = $%d
		JOIN %s ON mi.content_id = ip.content_id
		%s
		GROUP BY p.name
		HAVING MIN(ip.sort_order) <= 5
		ORDER BY SUM(1.0 / (ip.sort_order + 1)) DESC, COUNT(*) DESC
		LIMIT $%d
	`, argIdx, fromClause, whereClause, argIdx+1)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying top persons (kind=%d): %w", kind, err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scanning person name: %w", err)
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// topStudioCandidates returns the top N studio names by item count.
func (f *Fetcher) topStudioCandidates(ctx context.Context, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]string, error) {
	var conditions []string
	var args []any
	argIdx := 1

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "AND " + strings.Join(conditions, " AND ")
	}

	args = append(args, editorialCandidateLimit)
	query := fmt.Sprintf(`
		SELECT studio
		FROM (
			SELECT unnest(mi.studios) AS studio
			FROM %s
			WHERE mi.studios IS NOT NULL
			%s
		) sub
		GROUP BY studio
		ORDER BY COUNT(*) DESC
		LIMIT $%d
	`, fromClause, whereClause, argIdx)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying top studios: %w", err)
	}
	defer rows.Close()

	var studios []string
	for rows.Next() {
		var studio string
		if err := rows.Scan(&studio); err != nil {
			return nil, fmt.Errorf("scanning studio name: %w", err)
		}
		studios = append(studios, studio)
	}
	return studios, rows.Err()
}

type recommendationSectionConfig struct {
	// SourceItemID is the historical key for the because_you_watched anchor;
	// AnchorItemID is the name the recipe params and web UI use. Both are
	// honored so sections saved through either surface pin correctly.
	SourceItemID string `json:"source_item_id"`
	AnchorItemID string `json:"anchor_item_id"`
	Genre        string `json:"genre"`
}

// anchor returns the pinned because_you_watched anchor item, preferring the
// legacy key when both are present. Empty means auto-pick.
func (c recommendationSectionConfig) anchor() string {
	if strings.TrimSpace(c.SourceItemID) != "" {
		return strings.TrimSpace(c.SourceItemID)
	}
	return strings.TrimSpace(c.AnchorItemID)
}

func parseRecommendationSectionConfig(config json.RawMessage) recommendationSectionConfig {
	var cfg recommendationSectionConfig
	if len(config) == 0 {
		return cfg
	}
	_ = json.Unmarshal(config, &cfg)
	return cfg
}

func orderMediaItems(items []*models.MediaItem, orderedIDs []string) []*models.MediaItem {
	if len(items) <= 1 {
		return items
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		byID[item.ContentID] = item
	}
	ordered := make([]*models.MediaItem, 0, len(items))
	for _, id := range orderedIDs {
		item, ok := byID[id]
		if !ok {
			continue
		}
		ordered = append(ordered, item)
	}
	return ordered
}

func (f *Fetcher) fetchRecentlyAdded(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if items, total, handled, err := f.fetchEpisodeScopeRow(ctx, s, libraryID, libraryIDs, filter, "added_at"); handled {
		return items, total, err
	}
	if items, total, handled, err := f.fetchTVRecentlyAdded(ctx, s, libraryID, libraryIDs, filter); handled || err != nil {
		return items, total, err
	}
	if items, total, handled, err := f.fetchMixedRecentlyAdded(ctx, s, libraryID, libraryIDs, filter); handled || err != nil {
		return items, total, err
	}
	query, args := buildRecentlyAddedQuery(s, libraryID, libraryIDs, filter)
	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	items, err := scanMediaItems(rows)
	return items, len(items), err
}

func (f *Fetcher) fetchTVRecentlyAdded(
	ctx context.Context,
	s ResolvedSection,
	libraryID *int,
	libraryIDs []int,
	filter catalog.AccessFilter,
) ([]*models.MediaItem, int, bool, error) {
	if s.DisableTVEventGrouping {
		return nil, 0, false, nil
	}

	cfgFilters := recentlyAddedConfigFilters(s.Config)
	requested := cfgFilters.LibraryIDs()
	if libraryID != nil {
		requested = []int{*libraryID}
	} else if len(requested) == 0 {
		requested = append([]int(nil), libraryIDs...)
	}
	effectiveLibraryIDs, tvScoped, err := catalog.ResolveRecentTVLibraryIDs(
		ctx,
		f.pool,
		requested,
		cfgFilters.FilterType,
		filter,
	)
	if err != nil || !tvScoped {
		return nil, 0, tvScoped, err
	}

	items, hasMore, err := f.fetchRecentTVItems(ctx, effectiveLibraryIDs, s.ItemLimit, filter)
	if err != nil {
		return nil, 0, true, err
	}
	// total_count is a lower bound (the documented contract): one more than
	// the page when more cards exist, which is what clients test it for.
	total := len(items)
	if hasMore {
		total++
	}
	return items, total, true, nil
}

// fetchMixedRecentlyAdded serves a recently-added row that spans TV libraries
// and other libraries, such as the default home row. TV libraries go through
// arrival-event grouping, so a new episode of an old show still reaches the
// row; the other libraries use the plain query. The two newest-first lists
// merge by added time. Rows confined to one library, or to TV only, keep their
// dedicated paths, and a row with no TV library falls through to the plain
// query.
func (f *Fetcher) fetchMixedRecentlyAdded(
	ctx context.Context,
	s ResolvedSection,
	libraryID *int,
	libraryIDs []int,
	filter catalog.AccessFilter,
) ([]*models.MediaItem, int, bool, error) {
	if s.DisableTVEventGrouping || libraryID != nil {
		return nil, 0, false, nil
	}
	cfgFilters := recentlyAddedConfigFilters(s.Config)
	if cfgFilters.FilterType != "" {
		return nil, 0, false, nil
	}
	requested := cfgFilters.LibraryIDs()
	if len(requested) == 0 {
		if libraryIDs != nil && len(libraryIDs) == 0 {
			return nil, 0, false, nil
		}
		requested = append([]int(nil), libraryIDs...)
	}
	videoOnly := cfgFilters.MediaScope == catalog.MediaScopeVideo
	split, err := catalog.SplitRecentLibraries(ctx, f.pool, requested, videoOnly, filter)
	if err != nil {
		return nil, 0, true, err
	}
	if len(split.TV) == 0 {
		return nil, 0, false, nil
	}

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}
	// Each side reads one card past the page. A series in both a TV library
	// and a mixed library appears on both sides, so only the merged, deduped
	// set can tell whether a card exists beyond the page.
	tvItems, _, err := f.fetchRecentTVItems(ctx, scopeTVLibraries(split.TV, libraryIDs), limit+1, filter)
	if err != nil {
		return nil, 0, true, err
	}
	var otherItems []*models.MediaItem
	if len(split.Other) > 0 {
		// Always the created_at-ordered query, even for one library: the merge
		// compares other cards by CreatedAt, and the single-library query
		// orders by first_seen_at instead.
		otherFilters := SectionConfigFilters{FilterLibraryIDs: split.Other, MediaScope: cfgFilters.MediaScope}
		otherSection := s
		otherSection.ItemLimit = limit + 1
		query, args := buildRecentlyAddedMultiLibraryQuery(otherSection, otherFilters, nil, libraryIDs, filter)
		rows, err := f.pool.Query(ctx, query, args...)
		if err != nil {
			return nil, 0, true, err
		}
		otherItems, err = scanMediaItems(rows)
		rows.Close()
		if err != nil {
			return nil, 0, true, err
		}
	}

	merged, leftover := mergeRecentlyAdded(tvItems, otherItems, limit)
	// total_count is a lower bound, as on the TV path.
	total := len(merged)
	if leftover {
		total++
	}
	return merged, total, true, nil
}

// scopeTVLibraries limits a mixed row's TV libraries to the caller's scope
// (nil means every library). The other libraries' query checks the caller's
// scope as a separate membership test, but the TV event query reads only the
// libraries it is given, so a series in a configured TV library outside the
// scope is left out even when it also belongs to a library in scope.
func scopeTVLibraries(tv, scope []int) []int {
	if scope == nil {
		return tv
	}
	scoped := make([]int, 0, len(tv))
	for _, id := range tv {
		if slices.Contains(scope, id) {
			scoped = append(scoped, id)
		}
	}
	return scoped
}

// fetchRecentTVItems loads the newest arrival-grouped TV cards from the given
// visible TV libraries, newest first, each stamped with its event's added time.
// hasMore reports that more cards exist beyond limit.
func (f *Fetcher) fetchRecentTVItems(ctx context.Context, tvLibraryIDs []int, limit int, filter catalog.AccessFilter) ([]*models.MediaItem, bool, error) {
	// The home row needs the newest cards, not the size of the whole event
	// history: ListNewest groups only recently active shows.
	targets, hasMore, err := catalog.NewRecentTVRepository(f.pool).ListNewest(ctx, catalog.RecentTVQuery{
		LibraryIDs: tvLibraryIDs,
		Access:     filter,
		Limit:      limit,
	})
	if err != nil {
		return nil, false, err
	}

	seriesIDs := make([]string, 0, len(targets))
	episodeIDs := make([]string, 0, len(targets))
	for _, target := range targets {
		if target.Type == "episode" {
			episodeIDs = append(episodeIDs, target.ContentID)
		} else {
			seriesIDs = append(seriesIDs, target.ContentID)
		}
	}

	seriesItems, err := f.fetchItemsByContentIDs(ctx, seriesIDs, nil, tvLibraryIDs, filter)
	if err != nil {
		return nil, false, err
	}
	episodeItems, _, err := f.fetchEpisodeTargetsByContentIDs(ctx, episodeIDs, nil, tvLibraryIDs, filter)
	if err != nil {
		return nil, false, err
	}
	for _, item := range episodeItems {
		if parent := item.ParentArtwork; parent != nil {
			catalog.UseSeriesPoster(item, parent.SeriesPosterPath, parent.SeriesPosterThumbhash)
		}
	}
	itemByKey := make(map[string]*models.MediaItem, len(seriesItems)+len(episodeItems))
	for _, item := range append(seriesItems, episodeItems...) {
		itemByKey[item.Type+"\x00"+item.ContentID] = item
	}
	ordered := make([]*models.MediaItem, 0, len(targets))
	for _, target := range targets {
		if item := itemByKey[target.Type+"\x00"+target.ContentID]; item != nil {
			itemCopy := *item
			t := target.AddedAt
			itemCopy.AddedAt = &t
			itemCopy.PlayContentID = target.PlayContentID
			ordered = append(ordered, &itemCopy)
		}
	}
	return ordered, hasMore, nil
}

// mergeRecentlyAdded interleaves two newest-first lists by added time, keeping
// the first card for a content ID and stopping at limit. Equal times keep the
// TV card first so the merge is deterministic. leftover reports that the limit
// cut a card from either list that is not already in merged; duplicates left
// behind do not count.
func mergeRecentlyAdded(tv, other []*models.MediaItem, limit int) (merged []*models.MediaItem, leftover bool) {
	merged = make([]*models.MediaItem, 0, min(limit, len(tv)+len(other)))
	seen := make(map[string]struct{}, cap(merged))
	push := func(item *models.MediaItem) {
		if _, dup := seen[item.ContentID]; dup {
			return
		}
		seen[item.ContentID] = struct{}{}
		merged = append(merged, item)
	}
	i, j := 0, 0
	for len(merged) < limit && (i < len(tv) || j < len(other)) {
		if j >= len(other) || (i < len(tv) && !recentlyAddedTime(tv[i]).Before(recentlyAddedTime(other[j]))) {
			push(tv[i])
			i++
		} else {
			push(other[j])
			j++
		}
	}
	unseen := func(item *models.MediaItem) bool {
		_, dup := seen[item.ContentID]
		return !dup
	}
	return merged, slices.ContainsFunc(tv[i:], unseen) || slices.ContainsFunc(other[j:], unseen)
}

// recentlyAddedTime is the time a recently-added card sorts by: the TV event's
// added time when set, else the item's creation time, which the plain query
// orders by.
func recentlyAddedTime(item *models.MediaItem) time.Time {
	if item.AddedAt != nil {
		return *item.AddedAt
	}
	return item.CreatedAt
}

type sectionQuery struct {
	sql  string
	args []any
}

func buildRecentlyAddedQuery(s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) (string, []any) {
	cfgFilters := recentlyAddedConfigFilters(s.Config)
	if query, ok := buildRecentlyAddedSingleLibraryQuery(s, cfgFilters, libraryID, libraryIDs, filter); ok {
		return query.sql, query.args
	}
	return buildRecentlyAddedMultiLibraryQuery(s, cfgFilters, libraryID, libraryIDs, filter)
}

// buildRecentlyAddedMultiLibraryQuery builds the plain recently-added query
// for the given library and type filters, newest mi.created_at first. The
// section's media_scope still applies, so a mixed row's non-TV half stays
// inside its scope.
func buildRecentlyAddedMultiLibraryQuery(s ResolvedSection, cfgFilters SectionConfigFilters, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) (string, []any) {
	var conditions []string
	var args []any
	argIdx := 1

	applySectionTypeFilter("mi", cfgFilters, &conditions, &args, &argIdx)

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, cfgFilters.LibraryIDs(), filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	conditions = append(conditions, catalog.MangaChapterExclusionWhere("mi"))

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	query := fmt.Sprintf(
		`SELECT %s FROM %s %s ORDER BY mi.created_at DESC, mi.content_id ASC LIMIT $%d`,
		itemColumnsLatestMangaPoster("mi"), fromClause, whereClause, argIdx,
	)
	args = append(args, s.ItemLimit)
	return query, args
}

func recentlyAddedConfigFilters(config json.RawMessage) SectionConfigFilters {
	cfgFilters := ParseConfigFilters(config)
	var legacyCfg struct {
		Types []string `json:"types"`
	}
	if len(config) > 0 {
		_ = json.Unmarshal(config, &legacyCfg)
	}
	// The legacy types list applies only to a config with no other scope.
	if cfgFilters.FilterType == "" && cfgFilters.MediaScope == "" && len(legacyCfg.Types) > 0 {
		cfgFilters.FilterType = legacyCfg.Types[0]
	}
	return cfgFilters
}

func buildRecentlyAddedSingleLibraryQuery(s ResolvedSection, cfgFilters SectionConfigFilters, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) (sectionQuery, bool) {
	configLibraryIDs := cfgFilters.LibraryIDs()
	var singleLibraryID int
	switch {
	case libraryID != nil:
		singleLibraryID = *libraryID
	case len(configLibraryIDs) == 1:
		singleLibraryID = configLibraryIDs[0]
	default:
		return sectionQuery{}, false
	}
	if singleLibraryID <= 0 {
		return sectionQuery{}, false
	}

	var conditions []string
	var args []any
	argIdx := 1

	conditions = append(conditions, fmt.Sprintf("mil.media_folder_id = $%d", argIdx))
	args = append(args, singleLibraryID)
	argIdx++

	if libraryIDs != nil {
		if len(libraryIDs) == 0 {
			conditions = append(conditions, "1 = 0")
		} else {
			placeholders := make([]string, len(libraryIDs))
			for i, id := range libraryIDs {
				placeholders[i] = fmt.Sprintf("$%d", argIdx)
				args = append(args, id)
				argIdx++
			}
			conditions = append(conditions, fmt.Sprintf("mil.media_folder_id IN (%s)", strings.Join(placeholders, ", ")))
		}
	}

	if len(filter.DisabledLibraryIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf(
			"NOT EXISTS (SELECT 1 FROM media_item_libraries mil_scope_out WHERE mil_scope_out.content_id = mi.content_id AND mil_scope_out.media_folder_id = ANY($%d))",
			argIdx,
		))
		args = append(args, append([]int(nil), filter.DisabledLibraryIDs...))
		argIdx++
	}

	applySectionTypeFilter("mi", cfgFilters, &conditions, &args, &argIdx)
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	conditions = append(conditions, catalog.MangaChapterExclusionWhere("mi"))

	whereClause := "WHERE " + strings.Join(conditions, " AND ")
	query := fmt.Sprintf(
		`SELECT %s FROM media_item_libraries mil JOIN media_items mi ON mi.content_id = mil.content_id %s ORDER BY mil.first_seen_at DESC, mil.content_id ASC LIMIT $%d`,
		itemColumnsLatestMangaPoster("mi"), whereClause, argIdx,
	)
	args = append(args, s.ItemLimit)
	return sectionQuery{sql: query, args: args}, true
}

func buildRecentlyReleasedQuery(s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) (string, []any) {
	cfgFilters := ParseConfigFilters(s.Config)

	var conditions []string
	var args []any
	argIdx := 1

	applySectionTypeFilter("mi", cfgFilters, &conditions, &args, &argIdx)

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, cfgFilters.LibraryIDs(), filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	conditions = append(conditions, catalog.MangaChapterExclusionWhere("mi"))

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	// The row's See All page orders by exactly these terms (both paging paths),
	// so the row is always its first page. Titles with no date come last. A
	// movie-only row sorts by the movie release date alone, as See All does.
	releaseDate := catalog.ReleaseDateSortSQL("mi")
	if cfgFilters.FilterType == mediaScopeMovie {
		releaseDate = "mi.release_date"
	}
	query := fmt.Sprintf(
		`SELECT %s FROM %s %s ORDER BY %s DESC NULLS LAST, mi.content_id ASC LIMIT $%d`,
		itemColumnsLatestMangaPoster("mi"), fromClause, whereClause, releaseDate, argIdx,
	)
	args = append(args, s.ItemLimit)
	return query, args
}

func (f *Fetcher) fetchRecentlyReleased(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if items, total, handled, err := f.fetchEpisodeScopeRow(ctx, s, libraryID, libraryIDs, filter, "release_date"); handled {
		return items, total, err
	}
	query, args := buildRecentlyReleasedQuery(s, libraryID, libraryIDs, filter)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	items, err := scanMediaItems(rows)
	return items, len(items), err
}

// fetchEpisodeScopeRow answers a recently added, recently released or random
// row scoped to episodes with the first titles of its See All page, which
// reads the episode catalog rather than media_items. It reports false for any
// other scope.
func (f *Fetcher) fetchEpisodeScopeRow(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, sortField string) ([]*models.MediaItem, int, bool, error) {
	cfgFilters := ParseConfigFilters(s.Config)
	if cfgFilters.MediaScope != mediaScopeEpisode {
		return nil, 0, false, nil
	}
	def, ok := episodeScopeQuery(cfgFilters, libraryID, libraryIDs)
	if !ok {
		return []*models.MediaItem{}, 0, true, nil
	}
	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}
	items, hasMore, err := catalog.SectionOrderPreview(ctx, f.pool, def, filter, sortField, limit)
	if err != nil {
		return nil, 0, true, err
	}
	total := len(items)
	if hasMore {
		total = limit + 1
	}
	return items, total, true, nil
}

func (f *Fetcher) fetchFiltered(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	def, err := ParseQueryDefinition(s.Config)
	if err != nil {
		return nil, 0, fmt.Errorf("parsing query definition: %w", err)
	}
	// Rules and sorts on the viewer's own state (watched, favorited, progress,
	// ...) read it for the requesting profile. Such a row is never served from
	// the shared cache (isCacheableSectionType), so the scope stays per profile.
	if def.IsPersonalized() {
		filter.UserID, filter.ProfileID = userID, profileID
	}

	def, ok := applySectionLibraryScopeToQuery(def, libraryID, libraryIDs)
	if !ok {
		return []*models.MediaItem{}, 0, nil
	}

	// The row lists what its See all page lists: a sort by a rating clients are
	// not shown becomes date added, newest first.
	sel := catalog.RatingSelection(ctx, f.RatingSources, def.Sort)
	items, hasMore, err := catalog.CustomRowItems(ctx, f.pool, sel, def, filter, s.ItemLimit)
	if err != nil {
		return nil, 0, err
	}

	total := len(items)
	if hasMore && s.ItemLimit > 0 && total <= s.ItemLimit {
		total = s.ItemLimit + 1
	}

	return items, total, nil
}

// applySectionLibraryScopeToQuery scopes a section's query to the fetch's
// libraries: a pinned libraryID replaces the query's own libraries, and
// libraryIDs limits them. It reports false when libraryIDs is empty but
// non-nil, or when the query names libraries and none of them is in
// libraryIDs; the section must then return nothing.
// Clearing the query's libraries instead would read as "every library" and
// fill the section from libraries it was never scoped to.
func applySectionLibraryScopeToQuery(def catalog.QueryDefinition, libraryID *int, libraryIDs []int) (catalog.QueryDefinition, bool) {
	switch {
	case libraryID != nil:
		def.LibraryIDs = []int{*libraryID}
	case libraryIDs != nil:
		if len(libraryIDs) == 0 {
			return def, false
		}
		if len(def.LibraryIDs) == 0 {
			def.LibraryIDs = append([]int(nil), libraryIDs...)
			break
		}
		scoped, none := catalog.AccessFilter{AllowedLibraryIDs: libraryIDs}.LibraryScope(def.LibraryIDs)
		if none {
			return def, false
		}
		def.LibraryIDs = scoped
	}
	return def, true
}

func buildRandomQuery(s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) (string, []any, int) {
	cfgFilters := ParseConfigFilters(s.Config)

	var conditions []string
	var args []any
	argIdx := 1

	applySectionTypeFilter("mi", cfgFilters, &conditions, &args, &argIdx)

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, cfgFilters.LibraryIDs(), filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	conditions = append(conditions, catalog.MangaChapterExclusionWhere("mi"))

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}
	queryLimit := limit + 1

	query := fmt.Sprintf(
		`SELECT candidate.content_id
		FROM (
			SELECT DISTINCT mi.content_id
			FROM %s
			%s
		) candidate
		ORDER BY RANDOM()
		LIMIT $%d`,
		fromClause, whereClause, argIdx,
	)
	args = append(args, queryLimit)
	return query, args, limit
}

func (f *Fetcher) fetchRandom(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if items, total, handled, err := f.fetchEpisodeScopeRow(ctx, s, libraryID, libraryIDs, filter, "random"); handled {
		return items, total, err
	}
	query, args, limit := buildRandomQuery(s, libraryID, libraryIDs, filter)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var contentIDs []string
	for rows.Next() {
		var contentID string
		if err := rows.Scan(&contentID); err != nil {
			return nil, 0, fmt.Errorf("scanning random section content id: %w", err)
		}
		contentIDs = append(contentIDs, contentID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	hasMore := len(contentIDs) > limit
	if hasMore {
		contentIDs = contentIDs[:limit]
	}

	items, err := f.fetchItemsByContentIDs(ctx, contentIDs, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, 0, err
	}

	ordered := orderMediaItems(items, contentIDs)
	total := len(ordered)
	if hasMore && total <= limit {
		total = limit + 1
	}

	return ordered, total, nil
}

// fetchPersonalListItems reads a watchlist or favorites row's entries within
// the row's scope. An episode scope reads the listed episodes from the
// episode catalog, as the row's See All page does.
func (f *Fetcher) fetchPersonalListItems(ctx context.Context, contentIDs []string, libraryID *int, libraryIDs []int, cfgFilters SectionConfigFilters, filter catalog.AccessFilter) ([]*models.MediaItem, error) {
	if cfgFilters.MediaScope != mediaScopeEpisode {
		return f.fetchItemsByContentIDsFiltered(ctx, contentIDs, libraryID, libraryIDs, cfgFilters, filter)
	}
	def, ok := episodeScopeQuery(cfgFilters, libraryID, libraryIDs)
	if !ok {
		return []*models.MediaItem{}, nil
	}
	return catalog.EpisodesByID(ctx, f.pool, contentIDs, def, filter)
}

// episodeScopeQuery is an episode-scoped row's query: the episode scope within
// the row's libraries. It reports false when the row's libraries leave none.
func episodeScopeQuery(cfgFilters SectionConfigFilters, libraryID *int, libraryIDs []int) (catalog.QueryDefinition, bool) {
	def := catalog.QueryDefinition{MediaScope: mediaScopeEpisode, LibraryIDs: cfgFilters.LibraryIDs()}.Normalize()
	return applySectionLibraryScopeToQuery(def, libraryID, libraryIDs)
}

func (f *Fetcher) fetchItemsByContentIDs(ctx context.Context, contentIDs []string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, error) {
	return f.fetchItemsByContentIDsFiltered(ctx, contentIDs, libraryID, libraryIDs, SectionConfigFilters{}, filter)
}

// fetchItemsByContentIDsFiltered is fetchItemsByContentIDs with the section
// config's optional type and library filters applied on top of the access
// scope.
func (f *Fetcher) fetchItemsByContentIDsFiltered(ctx context.Context, contentIDs []string, libraryID *int, libraryIDs []int, cfgFilters SectionConfigFilters, filter catalog.AccessFilter) ([]*models.MediaItem, error) {
	if len(contentIDs) == 0 {
		return []*models.MediaItem{}, nil
	}

	// One array parameter keeps one statement shape for every list size; a
	// placeholder per ID made each count new SQL to prepare.
	conditions, args, fromClause := contentIDScopeConditions(contentIDs, libraryID, libraryIDs, cfgFilters, filter)
	conditions = append([]string{"mi.content_id = ANY($1::text[])"}, conditions...)

	query := fmt.Sprintf(
		`SELECT %s FROM %s WHERE %s`,
		itemColumns("mi"), fromClause, strings.Join(conditions, " AND "),
	)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanMediaItems(rows)
}

// fetchItemsInListOrder returns the first limit items of contentIDs, in list
// order, that the viewer can open. The access filter runs before the limit, so
// hidden members never take a card from a visible one. A limit of 0 or less
// returns every visible item.
func (f *Fetcher) fetchItemsInListOrder(ctx context.Context, contentIDs []string, limit int, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, error) {
	if len(contentIDs) == 0 {
		return []*models.MediaItem{}, nil
	}

	conditions, args, fromClause := contentIDScopeConditions(contentIDs, libraryID, libraryIDs, SectionConfigFilters{}, filter)
	fromClause = "unnest($1::text[]) WITH ORDINALITY AS member(content_id, position) JOIN " +
		fromClause + " ON mi.content_id = member.content_id"
	where := "TRUE"
	if len(conditions) > 0 {
		where = strings.Join(conditions, " AND ")
	}
	query := fmt.Sprintf(`SELECT %s FROM %s WHERE %s ORDER BY member.position`, itemColumns("mi"), fromClause, where)
	if limit > 0 {
		args = append(args, limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
	}

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanMediaItems(rows)
}

// contentIDScopeConditions builds the section config, library scope and access
// conditions for a read of contentIDs, which it binds as $1. The caller adds
// how $1 selects rows from media_items mi.
func contentIDScopeConditions(contentIDs []string, libraryID *int, libraryIDs []int, cfgFilters SectionConfigFilters, filter catalog.AccessFilter) ([]string, []any, string) {
	var conditions []string
	args := []any{contentIDs}
	argIdx := 2

	applySectionTypeFilter("mi", cfgFilters, &conditions, &args, &argIdx)

	effectiveLibraryIDs := effectiveFetchLibraryIDs(libraryIDs, filter)
	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, effectiveLibraryIDs, cfgFilters.LibraryIDs(), filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)
	return conditions, args, fromClause
}

// markEpisodeStillProvenance records whether the artwork the episode query
// picked is the episode's own still. It runs on the selected raw paths, before
// sizing or signing, so the flags stay with the paths through the section cache.
func markEpisodeStillProvenance(item *models.MediaItem, stillPath string) {
	item.PosterIsEpisodeStill = new(stillPath != "" && item.PosterPath == stillPath)
	item.BackdropIsEpisodeStill = new(stillPath != "" && item.BackdropPath == stillPath)
}

// episodeAirDate is an episode card's release date: its air date, as in the
// episode catalog scope.
func episodeAirDate(airDate *time.Time) *string {
	if airDate == nil {
		return nil
	}
	return new(airDate.Format(time.DateOnly))
}

func (f *Fetcher) fetchEpisodeTargetsByContentIDs(ctx context.Context, contentIDs []string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	return f.fetchEpisodeTargets(ctx, contentIDs, libraryID, libraryIDs, filter, false)
}

// fetchPresentEpisodeTargets is fetchEpisodeTargetsByContentIDs for cards that
// resume playback: it also leaves out episodes with no present file in the
// row's libraries.
func (f *Fetcher) fetchPresentEpisodeTargets(ctx context.Context, contentIDs []string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	return f.fetchEpisodeTargets(ctx, contentIDs, libraryID, libraryIDs, filter, true)
}

// episodeTargetConditions builds the WHERE conditions and arguments of an
// episode-target read of contentIDs, which it binds as $1. ok is false when the
// library scope allows nothing.
func episodeTargetConditions(contentIDs []string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, requirePresentFile bool) (conditions []string, args []any, ok bool) {
	// One array parameter for every list size, as fetchItemsByContentIDsFiltered.
	conditions = []string{"e.content_id = ANY($1::text[])"}
	args = []any{contentIDs}
	argIdx := 2
	if !applyEpisodeTargetLibraryAccess(filter, libraryID, libraryIDs, &conditions, &args, &argIdx) {
		return nil, nil, false
	}

	catalog.ApplySectionAccessFilter("si", filter, &conditions, &args, &argIdx)
	bind := func(value any) int {
		args = append(args, value)
		return len(args)
	}
	fileFilter := filter
	if requirePresentFile {
		// The section's libraries, but only those the viewer may open: a row
		// configured with a library the viewer can't see must not count its file.
		fileFilter = collectionRailQueryAccess(filter, libraryID, libraryIDs)
		fileFilter.AllowedLibraryIDs = narrowLibraryScope(fileFilter.AllowedLibraryIDs, filter.AllowedLibraryIDs)
		conditions = append(conditions, episodeHasPresentFileInLibrariesSQL(fileFilter, bind))
	}
	// An episode with no version within the viewer's playback-quality ceiling
	// cannot start, so it makes no card.
	if playable := catalog.EpisodePlayableUnderCeilingSQL("e.content_id", fileFilter, bind); playable != "" {
		conditions = append(conditions, playable)
	}
	return conditions, args, true
}

// episodeHasPresentFileInLibrariesSQL requires episode e to belong to a library filter
// allows, with a present file, linked or spanning, serving it there. A scan
// keeps an episode whose last file is deleted but drops that membership; a
// playback that finds the file gone only marks it missing, so the membership
// stays until the next scan and the file check covers the gap. The check runs
// only for memberships in scope, against their own folder.
func episodeHasPresentFileInLibrariesSQL(filter catalog.AccessFilter, bind func(any) int) string {
	conditions := []string{"el.episode_id = e.content_id", "NOT (" + catalog.NoServingEpisodeFileSQL + ")"}
	if filter.AllowedLibraryIDs != nil {
		conditions = append(conditions, fmt.Sprintf("el.media_folder_id = ANY($%d)", bind(filter.AllowedLibraryIDs)))
	}
	if len(filter.DisabledLibraryIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf("NOT (el.media_folder_id = ANY($%d))", bind(filter.DisabledLibraryIDs)))
	}
	return "EXISTS (SELECT 1 FROM episode_libraries el WHERE " + strings.Join(conditions, " AND ") + ")"
}

func (f *Fetcher) fetchEpisodeTargets(ctx context.Context, contentIDs []string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, requirePresentFile bool) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	if len(contentIDs) == 0 {
		return []*models.MediaItem{}, map[string]SectionItemMeta{}, nil
	}

	conditions, args, ok := episodeTargetConditions(contentIDs, libraryID, libraryIDs, filter, requirePresentFile)
	if !ok {
		return []*models.MediaItem{}, map[string]SectionItemMeta{}, nil
	}
	fromClause := "episodes e JOIN media_items si ON e.series_id = si.content_id LEFT JOIN seasons s ON s.content_id = e.season_id"

	query := fmt.Sprintf(`
		SELECT
			e.content_id,
			e.series_id,
			e.title,
			e.overview,
			e.runtime,
			e.rating_imdb,
			e.rating_tmdb,
			COALESCE(NULLIF(s.poster_path, ''), NULLIF(si.poster_path, ''), NULLIF(e.still_path, ''), '') AS poster_path,
			COALESCE(NULLIF(s.poster_thumbhash, ''), NULLIF(si.poster_thumbhash, ''), NULLIF(e.still_thumbhash, ''), '') AS poster_thumbhash,
			e.season_number,
			e.episode_number,
			e.air_date,
			si.title,
			si.genres,
			si.content_rating,
			COALESCE(NULLIF(e.still_path, ''), NULLIF(si.backdrop_path, ''), '') AS backdrop_path,
			COALESCE(NULLIF(e.still_thumbhash, ''), NULLIF(si.backdrop_thumbhash, ''), '') AS backdrop_thumbhash,
			si.logo_path,
			si.status,
			COALESCE(si.episode_labels, ''),
			COALESCE(e.still_path, ''),
			COALESCE(si.poster_path, ''),
			COALESCE(si.poster_thumbhash, ''),
			COALESCE(si.backdrop_path, ''),
			COALESCE(si.backdrop_thumbhash, ''),
			COALESCE(s.poster_path, ''),
			COALESCE(s.poster_thumbhash, ''),
			COALESCE(s.backdrop_path, ''),
			COALESCE(s.backdrop_thumbhash, '')
		FROM %s
		WHERE %s
	`, fromClause, strings.Join(conditions, " AND "))

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	return scanEpisodeTargets(rows)
}

// scanEpisodeTargets reads the rows of fetchEpisodeTargets' query into episode
// cards and their section metadata.
func scanEpisodeTargets(rows pgx.Rows) ([]*models.MediaItem, map[string]SectionItemMeta, error) {
	items := []*models.MediaItem{}
	itemMeta := map[string]SectionItemMeta{}
	for rows.Next() {
		var (
			item          models.MediaItem
			seriesID      string
			seasonNumber  int
			episodeNumber int
			seriesTitle   string
			airDate       *time.Time
			stillPath     string
			parent        models.EpisodeParentArtwork
			ratingTMDB    *float64
		)
		item.Type = "episode"
		err := rows.Scan(
			&item.ContentID,
			&seriesID,
			&item.Title,
			&item.Overview,
			&item.Runtime,
			&item.RatingIMDB,
			&ratingTMDB,
			&item.PosterPath,
			&item.PosterThumbhash,
			&seasonNumber,
			&episodeNumber,
			&airDate,
			&seriesTitle,
			&item.Genres,
			&item.ContentRating,
			&item.BackdropPath,
			&item.BackdropThumbhash,
			&item.LogoPath,
			&item.Status,
			&item.EpisodeLabels,
			&stillPath,
			&parent.SeriesPosterPath,
			&parent.SeriesPosterThumbhash,
			&parent.SeriesBackdropPath,
			&parent.SeriesBackdropThumbhash,
			&parent.SeasonPosterPath,
			&parent.SeasonPosterThumbhash,
			&parent.SeasonBackdropPath,
			&parent.SeasonBackdropThumbhash,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("scanning episode section item: %w", err)
		}
		markEpisodeStillProvenance(&item, stillPath)
		item.ParentArtwork = &parent
		items = append(items, &item)
		itemMeta[item.ContentID] = SectionItemMeta{
			EpisodeStillPath: new(stillPath),
			ParentArtwork:    &parent,
			EpisodeAirDate:   episodeAirDate(airDate),
			RatingTMDB:       ratingTMDB,
			SeriesID:         &seriesID,
			SeriesTitle:      seriesTitle,
			SeasonNumber:     &seasonNumber,
			EpisodeNumber:    &episodeNumber,
			Badges:           recentSeasonPremiereBadges(seasonNumber, episodeNumber, airDate),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	return items, itemMeta, nil
}

func effectiveFetchLibraryIDs(libraryIDs []int, filter catalog.AccessFilter) []int {
	if libraryIDs != nil {
		return libraryIDs
	}
	if filter.AllowedLibraryIDs != nil {
		return filter.AllowedLibraryIDs
	}
	return nil
}

// narrowLibraryScope limits a caller's library scope to allowed so the scope
// can never widen access. Nil on either side is unrestricted; when both are
// set the result is their intersection, empty but non-nil when they share no
// library so it still denies everything.
func narrowLibraryScope(scope, allowed []int) []int {
	switch {
	case allowed == nil:
		return scope
	case scope == nil:
		return allowed
	}
	narrowed := make([]int, 0, len(scope))
	for _, id := range scope {
		if slices.Contains(allowed, id) && !slices.Contains(narrowed, id) {
			narrowed = append(narrowed, id)
		}
	}
	return narrowed
}

func applyEpisodeTargetLibraryAccess(
	filter catalog.AccessFilter,
	libraryID *int,
	libraryIDs []int,
	conditions *[]string,
	args *[]any,
	argIdx *int,
) bool {
	scoped := collectionRailQueryAccess(filter, libraryID, libraryIDs)
	if scoped.AllowedLibraryIDs != nil && len(scoped.AllowedLibraryIDs) == 0 {
		return false
	}
	catalog.ApplyLibraryAccessFilter("si.content_id", scoped, conditions, args, argIdx)
	return true
}

// collectionRailQueryAccess expresses the section's explicit library scope as
// an AccessFilter for collection queries routed through QueryExecutor.
func collectionRailQueryAccess(filter catalog.AccessFilter, libraryID *int, libraryIDs []int) catalog.AccessFilter {
	result := filter
	effectiveLibraryIDs := effectiveFetchLibraryIDs(libraryIDs, filter)
	if libraryID == nil {
		// Clone keeps an empty scope non-nil, so it still denies everything.
		result.AllowedLibraryIDs = slices.Clone(effectiveLibraryIDs)
		return result
	}

	result.AllowedLibraryIDs = effectiveLibraryIDs
	scoped, none := result.LibraryScope([]int{*libraryID})
	if none {
		scoped = []int{}
	}
	result.AllowedLibraryIDs = scoped
	return result
}

func recentSeasonPremiereBadges(seasonNumber, episodeNumber int, airDate *time.Time) []string {
	if seasonNumber <= 1 || episodeNumber != 1 || airDate == nil {
		return nil
	}

	nowDate := utcDay(time.Now().UTC())
	premiereDate := utcDay(airDate.UTC())
	windowStart := nowDate.AddDate(0, 0, -(recentSeasonPremiereBadgeWindowDays - 1))
	if premiereDate.Before(windowStart) || premiereDate.After(nowDate) {
		return nil
	}

	return []string{"season_premiere"}
}

func utcDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// itemColumnsList returns the alias-prefixed SELECT columns matching
// scanMediaItems, in scan order. Mirrors catalog.browseItemColumns. The shared
// source of truth for itemColumns and its manga-poster-override variant.
func itemColumnsList(alias string) []string {
	cols := []string{
		"content_id", "type", "title", "sort_title", "original_title", "year", "genres",
		"content_rating", "runtime", "overview", "tagline",
		// Localizing a card compares its target language with these, and keeps
		// a locked title.
		"default_metadata_language", "original_language", "locked_fields", "overview_language", "tagline_language",
		"rating_imdb", "rating_tmdb", "rating_rt_critic", "rating_rt_audience",
		"imdb_id", "tmdb_id", "tvdb_id",
		"poster_path", "poster_thumbhash", "backdrop_path", "backdrop_thumbhash", "logo_path",
		"metadata_s3_path", "metadata_etag", "season_count",
		"studios", "networks", "countries", "release_date::text", "first_air_date", "last_air_date",
		"show_status", "episode_labels",
		"matched_at", "status", "created_at", "updated_at",
		"advisory_age", "advisory_source",
		// Jellyfin-compatible lists advertise these images from the paths.
		"banner_path", "thumb_path", "clearart_path", "disc_path",
	}
	prefixed := make([]string, len(cols))
	for i, c := range cols {
		if c == "advisory_source" {
			// Nullable in the table but a plain string on MediaItem. Aliased
			// back to its own name so itemColumnsLatestMangaPoster can still
			// match columns by name and the scan order is unchanged.
			prefixed[i] = "COALESCE(" + alias + ".advisory_source, '') AS advisory_source"
			continue
		}
		prefixed[i] = alias + "." + c
	}
	return prefixed
}

// itemColumns returns the SELECT column list matching scanMediaItems by
// position. It carries the columns section rows need, not catalog's list.
func itemColumns(alias string) string {
	return strings.Join(itemColumnsList(alias), ", ")
}

// itemColumnsLatestMangaPoster returns the same SELECT column list as
// itemColumns (identical order and aliases, so scanMediaItems is unchanged) but
// overrides poster_path/poster_thumbhash for type='manga' SERIES rows: a manga
// series card shows the cover of its latest-added volume/chapter (the linked
// manga_chapters row with the greatest created_at) instead of the AniList series
// cover, falling back to the series' own poster when no chapter cover exists.
//
// Strictly gated on mi.type = 'manga' so movies/TV/audiobooks/ebooks keep their
// own poster exactly. Used only by the recently-added / recently-released
// section builders; all other queries keep itemColumns.
func itemColumnsLatestMangaPoster(alias string) string {
	cols := itemColumnsList(alias)
	for i, c := range cols {
		switch c {
		case alias + ".poster_path":
			cols[i] = mangaLatestVolumePosterExpr(alias, "poster_path")
		case alias + ".poster_thumbhash":
			cols[i] = mangaLatestVolumePosterExpr(alias, "poster_thumbhash")
		}
	}
	return strings.Join(cols, ", ")
}

// mangaLatestVolumePosterExpr emits the manga-gated CASE override for a single
// poster column, aliased back to the original column name so the scan order and
// column set are unchanged.
func mangaLatestVolumePosterExpr(alias, col string) string {
	// NULLIF(...,'') on each operand: poster columns default to '' (empty
	// string), not NULL, so a plain COALESCE would surface a cover-less latest
	// chapter's empty poster instead of falling back to the series' own cover.
	// Mirrors the episode poster expressions above; trailing '' keeps the THEN
	// branch non-NULL.
	return "CASE WHEN " + alias + ".type = 'manga' THEN COALESCE(NULLIF((" +
		"SELECT c." + col + " FROM media_items c " +
		"JOIN manga_chapters mc ON mc.chapter_content_id = c.content_id " +
		"WHERE mc.series_content_id = " + alias + ".content_id " +
		"ORDER BY c.created_at DESC, c.content_id DESC LIMIT 1), ''), " +
		"NULLIF(" + alias + "." + col + ", ''), '') ELSE " + alias + "." + col + " END AS " + col
}

// scanMediaItems scans rows into MediaItem slices. Must match itemColumns order.
func scanMediaItems(rows pgx.Rows) ([]*models.MediaItem, error) {
	var items []*models.MediaItem
	for rows.Next() {
		var item models.MediaItem
		err := rows.Scan(
			&item.ContentID, &item.Type, &item.Title, &item.SortTitle, &item.OriginalTitle,
			&item.Year, &item.Genres, &item.ContentRating, &item.Runtime, &item.Overview, &item.Tagline,
			&item.DefaultMetadataLanguage, &item.OriginalLanguage, &item.LockedFields, &item.OverviewLanguage, &item.TaglineLanguage,
			&item.RatingIMDB, &item.RatingTMDB, &item.RatingRTCritic, &item.RatingRTAudience,
			&item.ImdbID, &item.TmdbID, &item.TvdbID,
			&item.PosterPath, &item.PosterThumbhash, &item.BackdropPath, &item.BackdropThumbhash, &item.LogoPath,
			&item.MetadataS3Path, &item.MetadataEtag, &item.SeasonCount,
			&item.Studios, &item.Networks, &item.Countries, &item.ReleaseDate, &item.FirstAirDate, &item.LastAirDate,
			&item.ShowStatus, &item.EpisodeLabels,
			&item.MatchedAt, &item.Status, &item.CreatedAt, &item.UpdatedAt,
			&item.AdvisoryAge, &item.AdvisorySource,
			&item.BannerPath, &item.ThumbPath, &item.ClearArtPath, &item.DiscPath,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning item: %w", err)
		}
		items = append(items, &item)
	}
	return items, rows.Err()
}

// trendingDiscoverEntry is a provider-agnostic external trending result.
type trendingDiscoverEntry struct {
	tmdbID    string
	imdbID    string
	tvdbID    string
	mediaType string // "movie" | "tv"
}

// newTrendingEntry normalizes a provider entry into a trendingDiscoverEntry,
// stringifying the numeric external IDs and dropping any that are unset (<= 0).
func newTrendingEntry(tmdbID, tvdbID int, imdbID, mediaType string) trendingDiscoverEntry {
	e := trendingDiscoverEntry{imdbID: imdbID, mediaType: mediaType}
	if tmdbID > 0 {
		e.tmdbID = strconv.Itoa(tmdbID)
	}
	if tvdbID > 0 {
		e.tvdbID = strconv.Itoa(tvdbID)
	}
	return e
}

// fetchTrendingDiscover surfaces external global trending (TMDB),
// mixing movies + series, matched to titles in the viewer's enabled libraries.
// A filter_type of "movie" or "series" keeps one of them. Every row reads the
// same mixed snapshot, so the filter runs before the display limit.
// The external fetch + ID resolution are cached briefly so it does not hit the
// upstream API on every home-page load.
func (f *Fetcher) fetchTrendingDiscover(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.TrendingDiscoverParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	source, window := canonicalTrendingKey(p.Source, p.Window)

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}

	orderedIDs, err := f.loadTrendingDiscoverContentIDs(ctx, source, window)
	if err != nil {
		return nil, 0, err
	}
	if len(orderedIDs) == 0 {
		return []*models.MediaItem{}, 0, nil
	}

	items, err := f.fetchItemsByContentIDsFiltered(ctx, orderedIDs, libraryID, libraryIDs, SectionConfigFilters{FilterType: p.FilterType}, filter)
	if err != nil {
		return nil, 0, err
	}

	// Re-order to trending rank (fetchItemsByContentIDs returns DB order) and
	// truncate to the section's display limit.
	ordered := orderMediaItems(items, orderedIDs)
	if len(ordered) > limit {
		ordered = ordered[:limit]
	}
	return ordered, len(ordered), nil
}

// loadTrendingDiscoverContentIDs returns the persisted, catalog-resolved content
// IDs for the canonical (source, window). It reads only the snapshot table; the
// upstream fetch happens out-of-band in TrendingRefresher. Returns nil when no
// snapshot reader is configured or no snapshot exists yet.
func (f *Fetcher) loadTrendingDiscoverContentIDs(ctx context.Context, source, window string) ([]string, error) {
	if f.TrendingSnapshots == nil {
		return nil, nil
	}
	snap, found, err := f.TrendingSnapshots.Get(ctx, source, window)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return snap.ContentIDs, nil
}

// orderedTrendingContentIDs maps trending entries to library content IDs in
// trending order, preferring TVDB (series) > TMDB > IMDb, de-duplicated.
func orderedTrendingContentIDs(entries []trendingDiscoverEntry, movieLookup, seriesLookup *catalog.ExternalIDLookup) []string {
	seen := make(map[string]struct{}, len(entries))
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		// Only movies and series are resolvable; skip anything else (TMDB
		// trending/all also returns media_type "person").
		var lookup *catalog.ExternalIDLookup
		isSeries := e.mediaType == "tv"
		switch e.mediaType {
		case "movie":
			lookup = movieLookup
		case "tv":
			lookup = seriesLookup
		default:
			continue
		}
		if lookup == nil {
			continue
		}
		var id string
		if isSeries && e.tvdbID != "" {
			id = lookup.ByTVDB[e.tvdbID]
		}
		if id == "" && e.tmdbID != "" {
			id = lookup.ByTMDB[e.tmdbID]
		}
		if id == "" && e.imdbID != "" {
			id = lookup.ByIMDb[e.imdbID]
		}
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (f *Fetcher) fetchTrending(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.TrendingParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	interval := "7 days"
	switch p.Window {
	case "24h":
		interval = "24 hours"
	case "7d", "":
		interval = "7 days"
	case "30d":
		interval = "30 days"
	}
	query, args := watchActivityQuery(s, libraryID, libraryIDs, filter, watchActivityScope{
		interval: interval,
		rank:     rankByViewers,
	})
	return f.queryWatchActivity(ctx, "trending", query, args)
}

// watchActivityQuery ranks titles by watch history inside interval. Watch
// history records an episode play against the episode, which has no
// media_items row, so plays are rolled up to their series first: every episode
// of a show counts toward the show. The library and access predicates apply to
// the resolved title before GROUP BY, so plays of titles outside the scope
// never enter the aggregate. A series is in scope by its own library
// membership, as for episode access elsewhere, so every play of its episodes
// counts. scope.rank picks the aggregate and its order; content ID breaks ties
// so the order is stable.
func watchActivityQuery(s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter, scope watchActivityScope) (string, []any) {
	var conditions []string
	var args []any
	argIdx := 1

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	conditions = append(conditions, catalog.MangaChapterExclusionWhere("mi"))

	conditions = append(conditions, fmt.Sprintf("uwh.watched_at > NOW() - $%d::interval", argIdx))
	args = append(args, scope.interval)
	argIdx++
	conditions = append(conditions, catalog.HistoryCountsAsWatchedSQL("uwh"))
	if scope.rank == rankByViewers || scope.rank == rankByPlays {
		// Rank by plays finished on this server, the rows the top-activity stats
		// count. The profile feed still includes marks and imports.
		conditions = append(conditions, "uwh.completed AND COALESCE(uwh.source, 'legacy') IN ('legacy', 'playback')")
	}

	if scope.userID > 0 {
		conditions = append(conditions, fmt.Sprintf("uwh.user_id = $%d", argIdx))
		args = append(args, scope.userID)
		argIdx++
	}

	if scope.profileID != "" {
		op := "="
		if scope.excludeProfile {
			op = "<>"
		}
		conditions = append(conditions, fmt.Sprintf("uwh.profile_id %s $%d", op, argIdx))
		args = append(args, scope.profileID)
		argIdx++
	}

	aggregate, orderBy := scope.rank.sql()

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}

	whereClause := "WHERE " + strings.Join(conditions, " AND ")

	query := fmt.Sprintf(
		`WITH wa AS (
			SELECT mi.content_id, %s
			FROM user_watch_history uwh
			LEFT JOIN episodes ep ON ep.content_id = uwh.media_item_id
			JOIN %s ON mi.content_id = COALESCE(ep.series_id, uwh.media_item_id)
			%s
			GROUP BY mi.content_id
		)
		SELECT %s FROM media_items mi JOIN wa ON wa.content_id = mi.content_id
		ORDER BY %s, mi.content_id LIMIT $%d`,
		aggregate, fromClause, whereClause, itemColumns("mi"), orderBy, argIdx,
	)
	args = append(args, limit)
	return query, args
}

// watchActivityScope selects the watch history a rail counts and how it ranks
// the per-title aggregate.
type watchActivityScope struct {
	interval string // Postgres interval, e.g. "7 days"
	rank     watchActivityRank
	// userID, when set, keeps only that account's history.
	userID int
	// profileID, when set, keeps only that profile's history, or with
	// excludeProfile every other profile's history.
	profileID      string
	excludeProfile bool
}

// watchActivityRank is how a watch-activity rail orders its titles.
type watchActivityRank int

const (
	// rankByViewers (Trending) ranks breadth first: how many profiles
	// watched a title, then how often.
	rankByViewers watchActivityRank = iota
	// rankByPlays (Most Watched) ranks raw volume: total plays.
	rankByPlays
	// rankByLatest (What Others Just Watched) ranks by each title's most
	// recent play.
	rankByLatest
)

// sql returns the per-title aggregate columns of wa and the ORDER BY over
// them. Only Trending counts distinct profiles: COUNT(DISTINCT) forces a sort
// of every play in the window, which the other ranks don't need.
func (r watchActivityRank) sql() (aggregate, orderBy string) {
	switch r {
	case rankByPlays:
		return "COUNT(*) AS plays", "wa.plays DESC"
	case rankByLatest:
		return "MAX(uwh.watched_at) AS latest", "wa.latest DESC"
	default:
		return "COUNT(DISTINCT uwh.profile_id) AS viewers, COUNT(*) AS plays", "wa.viewers DESC, wa.plays DESC"
	}
}

func (f *Fetcher) queryWatchActivity(ctx context.Context, rail, query string, args []any) ([]*models.MediaItem, int, error) {
	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("fetching %s: %w", rail, err)
	}
	defer rows.Close()
	items, err := scanMediaItems(rows)
	if err != nil {
		return nil, 0, err
	}
	return items, len(items), nil
}

// fetchProfileActivityFeed lists recent watches by every other profile on the
// server (household mode) or by one pinned profile. The pinned profile_id is
// saved section config, so it resolves only to a profile on the caller's
// account: pinning another account's profile lists nothing.
func (f *Fetcher) fetchProfileActivityFeed(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.ProfileActivityFeedParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	target := p.ProfileID

	// Household mode (target == "") leaks all history when caller is unauthenticated.
	if target == "" && profileID == "" {
		return []*models.MediaItem{}, 0, nil
	}
	// A pinned profile needs an account to check it against.
	if target != "" && userID <= 0 {
		return []*models.MediaItem{}, 0, nil
	}

	// Household mode lists the last week of every other profile's plays; a
	// named profile shows its last month. Each title appears once, ordered by
	// its most recent play.
	scope := watchActivityScope{interval: "7 days", rank: rankByLatest, profileID: profileID, excludeProfile: true}
	if target != "" {
		scope = watchActivityScope{interval: "30 days", rank: rankByLatest, userID: userID, profileID: target}
	}
	query, args := watchActivityQuery(s, libraryID, libraryIDs, filter, scope)
	return f.queryWatchActivity(ctx, "profile activity feed", query, args)
}

func (f *Fetcher) fetchNewToLibrary(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.NewToLibraryParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	days := p.LookbackDays
	if days <= 0 {
		days = 30
	}

	var conditions []string
	var args []any
	argIdx := 1

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	conditions = append(conditions, catalog.MangaChapterExclusionWhere("mi"))

	conditions = append(conditions, fmt.Sprintf("mi.created_at > NOW() - make_interval(days => $%d)", argIdx))
	args = append(args, days)
	argIdx++

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}

	whereClause := "WHERE " + strings.Join(conditions, " AND ")

	query := fmt.Sprintf(
		`SELECT %s FROM %s %s ORDER BY mi.created_at DESC, mi.content_id ASC LIMIT $%d`,
		itemColumns("mi"), fromClause, whereClause, argIdx,
	)
	args = append(args, limit)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("fetching new to library: %w", err)
	}
	defer rows.Close()
	items, err := scanMediaItems(rows)
	if err != nil {
		return nil, 0, err
	}
	return items, len(items), nil
}

func (f *Fetcher) fetchMostWatched(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.MostWatchedParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	interval := "7 days"
	if p.Window == "month" {
		interval = "30 days"
	}
	query, args := watchActivityQuery(s, libraryID, libraryIDs, filter, watchActivityScope{
		interval: interval,
		rank:     rankByPlays,
	})
	return f.queryWatchActivity(ctx, "most watched", query, args)
}

// buildLibraryScope returns the FROM clause and membership predicates that
// constrain a section query to the requested library scope. Membership is
// checked with EXISTS / NOT EXISTS semi-joins rather than a row join: an item
// present in several in-scope libraries must produce exactly ONE result row
// (rails without a GROUP BY would otherwise return duplicates that eat limit
// slots), and the deny check must be item-level — with a row join, an item
// linked to both an allowed and a disabled library passes via the allowed
// membership row (see catalog audit 2026-05-01 §3 Pattern D, the same reason
// catalog's buildLibraryScopeJoin uses semi-joins). With no library named, the
// item must still belong to some library, so a stale or provisional
// media_items row left without memberships (its files removed) never shows on
// Home while its library pages already leave it out.
func buildLibraryScope(libraryID *int, libraryIDs []int, configLibraryIDs []int, disabledLibraryIDs []int, argIdx int) (string, []string, []any, int) {
	fromClause := "media_items mi"
	var conditions []string
	var args []any

	memberOfAny := func(ids []int) {
		conditions = append(conditions, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM media_item_libraries mil_scope_in WHERE mil_scope_in.content_id = mi.content_id AND mil_scope_in.media_folder_id = ANY($%d))",
			argIdx,
		))
		args = append(args, append([]int(nil), ids...))
		argIdx++
	}

	if libraryID != nil {
		memberOfAny([]int{*libraryID})
	}

	if len(configLibraryIDs) > 0 && libraryID == nil {
		memberOfAny(configLibraryIDs)
	}

	if libraryIDs != nil {
		if len(libraryIDs) == 0 {
			conditions = append(conditions, "1 = 0")
			return fromClause, conditions, args, argIdx
		}
		memberOfAny(libraryIDs)
	}

	if libraryID == nil && libraryIDs == nil && len(configLibraryIDs) == 0 {
		conditions = append(conditions,
			"EXISTS (SELECT 1 FROM media_item_libraries mil_scope_any WHERE mil_scope_any.content_id = mi.content_id)",
		)
	}

	if len(disabledLibraryIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf(
			"NOT EXISTS (SELECT 1 FROM media_item_libraries mil_scope_out WHERE mil_scope_out.content_id = mi.content_id AND mil_scope_out.media_folder_id = ANY($%d))",
			argIdx,
		))
		args = append(args, append([]int(nil), disabledLibraryIDs...))
		argIdx++
	}

	return fromClause, conditions, args, argIdx
}

// applyConfigTypeFilter adds a WHERE condition for the config's filter_type.
func applyConfigTypeFilter(alias string, filterType string, conditions *[]string, args *[]any, argIdx *int) {
	if filterType == "" {
		return
	}
	*conditions = append(*conditions, fmt.Sprintf("%s.type = $%d", alias, *argIdx))
	*args = append(*args, filterType)
	*argIdx++
}

// applySectionTypeFilter limits alias to the item types the section config
// keeps to; an unscoped config adds no condition.
func applySectionTypeFilter(alias string, cfgFilters SectionConfigFilters, conditions *[]string, args *[]any, argIdx *int) {
	if cfgFilters.FilterType != "" {
		applyConfigTypeFilter(alias, cfgFilters.FilterType, conditions, args, argIdx)
		return
	}
	applyMediaTypesFilter(alias, cfgFilters.GroupItemTypes(), conditions, args, argIdx)
}

// applyMediaTypesFilter limits alias to the given item types; nil adds no
// condition.
func applyMediaTypesFilter(alias string, types []string, conditions *[]string, args *[]any, argIdx *int) {
	if len(types) == 0 {
		return
	}
	*conditions = append(*conditions, fmt.Sprintf("%s.type = ANY($%d)", alias, *argIdx))
	*args = append(*args, types)
	*argIdx++
}

const (
	// seasonalSeedCount is how many of a list's most popular owned titles
	// define its theme for the recommendation fill.
	seasonalSeedCount = 40
	// seasonalNeighborScanMin is the fewest nearest titles the fill scans; the
	// median-seed cutoff and the section's scope then trim them.
	seasonalNeighborScanMin = 80
)

// fetchSeasonalThemed returns items for a seasonal_themed section: the titles
// of the in-season list the library owns, most popular on IMDb first. Unless
// the row is set to lists only, a row the list cannot fill is topped up with
// the library's closest matches to the list's theme by recommendation
// embedding. Off season (nothing picked) the section is empty and the API
// drops it.
func (f *Fetcher) fetchSeasonalThemed(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.SeasonalThemedParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	pick, ok := recipes.ActiveSeasonalPick(p, f.now())
	if !ok || f.SeasonalLists == nil || f.SeasonalResolver == nil {
		return []*models.MediaItem{}, 0, nil
	}
	snapshot, found, err := f.SeasonalLists.Get(ctx, pick.ListURL)
	if err != nil {
		return nil, 0, fmt.Errorf("seasonal_themed list: %w", err)
	}
	if !found || len(snapshot.Entries) == 0 {
		return []*models.MediaItem{}, 0, nil
	}
	listIDs, err := resolveSeasonalEntries(ctx, f.SeasonalResolver, snapshot.Entries)
	if err != nil {
		return nil, 0, err
	}

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}
	items, err := f.fetchItemsByContentIDs(ctx, listIDs, libraryID, libraryIDs, filter)
	if err != nil {
		return nil, 0, err
	}
	items = orderMediaItems(items, listIDs)
	if len(items) < limit && !p.UsesListsOnly() && f.SeasonalNeighbors != nil && len(listIDs) > 0 {
		items = append(items, f.seasonalNeighborItems(ctx, listIDs, limit-len(items), limit, libraryID, libraryIDs, filter)...)
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return items, len(items), nil
}

// seasonalNeighborItems returns up to want library titles near the theme of
// the list's most popular owned titles, nearest first. The fill is best
// effort: a failure leaves the row with its list titles.
func (f *Fetcher) seasonalNeighborItems(ctx context.Context, listIDs []string, want, limit int, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) []*models.MediaItem {
	seeds := listIDs[:min(len(listIDs), seasonalSeedCount)]
	// Scan only the row's libraries, so a library page's fill is not spent on
	// titles the item fetch below would drop.
	scope := collectionRailQueryAccess(filter, libraryID, libraryIDs)
	neighbors, err := f.SeasonalNeighbors.ThemeNeighbors(ctx, seeds, max(limit*4, seasonalNeighborScanMin), scope)
	if err != nil {
		slog.WarnContext(ctx, "seasonal row: recommendation fill failed", "error", err)
		return nil
	}
	onList := make(map[string]bool, len(listIDs))
	for _, id := range listIDs {
		onList[id] = true
	}
	ids := make([]string, 0, len(neighbors))
	for _, n := range neighbors {
		if !onList[n.MediaItemID] {
			ids = append(ids, n.MediaItemID)
		}
	}
	items, err := f.fetchItemsByContentIDs(ctx, ids, libraryID, libraryIDs, filter)
	if err != nil {
		slog.WarnContext(ctx, "seasonal row: loading recommendation fill failed", "error", err)
		return nil
	}
	items = orderMediaItems(items, ids)
	if len(items) > want {
		items = items[:want]
	}
	return items
}

// fetchMoodCollection returns items for a mood_collection section: titles in
// any of the mood's genres that clear its TMDB rating floor and vote minimum.
func (f *Fetcher) fetchMoodCollection(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.MoodCollectionParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}

	info, ok := recipes.MoodByKey(p.Mood)
	if !ok {
		return []*models.MediaItem{}, 0, nil
	}

	limit, pool := discoveryLimits(s)
	items, err := catalog.NewDiscoveryRepository(f.pool).ListByRatingThreshold(ctx, catalog.RatingFilter{
		Min:        info.MinRating,
		MinVotes:   recipes.DiscoveryMinVotes,
		Types:      []string{"movie", "series"},
		GenresAny:  info.GenresAny,
		Limit:      pool,
		LibraryID:  libraryID,
		LibraryIDs: libraryIDs,
		Filter:     filter,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("mood_collection query: %w", err)
	}
	items = dailyBestOf(items, limit, "mood_collection|"+info.Key, f.now())
	return items, len(items), nil
}

// fetchShortWatches returns well-rated movies whose runtime fits under the
// configured cap — a "fits in a short evening" rail.
func (f *Fetcher) fetchShortWatches(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.ShortWatchesParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	if p.MaxMinutes <= 0 {
		p.MaxMinutes = 95
	}
	minRating := p.MinRating
	if minRating == 0 {
		minRating = 6.0
	}

	limit, pool := discoveryLimits(s)
	items, err := catalog.NewDiscoveryRepository(f.pool).ListByRatingThreshold(ctx, catalog.RatingFilter{
		Min:        minRating,
		MinVotes:   recipes.DiscoveryMinVotes,
		Types:      []string{"movie"},
		MaxRuntime: p.MaxMinutes,
		Limit:      pool,
		LibraryID:  libraryID,
		LibraryIDs: libraryIDs,
		Filter:     filter,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("fetching short watches: %w", err)
	}
	items = dailyBestOf(items, limit, string(s.SectionType), f.now())
	return items, len(items), nil
}

// fetchAnniversaries returns movies whose release month matches the current
// month and whose age is a round milestone (default: multiples of 5 years).
// Series are excluded: first_air_date is a free-text column, so anniversary
// math on it would be unreliable.
func (f *Fetcher) fetchAnniversaries(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	var p recipes.AnniversariesParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	milestone := p.MilestoneYears
	if milestone <= 0 {
		milestone = 5
	}

	now := f.now()

	var conditions []string
	var args []any
	argIdx := 1

	conditions = append(conditions,
		"mi.type = 'movie'",
		"mi.release_date IS NOT NULL",
		fmt.Sprintf("EXTRACT(MONTH FROM mi.release_date)::int = $%d", argIdx),
		fmt.Sprintf("EXTRACT(YEAR FROM mi.release_date)::int < $%d", argIdx+1),
	)
	args = append(args, int(now.Month()), now.Year())
	argIdx += 2

	if milestone > 1 {
		conditions = append(conditions, fmt.Sprintf("($%d - EXTRACT(YEAR FROM mi.release_date)::int) %% $%d = 0", argIdx, argIdx+1))
		args = append(args, now.Year(), milestone)
		argIdx += 2
	}

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}

	query := fmt.Sprintf(
		`SELECT %s FROM %s WHERE %s ORDER BY %s LIMIT $%d`,
		itemColumns("mi"), fromClause, strings.Join(conditions, " AND "), catalog.RatedOrder, argIdx,
	)
	args = append(args, limit)

	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("fetching anniversaries: %w", err)
	}
	defer rows.Close()

	items, err := scanMediaItems(rows)
	if err != nil {
		return nil, 0, err
	}
	return items, len(items), nil
}

// A full probe means there may be more plays. Only a shorter probe can
// identify every series the profile has watched.
const returningShowsHistoryProbe = 512

// fetchReturningShows returns series the profile has watched that received a
// brand-new season (newer than any the profile has watched, with at least one
// present file) within the lookback window, newest arrivals first.
//
// A season arrives with its first episode, so later episodes of it don't bring
// the series back. The time is episode_availability.released_at, as for Next
// Up's nextUpReleaseLateral: a library's first scan is not an arrival, and
// neither is a replaced file. episodes.created_at can't stand in for it: the
// provider can list a season months before its first file.
func (f *Fetcher) fetchReturningShows(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, userID int, profileID string, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if userID <= 0 || profileID == "" {
		return []*models.MediaItem{}, 0, nil
	}

	var p recipes.ReturningShowsParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	days := p.LookbackDays
	if days <= 0 {
		days = 30
	}

	// The new season's arrival and file must both be in libraries the viewer
	// can actually reach: section scope intersected with the viewer's allowed
	// set, minus disabled libraries. Without this, a file that only exists in
	// an out-of-scope folder would surface the series here.
	scopeIDs := libraryIDs
	if libraryID != nil {
		scopeIDs = []int{*libraryID}
	}
	allowedFolders, none := filter.LibraryScope(scopeIDs)
	if none {
		return []*models.MediaItem{}, 0, nil
	}

	var conditions []string
	var args []any

	// $1..$3 are shared by several subqueries below.
	args = append(args, userID, profileID, days)
	argIdx := 4

	arrivalScopeCond, fileScopeCond := "", ""
	if len(allowedFolders) > 0 {
		arrivalScopeCond += fmt.Sprintf(" AND lib.id = ANY($%d)", argIdx)
		fileScopeCond += fmt.Sprintf(" AND mf.media_folder_id = ANY($%d)", argIdx)
		args = append(args, allowedFolders)
		argIdx++
	}
	if len(filter.DisabledLibraryIDs) > 0 {
		arrivalScopeCond += fmt.Sprintf(" AND NOT (lib.id = ANY($%d))", argIdx)
		fileScopeCond += fmt.Sprintf(" AND NOT (mf.media_folder_id = ANY($%d))", argIdx)
		args = append(args, filter.DisabledLibraryIDs)
		argIdx++
	}

	conditions = append(conditions, "mi.type = 'series'", "new_season.arrived_at IS NOT NULL")

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}

	// Use the profile's plays themselves when the whole history fits in one
	// bounded index read. Otherwise start from series with a release in the
	// window and, as in seriesWatchCountsSQL, read the profile's plays of
	// each by episode ID range, plus the IDs from
	// idx_episodes_series_unanchored_id. An ID in range can now belong to
	// another series, so check the current parent. OFFSET 0 keeps this a
	// pair of index probes per candidate instead of allowing the planner to
	// read the profile's entire history.
	//
	// A season counts only if its earliest availability row is a release.
	// The table keeps rows for deleted libraries and episodes removed by a
	// match correction, so join both. Episodes join by number: one created
	// again keeps its row under the old ID.
	query := fmt.Sprintf(
		`WITH plays AS MATERIALIZED (
			SELECT user_id, profile_id, media_item_id, watched_at FROM user_watch_history
			WHERE user_id = $1 AND profile_id = $2
			ORDER BY media_item_id
			LIMIT %[1]d
		), candidates AS MATERIALIZED (
			SELECT DISTINCT ea.series_id
			FROM episode_availability ea
			JOIN media_folders lib ON lib.id = ea.library_id
			WHERE (SELECT COUNT(*) FROM plays) = %[1]d
			  AND ea.released_at > NOW() - make_interval(days => $3)
			  AND ea.season_number > 0%s
		), watched AS MATERIALIZED (
			SELECT we.series_id, MAX(we.season_number) AS max_season
			FROM plays uwh JOIN episodes we ON we.content_id = uwh.media_item_id
			WHERE (SELECT COUNT(*) FROM plays) < %[1]d
			  AND `+catalog.HistoryCountsAsWatchedSQL("uwh")+`
			GROUP BY we.series_id
			UNION ALL
			SELECT s.series_id, MAX(we.season_number)
			FROM candidates s
			CROSS JOIN LATERAL (
				SELECT h.user_id, h.profile_id, h.media_item_id, h.watched_at
				FROM user_watch_history h
				WHERE h.user_id = $1 AND h.profile_id = $2
				  AND h.media_item_id >= ('episode-' || substr(s.series_id, 8) || '-') COLLATE "C"
				  AND h.media_item_id < ('episode-' || substr(s.series_id, 8) || '.') COLLATE "C"
				UNION ALL
				SELECT h.user_id, h.profile_id, h.media_item_id, h.watched_at
				FROM user_watch_history h
				WHERE h.user_id = $1 AND h.profile_id = $2
				  AND h.media_item_id = ANY(ARRAY(
					SELECT e.content_id FROM episodes e
					WHERE e.series_id = s.series_id
					  AND NOT starts_with(e.content_id, 'episode-' || substr(e.series_id, 8) || '-')
				  ))
				OFFSET 0
			) uwh
			JOIN episodes we ON we.content_id = uwh.media_item_id AND we.series_id = s.series_id
			WHERE `+catalog.HistoryCountsAsWatchedSQL("uwh")+`
			GROUP BY s.series_id
		)
		SELECT %[3]s FROM %s JOIN watched w ON w.series_id = mi.content_id
		CROSS JOIN LATERAL (
			SELECT MAX(s.arrived_at) AS arrived_at
			FROM (
				SELECT ea.season_number, MIN(ea.available_at) AS arrived_at
				FROM media_folders lib
				JOIN episode_availability ea ON ea.library_id = lib.id
				JOIN episodes e ON e.series_id = ea.series_id
				 AND e.season_number = ea.season_number
				 AND e.episode_number = ea.episode_number
				WHERE ea.series_id = mi.content_id
				  AND ea.season_number > GREATEST(w.max_season, 0)%s
				GROUP BY ea.season_number
				HAVING MIN(ea.available_at) = MIN(ea.released_at)
				   AND MIN(ea.available_at) > NOW() - make_interval(days => $3)
			) s
			WHERE EXISTS (
				SELECT 1
				FROM episodes ne
				JOIN media_files mf ON mf.episode_id = ne.content_id
				WHERE ne.series_id = mi.content_id
				  AND ne.season_number = s.season_number
				  AND mf.missing_since IS NULL%s
			)
		) new_season
		WHERE %s
		ORDER BY new_season.arrived_at DESC, mi.content_id ASC
		LIMIT $%d`,
		returningShowsHistoryProbe, arrivalScopeCond, itemColumns("mi"), fromClause,
		arrivalScopeCond, fileScopeCond, strings.Join(conditions, " AND "), argIdx,
	)
	args = append(args, limit)

	// The same plan now works for both short and long histories. PostgreSQL
	// prices the lateral probes high enough to trigger JIT, which takes
	// longer than the query itself.
	var items []*models.MediaItem
	err := readtx.Query(ctx, f.pool, query, args, func(rows pgx.Rows) error {
		var err error
		items, err = scanMediaItems(rows)
		return err
	}, readtx.NoJIT, readtx.GenericPlan)
	if err != nil {
		return nil, 0, fmt.Errorf("fetching returning shows: %w", err)
	}
	return items, len(items), nil
}

// fetchGenreRoulette is the title-less fallback used by fetchSection; FetchOne
// intercepts genre_roulette to surface the rotating genre in the row title,
// mirroring the editorial_spotlight flow.
func (f *Fetcher) fetchGenreRoulette(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	items, total, _, err := f.fetchGenreRouletteWithTitle(ctx, s, libraryID, libraryIDs, filter)
	return items, total, err
}

// fetchGenreRouletteWithTitle picks one of the library's top genres with the
// same deterministic bucket hashing as editorial_spotlight and returns its
// best-rated titles plus a display title carrying the active genre.
func (f *Fetcher) fetchGenreRouletteWithTitle(ctx context.Context, s ResolvedSection, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]*models.MediaItem, int, string, error) {
	var p recipes.GenreRouletteParams
	if len(s.Config) > 0 {
		_ = json.Unmarshal(s.Config, &p)
	}
	minRating := p.MinRating
	if minRating == 0 {
		minRating = 6.0
	}

	// The candidates depend on the rating floor, so it is part of the cache key.
	subject := "genre_roulette|min_rating=" + strconv.FormatFloat(minRating, 'f', -1, 64)
	cands, err := f.cachedEditorialCandidates(ctx, subject, libraryID, libraryIDs, filter, editorialCandidateCacheTTL,
		func(ctx context.Context, _ string, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]string, error) {
			return f.genreRouletteCandidates(ctx, minRating, libraryID, libraryIDs, filter)
		})
	if err != nil {
		return nil, 0, "", fmt.Errorf("genre_roulette candidates: %w", err)
	}
	if len(cands) == 0 {
		return []*models.MediaItem{}, 0, "", nil
	}

	days := editorialCadenceDays(p.RotationCadence)
	libKey := "all"
	switch {
	case libraryID != nil:
		libKey = strconv.Itoa(*libraryID)
	case len(libraryIDs) > 0:
		// Multi-library scopes must not share one rotation bucket, or two
		// differently-scoped roulette rows would always advance in lockstep.
		parts := make([]string, len(libraryIDs))
		for i, id := range libraryIDs {
			parts[i] = strconv.Itoa(id)
		}
		libKey = strings.Join(parts, ",")
	}
	idx := recipes.RotationIndex(f.now(), "genre_roulette|"+libKey, len(cands), days)
	genre := cands[idx]

	limit := s.ItemLimit
	if limit <= 0 {
		limit = 20
	}
	// The genre already rotates, so the row shows the genre's best titles
	// rather than a daily pick.
	items, err := catalog.NewDiscoveryRepository(f.pool).ListByRatingThreshold(ctx, catalog.RatingFilter{
		Min:        minRating,
		MinVotes:   recipes.DiscoveryMinVotes,
		Types:      genreRouletteTypes,
		GenresAny:  []string{genre},
		Limit:      limit,
		LibraryID:  libraryID,
		LibraryIDs: libraryIDs,
		Filter:     filter,
	})
	if err != nil {
		return nil, 0, "", fmt.Errorf("genre_roulette query: %w", err)
	}
	return items, len(items), editorialSpotlightDisplayTitle(s.Title, genre), nil
}

// genreRouletteTypes are the media types a Genre Roulette row shows.
var genreRouletteTypes = []string{"movie", "series"}

// genreRouletteCandidates returns the most common genres in scope among the
// titles the row could show (its types, rating floor, vote minimum and the
// filter's content scope), so the chosen genre can fill it, mirroring
// topStudioCandidates.
func (f *Fetcher) genreRouletteCandidates(ctx context.Context, minRating float64, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) ([]string, error) {
	query, args := genreRouletteCandidatesQuery(minRating, libraryID, libraryIDs, filter)
	rows, err := f.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying top genres: %w", err)
	}
	defer rows.Close()

	var genres []string
	for rows.Next() {
		var genre string
		if err := rows.Scan(&genre); err != nil {
			return nil, fmt.Errorf("scanning genre name: %w", err)
		}
		genres = append(genres, genre)
	}
	return genres, rows.Err()
}

// genreRouletteCandidatesQuery builds the SQL statement and bind args for
// genreRouletteCandidates.
func genreRouletteCandidatesQuery(minRating float64, libraryID *int, libraryIDs []int, filter catalog.AccessFilter) (string, []any) {
	var conditions []string
	var args []any
	argIdx := 1

	fromClause, libConditions, libArgs, newArgIdx := buildLibraryScope(libraryID, libraryIDs, nil, filter.DisabledLibraryIDs, argIdx)
	conditions = append(conditions, libConditions...)
	args = append(args, libArgs...)
	argIdx = newArgIdx
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)
	catalog.AppendContentScope(&conditions, &args, &argIdx, filter)
	catalog.AppendTMDBRatingFloor(&conditions, &args, &argIdx, minRating, recipes.DiscoveryMinVotes)
	conditions = append(conditions, fmt.Sprintf("mi.type = ANY($%d)", argIdx))
	args = append(args, genreRouletteTypes)
	argIdx++

	args = append(args, editorialCandidateLimit)
	query := fmt.Sprintf(`
		SELECT genre
		FROM (
			SELECT unnest(mi.genres) AS genre
			FROM %s
			WHERE mi.genres IS NOT NULL
			  AND %s
		) sub
		GROUP BY genre
		ORDER BY COUNT(*) DESC
		LIMIT $%d
	`, fromClause, strings.Join(conditions, " AND "), argIdx)
	return query, args
}

// mangaChapterSeriesMetaQuery resolves the owning manga series for chapter
// items (type='ebook' rows linked via manga_chapters) appearing on section
// cards, so continue-reading surfaces can show the series instead of the
// chapter's raw file title.
const mangaChapterSeriesMetaQuery = `
	SELECT mc.chapter_content_id, mc.series_content_id, si.title
	FROM manga_chapters mc
	JOIN media_items si ON si.content_id = mc.series_content_id
	WHERE mc.chapter_content_id = ANY($1)
`

// FetchMangaChapterSeriesMeta returns series linkage keyed by chapter content
// id. IDs that are not manga chapters simply have no entry.
func (f *Fetcher) FetchMangaChapterSeriesMeta(ctx context.Context, ids []string) (map[string]SectionItemMeta, error) {
	meta := make(map[string]SectionItemMeta, len(ids))
	if f == nil || f.pool == nil || len(ids) == 0 {
		return meta, nil
	}
	rows, err := f.pool.Query(ctx, mangaChapterSeriesMetaQuery, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var chapterID, seriesID, seriesTitle string
		if err := rows.Scan(&chapterID, &seriesID, &seriesTitle); err != nil {
			return nil, err
		}
		id := seriesID
		meta[chapterID] = SectionItemMeta{SeriesID: &id, SeriesTitle: seriesTitle}
	}
	return meta, rows.Err()
}

// applyMangaChapterSeriesMeta resolves the owning manga series for any chapter
// (ebook) items in the set and merges SeriesID/SeriesTitle into the existing
// itemMeta, preserving the progress fields already populated there. Lets the
// shared series-collapse group multiple in-progress chapters of one manga.
func (f *Fetcher) applyMangaChapterSeriesMeta(ctx context.Context, items []*models.MediaItem, itemMeta map[string]SectionItemMeta) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && item.Type == "ebook" && strings.TrimSpace(item.ContentID) != "" {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return
	}
	seriesMeta, err := f.FetchMangaChapterSeriesMeta(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "continue-reading: manga series linkage lookup failed", "component", "sections", "error", err)
		return
	}
	for chapterID, sm := range seriesMeta {
		m := itemMeta[chapterID]
		m.SeriesID = sm.SeriesID
		m.SeriesTitle = sm.SeriesTitle
		itemMeta[chapterID] = m
	}
}
