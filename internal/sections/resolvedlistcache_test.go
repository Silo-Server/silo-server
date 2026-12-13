package sections

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
)

func getOrRefresh(ctx context.Context, key string, now time.Time, emptyTTL, maxStale time.Duration, loader resolvedListLoader) ([]*models.MediaItem, int, error) {
	return getOrRefreshChecked(ctx, key, now, emptyTTL, maxStale, loader, nil)
}

func mediaItems(ids ...string) []*models.MediaItem {
	items := make([]*models.MediaItem, 0, len(ids))
	for _, id := range ids {
		items = append(items, &models.MediaItem{ContentID: id})
	}
	return items
}

func itemIDs(items []*models.MediaItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ContentID)
	}
	return ids
}

func staticLoader(items []*models.MediaItem, calls *int64) resolvedListLoader {
	return func(context.Context) ([]*models.MediaItem, int, error) {
		if calls != nil {
			atomic.AddInt64(calls, 1)
		}
		return items, len(items), nil
	}
}

// TestResolvedListCacheInvalidationReleasesSupersededEntries verifies a
// generation bump actually frees the entries it obsoletes — a long rescan bumps
// the generation every 30s, well inside the 15-minute TTL, so leaving them for
// the expiry sweep would keep many generations of every (library × scope) entry
// resident at once. Generation-independent entries must survive.
func TestResolvedListCacheInvalidationReleasesSupersededEntries(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	clock := time.Unix(1_700_000_000, 0)
	resolvedListInvalidationMu.Lock()
	resolvedListNow = func() time.Time { return clock }
	resolvedListInvalidationMu.Unlock()

	recent := ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}
	genre := ResolvedSection{SectionType: SectionGenre, ItemLimit: 20}

	prime := func(key string) {
		t.Helper()
		if _, _, err := getOrRefresh(context.Background(), key, clock, 0, resolvedListMaxStale, staticLoader(mediaItems("cached"), nil)); err != nil {
			t.Fatalf("prime %q: %v", key, err)
		}
		if _, ok := resolvedListGet(key); !ok {
			t.Fatalf("entry %q should be cached right after priming", key)
		}
	}

	// Several access scopes of the generation-scoped rail, plus one rail that is
	// not generation scoped.
	var oldKeys []string
	for _, libraries := range [][]int{{1}, {2}, {3}} {
		key := resolvedListCacheKey(recent, nil, libraries, catalog.AccessFilter{})
		prime(key)
		oldKeys = append(oldKeys, key)
	}
	genreKey := resolvedListCacheKey(genre, nil, []int{1}, catalog.AccessFilter{})
	prime(genreKey)

	InvalidateResolvedListCache()

	for _, key := range oldKeys {
		if _, ok := resolvedListGet(key); ok {
			t.Fatalf("superseded entry %q was not released", key)
		}
	}
	if _, ok := resolvedListGet(genreKey); !ok {
		t.Fatal("generation-independent entry must survive an invalidation")
	}

	// The new generation caches normally and is itself released by the next bump.
	newKey := resolvedListCacheKey(recent, nil, []int{1}, catalog.AccessFilter{})
	resolvedListSet(newKey, mediaItems("refreshed"), 1, clock, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	clock = clock.Add(resolvedListInvalidationInterval)
	InvalidateResolvedListCache()
	if _, ok := resolvedListGet(newKey); ok {
		t.Fatal("second bump did not release the previous generation's entry")
	}
	if _, ok := resolvedListGet(genreKey); !ok {
		t.Fatal("generation-independent entry must survive repeated invalidations")
	}
	// Idle scopes retain only their original lifetime across invalidations.
	clock = clock.Add(resolvedListTTL)
	InvalidateResolvedListCache()
	resolvedListCacheMu.RLock()
	size := len(resolvedListCache)
	resolvedListCacheMu.RUnlock()
	if size != 1 {
		t.Fatalf("cache holds %d entries after three bumps, want 1 (the generation-independent rail)", size)
	}
}

func TestResolvedListCacheInvalidationDebouncesScanBursts(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	now := time.Unix(1_700_000_000, 0)
	resolvedListInvalidationMu.Lock()
	resolvedListNow = func() time.Time { return now }
	resolvedListInvalidationMu.Unlock()

	var callers sync.WaitGroup
	for range 100 {
		callers.Add(1)
		go func() {
			defer callers.Done()
			InvalidateResolvedListCache()
		}()
	}
	callers.Wait()
	if got := resolvedListGeneration.Load(); got != 1 {
		t.Fatalf("generation after burst = %d, want 1", got)
	}

	now = now.Add(29 * time.Second)
	InvalidateResolvedListCache()
	if got := resolvedListGeneration.Load(); got != 1 {
		t.Fatalf("generation inside debounce window = %d, want 1", got)
	}

	now = now.Add(time.Second)
	InvalidateResolvedListCache()
	if got := resolvedListGeneration.Load(); got != 2 {
		t.Fatalf("generation at debounce boundary = %d, want 2", got)
	}
}

func TestResolvedListCacheInvalidationRunsTrailingEdgeWithoutAnotherEvent(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	now := time.Unix(1_700_000_000, 0)
	var scheduled func()
	resolvedListInvalidationMu.Lock()
	resolvedListNow = func() time.Time { return now }
	resolvedListScheduleInvalidation = func(_ time.Duration, callback func()) func() {
		scheduled = callback
		return func() { scheduled = nil }
	}
	resolvedListInvalidationMu.Unlock()

	InvalidateResolvedListCache()
	now = now.Add(10 * time.Second)
	InvalidateResolvedListCache()
	if scheduled == nil {
		t.Fatal("suppressed invalidation did not schedule a trailing edge")
	}
	if got := resolvedListGeneration.Load(); got != 1 {
		t.Fatalf("generation before trailing edge = %d, want 1", got)
	}

	now = now.Add(20 * time.Second)
	scheduled()
	if got := resolvedListGeneration.Load(); got != 2 {
		t.Fatalf("generation after trailing edge = %d, want 2", got)
	}
}

