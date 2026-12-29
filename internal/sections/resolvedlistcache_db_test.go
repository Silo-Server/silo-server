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
