package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// visibleLibrariesContent is the direct content service with a fixed library
// list, so loadVisibleCollection sees the collection's library.
type visibleLibrariesContent struct {
	*directContentService
	libraries []upstreamUserLibrary
}

func (c *visibleLibrariesContent) ListUserLibraries(context.Context, *Session) ([]upstreamUserLibrary, error) {
	return c.libraries, nil
}

// seedBoxSetPageCollection stores an eight-member collection in a visible
// library. Curated position i holds the title "Title H" minus i, so SortName
// reverses the curated order. The member at position 2 lives only in a second
// library, the one at position 4 is rated 18, and the one at position 7 is in
// no library, as when the scanner's file removal grace holds a title whose
// file was moved away. It returns a handler whose
// viewer may see the first library up to PG-13, and the BoxSet's ParentId.
func seedBoxSetPageCollection(t *testing.T) (*ItemsHandler, string) {
	t.Helper()
	pool, suffix := jellyfin12CompatPool(t)
	ctx := context.Background()

	var visibleLib, hiddenLib int
	for _, target := range []*int{&visibleLib, &hiddenLib} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, TRUE) RETURNING id`,
			fmt.Sprintf("jf-boxset-page-%d-%p", suffix, target)).Scan(target); err != nil {
			t.Fatalf("seed folder: %v", err)
		}
	}

	type member struct {
		id, title string
		library   int
		ratingAge int
	}
	members := make([]member, 8)
	for i := range members {
		members[i] = member{id: fmt.Sprintf("jf-boxset-page-%d-m%d", suffix, i), title: fmt.Sprintf("Title %c", 'H'-i), library: visibleLib, ratingAge: 12}
	}
	members[2].library = hiddenLib // hidden by library access
	members[4].ratingAge = 18      // hidden by the rating ceiling
	members[7].library = 0         // in no library
	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.id
	}

	collections := catalog.NewLibraryCollectionRepository(pool)
	collection, err := collections.Create(ctx, catalog.CreateLibraryCollectionInput{
		LibraryID: visibleLib, Slug: fmt.Sprintf("jf-boxset-page-%d", suffix), Title: "Page Test",
		CollectionType: "manual", Visibility: "visible",
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, collection.ID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, ids)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{visibleLib, hiddenLib})
	})
	items := make([]catalog.LibraryCollectionItemInput, 0, len(members))
	for i, m := range members {
		jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, sort_title, content_rating, content_rating_age) VALUES ($1, 'movie', $2, $2, 'PG', $3)`, m.id, m.title, m.ratingAge)
		if i == 1 {
			jellyfin12Exec(t, pool, `UPDATE media_items SET type = 'series' WHERE content_id = $1`, m.id)
		}
		if m.library != 0 {
			jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, m.id, m.library)
		}
		items = append(items, catalog.LibraryCollectionItemInput{MediaItemID: m.id, SourceRank: i})
	}
	if err := collections.ReplaceItems(ctx, collection.ID, items); err != nil {
		t.Fatalf("fill collection: %v", err)
	}

	viewer := func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{AllowedLibraryIDs: []int{visibleLib}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	}
	browse := catalog.NewBrowseRepository(pool)
	codec := NewResourceIDCodec()
	h := &ItemsHandler{
		content: &visibleLibrariesContent{
			directContentService: &directContentService{browseRepo: browse, accessFilter: viewer},
			libraries:            []upstreamUserLibrary{{ID: visibleLib, Name: "Movies", Type: "movies"}},
		},
		userData:     &mockUserDataService{},
		codec:        codec,
		mapper:       newMapper(codec, &config.Config{}),
		collections:  collections,
		browseRepo:   browse,
		accessFilter: viewer,
	}
	return h, codec.EncodeStringID(EncodedIDCollection, collection.ID)
}