func TestResolvedListCacheInvalidationIsolatesInflightRefresh(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	resolved := ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}
	base := time.Unix(1_700_000_000, 0)
	oldKey := resolvedListCacheKey(resolved, nil, []int{7}, catalog.AccessFilter{})
	if _, _, err := getOrRefresh(context.Background(), oldKey, base, 0, resolvedListMaxStale, staticLoader(mediaItems("old"), nil)); err != nil {
		t.Fatalf("prime old generation: %v", err)
	}

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	refreshDone := make(chan struct{})
	oldRefresh := func(context.Context) ([]*models.MediaItem, int, error) {
		close(refreshStarted)
		<-releaseRefresh
		close(refreshDone)
		return mediaItems("late-stale"), 1, nil
	}
	if items, _, err := getOrRefresh(context.Background(), oldKey, base.Add(6*time.Minute), 0, resolvedListMaxStale, oldRefresh); err != nil || itemIDs(items)[0] != "old" {
		t.Fatalf("start old refresh: items %v, err %v", itemIDs(items), err)
	}
	<-refreshStarted

	InvalidateResolvedListCache()
	newKey := resolvedListCacheKey(resolved, nil, []int{7}, catalog.AccessFilter{})
	if _, _, err := getOrRefresh(context.Background(), newKey, base.Add(6*time.Minute), 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil)); err != nil {
		t.Fatalf("load active generation: %v", err)
	}
	close(releaseRefresh)
	<-refreshDone

	if !waitFor(2*time.Second, func() bool {
		entry, ok := resolvedListGet(oldKey)
		return ok && len(entry.items) == 1 && entry.items[0].ContentID == "late-stale"
	}) {
		t.Fatal("old generation refresh did not finish")
	}
	active, _, err := getOrRefresh(context.Background(), newKey, base.Add(6*time.Minute), 0, resolvedListMaxStale, func(context.Context) ([]*models.MediaItem, int, error) {
		t.Fatal("late old-generation refresh repopulated the active key")
		return nil, 0, nil
	})
	if err != nil || len(active) != 1 || active[0].ContentID != "fresh" {
		t.Fatalf("active generation = %v, err %v", itemIDs(active), err)
	}
}

// TestResolvedListCacheKeyScopeStillIsolatesWithoutID is the SECURITY guarantee:
// with the section ID removed from the key, two requests that are identical
// except for access scope (library, max content rating, or allowed-content-ids)
// must STILL hash to distinct keys so one profile can never be served another's
// membership.
func TestResolvedListCacheKeyScopeStillIsolatesWithoutID(t *testing.T) {
	// Deliberately identical section identity to prove scope alone splits the key.
	resolved := ResolvedSection{ID: "same-id", SectionType: SectionRecentlyAdded, ItemLimit: 24, Config: json.RawMessage(`{"filter_type":"movie"}`)}
	base := catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	lib1, lib2 := 7, 8

	baseline := resolvedListCacheKey(resolved, &lib1, nil, base)

	// Different presentation library.
	if resolvedListCacheKey(resolved, &lib2, nil, base) == baseline {
		t.Fatalf("different library must isolate the key even with identical section ID")
	}
	// Different max content rating.
	rating := base
	rating.MaxContentRating = "R"
	if resolvedListCacheKey(resolved, &lib1, nil, rating) == baseline {
		t.Fatalf("different max content rating must isolate the key")
	}
	// Different allowed-content-ids (content-restricted profile).
	restricted := base
	restricted.AllowedContentIDs = []string{"c1", "c2"}
	if resolvedListCacheKey(resolved, &lib1, nil, restricted) == baseline {
		t.Fatalf("different allowed-content-ids must isolate the key")
	}
	// Different accessible library set.
	accessible := base
	accessible.AllowedLibraryIDs = []int{1, 2, 3}
	if resolvedListCacheKey(resolved, &lib1, nil, accessible) == baseline {
		t.Fatalf("different accessible library set must isolate the key")
	}
	// Different disabled library set.
	disabled := base
	disabled.DisabledLibraryIDs = []int{9}
	if resolvedListCacheKey(resolved, &lib1, nil, disabled) == baseline {
		t.Fatalf("different disabled library set must isolate the key")
	}
	// Different excluded media types.
	excluded := base
	excluded.ExcludedMediaTypes = []string{"audiobook"}
	if resolvedListCacheKey(resolved, &lib1, nil, excluded) == baseline {
		t.Fatalf("different excluded media types must isolate the key")
	}
}

// TestResolvedListCacheKeyContentBoundaries verifies the content-scoping access
// boundaries (AllowedContentIDs, NamePrefix) that the filter-driven builders
// enforce as SQL constraints each produce a distinct key, so a content-restricted
// profile can never be served an unrestricted profile's membership.
func TestResolvedListCacheKeyContentBoundaries(t *testing.T) {
	resolved := ResolvedSection{ID: "sec-1", SectionType: SectionGenre, ItemLimit: 20}
	base := catalog.AccessFilter{AllowedLibraryIDs: []int{1}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}

	// nil (unrestricted) vs empty (restrict-to-nothing) vs a concrete allow-list
	// must all differ, and two different allow-lists must differ.
	unrestricted := resolvedListCacheKey(resolved, nil, nil, base)

	restrictNone := base
	restrictNone.AllowedContentIDs = []string{}
	keyRestrictNone := resolvedListCacheKey(resolved, nil, nil, restrictNone)

	allowX := base
	allowX.AllowedContentIDs = []string{"c1", "c2"}
	keyAllowX := resolvedListCacheKey(resolved, nil, nil, allowX)

	allowY := base
	allowY.AllowedContentIDs = []string{"c3"}
	keyAllowY := resolvedListCacheKey(resolved, nil, nil, allowY)

	for _, pair := range [][2]string{
		{unrestricted, keyRestrictNone},
		{unrestricted, keyAllowX},
		{keyRestrictNone, keyAllowX},
		{keyAllowX, keyAllowY},
	} {
		if pair[0] == pair[1] {
			t.Fatalf("expected distinct keys for distinct content scopes, got identical %q", pair[0])
		}
	}

	// Order-independence: the same allow-list in a different order shares a key.
	allowXReordered := base
	allowXReordered.AllowedContentIDs = []string{"c2", "c1"}
	if resolvedListCacheKey(resolved, nil, nil, allowXReordered) != keyAllowX {
		t.Fatalf("allow-list key should be order-independent")
	}

	// NamePrefix is an access boundary too.
	prefixed := base
	prefixed.NamePrefix = "The "
	if resolvedListCacheKey(resolved, nil, nil, prefixed) == unrestricted {
		t.Fatalf("NamePrefix must change the cache key")
	}
}

// TestResolvedListCacheDefensiveCopy verifies a caller mutating the returned
// slice cannot corrupt the cached entry.
func TestResolvedListCacheDefensiveCopy(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	key := "defensive-copy"
	now := time.Unix(1_700_000_000, 0)

	got, _, err := getOrRefresh(context.Background(), key, now, 0, resolvedListMaxStale, staticLoader(mediaItems("x1", "x2"), nil))
	if err != nil {
		t.Fatalf("initial load: %v", err)
	}
	got[0] = &models.MediaItem{ContentID: "tampered"}

	reGot, _, err := getOrRefresh(context.Background(), key, now, 0, resolvedListMaxStale, func(context.Context) ([]*models.MediaItem, int, error) {
		t.Fatalf("loader should not run while entry is fresh")
		return nil, 0, nil
	})
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if reGot[0].ContentID != "x1" {
		t.Fatalf("cached entry was corrupted by caller mutation: got %q", reGot[0].ContentID)
	}
}

