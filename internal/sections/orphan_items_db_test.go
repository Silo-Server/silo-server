package sections

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// A media_items row left without any library membership, as happens when its
// last file is removed, appears in no section: on Home, where no library
// narrows the scope, exactly as in a library's own sections.
func TestSectionsSkipItemsInNoLibraryPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "orphan-scope-" + uuid.NewString()[:8] + "-"
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})

	present, orphan := prefix+"present", prefix+"orphan"
	for _, id := range []string{present, orphan} {
		// Far-future year and a high rating put both titles at the top of
		// Recently Released and inside Critically Acclaimed.
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres, year, tmdb_vote_average, tmdb_vote_count)
			VALUES ($1, 'movie', $1, 'matched', '{}'::text[], 9999, 9.5, 100000)`, id); err != nil {
			t.Fatalf("seed item: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, present, library, time.Now()); err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	fetcher := NewFetcher(pool)
	fetcher.RecommendationReader = &poolReader{pool: []recommendations.ScoredItem{
		{MediaItemID: orphan, Score: 2},
		{MediaItemID: present, Score: 1},
	}}

	scopes := []struct {
		name      string
		libraryID *int
		filter    catalog.AccessFilter
	}{
		{name: "home", libraryID: nil},
		{name: "home with a disabled library", libraryID: nil, filter: catalog.AccessFilter{DisabledLibraryIDs: []int{-1}}},
		{name: "library", libraryID: &library},
	}
	for _, sectionType := range []SectionType{SectionRecommendedForYou, SectionRecentlyReleased, SectionCriticallyAcclaimed} {
		for _, scope := range scopes {
			got, err := fetcher.FetchOne(ctx, ResolvedSection{ID: "orphans", SectionType: sectionType, Title: "Row", ItemLimit: 100}, scope.libraryID, nil, 7, "p1", scope.filter)
			if err != nil {
				t.Fatalf("FetchOne(%s, %s): %v", sectionType, scope.name, err)
			}
			ids := contentIDs(got.Items)
			if slices.Contains(ids, orphan) {
				t.Errorf("%s on %s returned %s, which is in no library", sectionType, scope.name, orphan)
			}
			if !slices.Contains(ids, present) {
				t.Errorf("%s on %s = %v, want it to keep %s", sectionType, scope.name, ids, present)
			}
		}
	}
}

// A Home row for a personal smart collection holds at most the collection's
// own item limit, as the collection's page does, and at most the row's size.
func TestPersonalSmartCollectionRowKeepsTheCollectionLimitPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "coll-limit-" + uuid.NewString()[:8] + "-"
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_collection_revisions WHERE user_id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_collection_order_revisions WHERE user_id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})

	movies := []string{prefix + "a", prefix + "b", prefix + "c"}
	for _, id := range movies {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', $1, 'matched')`, id); err != nil {
			t.Fatalf("seed item: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, id, library, time.Now()); err != nil {
			t.Fatalf("seed membership: %v", err)
		}
	}

	stores := pgstore.NewPostgresProvider(pool)
	store, err := stores.ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("user store: %v", err)
	}
	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = stores

	for _, tc := range []struct {
		name      string
		query     string
		itemLimit int
		want      []string
	}{
		{
			name:      "collection limit below the row size",
			query:     `{"match":"all","groups":[{"match":"all","rules":[{"field":"type","op":"is","value":"movie"}]}],"sort":{"field":"title","order":"asc"},"limit":1}`,
			itemLimit: 20,
			want:      movies[:1],
		},
		{
			name:      "row size below the collection",
			query:     `{"match":"all","groups":[{"match":"all","rules":[{"field":"type","op":"is","value":"movie"}]}],"sort":{"field":"title","order":"asc"}}`,
			itemLimit: 2,
			want:      movies[:2],
		},
	} {
		collection, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{
			CreatorProfileID: "creator",
			Name:             tc.name,
			CollectionType:   "smart",
			QueryDefinition:  tc.query,
		})
		if err != nil {
			t.Fatalf("%s: create collection: %v", tc.name, err)
		}
		row := ResolvedSection{
			ID:          "row-" + collection.ID,
			SectionType: SectionCollection,
			Title:       tc.name,
			ItemLimit:   tc.itemLimit,
			Config:      mustJSON(t, SectionCollectionConfig{UserCollectionID: collection.ID}),
		}
		got, err := fetcher.FetchOne(ctx, row, &library, nil, userID, "creator", catalog.AccessFilter{})
		if err != nil {
			t.Fatalf("%s: FetchOne: %v", tc.name, err)
		}
		if ids := contentIDs(got.Items); !slices.Equal(ids, tc.want) {
			t.Errorf("%s: row = %v, want %v", tc.name, ids, tc.want)
		}
	}
}

