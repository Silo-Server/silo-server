package sections

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A server that missed another server's split keeps a viewer's cached row
// listing the title the split moved out of the viewer's libraries. Served
// past its hard expiry, the row leaves that title out, the same way for an
// allowlist and for a disabled library.
func TestStaleRowDropsTitlesOutsideViewerLibrariesDB(t *testing.T) {
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	pool, prefix := mediaScopeTestPool(t)
	ctx := context.Background()
	open, closed := seedScopeLibrary(t, pool, prefix, "movies"), seedScopeLibrary(t, pool, prefix, "movies")
	exec := seedExec(t, pool)
	stays, moves := prefix+"stays", prefix+"moves"
	for _, id := range []string{stays, moves} {
		exec(`INSERT INTO media_items (content_id, type, title, status, genres, year) VALUES ($1, 'movie', $1, 'matched', '{}'::text[], 9999)`, id)
		exec(scopeMembershipSQL, id, open)
	}
	row := ResolvedSection{ID: "curated", SectionType: SectionAdminCuratedList, Title: "Row", ItemLimit: 20,
		Config: mustJSON(t, map[string]any{"item_ids": []string{stays, moves}})}

	viewers := []struct {
		name   string
		filter catalog.AccessFilter
	}{
		{name: "allowlist", filter: catalog.AccessFilter{AllowedLibraryIDs: []int{open}}},
		{name: "disabled library", filter: catalog.AccessFilter{DisabledLibraryIDs: []int{closed}}},
	}
	built := time.Unix(1_800_000_000, 0)
	fetcher := NewFetcher(pool)
	fetcher.Clock = fixedClock(built)
	for _, viewer := range viewers {
		got, err := fetcher.FetchOne(ctx, row, nil, nil, 7, "p1", viewer.filter)
		if err != nil || !slices.Equal(contentIDs(got.Items), []string{stays, moves}) {
			t.Fatalf("%s: first read = %v, %v; want both titles", viewer.name, contentIDs(got.Items), err)
		}
	}

	// The split commits on another server; this one hears nothing, so the
	// catalog revision stays put and nothing is evicted.
	exec(`UPDATE media_item_libraries SET media_folder_id = $2 WHERE content_id = $1`, moves, closed)

	fetcher.Clock = fixedClock(built.Add(resolvedListTTL + 5*time.Minute))
	for _, viewer := range viewers {
		got, err := fetcher.FetchOne(ctx, row, nil, nil, 7, "p1", viewer.filter)
		if err != nil || !slices.Equal(contentIDs(got.Items), []string{stays}) || got.TotalCount != 1 {
			t.Errorf("%s: stale read = %v (total %d), %v; want only %s", viewer.name, contentIDs(got.Items), got.TotalCount, err, stays)
		}
	}
}

// A shortened row would tell See All there are no more matches. Rebuild it
// when a card leaves the library so the next title takes its place.
func TestStaleRowRefillsRemovedCardsDB(t *testing.T) {
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	pool, prefix := mediaScopeTestPool(t)
	exec := seedExec(t, pool)
	lib := seedScopeLibrary(t, pool, prefix, "movies")
	other := seedScopeLibrary(t, pool, prefix, "movies")
	ids := []string{prefix + "a", prefix + "b", prefix + "c"}
	for i, id := range ids {
		exec(`INSERT INTO media_items (content_id, type, title, status, genres, year, created_at) VALUES ($1, 'movie', $1, 'matched', '{}'::text[], 9999, NOW() - $2::int * interval '1 day')`, id, i+1)
		exec(scopeMembershipSQL, id, lib)
	}
	row := ResolvedSection{SectionType: SectionNewToLibrary, ItemLimit: 2}
	built := time.Now()
	f := NewFetcher(pool)
	check := func(now time.Time, want []string) {
		t.Helper()
		f.Clock = fixedClock(now)
		for _, filter := range []catalog.AccessFilter{{}, {AllowedLibraryIDs: []int{lib}}} {
			got, err := f.FetchOne(t.Context(), row, &lib, nil, 7, "p1", filter)
			if err != nil || !slices.Equal(contentIDs(got.Items), want) {
				t.Errorf("allowed %v: got %v, %v; want %v", filter.AllowedLibraryIDs, contentIDs(got.Items), err, want)
			}
		}
	}
	check(built, ids[:2])
	exec(`UPDATE media_item_libraries SET media_folder_id = $2 WHERE content_id = $1`, ids[0], other)
	check(built.Add(20*time.Minute), ids[1:])
}