// TestResolvedListCacheCollectionUserExclusion verifies library collections are
// cacheable while user (profile-scoped) collections are not.
func TestResolvedListCacheCollectionUserExclusion(t *testing.T) {
	f := &Fetcher{}
	libraryCollection := ResolvedSection{
		SectionType: SectionCollection,
		Config:      mustJSON(t, SectionCollectionConfig{LibraryCollectionID: "lib-coll-1"}),
	}
	if !f.isCacheableSectionType(libraryCollection) {
		t.Fatalf("library collection should be cacheable")
	}

	userCollection := ResolvedSection{
		SectionType: SectionCollection,
		Config:      mustJSON(t, SectionCollectionConfig{UserCollectionID: "user-coll-1"}),
	}
	if f.isCacheableSectionType(userCollection) {
		t.Fatalf("user collection must NOT be cacheable (profile-scoped)")
	}
}

// TestResolvedListCacheStampede verifies N concurrent cold requests for the
// same key invoke the loader exactly once.
func TestResolvedListCacheStampede(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	key := "stampede"
	now := time.Unix(1_700_000_000, 0)

	const n = 50
	var calls int64
	release := make(chan struct{})
	loader := func(context.Context) ([]*models.MediaItem, int, error) {
		atomic.AddInt64(&calls, 1)
		// Block until every goroutine has entered singleflight so the collapse
		// window is guaranteed to overlap.
		<-release
		return mediaItems("shared"), 1, nil
	}

	var started sync.WaitGroup
	var finished sync.WaitGroup
	started.Add(n)
	finished.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer finished.Done()
			started.Done()
			items, _, err := getOrRefresh(context.Background(), key, now, 0, resolvedListMaxStale, loader)
			if err != nil {
				t.Errorf("stampede read: %v", err)
				return
			}
			if ids := itemIDs(items); len(ids) != 1 || ids[0] != "shared" {
				t.Errorf("stampede read returned %v, want [shared]", ids)
			}
		}()
	}

	// Give every goroutine time to reach the singleflight flight before letting
	// the single in-flight loader complete.
	started.Wait()
	time.Sleep(50 * time.Millisecond)
	close(release)
	finished.Wait()

	if got := atomic.LoadInt64(&calls); got != 1 {
		t.Fatalf("loader invoked %d times, want exactly 1", got)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshaling config: %v", err)
	}
	return b
}

// waitFor polls cond until it returns true or timeout elapses. Used instead of
// a fixed sleep to observe the async rebuild swap deterministically.
func waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return cond()
}

// TestBlockingRebuildDetachedFromLeaderCancellation verifies a cold-miss
// blocking rebuild survives the initiating request's cancellation: singleflight
// shares one build across every collapsed waiter, so the leader's client
// disconnecting must not fail the build. The leader itself stops waiting at
// once with its context's error, and a later caller reads the shared result.
func TestBlockingRebuildDetachedFromLeaderCancellation(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	loadErr := make(chan error, 1)
	loader := func(loadCtx context.Context) ([]*models.MediaItem, int, error) {
		calls.Add(1)
		close(entered)
		<-release
		// The loader honors ctx like the real fetchers do: without detachment
		// the leader's cancellation would fail the shared build here.
		loadErr <- loadCtx.Err()
		if err := loadCtx.Err(); err != nil {
			return nil, 0, err
		}
		return mediaItems("x1"), 1, nil
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	now := time.Unix(1_700_000_000, 0)
	ctx, cancel := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, _, err := getOrRefresh(ctx, "detach-key", now, 0, resolvedListMaxStale, loader)
		leaderDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the rebuild never started")
	}

	// The leader gives up while the build is still running.
	cancel()
	select {
	case err := <-leaderDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a canceled waiter kept waiting on the shared rebuild")
	}

	// A caller whose context is already done starts no second build.
	if _, _, err := getOrRefresh(ctx, "detach-key", now, 0, resolvedListMaxStale, loader); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled caller returned %v, want context.Canceled", err)
	}

	close(release)
	select {
	case err := <-loadErr:
		if err != nil {
			t.Fatalf("the detached build saw the leader's cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the rebuild never finished")
	}
	if !waitFor(5*time.Second, func() bool {
		_, ok := resolvedListGet("detach-key")
		return ok
	}) {
		t.Fatal("detached rebuild did not cache its result")
	}

	// A later caller reads the shared result without another build.
	items, total, err := getOrRefresh(context.Background(), "detach-key", now, 0, resolvedListMaxStale, loader)
	if err != nil {
		t.Fatalf("later caller: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ContentID != "x1" {
		t.Fatalf("unexpected result: items=%v total=%d", itemIDs(items), total)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("loader invoked %d times, want exactly 1", got)
	}
}

// TestBlockingRebuildPanicBecomesError verifies a loader panic on the
// detached build goroutine reaches the waiter as an error instead of
// crashing the process.
func TestBlockingRebuildPanicBecomesError(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	_, _, err := getOrRefresh(context.Background(), "panic-key", time.Unix(1_700_000_000, 0), 0, resolvedListMaxStale, func(context.Context) ([]*models.MediaItem, int, error) {
		panic("loader exploded")
	})
	if err == nil {
		t.Fatal("a panicking rebuild returned no error")
	}
	if _, ok := resolvedListGet("panic-key"); ok {
		t.Fatal("a panicking rebuild cached a result")
	}
}

// A subscriber-backed bus delivers the scan separately. Publishing must
// not consume the refresh window before that delivery.
func TestCatalogPublishLeavesRecentlyAddedForSubscriber(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()
	type deferredBus struct{ cache.EventBus }
	bus := cache.NewObservedEventBus(deferredBus{&cache.NoopEventBus{}})
	ObserveCatalogPublishes(bus)
	sec := ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}
	key := func() string { return resolvedListCacheKey(sec, nil, []int{7}, catalog.AccessFilter{}) }
	before := key()
	if err := bus.Publish(t.Context(), cache.ChannelCatalog, cache.Event{Type: cache.EventScanComplete}); err != nil {
		t.Fatal(err)
	}
	if key() != before {
		t.Fatal("publish refreshed Recently Added before subscriber delivery")
	}
	InvalidateResolvedListCache()
	if key() == before {
		t.Fatal("subscriber delivery did not refresh Recently Added")
	}
}

