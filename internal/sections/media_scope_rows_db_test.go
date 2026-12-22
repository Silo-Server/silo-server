package sections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// seeAllSection answers the catalog's section lookup with one fixed row, as
// the page resolver does for a stored row.
type seeAllSection struct {
	sectionType SectionType
	config      json.RawMessage
}

func (s seeAllSection) ResolveCatalogSection(context.Context, catalog.CatalogRequest) (catalog.SectionDefinition, error) {
	return catalog.SectionDefinition{SectionType: string(s.sectionType), Title: "Row", ItemLimit: 100, Config: s.config}, nil
}

// A row scoped to a media type shows the titles its See All page lists, even
// when its library also holds titles of other types. Video keeps to movies
// and series, episode reads the episode catalog, and the book scopes keep to
// their one type. A favorites row keeps to the same titles among its entries,
// and an episode it lists counts only in a library that holds the episode.
func TestMediaScopeRowsMatchSeeAllPostgres(t *testing.T) {
	pool, prefix := mediaScopeTestPool(t)
	ctx := context.Background()
	// The row's library holds every type; elsewhere is a TV library holding
	// the series too, with an episode that only it has.
	library, elsewhere := seedScopeLibrary(t, pool, prefix, "movies"), seedScopeLibrary(t, pool, prefix, "series")
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix+"user").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })

	exec := seedExec(t, pool)
	for _, itemType := range []string{"movie", "series", "audiobook", "ebook", "manga"} {
		exec(`INSERT INTO media_items (content_id, type, title, status, genres, year) VALUES ($1, $2, $1, 'matched', '{}'::text[], 9999)`, prefix+itemType, itemType)
		exec(scopeMembershipSQL, prefix+itemType, library)
	}
	exec(scopeMembershipSQL, prefix+"series", elsewhere)
	episodes := []string{prefix + "episode-1", prefix + "episode-2"}
	seedScopeEpisodes(t, pool, prefix+"series", library, 1, episodes...)
	seedScopeEpisodes(t, pool, prefix+"series", elsewhere, 3, prefix+"episode-elsewhere")

	want := map[string][]string{
		"video":   {prefix + "movie", prefix + "series"},
		"episode": episodes,
		"ebook":   {prefix + "ebook"},
		"manga":   {prefix + "manga"},
	}
	// Configs a structured media_scope does not describe alone: a legacy
	// filter_type, and a stray legacy types list beside a media_scope.
	configs := map[string]json.RawMessage{
		"legacy video":     json.RawMessage(`{"filter_type":"video"}`),
		"video with types": json.RawMessage(`{"media_scope":"video","types":["audiobook"]}`),
	}
	want["legacy video"], want["video with types"] = want["video"], want["video"]
	// The profile favorites every title, including the episode the row's
	// library does not hold.
	profileID := prefix + "profile"
	provider := seedFavorites(t, pool, userID, profileID, prefix, "movie", "series", "audiobook", "ebook", "manga", "episode-1", "episode-2", "episode-elsewhere")

	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = provider
	for _, scope := range []string{"video", "episode", "ebook", "manga", "legacy video", "video with types"} {
		for _, sectionType := range []SectionType{SectionRecentlyAdded, SectionRecentlyReleased, SectionRandom, SectionFavorites} {
			if scope == "video with types" && sectionType != SectionRecentlyAdded {
				continue // only Recently Added reads the legacy types list
			}
			t.Run(fmt.Sprintf("%s %s", sectionType, scope), func(t *testing.T) {
				config, ok := configs[scope]
				if !ok {
					config = defaultMediaScopeConfig(scope)
				}
				section := ResolvedSection{ID: "scoped", SectionType: sectionType, Title: "Row", ItemLimit: 100, Config: config}
				row, err := fetcher.FetchOne(ctx, section, &library, nil, userID, profileID, catalog.AccessFilter{})
				if err != nil {
					t.Fatalf("FetchOne: %v", err)
				}
				resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool)).
					WithSectionResolver(seeAllSection{sectionType: sectionType, config: config}).
					WithUserStoreProvider(provider)
				page, err := resolver.Resolve(ctx, catalog.CatalogRequest{
					Source: catalog.CatalogSourceSection, Scope: "library", LibraryID: library, SectionID: "scoped", Limit: 100, CursorPaging: true,
				}, catalog.AccessFilter{UserID: userID, ProfileID: profileID})
				if err != nil {
					t.Fatalf("resolve See All: %v", err)
				}
				rowIDs, seeAllIDs := sortedContentIDs(row.Items), sortedContentIDs(page.Items)
				if !slices.Equal(seeAllIDs, want[scope]) {
					t.Fatalf("See All = %v, want %v", seeAllIDs, want[scope])
				}
				if !slices.Equal(rowIDs, seeAllIDs) {
					t.Errorf("row = %v, See All = %v", rowIDs, seeAllIDs)
				}
			})
		}
	}

	// A Recently Added row over the TV library and the mixed one merges two
	// reads; the video scope holds on the mixed side too.
	mixed := ResolvedSection{ID: "mixed", SectionType: SectionRecentlyAdded, Title: "Row", ItemLimit: 100,
		Config: json.RawMessage(fmt.Sprintf(`{"media_scope":"video","library_ids":[%d,%d]}`, library, elsewhere))}
	row, err := fetcher.FetchOne(ctx, mixed, nil, nil, userID, profileID, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("FetchOne mixed: %v", err)
	}
	got := sortedContentIDs(row.Items)
	if !slices.Contains(got, prefix+"movie") || slices.ContainsFunc(got, func(id string) bool {
		return id == prefix+"audiobook" || id == prefix+"ebook" || id == prefix+"manga"
	}) {
		t.Errorf("video row over TV and mixed libraries = %v, want the movie and no books", got)
	}
}

