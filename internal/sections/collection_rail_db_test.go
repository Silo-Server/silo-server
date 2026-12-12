package sections

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLibraryCollectionRailsMatchTheCollectionPageDB checks that a Home or
// library row showing a server collection lists the same titles, in the same
// order, as the collection's own page, for smart collections and for manual
// collections, including one whose first members the viewer cannot open. A cached row costs one statement,
// the revision read that keys it.
func TestLibraryCollectionRailsMatchTheCollectionPageDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	tracer := &nextUpStatementTracer{}
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	prefix := fmt.Sprintf("smart-rail-%d", time.Now().UnixNano())
	var shown, other int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix+"-shown").Scan(&shown); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, prefix+"-other").Scan(&other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{shown, other})
	})
	movie := func(name string, year, library int) string {
		id := prefix + "-" + name
		exec(`INSERT INTO media_items(content_id,type,title,status,genres,year) VALUES($1,'movie',$2,'released','{}',$3)`, id, name, year)
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, id, library)
		return id
	}
	echo := movie("Echo", 2024, shown)
	alpha := movie("Alpha", 2023, shown)
	delta := movie("Delta", 2022, shown)
	bravo := movie("Bravo", 2010, shown)
	aardvark := movie("Aardvark", 2025, other)

	repo := catalog.NewLibraryCollectionRepository(pool)
	create := func(input catalog.CreateLibraryCollectionInput) *models.LibraryCollection {
		t.Helper()
		input.Slug = prefix + "-" + input.Title
		collection, err := repo.Create(ctx, input)
		if err != nil {
			t.Fatalf("create collection %q: %v", input.Title, err)
		}
		t.Cleanup(func() {
			_ = repo.Delete(context.Background(), collection.ID)
			_, _ = pool.Exec(context.Background(), `DELETE FROM library_collection_revisions WHERE collection_id = $1`, collection.ID)
		})
		return collection
	}

	fetcher := NewFetcher(pool)
	fetcher.CollectionRepo = repo
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool))
	rail := func(collectionID string, libraryID *int, access catalog.AccessFilter) ([]string, int) {
		t.Helper()
		section := ResolvedSection{
			ID:          prefix + "-section",
			SectionType: SectionCollection,
			Title:       "Row",
			ItemLimit:   2,
			Config:      json.RawMessage(fmt.Sprintf(`{"library_collection_id":%q}`, collectionID)),
		}
		got, err := fetcher.FetchOne(ctx, section, libraryID, nil, 0, "", access)
		if err != nil {
			t.Fatalf("fetch rail: %v", err)
		}
		return railContentIDs(got.Items), got.TotalCount
	}
	collectionPage := func(collectionID string, access catalog.AccessFilter) []string {
		t.Helper()
		page, err := resolver.Resolve(ctx, catalog.CatalogRequest{
			Source:         catalog.CatalogSourceLibraryCollection,
			CollectionID:   collectionID,
			CursorPaging:   true,
			UseSourceOrder: true,
			Limit:          10,
		}, access)
		if err != nil {
			t.Fatalf("resolve collection page: %v", err)
		}
		return railContentIDs(page.Items)
	}
	viewer := catalog.AccessFilter{AllowedLibraryIDs: []int{shown}}

	t.Run("smart collection", func(t *testing.T) {
		// The query keeps the three newest movies; the collection's default
		// sort lists them by title. Aardvark is newer but in a library the
		// viewer cannot open, and Bravo is too old to be a member.
		smart := create(catalog.CreateLibraryCollectionInput{
			LibraryIDs:      []int{shown, other},
			Title:           "Smart",
			CollectionType:  "smart",
			QueryDefinition: json.RawMessage(`{"media_scope":"movie","sort":{"field":"year","order":"desc"},"limit":3}`),
			SortConfig:      json.RawMessage(`{"field":"title","order":"asc"}`),
		})

		page := collectionPage(smart.ID, viewer)
		assertContentIDs(t, "collection page", page, alpha, delta, echo)
		got, total := rail(smart.ID, nil, viewer)
		assertContentIDs(t, "rail", got, page[:2]...)
		if total != 3 {
			t.Fatalf("rail total = %d, want 3 members", total)
		}

		// Every request reads the revision, so an edit on any node shows on
		// the next read; the cached titles cost nothing more.
		tracer.take()
		cached, _ := rail(smart.ID, nil, viewer)
		assertContentIDs(t, "cached rail", cached, page[:2]...)
		if queries := tracer.take(); len(queries) != 1 || !strings.Contains(queries[0], "library_collection_revisions") {
			t.Fatalf("cached rail ran %d statements %q, want only the revision read", len(queries), queries)
		}

		libraryRow, _ := rail(smart.ID, &other, catalog.AccessFilter{})
		assertContentIDs(t, "library row", libraryRow, aardvark)

		// A rules edit shows on the next read instead of waiting out the
		// cached rail.
		if err := repo.Update(ctx, catalog.UpdateLibraryCollectionInput{
			ID:         smart.ID,
			SortConfig: json.RawMessage(`{"field":"title","order":"desc"}`),
		}); err != nil {
			t.Fatalf("update collection: %v", err)
		}
		edited, _ := rail(smart.ID, nil, viewer)
		assertContentIDs(t, "rail after edit", edited, echo, delta)
	})

	t.Run("library row under a playback-quality ceiling", func(t *testing.T) {
		// On the shown library's page, a movie whose only playable version
		// sits in another library the viewer can open stays in the row; a
		// movie with no playable version anywhere leaves it.
		split := movie("Split", 2030, shown)
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, split, other)
		ultra := movie("Ultra", 2031, shown)
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id = ANY($1)`, []string{split, ultra})
		})
		for _, f := range []struct {
			id, resolution string
			library        int
		}{{split, "2160p", shown}, {split, "1080p", other}, {ultra, "2160p", shown}} {
			exec(`INSERT INTO media_files(content_id,media_folder_id,file_path,resolution) VALUES($1,$2,$3,$4)`, f.id, f.library, "/"+f.id+"-"+f.resolution+".mkv", f.resolution)
		}
		ceiling := create(catalog.CreateLibraryCollectionInput{
			LibraryIDs:      []int{shown, other},
			Title:           "Ceiling",
			CollectionType:  "smart",
			QueryDefinition: json.RawMessage(`{"media_scope":"movie","sort":{"field":"year","order":"desc"},"limit":2}`),
		})
		got, _ := rail(ceiling.ID, &shown, catalog.AccessFilter{MaxPlaybackQuality: "1080p"})
		assertContentIDs(t, "library row", got, split)
	})

	t.Run("smart collection outside the viewer's libraries", func(t *testing.T) {
		// The query names only a library the viewer cannot open. Narrowed to
		// the viewer's libraries it has no members; it must not fall back to
		// every library.
		hidden := create(catalog.CreateLibraryCollectionInput{
			LibraryIDs:      []int{shown, other},
			Title:           "Hidden",
			CollectionType:  "smart",
			QueryDefinition: json.RawMessage(fmt.Sprintf(`{"library_ids":[%d]}`, shown)),
		})
		outsider := catalog.AccessFilter{AllowedLibraryIDs: []int{other}}
		if got, total := rail(hidden.ID, nil, outsider); len(got) != 0 || total != 0 {
			t.Fatalf("rail = %v (total %d), want nothing", got, total)
		}
		if got := collectionPage(hidden.ID, outsider); len(got) != 0 {
			t.Fatalf("collection page = %v, want nothing", got)
		}
		// Readers that hand the query's own libraries to the executor, such
		// as jellycompat BoxSets and collection items, get nothing either.
		items, total, err := (&catalog.QueryExecutor{Pool: pool}).Preview(ctx, catalog.QueryDefinition{LibraryIDs: []int{shown}}, outsider, 10)
		if err != nil {
			t.Fatalf("preview query: %v", err)
		}
		if got := railContentIDs(items); len(got) != 0 || total != 0 {
			t.Fatalf("query = %v (total %d), want nothing", got, total)
		}
	})

	t.Run("smart collection with an unusable query", func(t *testing.T) {
		// A legacy per-profile rule cannot apply to a shared row. The row
		// lists nothing, like an empty collection, instead of failing every
		// request that shows it.
		legacy := create(catalog.CreateLibraryCollectionInput{
			LibraryIDs:      []int{shown},
			Title:           "Legacy",
			CollectionType:  "smart",
			QueryDefinition: json.RawMessage(`{"groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":true}]}]}`),
		})
		if got, total := rail(legacy.ID, nil, viewer); len(got) != 0 || total != 0 {
			t.Fatalf("rail = %v (total %d), want nothing", got, total)
		}
	})

	t.Run("manual collection with a query definition", func(t *testing.T) {
		// Only collection_type makes a collection live; a manual collection
		// lists its stored items wherever it is shown.
		manual := create(catalog.CreateLibraryCollectionInput{
			LibraryIDs:      []int{shown},
			Title:           "Manual",
			CollectionType:  "manual",
			QueryDefinition: json.RawMessage(`{"media_scope":"movie"}`),
		})
		if err := repo.ReplaceItems(ctx, manual.ID, []catalog.LibraryCollectionItemInput{
			{MediaItemID: bravo, Position: 0},
			{MediaItemID: echo, Position: 1},
		}); err != nil {
			t.Fatalf("store items: %v", err)
		}
		assertContentIDs(t, "collection page", collectionPage(manual.ID, viewer), bravo, echo)
		got, _ := rail(manual.ID, nil, viewer)
		assertContentIDs(t, "rail", got, bravo, echo)
	})

	t.Run("manual collection whose first members are hidden", func(t *testing.T) {
		// The row's first item_limit members sit in a library the viewer
		// cannot open. The row skips them and fills from the visible members
		// in collection order, as the collection's page does.
		zulu := movie("Zulu", 2001, other)
		manual := create(catalog.CreateLibraryCollectionInput{
			LibraryIDs:     []int{shown, other},
			Title:          "Mixed",
			CollectionType: "manual",
		})
		if err := repo.ReplaceItems(ctx, manual.ID, []catalog.LibraryCollectionItemInput{
			{MediaItemID: aardvark, Position: 0},
			{MediaItemID: zulu, Position: 1},
			{MediaItemID: delta, Position: 2},
			{MediaItemID: bravo, Position: 3},
			{MediaItemID: alpha, Position: 4},
		}); err != nil {
			t.Fatalf("store items: %v", err)
		}
		page := collectionPage(manual.ID, viewer)
		assertContentIDs(t, "collection page", page, delta, bravo, alpha)
		got, total := rail(manual.ID, nil, viewer)
		assertContentIDs(t, "rail", got, page[:2]...)
		if total != 2 {
			t.Fatalf("rail total = %d, want 2 cards", total)
		}
	})
}

// hiddenRatingStores serves one user store to every account.
type hiddenRatingStores struct{ store userstore.UserStore }

func (p hiddenRatingStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}

func (hiddenRatingStores) Close() error { return nil }

// seedHiddenRatingTitles adds three movies to library, with both added-date
// columns set since date added reads either one by library scope. The critic
// top two, X and Y, are in reverse added order, and Z, the newest, is outside
// them: critic order is X, Y, Z; newest first is Z, Y, X; the fallback for a
// capped critic query, which keeps X and Y and lists them newest first, is
// Y, X.
func seedHiddenRatingTitles(t *testing.T, pool *pgxpool.Pool, prefix string, library int) (x, y, z string) {
	t.Helper()
	exec := seedExec(t, pool)
	for _, title := range []struct {
		key, release, added string
		critic              int
	}{
		{"x", "2003-06-01", "2024-01-01T00:00:00Z", 90},
		{"y", "2001-06-01", "2024-02-01T00:00:00Z", 80},
		{"z", "2002-06-01", "2024-03-01T00:00:00Z", 10},
	} {
		exec(`INSERT INTO media_items (content_id, type, title, status, genres, release_date, rating_rt_critic, created_at)
			VALUES ($1, 'movie', $1, 'released', '{}', $2::date, $3, $4::timestamptz)`, prefix+title.key, title.release, title.critic, title.added)
		exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3::timestamptz)`, prefix+title.key, library, title.added)
	}
	return prefix + "x", prefix + "y", prefix + "z"
}