// TestBoxSetChildrenPageVisibleMembersDB: a stored BoxSet pages its members in
// SQL over only what the viewer can see. Members hidden by library access or
// by the rating ceiling sit in the middle of a page; they must neither shorten
// that page nor shift later pages, and TotalRecordCount counts visible members
// only, in curated order and with an explicit SortBy alike. Limit=0 returns
// only that total.
func TestBoxSetChildrenPageVisibleMembersDB(t *testing.T) {
	h, parentID := seedBoxSetPageCollection(t)

	page := func(query string) ([]string, int) {
		t.Helper()
		result := performItemsRequest(t, h, "/Items?ParentId="+url.QueryEscape(parentID)+query)
		names := make([]string, 0, len(result.Items))
		for _, item := range result.Items {
			if item.ParentID != parentID {
				t.Fatalf("%s: ParentId = %q, want %q", query, item.ParentID, parentID)
			}
			names = append(names, item.Name)
		}
		return names, result.TotalRecordCount
	}

	// Title G is a series. Skip it before paging in curated order.
	if names, total := page("&Filters=IsNotFolder&Limit=2"); !slices.Equal(names, []string{"Title H", "Title E"}) || total != 4 {
		t.Errorf("leaf page = %v (total %d), want H, E (total 4)", names, total)
	}

	// Visible members in curated order: positions 0, 1, 3, 5, 6.
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"&StartIndex=0&Limit=3", []string{"Title H", "Title G", "Title E"}},
		{"&StartIndex=3&Limit=3", []string{"Title C", "Title B"}},
		{"&StartIndex=1&Limit=2", []string{"Title G", "Title E"}},
		{"&StartIndex=5&Limit=3", []string{}},
		{"&Limit=0", []string{}},
		{"&StartIndex=2&Limit=0", []string{}},
		{"", []string{"Title H", "Title G", "Title E", "Title C", "Title B"}},
		{"&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=3", []string{"Title B", "Title C", "Title E"}},
		{"&SortBy=SortName&SortOrder=Ascending&StartIndex=3&Limit=3", []string{"Title G", "Title H"}},
		{"&SortBy=SortName&SortOrder=Ascending&Limit=0", []string{}},
	} {
		names, total := page(tc.query)
		if !slices.Equal(names, tc.want) || total != 5 {
			t.Errorf("%q: got %v (total %d), want %v (total 5)", tc.query, names, total, tc.want)
		}
	}

	// A viewer without restrictions sees every member in a library.
	h.accessFilter = nil
	h.content.(*visibleLibrariesContent).accessFilter = nil
	if names, total := page("&StartIndex=0&Limit=10"); len(names) != 7 || total != 7 || slices.Contains(names, "Title A") {
		t.Errorf("unrestricted viewer: got %v (total %d), want the 7 members in a library", names, total)
	}
}

// sqliteStoreProvider serves one SQLite user store to every account, so the
// saved-sort lookup runs against a store that has no catalog SQL state.
type sqliteStoreProvider struct{ store userstore.UserStore }

func (p sqliteStoreProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}

func (sqliteStoreProvider) Close() error { return nil }

// resolvedOrderFixture is a viewer (account 1, profile "profile-1") who may see
// a movie library, a second movie library and a TV library, with one stored
// collection per case, a movie-scoped and an episode-scoped smart collection,
// and a handler whose resolver reads the viewer's saved sorts.
type resolvedOrderFixture struct {
	h     *ItemsHandler
	store userstore.UserStore
	repo  *catalog.LibraryCollectionRepository
	// prefix names the fixture's rows; libs and seeded are what it seeded.
	prefix string
	libs   orderLibraries
	seeded orderCatalog
	// Route ids of the BoxSets, as a client sends them in ParentId.
	small, large, smart, episodes string
	// Raw collection ids, which saved sorts are keyed by.
	smallID, smartID, episodesID string
}

// orderLibraries are the libraries of the resolved-order fixture: two movie
// libraries the viewer sees, one it does not, and a TV library.
type orderLibraries struct{ v, l, hidden, tv int }

// orderCatalog is what the fixture seeds into the catalog.
type orderCatalog struct {
	// small and large hold the members of the two stored collections, in stored
	// order.
	small, large []string
	series       string
	episodes     []string
}

func seedResolvedOrderFixture(t *testing.T) resolvedOrderFixture {
	t.Helper()
	pool, suffix := jellyfin12CompatPool(t)
	prefix := fmt.Sprintf("jf-order-%d", suffix)
	libs := seedOrderLibraries(t, pool, suffix)
	seeded := seedOrderCatalog(t, pool, prefix, libs)

	repo := catalog.NewLibraryCollectionRepository(pool)
	small, large, smart, episodes := seedOrderCollections(t, pool, repo, prefix, libs, seeded)
	store, provider := newOrderUserStore(t)
	h := newOrderHandler(pool, repo, provider, libs)
	route := func(id string) string { return h.codec.EncodeStringID(EncodedIDCollection, id) }
	return resolvedOrderFixture{
		h: h, store: store, repo: repo, prefix: prefix, libs: libs, seeded: seeded,
		small: route(small.ID), large: route(large.ID), smart: route(smart.ID), episodes: route(episodes.ID),
		smallID: small.ID, smartID: smart.ID, episodesID: episodes.ID,
	}
}