// A scan must not make every waiting client pay for the same expensive rebuild.
func TestResolvedListCacheScanRefreshServesBoundedMembership(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()
	now := time.Now()
	resolvedListNow = func() time.Time { return now }
	sec := ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}
	oldKey := resolvedListCacheKey(sec, nil, []int{7}, catalog.AccessFilter{})
	resolvedListSet(oldKey, mediaItems("old"), 1, now, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	bus := cache.NewObservedEventBus(&cache.NoopEventBus{})
	ObserveCatalogPublishes(bus)
	if err := bus.Publish(t.Context(), cache.ChannelCatalog, cache.Event{Type: cache.EventScanComplete}); err != nil {
		t.Fatal(err)
	}
	// No readers during this interval: a scan must not make an idle scope cold.
	now = now.Add(2 * time.Minute)
	key := resolvedListCacheKey(sec, nil, []int{7}, catalog.AccessFilter{})
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	loader := func(context.Context) ([]*models.MediaItem, int, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return mediaItems("new"), 1, nil
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	for range 100 {
		items, _, err := getOrRefresh(t.Context(), key, now, 0, resolvedListMaxStale, loader)
		if err != nil || !slices.Equal(itemIDs(items), []string{"old"}) {
			t.Fatalf("during refresh: %v, %v", itemIDs(items), err)
		}
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not start")
	}
	if calls.Load() != 1 {
		t.Fatalf("loaders = %d", calls.Load())
	}
	entry, _ := resolvedListGet(key)
	if !entry.expiresAt.Equal(now.Add(resolvedListInvalidationGrace)) {
		t.Fatalf("expiry = %s", entry.expiresAt)
	}
	otherKey := resolvedListCacheKey(sec, nil, []int{8}, catalog.AccessFilter{})
	if _, ok := resolvedListGet(otherKey); ok {
		t.Fatal("fallback crossed a library scope")
	}
	close(release)
	if !waitFor(2*time.Second, func() bool {
		e, ok := resolvedListGet(key)
		return ok && len(e.items) > 0 && e.items[0].ContentID == "new"
	}) {
		t.Fatal("fresh membership did not replace fallback")
	}
}

func TestResolvedListCacheScanGraceExpiresAfterFailedRefresh(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()
	now := time.Now()
	resolvedListNow = func() time.Time { return now }
	sec := ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}
	key := resolvedListCacheKey(sec, nil, []int{7}, catalog.AccessFilter{})
	resolvedListSet(key, mediaItems("old"), 1, now, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	InvalidateResolvedListCache()
	key = resolvedListCacheKey(sec, nil, []int{7}, catalog.AccessFilter{})
	_, _, err := getOrRefresh(t.Context(), key, now, 0, resolvedListMaxStale, func(context.Context) ([]*models.MediaItem, int, error) {
		return nil, 0, errors.New("test refresh failure")
	})
	if err != nil {
		t.Fatal(err)
	}
	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		_, running := resolvedListRefreshing[key]
		return !running
	}) {
		t.Fatal("failed refresh did not finish")
	}
	// Even when refreshes have produced no replacement, the grace deadline is
	// a hard boundary. A blocking load must supply the result after it.
	items, _, err := getOrRefresh(t.Context(), key, now.Add(resolvedListInvalidationGrace), 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil))
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) {
		t.Fatalf("after deadline: %v, %v", itemIDs(items), err)
	}
}

func TestResolvedListCacheScanPreservesConcurrentNewGenerationLoad(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()
	now := time.Now()
	sec := ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}
	oldKey := resolvedListCacheKey(sec, nil, []int{7}, catalog.AccessFilter{})
	resolvedListSet(oldKey, mediaItems("old"), 1, now, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	// Reproduce a reader finishing after namespace publication but before the
	// invalidator has acquired the cache lock to carry fallback entries.
	generation := resolvedListGeneration.Add(1)
	current := resolvedListCacheKey(sec, nil, []int{7}, catalog.AccessFilter{})
	resolvedListSet(current, mediaItems("fresh"), 1, now, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	resolvedListInvalidationMu.Lock()
	dropSupersededResolvedListEntries(generation)
	resolvedListInvalidationMu.Unlock()
	entry, ok := resolvedListGet(current)
	if !ok || !slices.Equal(itemIDs(entry.items), []string{"fresh"}) {
		t.Fatal("invalidation replaced the completed current-generation load")
	}
	if !entry.expiresAt.Equal(now.Add(resolvedListTTL)) {
		t.Fatal("invalidation shortened a fresh entry's lifetime")
	}
}

// TestEvictResolvedListItemsRebuildsOnlyListsWithTheItem covers an admin edit:
// every cached list holding the edited item, with or without a scan generation,
// rebuilds on its next read, and lists without it keep serving from the cache.
func TestEvictResolvedListItemsRebuildsOnlyListsWithTheItem(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	now := time.Unix(1_700_000_000, 0)
	added := resolvedListCacheKey(ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})
	released := resolvedListCacheKey(ResolvedSection{SectionType: SectionRecentlyReleased, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})
	other := resolvedListCacheKey(ResolvedSection{SectionType: SectionRecentlyReleased, ItemLimit: 20}, nil, []int{2}, catalog.AccessFilter{})
	episodes := resolvedListCacheKey(ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}, nil, []int{2}, catalog.AccessFilter{})
	for key, ids := range map[string][]string{
		added:    {"edited", "a"},
		released: {"b", "edited"},
		// An episode card shows its series' artwork.
		episodes: {"episode-tvdb-296762-1-5"},
		other:    {"c", "episode-tvdb-81189-1-1"},
	} {
		if _, _, err := getOrRefresh(context.Background(), key, now, 0, resolvedListMaxStale, staticLoader(mediaItems(ids...), nil)); err != nil {
			t.Fatalf("prime %q: %v", key, err)
		}
	}

	EvictResolvedListItems("edited", "series-tvdb-296762")

	var rebuilds int64
	for _, key := range []string{added, released, episodes} {
		items, _, err := getOrRefresh(context.Background(), key, now.Add(time.Minute), 0, resolvedListMaxStale, staticLoader(mediaItems("rebuilt"), &rebuilds))
		if err != nil || len(items) != 1 || items[0].ContentID != "rebuilt" {
			t.Fatalf("list with the edited item served %v, err %v; want a rebuild", itemIDs(items), err)
		}
	}
	if rebuilds != 3 {
		t.Fatalf("rebuilds = %d, want 3", rebuilds)
	}
	items, _, err := getOrRefresh(context.Background(), other, now.Add(time.Minute), 0, resolvedListMaxStale, func(context.Context) ([]*models.MediaItem, int, error) {
		t.Fatal("list without the edited item was rebuilt")
		return nil, 0, nil
	})
	if err != nil || len(items) != 2 || items[0].ContentID != "c" {
		t.Fatalf("unrelated list = %v, err %v", itemIDs(items), err)
	}
}