// A hand-picked personal collection is the profile's own record, so its Home
// row keeps a movie whose every version is above the viewer's playback-quality
// ceiling, as the collection's page does (#6087). A smart one leaves it out.
func TestPersonalCollectionRowKeepsMoviesAboveTheCeilingPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "coll-ceiling-" + uuid.NewString()[:8] + "-"
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_collection_revisions WHERE user_id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_collection_order_revisions WHERE user_id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})
	uhd := prefix + "uhd"
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', $1, 'matched')`, uhd); err != nil {
		t.Fatalf("seed movie: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, uhd, library); err != nil {
		t.Fatalf("seed membership: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_files (content_id, media_folder_id, file_path, resolution) VALUES ($1, $2, '/' || $1 || '.mkv', '2160p')`, uhd, library); err != nil {
		t.Fatalf("seed file: %v", err)
	}

	stores := pgstore.NewPostgresProvider(pool)
	store, err := stores.ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("user store: %v", err)
	}
	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = stores
	manual, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "creator", Name: "manual", CollectionType: "manual"})
	if err != nil {
		t.Fatalf("create manual collection: %v", err)
	}
	if err := store.AddCollectionItem(ctx, manual.ID, uhd, 0); err != nil {
		t.Fatalf("add collection item: %v", err)
	}
	smart, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{
		CreatorProfileID: "creator", Name: "smart", CollectionType: "smart",
		QueryDefinition: `{"match":"all","groups":[{"match":"all","rules":[{"field":"type","op":"is","value":"movie"}]}]}`,
	})
	if err != nil {
		t.Fatalf("create smart collection: %v", err)
	}
	for _, tc := range []struct {
		name, collection string
		want             []string
	}{{"manual", manual.ID, []string{uhd}}, {"smart", smart.ID, []string{}}} {
		row := ResolvedSection{
			ID:          "row-" + tc.collection,
			SectionType: SectionCollection,
			ItemLimit:   20,
			Config:      mustJSON(t, SectionCollectionConfig{UserCollectionID: tc.collection}),
		}
		got, err := fetcher.FetchOne(ctx, row, &library, nil, userID, "creator", catalog.AccessFilter{MaxPlaybackQuality: "1080p"})
		if err != nil {
			t.Fatalf("%s: FetchOne: %v", tc.name, err)
		}
		if ids := contentIDs(got.Items); !slices.Equal(ids, tc.want) {
			t.Errorf("%s collection row = %v, want %v", tc.name, ids, tc.want)
		}
	}
}

// A rule row may use a viewer's own state ("Watched is No"). It reads that
// state for the profile asking, and leaves another profile's history out.
func TestRuleRowsReadTheViewersWatchStatePostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "rule-watched-" + uuid.NewString()[:8] + "-"
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})

	seen, unseen := prefix+"seen", prefix+"unseen"
	for _, id := range []string{seen, unseen} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres, rating_imdb) VALUES ($1, 'movie', $1, 'matched', '{Comedy}', 7.5)`, id); err != nil {
			t.Fatalf("seed item: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, id, library, time.Now()); err != nil {
			t.Fatalf("seed membership: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed) VALUES ($1, 'viewer', $2, TRUE)`, userID, seen); err != nil {
		t.Fatalf("seed watch state: %v", err)
	}

	// The rules from the report: two "or" groups, each with Watched is No.
	config := []byte(`{"library_ids":[],"match":"any","groups":[
		{"match":"all","rules":[{"field":"genre","op":"is","value":"Comedy"},{"field":"watched","op":"is","value":false},{"field":"rating_imdb","op":"gte","value":6.5}]},
		{"match":"all","rules":[{"field":"genre","op":"is","value":"Family"},{"field":"watched","op":"is","value":false},{"field":"rating_imdb","op":"gte","value":6.5}]}],
		"sort":{"field":"added_at","order":"desc"}}`)
	row := ResolvedSection{ID: "feel-good", SectionType: SectionCustomFilter, Title: "Feel-Good Comedies", ItemLimit: 50, Config: config}
	fetcher := NewFetcher(pool)

	for _, tc := range []struct {
		profile string
		want    []string
	}{
		{profile: "viewer", want: []string{unseen}},
		{profile: "other", want: []string{seen, unseen}},
	} {
		got, err := fetcher.FetchOne(ctx, row, &library, nil, userID, tc.profile, catalog.AccessFilter{})
		if err != nil {
			t.Fatalf("FetchOne for profile %s: %v", tc.profile, err)
		}
		ids := contentIDs(got.Items)
		slices.Sort(ids)
		if !slices.Equal(ids, tc.want) {
			t.Errorf("profile %s sees %v, want %v", tc.profile, ids, tc.want)
		}
	}
}