// A Recently Added card for a single new episode shows its show's poster, on
// the row and on its See All page. The season poster stays when the show has
// none.
func TestRecentlyAddedEpisodeCardsShowSeriesPosterPostgres(t *testing.T) {
	pool, prefix := mediaScopeTestPool(t)
	ctx := context.Background()
	library := seedScopeLibrary(t, pool, prefix, "series")
	exec := seedExec(t, pool)
	want := map[string][2]string{
		prefix + "with-poster-episode":    {"series/poster", "series-hash"},
		prefix + "without-poster-episode": {"season/poster", "season-hash"},
	}
	for show, poster := range map[string][2]string{"with-poster": {"series/poster", "series-hash"}, "without-poster": {}} {
		series := prefix + show
		exec(`INSERT INTO media_items (content_id, type, title, status, genres, poster_path, poster_thumbhash) VALUES ($1, 'series', $1, 'matched', '{}'::text[], $2, $3)`, series, poster[0], poster[1])
		exec(scopeMembershipSQL, series, library)
		exec(`INSERT INTO seasons (content_id, series_id, season_number, poster_path, poster_thumbhash) VALUES ($1 || '-season', $1, 1, 'season/poster', 'season-hash')`, series)
		seedScopeEpisodes(t, pool, series, library, 1, series+"-episode")
		exec(`UPDATE episodes SET season_id = $1 || '-season' WHERE series_id = $1`, series)
	}

	row, err := NewFetcher(pool).FetchOne(ctx, ResolvedSection{ID: "recent", SectionType: SectionRecentlyAdded, ItemLimit: 20}, &library, nil, 0, "", catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("FetchOne: %v", err)
	}
	seeAll, err := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool)).
		WithSectionResolver(seeAllSection{sectionType: SectionRecentlyAdded}).
		Resolve(ctx, catalog.CatalogRequest{
			Source: catalog.CatalogSourceSection, Scope: "library", LibraryID: library, SectionID: "recent", Limit: 20, CursorPaging: true,
		}, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("resolve See All: %v", err)
	}
	for surface, items := range map[string][]*models.MediaItem{"row": row.Items, "See All": seeAll.Items} {
		got := make(map[string][2]string, len(items))
		for _, item := range items {
			got[item.ContentID] = [2]string{item.PosterPath, item.PosterThumbhash}
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s posters = %v, want %v", surface, got, want)
		}
	}
}

// An episode row longer than one catalog cursor page reads several pages.
func TestEpisodeScopeRowReadsPastOneCursorPagePostgres(t *testing.T) {
	pool, prefix := mediaScopeTestPool(t)
	library := seedScopeLibrary(t, pool, prefix, "series")
	exec := seedExec(t, pool)
	exec(`INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'series', $1, 'matched', '{}'::text[])`, prefix+"series")
	exec(scopeMembershipSQL, prefix+"series", library)
	episodes := make([]string, 202)
	for i := range episodes {
		episodes[i] = fmt.Sprintf("%sepisode-%03d", prefix, i)
	}
	seedScopeEpisodes(t, pool, prefix+"series", library, 1, episodes...)

	section := ResolvedSection{ID: "long", SectionType: SectionRecentlyReleased, Title: "Row", ItemLimit: 201, Config: defaultMediaScopeConfig("episode")}
	row, err := NewFetcher(pool).FetchOne(context.Background(), section, &library, nil, 0, "", catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("FetchOne: %v", err)
	}
	distinct := slices.Compact(sortedContentIDs(row.Items))
	if len(row.Items) != 201 || len(distinct) != 201 || row.TotalCount <= 201 {
		t.Fatalf("row = %d distinct of %d items, total %d; want 201 distinct episodes and more beyond", len(distinct), len(row.Items), row.TotalCount)
	}
}