// TestEvictResolvedListItemsDropsLoadStartedBeforeTheEdit covers a background
// refresh that read the item before the edit and finishes after the eviction:
// its result must not be installed, or the old title would come back.
func TestEvictResolvedListItemsDropsLoadStartedBeforeTheEdit(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	base := time.Unix(1_700_000_000, 0)
	key := resolvedListCacheKey(ResolvedSection{SectionType: SectionRecentlyReleased, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})
	if _, _, err := getOrRefresh(context.Background(), key, base, 0, resolvedListMaxStale, staticLoader(mediaItems("edited"), nil)); err != nil {
		t.Fatalf("prime: %v", err)
	}

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})
	staleRefresh := func(context.Context) ([]*models.MediaItem, int, error) {
		close(refreshStarted)
		<-releaseRefresh
		return mediaItems("edited", "read-before-edit"), 2, nil
	}
	// Past refreshAfter: serves the cached list and starts a background load.
	if _, _, err := getOrRefresh(context.Background(), key, base.Add(6*time.Minute), 0, resolvedListMaxStale, staleRefresh); err != nil {
		t.Fatalf("start refresh: %v", err)
	}
	<-refreshStarted
	EvictResolvedListItems("edited")
	close(releaseRefresh)

	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		_, inflight := resolvedListRefreshing[key]
		return !inflight
	}) {
		t.Fatal("background refresh did not finish")
	}
	if entry, ok := resolvedListGet(key); ok {
		t.Fatalf("refresh started before the eviction installed %v", itemIDs(entry.items))
	}
}

// A request that arrives after an admin edit can join a cold rebuild that
// started before it. It must not be handed that rebuild's pre-edit list.
func TestEvictResolvedListItemsRetriesCallerThatJoinedAnOlderRebuild(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	now := time.Unix(1_700_000_000, 0)
	key := resolvedListCacheKey(ResolvedSection{SectionType: SectionRecentlyReleased, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})

	started := make(chan struct{})
	release := make(chan struct{})
	staleDone := make(chan []string, 1)
	go func() {
		items, _, _ := getOrRefresh(context.Background(), key, now, 0, resolvedListMaxStale, func(context.Context) ([]*models.MediaItem, int, error) {
			close(started)
			<-release
			return mediaItems("read-before-edit"), 1, nil
		})
		staleDone <- itemIDs(items)
	}()
	<-started
	EvictResolvedListItems("edited")

	freshDone := make(chan []string, 1)
	go func() {
		items, _, _ := getOrRefresh(context.Background(), key, now, 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil))
		freshDone <- itemIDs(items)
	}()
	// Give the second caller time to join the in-flight rebuild. If it hasn't
	// joined yet it starts its own rebuild, which also yields "fresh", so the
	// pause can't make this test fail spuriously.
	time.Sleep(20 * time.Millisecond) //nolint:forbidigo // singleflight exposes no signal for a caller joining a flight.
	close(release)

	if got := <-freshDone; len(got) != 1 || got[0] != "fresh" {
		t.Fatalf("caller after the eviction got %v, want a rebuild after the edit", got)
	}
	if got := <-staleDone; len(got) != 1 || got[0] != "read-before-edit" {
		t.Fatalf("caller before the eviction got %v", got)
	}
}

// Recently added TV rows hold only arrivals within the viewer's playback
// quality ceiling, so a row cached for a viewer with one must not be served
// to a viewer with another, or to one with none.
func TestRecentlyAddedCacheKeySeparatesQualityCeilings(t *testing.T) {
	recent := ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}
	keys := map[string]string{}
	for _, ceiling := range []string{"", "1080p", "2160p"} {
		key := resolvedListCacheKey(recent, nil, []int{1}, catalog.AccessFilter{MaxPlaybackQuality: ceiling})
		if other, ok := keys[key]; ok {
			t.Fatalf("ceilings %q and %q share the key %q", other, ceiling, key)
		}
		keys[key] = ceiling
	}
}

// Other rows can be empty for a moment while their source refreshes, so an
// empty one is still rebuilt on every read.
func TestEmptyNonSeasonalRowIsRebuiltOnEveryRead(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	if ttl := resolvedListEmptyTTL(SectionTrendingDiscover); ttl != 0 {
		t.Fatalf("trending empty TTL = %v, want 0", ttl)
	}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	loads := 0
	empty := func(context.Context) ([]*models.MediaItem, int, error) {
		loads++
		return nil, 0, nil
	}
	for range 2 {
		if _, _, err := getOrRefresh(t.Context(), "trending-empty", now, 0, resolvedListMaxStale, empty); err != nil {
			t.Fatal(err)
		}
	}
	if loads != 2 {
		t.Fatalf("an empty row loaded %d times in two reads, want 2", loads)
	}
}

// TestResolvedListCacheServesStaleRowDuringRebuild covers a generation-
// independent row (trending) read after it went idle past its hard expiry:
// every reader gets the previous list at once while exactly one background
// rebuild runs, and the rebuilt list replaces it. Past resolvedListMaxStale a
// read waits on the rebuild instead.
func TestResolvedListCacheServesStaleRowDuringRebuild(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	base := time.Unix(1_700_000_000, 0)
	key := resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})
	resolvedListSet(key, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())

	stale := base.Add(resolvedListTTL + 10*time.Minute)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	loader := func(context.Context) ([]*models.MediaItem, int, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return mediaItems("new"), 1, nil
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var readers sync.WaitGroup
	for range 20 {
		readers.Go(func() {
			// A reader that waits on the rebuild instead fails here.
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			items, _, err := getOrRefresh(ctx, key, stale, 0, resolvedListMaxStale, loader)
			if err != nil || !slices.Equal(itemIDs(items), []string{"old"}) {
				t.Errorf("stale read = %v, %v; want [old]", itemIDs(items), err)
			}
		})
	}
	readers.Wait()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("background rebuild did not start")
	}
	close(release)
	if !waitFor(2*time.Second, func() bool {
		e, ok := resolvedListGet(key)
		return ok && slices.Equal(itemIDs(e.items), []string{"new"})
	}) {
		t.Fatal("rebuilt list did not replace the stale one")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("rebuilds = %d, want 1", got)
	}

	// The staleness bound: an entry built resolvedListMaxStale ago is not served.
	other := resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, []int{2}, catalog.AccessFilter{})
	resolvedListSet(other, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	items, _, err := getOrRefresh(t.Context(), other, base.Add(resolvedListMaxStale), 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil))
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) {
		t.Fatalf("read past the staleness bound = %v, %v; want [fresh]", itemIDs(items), err)
	}
}