// An episode can disappear from a library that still holds its series.
func TestExpiredEpisodeRowUsesEpisodeMembershipDB(t *testing.T) {
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	pool, prefix := mediaScopeTestPool(t)
	exec := seedExec(t, pool)
	lib := seedScopeLibrary(t, pool, prefix, "series")
	series, first, second := prefix+"series", prefix+"one", prefix+"two"
	exec(`INSERT INTO media_items (content_id, type, title, status, genres, year) VALUES ($1, 'series', $1, 'matched', '{}'::text[], 9999)`, series)
	exec(scopeMembershipSQL, series, lib)
	seedScopeEpisodes(t, pool, series, lib, 1, first, second)
	row := ResolvedSection{SectionType: SectionRecentlyReleased, ItemLimit: 20, Config: defaultMediaScopeConfig("episode")}
	built := time.Now()
	f := NewFetcher(pool)
	check := func(now time.Time, want ...string) {
		t.Helper()
		f.Clock = fixedClock(now)
		got, err := f.FetchOne(t.Context(), row, &lib, nil, 7, "p1", catalog.AccessFilter{AllowedLibraryIDs: []int{lib}})
		if err != nil || !slices.Equal(contentIDs(got.Items), want) {
			t.Fatalf("episodes = %v, %v; want %v", contentIDs(got.Items), err, want)
		}
	}
	check(built, second, first)
	exec(`DELETE FROM media_files WHERE episode_id = $1`, second)
	exec(`DELETE FROM episode_libraries WHERE episode_id = $1`, second)
	check(built.Add(20*time.Minute), first)
}

// Only the shared library belongs to both the viewer and the custom row.
func TestExpiredCustomRowUsesLibraryIntersectionDB(t *testing.T) {
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	pool, prefix := mediaScopeTestPool(t)
	exec := seedExec(t, pool)
	viewerOnly := seedScopeLibrary(t, pool, prefix, "movies")
	shared := seedScopeLibrary(t, pool, prefix, "movies")
	rowOnly := seedScopeLibrary(t, pool, prefix, "movies")
	id := prefix + "movie"
	exec(`INSERT INTO media_items (content_id, type, title, status, genres, year) VALUES ($1, 'movie', $1, 'matched', '{}'::text[], 9999)`, id)
	exec(scopeMembershipSQL, id, shared)
	row := ResolvedSection{SectionType: SectionCustomFilter, ItemLimit: 20, Config: mustJSON(t, map[string]any{"media_scope": "movie", "library_ids": []int{shared, rowOnly}, "sort": map[string]string{"field": "title", "order": "desc"}})}
	f := NewFetcher(pool)
	filter := catalog.AccessFilter{AllowedLibraryIDs: []int{viewerOnly, shared}}
	check := func(now time.Time, want ...string) {
		t.Helper()
		f.Clock = fixedClock(now)
		got, err := f.FetchOne(t.Context(), row, nil, filter.AllowedLibraryIDs, 7, "p1", filter)
		if err != nil || !slices.Equal(contentIDs(got.Items), want) {
			t.Fatalf("custom row = %v, %v; want %v", contentIDs(got.Items), err, want)
		}
	}
	built := time.Now()
	check(built, id)
	exec(`UPDATE media_item_libraries SET media_folder_id = $2 WHERE content_id = $1`, id, viewerOnly)
	exec(scopeMembershipSQL, id, rowOnly)
	check(built.Add(20 * time.Minute))
}