// A custom filter row whose query sorts by a rating the administrator hides
// lists the titles its own sort and limit select, newest first, on the row
// and on its See All page alike. The row's size is below the query's limit, so
// a row that took its members from its size would show the top title by the
// hidden score instead of the first card of See All.
func TestCustomRowHiddenRatingSortMatchesSeeAllPostgres(t *testing.T) {
	pool, prefix := mediaScopeTestPool(t)
	ctx := context.Background()
	library := seedScopeLibrary(t, pool, prefix, "movies")
	x, y, _ := seedHiddenRatingTitles(t, pool, prefix, library)

	config := json.RawMessage(`{"media_scope":"movie","sort":{"field":"rating_rt_critic","order":"desc"},"limit":2}`)
	section := ResolvedSection{ID: "hidden-rating", SectionType: SectionCustomFilter, Title: "Row", ItemLimit: 1, Config: config}
	row, err := NewFetcher(pool).FetchOne(ctx, section, &library, nil, 0, "", catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("FetchOne: %v", err)
	}
	if got := contentIDs(row.Items); !slices.Equal(got, []string{y}) {
		t.Errorf("row = %v, want the first card of See All %v", got, []string{y})
	}
	// The row holds one card of the two titles its query selects, so it reports
	// one more than it lists.
	if row.TotalCount != 2 {
		t.Errorf("row total = %d, want 2", row.TotalCount)
	}

	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool)).
		WithSectionResolver(seeAllSection{sectionType: SectionCustomFilter, config: config})
	page, err := resolver.Resolve(ctx, catalog.CatalogRequest{
		Source: catalog.CatalogSourceSection, Scope: "library", LibraryID: library, SectionID: "hidden-rating", Limit: 100, CursorPaging: true,
	}, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("resolve See All: %v", err)
	}
	if got := contentIDs(page.Items); !slices.Equal(got, []string{y, x}) {
		t.Errorf("See All = %v, want %v", got, []string{y, x})
	}
	if page.Total != 2 {
		t.Errorf("See All total = %d, want 2", page.Total)
	}
}

// A custom filter row with a query limit and a hidden rating sort lists its
// titles by the date each entered the row's library, as a row with no sort
// does, even when the catalog dates them the other way round. The titles are
// imported ones: X is older in the library and newer in the catalog.
func TestCustomRowHiddenRatingSortKeepsLibraryDateAddedPostgres(t *testing.T) {
	pool, prefix := mediaScopeTestPool(t)
	ctx := context.Background()
	library := seedScopeLibrary(t, pool, prefix, "movies")
	x, y, _ := seedHiddenRatingTitles(t, pool, prefix, library)
	// The library dates are X 2024-01-01 and Y 2024-02-01; the catalog dates
	// reverse them.
	exec := seedExec(t, pool)
	exec(`UPDATE media_items
		SET created_at = CASE WHEN content_id = $1 THEN '2024-04-01'::timestamptz ELSE '2024-01-01'::timestamptz END
		WHERE content_id IN ($1, $2)`, x, y)

	config := json.RawMessage(`{"media_scope":"movie","sort":{"field":"rating_rt_critic","order":"desc"},"limit":2}`)
	section := ResolvedSection{ID: "hidden-rating", SectionType: SectionCustomFilter, Title: "Row", ItemLimit: 1, Config: config}
	row, err := NewFetcher(pool).FetchOne(ctx, section, &library, nil, 0, "", catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("FetchOne: %v", err)
	}
	if got := contentIDs(row.Items); !slices.Equal(got, []string{y}) {
		t.Errorf("row = %v, want the library's newest title %v", got, []string{y})
	}
	if row.TotalCount != 2 {
		t.Errorf("row total = %d, want 2", row.TotalCount)
	}

	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool)).
		WithSectionResolver(seeAllSection{sectionType: SectionCustomFilter, config: config})
	page, err := resolver.Resolve(ctx, catalog.CatalogRequest{
		Source: catalog.CatalogSourceSection, Scope: "library", LibraryID: library, SectionID: "hidden-rating", Limit: 100, CursorPaging: true,
	}, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("resolve See All: %v", err)
	}
	if got := contentIDs(page.Items); !slices.Equal(got, []string{y, x}) {
		t.Errorf("See All = %v, want library date-added order %v", got, []string{y, x})
	}
	if page.Total != 2 {
		t.Errorf("See All total = %d, want 2", page.Total)
	}
}