// The stale access check costs nothing before a row's hard expiry, and a
// check that fails never serves the unchecked list: the read blocks on the
// rebuild instead.
func TestResolvedListStaleCheckRunsOnlyPastExpiry(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	base := time.Unix(1_700_000_000, 0)
	key := resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, nil, catalog.AccessFilter{AllowedLibraryIDs: []int{1}})
	var checks atomic.Int32
	var refreshedFirst atomic.Bool
	checked := make(chan struct{})
	failing := func(context.Context, []*models.MediaItem) (bool, error) {
		checks.Add(1)
		resolvedListRefreshMu.Lock()
		refreshedFirst.Store(len(resolvedListRefreshing) > 0)
		resolvedListRefreshMu.Unlock()
		close(checked)
		return false, errors.New("database down")
	}
	resolvedListSet(key, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())

	// Inside the TTL, past the soft refresh point: served as is, unchecked.
	items, _, err := getOrRefreshChecked(t.Context(), key, base.Add(resolvedListTTL-time.Minute), 0, resolvedListMaxStale, staticLoader(mediaItems("old"), nil), failing)
	if err != nil || !slices.Equal(itemIDs(items), []string{"old"}) || checks.Load() != 0 {
		t.Fatalf("read inside the TTL = %v, %v after %d checks; want [old] unchecked", itemIDs(items), err, checks.Load())
	}
	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		return len(resolvedListRefreshing) == 0
	}) {
		t.Fatal("background refresh did not finish")
	}

	// The refresh replaced that entry; build another scope's at base.
	key = resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, nil, catalog.AccessFilter{AllowedLibraryIDs: []int{2}})
	resolvedListSet(key, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	load := func(ctx context.Context) ([]*models.MediaItem, int, error) {
		select {
		case <-checked:
			return mediaItems("fresh"), 1, nil
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	items, _, err = getOrRefreshChecked(t.Context(), key, base.Add(resolvedListTTL+time.Minute), 0, resolvedListMaxStale, load, failing)
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) || checks.Load() != 1 {
		t.Fatalf("stale read with a failing check = %v, %v after %d checks; want [fresh] after 1", itemIDs(items), err, checks.Load())
	}
	waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		return len(resolvedListRefreshing) == 0
	})
	// The blocking rebuild is the only load: a background one started before
	// the check, with the same build time, could finish last and replace it.
	if refreshedFirst.Load() {
		t.Fatal("a background rebuild started before the check")
	}
}

// TestResolvedListSetKeepsNewerBuild covers a background refresh and a
// blocking rebuild of one key overlapping: the load that started first must
// not replace the newer list when it finishes last.
func TestResolvedListSetKeepsNewerBuild(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	base := time.Unix(1_700_000_000, 0)
	epoch := resolvedListEvictionEpoch.Load()
	resolvedListSet("key", mediaItems("newer"), 1, base.Add(time.Minute), resolvedListTTL, resolvedListMaxStale, epoch, resolvedListCatalogRevision.Load())
	resolvedListSet("key", mediaItems("older"), 1, base, resolvedListTTL, resolvedListMaxStale, epoch, resolvedListCatalogRevision.Load())
	if entry, _ := resolvedListGet("key"); !slices.Equal(itemIDs(entry.items), []string{"newer"}) {
		t.Fatalf("cached = %v, want [newer]", itemIDs(entry.items))
	}

	// The same holds when the newer build was an empty, uncached rebuild: a
	// background refresh started before it must not bring the old list back.
	resetResolvedListCacheForTest()
	resolvedListSet("key", mediaItems("old"), 1, base, resolvedListTTL, 0, epoch, resolvedListCatalogRevision.Load())
	release, done := make(chan struct{}), make(chan struct{})
	older := func(context.Context) ([]*models.MediaItem, int, error) {
		defer close(done)
		<-release
		return mediaItems("older"), 1, nil
	}
	if _, _, err := getOrRefresh(t.Context(), "key", base.Add(10*time.Minute), 0, 0, older); err != nil {
		t.Fatal(err)
	}
	items, _, err := getOrRefresh(t.Context(), "key", base.Add(resolvedListTTL), 0, 0, staticLoader(nil, nil))
	if err != nil || len(items) != 0 {
		t.Fatalf("blocking rebuild = %v, %v; want no items", itemIDs(items), err)
	}
	// A sweep triggered through another key while the older refresh still
	// runs, however long after the rebuild, must keep the rebuild's entry.
	resolvedListSet("other", mediaItems("x"), 1, base.Add(resolvedListTTL+2*time.Minute), resolvedListTTL, resolvedListMaxStale, epoch, resolvedListCatalogRevision.Load())
	close(release)
	<-done
	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		_, inflight := resolvedListRefreshing["key"]
		return !inflight
	}) {
		t.Fatal("background refresh did not finish")
	}
	items, _, err = getOrRefresh(t.Context(), "key", base.Add(resolvedListTTL), 0, 0, staticLoader(nil, nil))
	if err != nil || len(items) != 0 {
		t.Fatalf("read after the older refresh = %v, %v; want no items", itemIDs(items), err)
	}
}