// TestHiddenRatingCollectionOrderDB: no list a collection reader returns
// orders by a rating the administrator hides. A saved profile sort by it is
// skipped for the collection's default. A smart collection whose own sort is
// by it keeps the titles that sort and its limit select and lists them newest
// first, on the collection's page and on its Home rail alike. The critic
// source is hidden here because no rating policy is wired.
func TestHiddenRatingCollectionOrderDB(t *testing.T) {
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	pool, prefix := mediaScopeTestPool(t)
	ctx := context.Background()
	library := seedScopeLibrary(t, pool, prefix, "movies")
	x, y, z := seedHiddenRatingTitles(t, pool, prefix, library)

	repo := catalog.NewLibraryCollectionRepository(pool)
	create := func(input catalog.CreateLibraryCollectionInput) *models.LibraryCollection {
		t.Helper()
		input.Slug = prefix + input.Title
		collection, err := repo.Create(ctx, input)
		if err != nil {
			t.Fatalf("create collection %q: %v", input.Title, err)
		}
		t.Cleanup(func() {
			_ = repo.Delete(context.Background(), collection.ID)
			_, _ = pool.Exec(context.Background(), `DELETE FROM library_collection_revisions WHERE collection_id = $1`, collection.ID)
		})
		return collection
	}

	store := newNextUpModeTestStore(t)
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool)).
		WithUserStoreProvider(hiddenRatingStores{store: store})
	viewer := catalog.AccessFilter{UserID: 1, ProfileID: "profile-1", AllowedLibraryIDs: []int{library}}
	browse := func(collectionID string) *catalog.CatalogResult {
		t.Helper()
		page, err := resolver.Resolve(ctx, catalog.CatalogRequest{
			Source: catalog.CatalogSourceLibraryCollection, CollectionID: collectionID,
			CursorPaging: true, UseSourceOrder: true, Limit: 10,
		}, viewer)
		if err != nil {
			t.Fatalf("resolve collection page: %v", err)
		}
		return page
	}

	t.Run("saved hidden sort", func(t *testing.T) {
		// Stored positions Z, X, Y; the collection's default is release date
		// ascending, which lists Y (2001), Z (2002), X (2003).
		stored := create(catalog.CreateLibraryCollectionInput{
			LibraryIDs: []int{library}, Title: "Stored", CollectionType: "manual",
			SortConfig: json.RawMessage(`{"field":"release_date","order":"asc"}`),
		})
		if err := repo.ReplaceItems(ctx, stored.ID, []catalog.LibraryCollectionItemInput{
			{MediaItemID: z, Position: 0}, {MediaItemID: x, Position: 1}, {MediaItemID: y, Position: 2},
		}); err != nil {
			t.Fatalf("store items: %v", err)
		}
		if err := store.SetCollectionSortPreference(ctx, userstore.CollectionSortPreference{
			ProfileID: "profile-1", CollectionKind: userstore.CollectionKindLibrary, CollectionID: stored.ID,
			SortField: "rating_rt_critic", SortOrder: "desc",
		}); err != nil {
			t.Fatalf("save the viewer's sort: %v", err)
		}
		page := browse(stored.ID)
		assertContentIDs(t, "collection page", railContentIDs(page.Items), y, z, x)
		if want := (catalog.QuerySort{Field: "release_date", Order: "asc"}); page.EffectiveSort != want {
			t.Fatalf("effective sort = %+v, want %+v", page.EffectiveSort, want)
		}
		if page.Total != 3 {
			t.Fatalf("collection page total = %d, want 3", page.Total)
		}
	})

	// The collection's own query sorts by the hidden critic score and keeps the
	// top two titles, X and Y.
	smart := create(catalog.CreateLibraryCollectionInput{
		LibraryIDs: []int{library}, Title: "Smart", CollectionType: "smart",
		QueryDefinition: json.RawMessage(`{"media_scope":"movie","sort":{"field":"rating_rt_critic","order":"desc"},"limit":2}`),
	})

	t.Run("smart own sort", func(t *testing.T) {
		page := browse(smart.ID)
		assertContentIDs(t, "collection page", railContentIDs(page.Items), y, x)
		if want := (catalog.QuerySort{Field: "added_at", Order: "desc"}); page.EffectiveSort != want {
			t.Fatalf("effective sort = %+v, want %+v", page.EffectiveSort, want)
		}
		if page.Total != 2 {
			t.Fatalf("collection page total = %d, want 2", page.Total)
		}
	})

	t.Run("rail", func(t *testing.T) {
		fetcher := NewFetcher(pool)
		fetcher.CollectionRepo = repo
		section := ResolvedSection{
			ID: prefix + "-section", SectionType: SectionCollection, Title: "Row", ItemLimit: 10,
			Config: json.RawMessage(fmt.Sprintf(`{"library_collection_id":%q}`, smart.ID)),
		}
		got, err := fetcher.FetchOne(ctx, section, nil, nil, 0, "", catalog.AccessFilter{AllowedLibraryIDs: []int{library}})
		if err != nil {
			t.Fatalf("fetch rail: %v", err)
		}
		assertContentIDs(t, "rail", railContentIDs(got.Items), y, x)
		if got.TotalCount != 2 {
			t.Fatalf("rail total = %d, want 2", got.TotalCount)
		}
	})
}