// A watched-state row with a query limit and a hidden rating sort selects its
// titles through a membership subquery on PostgreSQL viewer state. Its See All
// page refuses a user store whose viewer state is elsewhere, as a direct
// personalized query does, rather than reading unrelated PostgreSQL rows.
func TestCustomRowHiddenRatingSortRefusesStoreWithoutCatalogSQLPostgres(t *testing.T) {
	pool, prefix := mediaScopeTestPool(t)
	library := seedScopeLibrary(t, pool, prefix, "movies")
	seedHiddenRatingTitles(t, pool, prefix, library)

	config := json.RawMessage(`{"media_scope":"movie","groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":false}]}],"sort":{"field":"rating_rt_critic","order":"desc"},"limit":2}`)
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool)).
		WithUserStoreProvider(storeWithoutCatalogSQL{}).
		WithSectionResolver(seeAllSection{sectionType: SectionCustomFilter, config: config})
	_, err := resolver.Resolve(context.Background(), catalog.CatalogRequest{
		Source: catalog.CatalogSourceSection, Scope: "library", LibraryID: library, SectionID: "hidden-rating", Limit: 100, CursorPaging: true,
	}, catalog.AccessFilter{UserID: 1, ProfileID: "scope"})
	if !errors.Is(err, catalog.ErrCatalogStorageUnsupported) {
		t.Fatalf("resolve See All = %v, want %v", err, catalog.ErrCatalogStorageUnsupported)
	}
}

// storeWithoutCatalogSQL is a user store provider whose viewer state is not in
// PostgreSQL, as the SQLite store's is not.
type storeWithoutCatalogSQL struct{}

func (storeWithoutCatalogSQL) ForUser(context.Context, int) (userstore.UserStore, error) {
	return struct{ userstore.UserStore }{}, nil
}
func (storeWithoutCatalogSQL) Close() error { return nil }

const scopeMembershipSQL = `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, NOW())`

// mediaScopeTestPool connects to the test database and returns a unique
// content ID prefix; seeded titles and episodes under it are removed after
// the test.
func mediaScopeTestPool(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	prefix := "media-scope-" + uuid.NewString()[:8] + "-"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM episodes WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		pool.Close()
	})
	return pool, prefix
}

func seedScopeLibrary(t *testing.T, pool *pgxpool.Pool, prefix, libraryType string) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(context.Background(), `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2 || gen_random_uuid()::text, true) RETURNING id`, libraryType, prefix).Scan(&id); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, id) })
	return id
}

// seedScopeEpisodes adds playable episodes of series in library, numbered
// from first and aired one day apart in the given order.
func seedScopeEpisodes(t *testing.T, pool *pgxpool.Pool, series string, library, first int, ids ...string) {
	t.Helper()
	exec := seedExec(t, pool)
	for i, id := range ids {
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, rating_imdb, air_date)
			VALUES ($1, $2, 1, $3, 'Episode', '', 0, 0, DATE '2020-01-01' + $3::int)`, id, series, first+i)
		exec(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, id, library)
		exec(`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path) VALUES ($1, $2, $3, $2 || '.mkv')`, series, id, library)
	}
}

func seedExec(t *testing.T, pool *pgxpool.Pool) func(string, ...any) {
	return func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
}

// seedFavorites creates profileID on userID's store and favorites each
// prefix+id.
func seedFavorites(t *testing.T, pool *pgxpool.Pool, userID int, profileID, prefix string, ids ...string) userstore.UserStoreProvider {
	t.Helper()
	ctx := context.Background()
	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("user store: %v", err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profileID, Name: "Scope"}); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	for _, id := range ids {
		if _, err := store.AddFavorite(ctx, profileID, prefix+id); err != nil {
			t.Fatalf("seed favorite: %v", err)
		}
	}
	return provider
}

func sortedContentIDs(items []*models.MediaItem) []string {
	ids := contentIDs(items)
	slices.Sort(ids)
	return ids
}