// TestResolvedListCacheEmptyRefreshDropsExpiredRow covers a row that really
// became empty: once the background rebuild past hard expiry confirms it, the
// stale list stops being served.
func TestResolvedListCacheEmptyRefreshDropsExpiredRow(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	base := time.Unix(1_700_000_000, 0)
	key := resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})
	resolvedListSet(key, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())

	stale := base.Add(resolvedListTTL + 10*time.Minute)
	empty := staticLoader(mediaItems(), nil)
	items, _, err := getOrRefresh(t.Context(), key, stale, 0, resolvedListMaxStale, empty)
	if err != nil || !slices.Equal(itemIDs(items), []string{"old"}) {
		t.Fatalf("stale read = %v, %v; want [old]", itemIDs(items), err)
	}
	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		_, inflight := resolvedListRefreshing[key]
		return !inflight
	}) {
		t.Fatal("background refresh did not finish")
	}

	items, _, err = getOrRefresh(t.Context(), key, stale, 0, resolvedListMaxStale, empty)
	if err != nil || len(items) != 0 {
		t.Fatalf("read after empty refresh = %v, %v; want no items", itemIDs(items), err)
	}

	// A refresh started before the hard expiry that comes back empty after it
	// ends the old list too.
	crossing := resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, []int{2}, catalog.AccessFilter{})
	resolvedListSet(crossing, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	resolvedListNow = func() time.Time { return base.Add(resolvedListTTL) }
	if _, _, err := getOrRefresh(t.Context(), crossing, base.Add(resolvedListTTL-time.Second), 0, resolvedListMaxStale, empty); err != nil {
		t.Fatal(err)
	}
	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		_, inflight := resolvedListRefreshing[crossing]
		return !inflight
	}) {
		t.Fatal("background refresh did not finish")
	}
	items, _, err = getOrRefresh(t.Context(), crossing, base.Add(resolvedListTTL), 0, resolvedListMaxStale, staticLoader(mediaItems("unexpected"), nil))
	if err != nil || slices.Contains(itemIDs(items), "old") {
		t.Fatalf("read after an empty refresh that finished past expiry = %v, %v; want no old list", itemIDs(items), err)
	}

	// An eviction of another item while the empty refresh loads doesn't keep
	// the old list: an empty result holds nothing the eviction changed.
	evicted := resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, []int{4}, catalog.AccessFilter{})
	resolvedListSet(evicted, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	resolvedListNow = func() time.Time { return stale }
	emptyAfterEviction := func(context.Context) ([]*models.MediaItem, int, error) {
		EvictResolvedListItems("unrelated")
		return nil, 0, nil
	}
	if _, _, err := getOrRefresh(t.Context(), evicted, stale, 0, resolvedListMaxStale, emptyAfterEviction); err != nil {
		t.Fatal(err)
	}
	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		_, inflight := resolvedListRefreshing[evicted]
		return !inflight
	}) {
		t.Fatal("background refresh did not finish")
	}
	items, _, err = getOrRefresh(t.Context(), evicted, stale, 0, resolvedListMaxStale, staticLoader(mediaItems(), nil))
	if err != nil || len(items) != 0 {
		t.Fatalf("read after an empty refresh that spanned an unrelated eviction = %v, %v; want no items", itemIDs(items), err)
	}

	// A seasonal row that empties past expiry keeps the empty result for its
	// short TTL, as a blocking rebuild would, so the next read doesn't block.
	seasonal := resolvedListCacheKey(ResolvedSection{SectionType: SectionSeasonalThemed, ItemLimit: 20}, nil, []int{3}, catalog.AccessFilter{})
	resolvedListSet(seasonal, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	resolvedListNow = func() time.Time { return stale }
	if _, _, err := getOrRefresh(t.Context(), seasonal, stale, seasonalEmptyRowTTL, resolvedListMaxStale, empty); err != nil {
		t.Fatal(err)
	}
	if !waitFor(2*time.Second, func() bool {
		entry, ok := resolvedListGet(seasonal)
		return ok && len(entry.items) == 0
	}) {
		t.Fatal("an empty seasonal refresh past expiry was not cached")
	}
	items, _, err = getOrRefresh(t.Context(), seasonal, stale.Add(time.Second), seasonalEmptyRowTTL, resolvedListMaxStale, staticLoader(mediaItems("blocked"), nil))
	if err != nil || len(items) != 0 {
		t.Fatalf("read after an empty seasonal refresh = %v, %v; want the cached empty row", itemIDs(items), err)
	}
}

// TestResolvedListCacheBlocksPastExpiryForScanAndShortLivedRows covers the
// rows that must never be served past their hard expiry: Recently Added, whose
// key carries the scan generation, an entry cached for less than the full TTL
// (an empty seasonal row), and any row read by a viewer with maturity limits.
func TestResolvedListCacheBlocksPastExpiryForScanAndShortLivedRows(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	base := time.Unix(1_700_000_000, 0)
	recent := resolvedListCacheKey(ResolvedSection{SectionType: SectionRecentlyAdded, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})
	seasonal := resolvedListCacheKey(ResolvedSection{SectionType: SectionSeasonalThemed, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})
	resolvedListSet(recent, mediaItems("old"), 1, base, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	resolvedListSet(seasonal, mediaItems(), 0, base, seasonalEmptyRowTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())

	for key, expired := range map[string]time.Time{
		recent:   base.Add(resolvedListTTL),
		seasonal: base.Add(seasonalEmptyRowTTL),
	} {
		items, _, err := getOrRefresh(t.Context(), key, expired, 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil))
		if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) {
			t.Fatalf("%s past expiry = %v, %v; want [fresh]", key, itemIDs(items), err)
		}
	}

	// A viewer with maturity limits never gets a stale-servable row past its
	// hard expiry: only a rebuild applies a raised rating. The entry is swept
	// at that expiry too, not kept for the stale window.
	limited := catalog.AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}
	trending := resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, []int{1}, limited)
	if _, _, err := getOrRefresh(t.Context(), trending, base, 0, resolvedListStaleBound(SectionTrendingOnServer, limited), staticLoader(mediaItems("old"), nil)); err != nil {
		t.Fatal(err)
	}
	expired := base.Add(resolvedListTTL)
	items, _, err := getOrRefresh(t.Context(), trending, expired, 0, resolvedListStaleBound(SectionTrendingOnServer, limited), staticLoader(mediaItems("fresh"), nil))
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) {
		t.Fatalf("maturity-limited row past expiry = %v, %v; want [fresh]", itemIDs(items), err)
	}
	resolvedListSet("sweep", mediaItems("x"), 1, expired.Add(resolvedListTTL), resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	if _, ok := resolvedListGet(trending); ok {
		t.Fatal("maturity-limited row kept past its hard expiry")
	}
}