func seedOrderLibraries(t *testing.T, pool *pgxpool.Pool, suffix int64) orderLibraries {
	t.Helper()
	folder := func(kind, name string) int {
		var id int
		if err := pool.QueryRow(context.Background(), `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, TRUE) RETURNING id`,
			kind, fmt.Sprintf("jf-order-%s-%d", name, suffix)).Scan(&id); err != nil {
			t.Fatalf("seed folder %s: %v", name, err)
		}
		return id
	}
	libs := orderLibraries{v: folder("movies", "v"), l: folder("movies", "l"), hidden: folder("movies", "hidden"), tv: folder("tv", "tv")}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{libs.v, libs.l, libs.hidden, libs.tv})
	})
	return libs
}

// seedOrderCatalog seeds the movies, the series and its episodes, and removes
// them again when the test ends.
func seedOrderCatalog(t *testing.T, pool *pgxpool.Pool, prefix string, libs orderLibraries) orderCatalog {
	t.Helper()
	var contentIDs []string
	movie := func(key, title, release string, critic, ratingAge, library int) string {
		id := prefix + "-" + key
		contentIDs = append(contentIDs, id)
		jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, sort_title, content_rating, content_rating_age, release_date, rating_rt_critic)
			VALUES ($1, 'movie', $2, $2, 'PG', $3, $4::date, $5)`, id, title, ratingAge, release, critic)
		if library != 0 {
			jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
		}
		return id
	}

	var seeded orderCatalog
	// Stored order Delta, Alpha, Echo, Charlie, Bravo, Foxtrot, Golf. The viewer
	// sees the first four: Bravo is rated 18, Foxtrot is only in a library the
	// viewer cannot see, and Golf is in no library.
	seeded.small = []string{
		movie("delta", "Delta", "2004-06-01", 10, 12, libs.v),
		movie("alpha", "Alpha", "2002-06-01", 90, 12, libs.v),
		movie("echo", "Echo", "2001-06-01", 50, 12, libs.v),
		movie("charlie", "Charlie", "2003-06-01", 70, 12, libs.v),
		movie("bravo", "Bravo", "2000-06-01", 30, 18, libs.v),
		movie("foxtrot", "Foxtrot", "1999-06-01", 20, 12, libs.hidden),
		movie("golf", "Golf", "1998-06-01", 40, 12, 0),
	}
	// Position i holds "Movie NN" (NN = i+1), released 2000+(21-i), so release
	// order runs from Movie 22 down to Movie 01.
	seeded.large = make([]string, 22)
	for i := range seeded.large {
		seeded.large[i] = movie(fmt.Sprintf("movie-%02d", i+1), fmt.Sprintf("Movie %02d", i+1), fmt.Sprintf("%d-06-01", 2000+(21-i)), 50, 12, libs.l)
	}

	seeded.series = prefix + "-series"
	contentIDs = append(contentIDs, seeded.series)
	// The episode target loader scans the artwork paths into plain strings, so
	// the rows carry empty ones, as a scan leaves them.
	jellyfin12Exec(t, pool, `INSERT INTO media_items (content_id, type, title, sort_title, content_rating, content_rating_age, poster_path, backdrop_path, logo_path)
		VALUES ($1, 'series', 'Order Series', 'Order Series', 'PG', 12, '', '', '')`, seeded.series)
	jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, seeded.series, libs.tv)
	// Query order is newest first; the collection's default is oldest first.
	seeded.episodes = make([]string, 3)
	for i, ep := range []struct{ title, airDate string }{{"Episode One", "2020-01-01"}, {"Episode Two", "2020-01-02"}, {"Episode Three", "2020-01-03"}} {
		seeded.episodes[i] = fmt.Sprintf("%s-ep%d", prefix, i+1)
		jellyfin12Exec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, still_path, air_date)
			VALUES ($1, $2, 1, $3, $4, '', 0, '', $5::date)`,
			seeded.episodes[i], seeded.series, i+1, ep.title, ep.airDate)
		jellyfin12Exec(t, pool, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, seeded.episodes[i], libs.tv)
		jellyfin12Exec(t, pool, `INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path) VALUES ($1, $2, $3, $2 || '.mkv')`, seeded.series, seeded.episodes[i], libs.tv)
	}

	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE content_id = $1`, seeded.series)
		_, _ = pool.Exec(bg, `DELETE FROM episode_libraries WHERE episode_id = ANY($1)`, seeded.episodes)
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id = $1`, seeded.series)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = ANY($1)`, contentIDs)
	})
	return seeded
}

// seedOrderCollections creates a small and a large stored collection, a
// movie-scoped smart collection and an episode-scoped smart collection, all
// with a creator default of oldest release first.
func seedOrderCollections(t *testing.T, pool *pgxpool.Pool, repo *catalog.LibraryCollectionRepository, prefix string, libs orderLibraries, seeded orderCatalog) (small, large, smart, episodes *models.LibraryCollection) {
	t.Helper()
	ctx := context.Background()
	create := func(in catalog.CreateLibraryCollectionInput) *models.LibraryCollection {
		t.Helper()
		in.Visibility = "visible"
		collection, err := repo.Create(ctx, in)
		if err != nil {
			t.Fatalf("create collection %q: %v", in.Title, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, collection.ID)
		})
		return collection
	}
	fill := func(collectionID string, ids []string) {
		t.Helper()
		items := make([]catalog.LibraryCollectionItemInput, len(ids))
		for i, id := range ids {
			items[i] = catalog.LibraryCollectionItemInput{MediaItemID: id, SourceRank: i}
		}
		if err := repo.ReplaceItems(ctx, collectionID, items); err != nil {
			t.Fatalf("fill collection: %v", err)
		}
	}
	releaseAsc := json.RawMessage(`{"field":"release_date","order":"asc"}`)
	small = create(catalog.CreateLibraryCollectionInput{LibraryID: libs.v, LibraryIDs: []int{libs.v}, Slug: prefix + "-small", Title: "Small",
		CollectionType: "manual", SortConfig: releaseAsc})
	fill(small.ID, seeded.small)
	large = create(catalog.CreateLibraryCollectionInput{LibraryID: libs.l, LibraryIDs: []int{libs.l}, Slug: prefix + "-large", Title: "Large",
		CollectionType: "manual", SortConfig: releaseAsc})
	fill(large.ID, seeded.large)
	smart = create(catalog.CreateLibraryCollectionInput{LibraryID: libs.v, LibraryIDs: []int{libs.v}, Slug: prefix + "-smart", Title: "Smart",
		CollectionType: "smart", SortConfig: releaseAsc,
		QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":"movie","library_ids":[%d],"sort":{"field":"title","order":"asc"}}`, libs.v))})
	episodes = create(catalog.CreateLibraryCollectionInput{LibraryID: libs.tv, LibraryIDs: []int{libs.tv}, Slug: prefix + "-episodes", Title: "Episodes",
		CollectionType: "smart", SortConfig: releaseAsc,
		QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":"episode","library_ids":[%d],"sort":{"field":"release_date","order":"desc"}}`, libs.tv))})
	return small, large, smart, episodes
}

// newOrderUserStore opens a SQLite user store holding the viewer's profile.
func newOrderUserStore(t *testing.T) (userstore.UserStore, sqliteStoreProvider) {
	t.Helper()
	userDB, err := userdb.NewUserDB(filepath.Join(t.TempDir(), "user.db"), 1)
	if err != nil {
		t.Fatalf("open user database: %v", err)
	}
	t.Cleanup(func() { _ = userDB.Close() })
	store := userdb.NewSQLiteUserStore(userDB.DB)
	if err := store.CreateProfile(context.Background(), userstore.Profile{ID: "profile-1", Name: "profile-1"}); err != nil {
		t.Fatalf("create profile: %v", err)
	}
	return store, sqliteStoreProvider{store: store}
}

// newOrderHandler builds the handler for the viewer of the fixture.
func newOrderHandler(pool *pgxpool.Pool, repo *catalog.LibraryCollectionRepository, provider sqliteStoreProvider, libs orderLibraries) *ItemsHandler {
	viewer := func(context.Context, int, string) catalog.AccessFilter {
		return catalog.AccessFilter{
			UserID: 1, ProfileID: "profile-1",
			AllowedLibraryIDs: []int{libs.v, libs.l, libs.tv},
			MaturityLimits:    access.MaturityLimits{MaxContentRating: "PG-13"},
		}
	}
	browse := catalog.NewBrowseRepository(pool)
	items := catalog.NewItemRepository(pool)
	codec := NewResourceIDCodec()
	return &ItemsHandler{
		content: &visibleLibrariesContent{
			directContentService: &directContentService{browseRepo: browse, accessFilter: viewer},
			libraries: []upstreamUserLibrary{
				{ID: libs.v, Name: "Movies", Type: "movies"}, {ID: libs.l, Name: "More Movies", Type: "movies"}, {ID: libs.tv, Name: "Shows", Type: "tvshows"},
			},
		},
		userData:      &mockUserDataService{},
		codec:         codec,
		mapper:        newMapper(codec, &config.Config{}),
		collections:   repo,
		browseRepo:    browse,
		accessFilter:  viewer,
		queryExecutor: &catalog.QueryExecutor{Pool: pool},
		storeProvider: provider,
		itemRepo:      items,
		episodeRepo:   catalog.NewEpisodeRepository(pool),
		// The critic source is hidden: no rating policy shows only IMDb and TMDB.
		resolver: catalog.NewCatalogResolver(browse, items).WithUserStoreProvider(provider).WithRatingSources(nil),
	}
}

// saveSort stores the viewer's saved sort for a library collection; an empty
// field is the "keep stored order" choice.
func (f resolvedOrderFixture) saveSort(t *testing.T, collectionID, field, order string) {
	t.Helper()
	if err := f.store.SetCollectionSortPreference(context.Background(), userstore.CollectionSortPreference{
		ProfileID: "profile-1", CollectionKind: userstore.CollectionKindLibrary, CollectionID: collectionID,
		SortField: field, SortOrder: order,
	}); err != nil {
		t.Fatalf("save sort %q %q: %v", field, order, err)
	}
}

func (f resolvedOrderFixture) clearSort(t *testing.T, collectionID string) {
	t.Helper()
	if err := f.store.ClearCollectionSortPreference(context.Background(), "profile-1", userstore.CollectionKindLibrary, collectionID); err != nil {
		t.Fatalf("clear saved sort: %v", err)
	}
}

// list requests the BoxSet's children and returns the item names and total.
func (f resolvedOrderFixture) list(t *testing.T, parent, query string) ([]string, int) {
	t.Helper()
	result := performItemsRequest(t, f.h, "/Items?ParentId="+url.QueryEscape(parent)+query)
	names := make([]string, 0, len(result.Items))
	for _, item := range result.Items {
		names = append(names, item.Name)
	}
	return names, result.TotalRecordCount
}

// TestBoxSetChildrenResolvedOrderDB: a BoxSet listed or played without SortBy
// follows the order the native API resolves for the viewer: the viewer's saved
// sort, then the collection's default, then stored order, and never a rating
// the administrator hides. Filtered and explicitly sorted requests keep their
// own order. Every row asserts the names in order and the visible total.
func TestBoxSetChildrenResolvedOrderDB(t *testing.T) {
	f := seedResolvedOrderFixture(t)
	expect := f.expect
	releaseOrder := []string{"Echo", "Alpha", "Charlie", "Delta"}
	storedOrder := []string{"Delta", "Alpha", "Echo", "Charlie"}

	t.Run("a listing without a saved sort follows the collection default", func(t *testing.T) {
		expect(t, f.small, "&StartIndex=0&Limit=3", releaseOrder[:3], 4)
	})

	t.Run("a window past the first page keeps the visible total", func(t *testing.T) {
		expect(t, f.small, "&StartIndex=2&Limit=2", []string{"Charlie", "Delta"}, 4)
		expect(t, f.small, "&StartIndex=4&Limit=2", []string{}, 4)
		expect(t, f.small, "&Limit=0", []string{}, 4)
	})

	t.Run("a saved title sort wins over the collection default", func(t *testing.T) {
		f.saveSort(t, f.smallID, "title", "asc")
		t.Cleanup(func() { f.clearSort(t, f.smallID) })
		expect(t, f.small, "", []string{"Alpha", "Charlie", "Delta", "Echo"}, 4)
	})

	t.Run("a saved personalized sort the SQLite store cannot run keeps stored order", func(t *testing.T) {
		f.saveSort(t, f.smallID, "progress", "desc")
		t.Cleanup(func() { f.clearSort(t, f.smallID) })
		expect(t, f.small, "", storedOrder, 4)
	})

	t.Run("a saved empty field keeps stored order", func(t *testing.T) {
		f.saveSort(t, f.smallID, "", "")
		t.Cleanup(func() { f.clearSort(t, f.smallID) })
		expect(t, f.small, "", storedOrder, 4)
	})

	t.Run("an explicit SortBy wins over a saved sort", func(t *testing.T) {
		f.saveSort(t, f.smallID, "title", "asc")
		t.Cleanup(func() { f.clearSort(t, f.smallID) })
		expect(t, f.small, "&SortBy=SortName&SortOrder=Descending", []string{"Echo", "Delta", "Charlie", "Alpha"}, 4)
	})

	t.Run("a saved sort by a hidden rating is skipped for the collection default", func(t *testing.T) {
		f.saveSort(t, f.smallID, "rating_rt_critic", "desc")
		t.Cleanup(func() { f.clearSort(t, f.smallID) })
		expect(t, f.small, "", releaseOrder, 4)
	})

	t.Run("an episode smart collection lists its episodes in the collection default", f.checkEpisodeSmartCollection)

	t.Run("expanded Play all follows the resolved order past the first twenty members", func(t *testing.T) {
		expect(t, f.large, "&Recursive=true&Filters=IsNotFolder&StartIndex=20&Limit=5", []string{"Movie 02", "Movie 01"}, 22)
	})

	t.Run("expanded Play all keeps stored order when the saved sort cannot run", func(t *testing.T) {
		f.saveSort(t, f.smallID, "progress", "desc")
		t.Cleanup(func() { f.clearSort(t, f.smallID) })
		expect(t, f.small, "&Recursive=true&Filters=IsNotFolder", storedOrder, 4)
	})

	t.Run("direct Play all of a smart collection follows the resolved order", func(t *testing.T) {
		expect(t, f.smart, "&Recursive=true&IncludeItemTypes=Movie,Episode", releaseOrder, 4)
	})

	t.Run("direct Play all keeps the query order when the saved sort cannot run", func(t *testing.T) {
		f.saveSort(t, f.smartID, "progress", "desc")
		t.Cleanup(func() { f.clearSort(t, f.smartID) })
		expect(t, f.smart, "&Recursive=true&IncludeItemTypes=Movie,Episode", []string{"Alpha", "Charlie", "Delta", "Echo"}, 4)
	})

	t.Run("a hidden own sort never ranks the list when the saved sort cannot run", func(t *testing.T) {
		f.checkHiddenOwnSort(t, releaseOrder)
	})
	t.Run("folder exclusion follows the collection default and counts only movies", func(t *testing.T) {
		jellyfin12Exec(t, f.h.compatPool(), `INSERT INTO library_collection_items (collection_id, media_item_id, position) VALUES ($1, $2, 20)`, f.smallID, f.seeded.series)
		expect(t, f.small, "&IsFolder=false&Limit=2", releaseOrder[:2], 4)
	})
	t.Run("folder exclusion follows the smart limit", func(t *testing.T) {
		// In descending title order the first two are Order Series and Echo.
		def := fmt.Sprintf(`{"media_scope":"video","library_ids":[%d,%d],"limit":2,"sort":{"field":"title","order":"desc"}}`, f.libs.v, f.libs.tv)
		jellyfin12Exec(t, f.h.compatPool(), `UPDATE library_collections SET query_definition = $1 WHERE id = $2`, def, f.smartID)
		expect(t, f.smart, "&IsFolder=false", []string{"Echo"}, 1)
		movie := func(id string) string { return f.h.codec.EncodeStringID(EncodedIDItem, f.prefix+"-"+id) }
		expect(t, f.smart, "&IncludeItemTypes=Movie&Ids="+movie("echo")+","+movie("delta"), []string{"Echo"}, 1)
		f.saveSort(t, f.smartID, "", "")
		t.Cleanup(func() { f.clearSort(t, f.smartID) })
		expect(t, f.smart, "&Filters=IsNotFolder", []string{"Echo"}, 1)
	})
	t.Run("folder exclusion preserves the source of the date added sort", func(t *testing.T) {
		f.dateTitlesAdded(t)
		pool := f.h.compatPool()
		// Alpha entered L in January, then V in May. It is the oldest
		// movie across the viewer's libraries but the newest in V.
		alpha := f.seeded.small[1]
		jellyfin12Exec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
			VALUES ($1, $2, '2024-01-01')`, alpha, f.libs.l)
		jellyfin12Exec(t, pool, `UPDATE media_item_libraries SET first_seen_at = '2024-05-01'
			WHERE content_id = $1 AND media_folder_id = $2`, alpha, f.libs.v)
		def := fmt.Sprintf(`{"media_scope":"video","library_ids":[%d],"sort":{"field":"added_at","order":"desc"}}`, f.libs.v)
		jellyfin12Exec(t, pool, `UPDATE library_collections SET query_definition = $1, sort_config = $2 WHERE id = $3`,
			def, `{"field":"added_at","order":"desc"}`, f.smartID)
		viewerOrder := []string{"Delta", "Echo", "Charlie", "Alpha"}
		expect(t, f.smart, "", viewerOrder, 4)
		expect(t, f.smart, "&IsFolder=false", viewerOrder, 4)
		f.saveSort(t, f.smartID, "added_at", "desc")
		t.Cleanup(func() { f.clearSort(t, f.smartID) })
		expect(t, f.smart, "&Filters=IsNotFolder", viewerOrder, 4)
		f.saveSort(t, f.smartID, "", "")
		expect(t, f.smart, "&IsFolder=false", []string{"Alpha", "Delta", "Echo", "Charlie"}, 4)
	})
}

// expect lists parent with query and asserts the names in order and the
// visible total.
func (f resolvedOrderFixture) expect(t *testing.T, parent, query string, want []string, wantTotal int) {
	t.Helper()
	got, total := f.list(t, parent, query)
	if !slices.Equal(got, want) || total != wantTotal {
		t.Errorf("%s: got %v (total %d), want %v (total %d)", query, got, total, want, wantTotal)
	}
}

// checkEpisodeSmartCollection asserts an episode smart collection lists its
// episodes in the collection default.
func (f resolvedOrderFixture) checkEpisodeSmartCollection(t *testing.T) {
	result := performItemsRequest(t, f.h, "/Items?ParentId="+url.QueryEscape(f.episodes))
	var names, ids []string
	for _, item := range result.Items {
		names = append(names, item.Name)
		ids = append(ids, item.ID)
		if item.SeriesName != "Order Series" {
			t.Errorf("episode %q: SeriesName = %q, want Order Series", item.Name, item.SeriesName)
		}
	}
	if want := []string{"Episode One", "Episode Two", "Episode Three"}; !slices.Equal(names, want) || result.TotalRecordCount != 3 {
		t.Errorf("episodes: got %v (total %d), want %v (total 3)", names, result.TotalRecordCount, want)
	}
	// The collection's default is oldest aired first, the order the fixture
	// seeded the episodes in; their ids are the content ids with the item
	// kind.
	var wantIDs []string
	for _, id := range f.seeded.episodes {
		wantIDs = append(wantIDs, f.h.codec.EncodeStringID(EncodedIDItem, id))
	}
	if !slices.Equal(ids, wantIDs) {
		t.Errorf("episode ids = %v, want %v", ids, wantIDs)
	}
}

// checkHiddenOwnSort asserts a smart collection whose own query sorts by the
// hidden critic score (critic order Alpha, Charlie, Echo, Delta) lists in the
// order every other viewer gets, never by that score, even when the viewer's
// saved sort is one the SQLite store cannot run. releaseOrder is the order of
// a collection default by release date.
func (f resolvedOrderFixture) checkHiddenOwnSort(t *testing.T, releaseOrder []string) {
	expect := f.expect
	f.dateTitlesAdded(t)
	newestFirst := []string{"Delta", "Echo", "Charlie", "Alpha"}
	movies := f.hiddenOwnSortCollection(t, "movie", nil)
	videos := f.hiddenOwnSortCollection(t, "video", nil)
	releaseDefault := f.hiddenOwnSortCollection(t, "movie", json.RawMessage(`{"field":"release_date","order":"asc"}`))
	for _, c := range []hiddenOwnCollection{movies, videos, releaseDefault} {
		f.saveSort(t, c.id, "progress", "desc")
		t.Cleanup(func() { f.clearSort(t, c.id) })
	}

	t.Run("listing", func(t *testing.T) {
		expect(t, movies.route, "", newestFirst, 4)
	})
	t.Run("direct Play all", func(t *testing.T) {
		expect(t, movies.route, "&Recursive=true&IncludeItemTypes=Movie,Episode", newestFirst, 4)
	})
	t.Run("expanded Play all", func(t *testing.T) {
		expect(t, videos.route, "&Recursive=true&Filters=IsNotFolder", newestFirst, 4)
	})
	t.Run("a shown creator default wins over date added", func(t *testing.T) {
		expect(t, releaseDefault.route, "", releaseOrder, 4)
	})
	// Play all with a non-random SortBy keeps collection order, which for
	// these collections is date added, never the hidden score.
	t.Run("direct Play all with a SortBy", func(t *testing.T) {
		expect(t, movies.route, "&Recursive=true&IncludeItemTypes=Movie,Episode&SortBy=SortName", newestFirst, 4)
	})
	t.Run("expanded Play all with a SortBy", func(t *testing.T) {
		expect(t, videos.route, "&Recursive=true&Filters=IsNotFolder&SortBy=SortName", newestFirst, 4)
	})
}

// dateTitlesAdded dates the four visible titles of library V as added in the
// order Alpha, Charlie, Echo, Delta (oldest first), in both date-added columns,
// which neither the release order, the stored order nor the critic order
// matches.
func (f resolvedOrderFixture) dateTitlesAdded(t *testing.T) {
	t.Helper()
	pool := f.h.compatPool()
	jellyfin12Exec(t, pool, `UPDATE media_items SET created_at = CASE title
			WHEN 'Delta' THEN '2024-04-01'::timestamptz
			WHEN 'Echo' THEN '2024-03-01'::timestamptz
			WHEN 'Charlie' THEN '2024-02-01'::timestamptz
			ELSE '2024-01-01'::timestamptz END
		WHERE content_id = ANY($1)`, f.seeded.small)
	jellyfin12Exec(t, pool, `UPDATE media_item_libraries mil SET first_seen_at = mi.created_at
		FROM media_items mi WHERE mi.content_id = mil.content_id AND mil.media_folder_id = $1`, f.libs.v)
}

// hiddenOwnCollection is a collection's id, which saved sorts are keyed by, and
// its BoxSet route id.
type hiddenOwnCollection struct{ id, route string }

// hiddenOwnSortCollection creates a smart collection over library V whose own
// query sorts by the critic score, with the given media scope and creator
// default, and returns its id and BoxSet route id.
func (f resolvedOrderFixture) hiddenOwnSortCollection(t *testing.T, scope string, sortConfig json.RawMessage) hiddenOwnCollection {
	t.Helper()
	collection, err := f.repo.Create(context.Background(), catalog.CreateLibraryCollectionInput{
		LibraryID: f.libs.v, LibraryIDs: []int{f.libs.v}, Slug: fmt.Sprintf("%s-hidden-own-%s-%t", f.prefix, scope, sortConfig != nil),
		Title: "Hidden Own " + scope, CollectionType: "smart", Visibility: "visible", SortConfig: sortConfig,
		QueryDefinition: json.RawMessage(fmt.Sprintf(`{"media_scope":%q,"library_ids":[%d],"sort":{"field":"rating_rt_critic","order":"desc"}}`, scope, f.libs.v)),
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.h.compatPool().Exec(context.Background(), `DELETE FROM library_collections WHERE id = $1`, collection.ID)
	})
	return hiddenOwnCollection{collection.ID, f.h.codec.EncodeStringID(EncodedIDCollection, collection.ID)}
}

func TestParentResumeRequiresPresentEpisodeFileDB(t *testing.T) {
	f := seedResolvedOrderFixture(t)
	pool := f.h.compatPool()
	f.h.userData = &directUserDataService{storeProvider: f.h.storeProvider, resumeFilter: catalog.NewContinueWatchingProgressFilter(pool)}
	episode := f.seeded.episodes[0]
	if err := f.store.SetProgressAt(t.Context(), "profile-1", episode, 300, 600, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		parent := f.h.codec.EncodeStringID(EncodedIDItem, f.seeded.series)
		req := httptest.NewRequest("GET", "/Items/Resume?ParentId="+parent, nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession()))
		rec := httptest.NewRecorder()
		f.h.HandleResume(rec, req)
		var page queryResultDTO
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != want || page.TotalRecordCount != want {
			t.Fatalf("want %d resumable episodes, got %d: %s", want, rec.Code, rec.Body.String())
		}
	}
	check(1)
	// Playback can mark the file missing before a scan removes membership.
	jellyfin12Exec(t, pool, "UPDATE media_files SET missing_since = now() WHERE episode_id = $1", episode)
	check(0)
}