// unrestrictedOwners lets a shared personal collection's owner see everything.
type unrestrictedOwners struct{}

func (unrestrictedOwners) OwnerFilter(context.Context, int, string) (catalog.AccessFilter, error) {
	return catalog.AccessFilter{}, nil
}

// A personal smart collection on "Watched is No" with a display filter reads
// both queries for the profile asking: its creator and a profile it is shared
// with each see the titles they have not watched.
func TestSmartCollectionRowWithDisplayFilterReadsTheViewersWatchStatePostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	resetResolvedListCacheForTest()
	t.Cleanup(resetResolvedListCacheForTest)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "coll-watched-" + uuid.NewString()[:8] + "-"
	var library, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, '', 'user') RETURNING id`, prefix+"user", prefix+"user@example.test").Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_collection_revisions WHERE user_id = $1`, userID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, library)
	})

	seenByCreator, seenByOther, unseen := prefix+"a", prefix+"b", prefix+"c"
	for _, id := range []string{seenByCreator, seenByOther, unseen} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'movie', $1, 'matched')`, id); err != nil {
			t.Fatalf("seed item: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, $3)`, id, library, time.Now()); err != nil {
			t.Fatalf("seed membership: %v", err)
		}
	}
	for profile, item := range map[string]string{"creator": seenByCreator, "other": seenByOther} {
		if _, err := pool.Exec(ctx, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed) VALUES ($1, $2, $3, TRUE)`, userID, profile, item); err != nil {
			t.Fatalf("seed watch state: %v", err)
		}
	}

	stores := pgstore.NewPostgresProvider(pool)
	store, err := stores.ForUser(ctx, userID)
	if err != nil {
		t.Fatalf("user store: %v", err)
	}
	unwatched := `{"match":"all","groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":false}]}]}`
	collection, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{
		CreatorProfileID:       "creator",
		Name:                   "Unwatched",
		CollectionType:         "smart",
		IsShared:               true,
		QueryDefinition:        `{"match":"all","groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":false}]}],"sort":{"field":"title","order":"asc"}}`,
		DisplayQueryDefinition: unwatched,
	})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}

	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = stores
	fetcher.CollectionOwners = unrestrictedOwners{}
	row := ResolvedSection{
		ID:          "unwatched-row",
		SectionType: SectionCollection,
		Title:       "Unwatched",
		ItemLimit:   20,
		Config:      mustJSON(t, SectionCollectionConfig{UserCollectionID: collection.ID}),
	}
	for _, tc := range []struct {
		profile string
		want    []string
	}{
		{profile: "creator", want: []string{seenByOther, unseen}},
		{profile: "other", want: []string{seenByCreator, unseen}},
	} {
		got, err := fetcher.FetchOne(ctx, row, &library, nil, userID, tc.profile, catalog.AccessFilter{})
		if err != nil {
			t.Fatalf("FetchOne for profile %s: %v", tc.profile, err)
		}
		if ids := contentIDs(got.Items); !slices.Equal(ids, tc.want) {
			t.Errorf("profile %s sees %v, want %v", tc.profile, ids, tc.want)
		}
	}
}