// TestResolvedListCacheStopsServingStaleAfterCatalogChange covers a scan or
// metadata refresh that changed the catalog: a row loaded before it may list a
// removed title or an old name, so it is served only until its hard expiry,
// including a background refresh that started before the change and finished
// after it.
func TestResolvedListCacheStopsServingStaleAfterCatalogChange(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	base := time.Unix(1_700_000_000, 0)
	resolvedListNow = func() time.Time { return base }
	trending := func(library int) string {
		return resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, []int{library}, catalog.AccessFilter{})
	}
	stale := base.Add(resolvedListTTL + 10*time.Minute)

	built := trending(1)
	if _, _, err := getOrRefresh(t.Context(), built, base, 0, resolvedListMaxStale, staticLoader(mediaItems("old"), nil)); err != nil {
		t.Fatal(err)
	}
	InvalidateResolvedListCache()
	items, _, err := getOrRefresh(t.Context(), built, stale, 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil))
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) {
		t.Fatalf("read past expiry after a catalog change = %v, %v; want [fresh]", itemIDs(items), err)
	}

	inflight := trending(2)
	if _, _, err := getOrRefresh(t.Context(), inflight, base, 0, resolvedListMaxStale, staticLoader(mediaItems("old"), nil)); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	preChange := func(context.Context) ([]*models.MediaItem, int, error) {
		close(started)
		<-release
		return mediaItems("pre-change"), 1, nil
	}
	if items, _, err := getOrRefresh(t.Context(), inflight, stale, 0, resolvedListMaxStale, preChange); err != nil || !slices.Equal(itemIDs(items), []string{"old"}) {
		t.Fatalf("stale read = %v, %v; want [old]", itemIDs(items), err)
	}
	<-started
	// Inside the coalescing window: Recently Added's namespace moves later,
	// but stale serving must end now.
	InvalidateResolvedListCache()
	close(release)
	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		_, running := resolvedListRefreshing[inflight]
		return !running
	}) {
		t.Fatal("background refresh did not finish")
	}
	items, _, err = getOrRefresh(t.Context(), inflight, stale.Add(resolvedListTTL+time.Minute), 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil))
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) {
		t.Fatalf("read past expiry of a refresh that spanned a catalog change = %v, %v; want [fresh]", itemIDs(items), err)
	}

	// A library metadata refresh publishes metadata_updated, not scan_complete.
	renamed := trending(3)
	if _, _, err := getOrRefresh(t.Context(), renamed, base, 0, resolvedListMaxStale, staticLoader(mediaItems("old"), nil)); err != nil {
		t.Fatal(err)
	}
	NoteResolvedListCatalogChange()
	items, _, err = getOrRefresh(t.Context(), renamed, stale, 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil))
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) {
		t.Fatalf("read past expiry after a metadata refresh = %v, %v; want [fresh]", itemIDs(items), err)
	}
}

// TestResolvedListCacheStopsServingStaleOnRealtimeCatalogEvent covers catalog
// changes that reach only clients, such as a match the background worker
// committed on another server: its catalog event ends stale serving here.
func TestResolvedListCacheStopsServingStaleOnRealtimeCatalogEvent(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()

	hub := evt.NewHub("this-node", nil)
	WatchCatalogEvents(t.Context(), hub)

	base := time.Unix(1_700_000_000, 0)
	key := resolvedListCacheKey(ResolvedSection{SectionType: SectionTrendingOnServer, ItemLimit: 20}, nil, []int{1}, catalog.AccessFilter{})
	if _, _, err := getOrRefresh(t.Context(), key, base, 0, resolvedListMaxStale, staticLoader(mediaItems("old"), nil)); err != nil {
		t.Fatal(err)
	}
	revision := resolvedListCatalogRevision.Load()
	if err := hub.Publish(t.Context(), evt.Envelope{SourceID: "other-node", Channel: evt.ChannelCatalog, Event: "catalog.item.changed"}); err != nil {
		t.Fatal(err)
	}
	if !waitFor(2*time.Second, func() bool { return resolvedListCatalogRevision.Load() != revision }) {
		t.Fatal("a catalog event did not end stale serving")
	}
	items, _, err := getOrRefresh(t.Context(), key, base.Add(resolvedListTTL+10*time.Minute), 0, resolvedListMaxStale, staticLoader(mediaItems("fresh"), nil))
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) {
		t.Fatalf("read past expiry after a catalog event = %v, %v; want [fresh]", itemIDs(items), err)
	}
}

// Another reader finishes refreshing the row while the membership query runs.
func TestStaleCheckUsesConcurrentRefresh(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()
	now := time.Now()
	const key = "overlap"
	store := func(id string, at time.Time) {
		resolvedListSet(key, mediaItems(id), 1, at, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	}
	store("old", now.Add(-20*time.Minute))
	check := func(context.Context, []*models.MediaItem) (bool, error) {
		store("fresh", now)
		return true, nil
	}
	var loads int64
	items, _, err := getOrRefreshChecked(t.Context(), key, now, 0, resolvedListMaxStale, staticLoader(mediaItems("extra"), &loads), check)
	if !waitFor(2*time.Second, func() bool {
		resolvedListRefreshMu.Lock()
		defer resolvedListRefreshMu.Unlock()
		return len(resolvedListRefreshing) == 0
	}) {
		t.Fatal("background refresh did not finish")
	}
	if err != nil || !slices.Equal(itemIDs(items), []string{"fresh"}) || atomic.LoadInt64(&loads) != 0 {
		t.Fatalf("got %v, %v, %d redundant loads; want [fresh] and no extra load", itemIDs(items), err, loads)
	}
}

// A load that read a removed title can finish before the reader that
// detected the removal gets to the blocking path.
func TestRejectedStaleRowDiscardsEarlierRefresh(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()
	now := time.Now()
	const key = "rejected"
	store := func(at time.Time) {
		resolvedListSet(key, mediaItems("removed"), 1, at, resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())
	}
	store(now.Add(-20 * time.Minute))
	check := func(context.Context, []*models.MediaItem) (bool, error) {
		// The refresh started after this request but read the title
		// before the membership change this query observed.
		store(now.Add(time.Millisecond))
		return false, nil
	}
	items, _, err := getOrRefreshChecked(t.Context(), key, now, 0, resolvedListMaxStale, staticLoader(mediaItems("replacement"), nil), check)
	if err != nil || !slices.Equal(itemIDs(items), []string{"replacement"}) {
		t.Fatalf("got %v, %v; want [replacement]", itemIDs(items), err)
	}
}

// Two readers check the same expired page. The first rebuilds it while
// the other is still waiting for its membership query to return.
func TestDelayedStaleRejectionReusesRebuiltRow(t *testing.T) {
	resetResolvedListCacheForTest()
	defer resetResolvedListCacheForTest()
	now := time.Now()
	const key = "delayed-rejection"
	resolvedListSet(key, mediaItems("removed"), 1, now.Add(-20*time.Minute), resolvedListTTL, resolvedListMaxStale, resolvedListEvictionEpoch.Load(), resolvedListCatalogRevision.Load())

	var loads int64
	read := func(check resolvedListStaleCheck) {
		t.Helper()
		items, _, err := getOrRefreshChecked(t.Context(), key, now, 0, resolvedListMaxStale, staticLoader(mediaItems("replacement"), &loads), check)
		if err != nil || !slices.Equal(itemIDs(items), []string{"replacement"}) {
			t.Fatalf("got %v, %v; want [replacement]", itemIDs(items), err)
		}
	}
	read(func(context.Context, []*models.MediaItem) (bool, error) {
		read(func(context.Context, []*models.MediaItem) (bool, error) { return false, nil })
		return false, nil
	})
	if got := atomic.LoadInt64(&loads); got != 1 {
		t.Fatalf("rebuilt the same rejected page %d times, want 1", got)
	}
}