func railContentIDs(items []*models.MediaItem) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ContentID)
	}
	return ids
}

func assertContentIDs(t *testing.T, label string, got []string, want ...string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

// TestHiddenRatingSmartCollectionKeepsLibraryDateAddedDB: a smart collection
// that names its library and whose own sort is by a hidden rating lists the
// titles that sort and limit select by the date each entered that library,
// newest first, as a query with no sort does, on the collection's page, its
// Home rail and the page the Jellyfin handler reads, even when the catalog
// dates the titles the other way round and the viewer has no library
// allowlist.
func TestHiddenRatingSmartCollectionKeepsLibraryDateAddedDB(t *testing.T) {
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	pool, prefix := mediaScopeTestPool(t)
	ctx := context.Background()
	library := seedScopeLibrary(t, pool, prefix, "movies")
	x, y, _ := seedHiddenRatingTitles(t, pool, prefix, library)
	// The library dates are X 2024-01-01 and Y 2024-02-01; the catalog dates
	// reverse them, so only the library's dates give Y, X.
	seedExec(t, pool)(`UPDATE media_items
		SET created_at = CASE WHEN content_id = $1 THEN '2024-04-01'::timestamptz ELSE '2024-01-01'::timestamptz END
		WHERE content_id IN ($1, $2)`, x, y)

	repo := catalog.NewLibraryCollectionRepository(pool)
	collection, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{
		LibraryIDs: []int{library}, Slug: prefix + "smart", Title: "Smart", CollectionType: "smart",
		QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":"movie","library_ids":[%d],"sort":{"field":"rating_rt_critic","order":"desc"},"limit":2}`, library)),
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	t.Cleanup(func() {
		_ = repo.Delete(context.Background(), collection.ID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_collection_revisions WHERE collection_id = $1`, collection.ID)
	})

	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool))
	for _, viewer := range []struct {
		name   string
		access catalog.AccessFilter
	}{
		{"no allowlist", catalog.AccessFilter{}},
		{"allowlist", catalog.AccessFilter{AllowedLibraryIDs: []int{library}}},
	} {
		t.Run(viewer.name, func(t *testing.T) {
			t.Run("collection page", func(t *testing.T) {
				page, err := resolver.Resolve(ctx, catalog.CatalogRequest{
					Source: catalog.CatalogSourceLibraryCollection, CollectionID: collection.ID,
					CursorPaging: true, UseSourceOrder: true, Limit: 10,
				}, viewer.access)
				if err != nil {
					t.Fatalf("resolve collection page: %v", err)
				}
				assertContentIDs(t, "collection page", railContentIDs(page.Items), y, x)
				if page.Total != 2 {
					t.Fatalf("collection page total = %d, want 2", page.Total)
				}
			})

			t.Run("rail", func(t *testing.T) {
				fetcher := NewFetcher(pool)
				fetcher.CollectionRepo = repo
				section := ResolvedSection{
					ID: prefix + "-section", SectionType: SectionCollection, Title: "Row", ItemLimit: 10,
					Config: json.RawMessage(fmt.Sprintf(`{"library_collection_id":%q}`, collection.ID)),
				}
				got, err := fetcher.FetchOne(ctx, section, nil, nil, 0, "", viewer.access)
				if err != nil {
					t.Fatalf("fetch rail: %v", err)
				}
				assertContentIDs(t, "rail", railContentIDs(got.Items), y, x)
				if got.TotalCount != 2 {
					t.Fatalf("rail total = %d, want 2", got.TotalCount)
				}
			})

			t.Run("jellycompat page", func(t *testing.T) {
				loaded, err := repo.GetByID(ctx, collection.ID)
				if err != nil {
					t.Fatalf("load collection: %v", err)
				}
				ids, total, err := resolver.LibraryCollectionPage(ctx, loaded, viewer.access, catalog.QuerySort{Field: "added_at", Order: "desc"}, 0, 0)
				if err != nil {
					t.Fatalf("library collection page: %v", err)
				}
				assertContentIDs(t, "library collection page", ids, y, x)
				if total != 2 {
					t.Fatalf("library collection page total = %d, want 2", total)
				}
			})
		})
	}
}

// TestChosenDateAddedSortKeepsCatalogDatesOnSmartCollectionDB: a date-added
// sort someone chose on a smart collection that names its library orders by
// the catalog date, not by the date each title entered the library. Only the
// order a hidden rating falls back to reads the library dates
// (TestHiddenRatingSmartCollectionKeepsLibraryDateAddedDB). The viewer has no
// library allowlist, because an allowlist already makes the executor read the
// library dates.
func TestChosenDateAddedSortKeepsCatalogDatesOnSmartCollectionDB(t *testing.T) {
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	pool, prefix := mediaScopeTestPool(t)
	ctx := context.Background()
	library := seedScopeLibrary(t, pool, prefix, "movies")
	x, y, _ := seedHiddenRatingTitles(t, pool, prefix, library)
	// The library dates are X 2024-01-01 and Y 2024-02-01; the catalog dates
	// reverse them, so newest first is X, Y by the catalog and Y, X by the library.
	seedExec(t, pool)(`UPDATE media_items
		SET created_at = CASE WHEN content_id = $1 THEN '2024-04-01'::timestamptz ELSE '2024-01-01'::timestamptz END
		WHERE content_id IN ($1, $2)`, x, y)

	repo := catalog.NewLibraryCollectionRepository(pool)
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool))
	for _, shape := range []struct {
		name       string
		ownSort    string
		sortConfig string
	}{
		// The viewer picks date added on a collection whose own sort is shown.
		{"shown own sort", `{"field":"title","order":"asc"}`, `{}`},
		// The creator's shown default is date added on a collection whose own
		// sort is hidden: the default is a chosen sort, not the fallback.
		{"hidden own sort and shown creator default", `{"field":"rating_rt_critic","order":"desc"}`, `{"field":"added_at","order":"desc"}`},
	} {
		t.Run(shape.name, func(t *testing.T) {
			collection, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{
				LibraryIDs: []int{library}, Slug: prefix + strings.ReplaceAll(shape.name, " ", "-"), Title: shape.name, CollectionType: "smart",
				QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":"movie","library_ids":[%d],"sort":%s,"limit":2}`, library, shape.ownSort)),
				SortConfig:      json.RawMessage(shape.sortConfig),
			})
			if err != nil {
				t.Fatalf("create collection: %v", err)
			}
			t.Cleanup(func() {
				_ = repo.Delete(context.Background(), collection.ID)
				_, _ = pool.Exec(context.Background(), `DELETE FROM library_collection_revisions WHERE collection_id = $1`, collection.ID)
			})

			t.Run("collection page", func(t *testing.T) {
				page, err := resolver.Resolve(ctx, catalog.CatalogRequest{
					Source: catalog.CatalogSourceLibraryCollection, CollectionID: collection.ID,
					CursorPaging: true, Limit: 10,
					Query: catalog.QueryDefinition{Sort: catalog.QuerySort{Field: "added_at", Order: "desc"}},
				}, catalog.AccessFilter{})
				if err != nil {
					t.Fatalf("resolve collection page: %v", err)
				}
				assertContentIDs(t, "collection page", railContentIDs(page.Items), x, y)
			})

			t.Run("jellycompat page", func(t *testing.T) {
				loaded, err := repo.GetByID(ctx, collection.ID)
				if err != nil {
					t.Fatalf("load collection: %v", err)
				}
				ids, _, err := resolver.LibraryCollectionPage(ctx, loaded, catalog.AccessFilter{}, catalog.QuerySort{Field: "added_at", Order: "desc"}, 0, 0)
				if err != nil {
					t.Fatalf("library collection page: %v", err)
				}
				assertContentIDs(t, "library collection page", ids, x, y)
			})

			if shape.sortConfig == `{}` {
				return
			}
			t.Run("rail", func(t *testing.T) {
				fetcher := NewFetcher(pool)
				fetcher.CollectionRepo = repo
				section := ResolvedSection{
					ID: prefix + "-section", SectionType: SectionCollection, Title: "Row", ItemLimit: 10,
					Config: json.RawMessage(fmt.Sprintf(`{"library_collection_id":%q}`, collection.ID)),
				}
				got, err := fetcher.FetchOne(ctx, section, nil, nil, 0, "", catalog.AccessFilter{})
				if err != nil {
					t.Fatalf("fetch rail: %v", err)
				}
				assertContentIDs(t, "rail", railContentIDs(got.Items), x, y)
			})
		})
	}
}
