package sections

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// An episode card needs a version the viewer may play: under a 1080p ceiling a
// Continue Watching or Next Up card for a 4K-only episode would not start, so
// the lookup leaves it out. Without a ceiling the episode still makes a card.
func TestEpisodeCardsSkipEpisodesAboveQualityCeilingPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	prefix := "ceiling-cards-" + uuid.NewString()[:8] + "-"
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix+"lib").Scan(&library); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = pool.Exec(bg, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, library)
	})
	series, fullHD, uhd := prefix+"series", prefix+"e1", prefix+"e2"
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, 'series', $1, 'matched')`, series)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, now())`, series, library)
	for i, ep := range []struct{ id, resolution string }{{fullHD, "1080p"}, {uhd, "2160p"}} {
		exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, rating_imdb) VALUES ($1, $2, 1, $3, 'Episode', '', 0, 0)`, ep.id, series, i+1)
		exec(`INSERT INTO media_files (episode_id, media_folder_id, file_path, resolution) VALUES ($1, $2, $3, $4)`, ep.id, library, "/"+ep.id, ep.resolution)
	}

	fetcher := NewFetcher(pool)
	for _, tc := range []struct {
		ceiling string
		want    []string
	}{{"", []string{fullHD, uhd}}, {"1080p", []string{fullHD}}} {
		items, _, err := fetcher.fetchEpisodeTargetsByContentIDs(ctx, []string{fullHD, uhd}, nil, nil, catalog.AccessFilter{MaxPlaybackQuality: tc.ceiling})
		if err != nil {
			t.Fatal(err)
		}
		got := contentIDs(items)
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("ceiling %q: episode cards = %v, want %v", tc.ceiling, got, tc.want)
		}
	}
}

// A row over a list much longer than itself picks its cards by ID before it
// reads them. It must still leave out a title the viewer cannot open, from the
// cards and the total, and keep list order. Rows that sort by a title's own
// fields, list episodes or hide watched titles have to look at the whole list.
func TestRowsOverLongListsKeepOrderAndAccessPostgres(t *testing.T) {
	pool, prefix := mediaScopeTestPool(t)
	ctx := t.Context()
	exec := seedExec(t, pool)
	library, closed := seedScopeLibrary(t, pool, prefix, "mixed"), seedScopeLibrary(t, pool, prefix, "mixed")
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })

	listed := []string{"closed", "d", "a", "series", "c", "b", "e", "f", "g", "episode"}
	for _, id := range listed[:9] {
		kind, in := "movie", library
		switch id {
		case "closed":
			in = closed
		case "series":
			kind = "series"
		}
		exec(`INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'matched')`, prefix+id, kind)
		exec(scopeMembershipSQL, prefix+id, in)
	}
	seedScopeEpisodes(t, pool, prefix+"series", library, 1, prefix+"episode")

	// Favorites list the last one added first.
	profileID := prefix + "profile"
	newestLast := slices.Clone(listed)
	slices.Reverse(newestLast)
	provider := seedFavorites(t, pool, userID, profileID, prefix, newestLast...)
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	unwatched, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{
		CreatorProfileID: profileID, Name: "Unwatched", CollectionType: "manual",
		DisplayQueryDefinition: `{"match":"all","groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":false}]}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range listed[:9] {
		if err := store.AddCollectionItem(ctx, unwatched.ID, prefix+id, i); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed) VALUES ($1, $2, $3, TRUE)`, userID, profileID, prefix+"d")

	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = provider
	access := catalog.AccessFilter{UserID: userID, ProfileID: profileID, AllowedLibraryIDs: []int{library}}
	for _, tc := range []struct {
		kind         SectionType
		config, want string
		total        int
	}{
		{SectionFavorites, `{}`, "d", 8},
		{SectionFavorites, `{"filter_type":"series"}`, "series", 1},
		{SectionFavorites, `{"sort":"title","order":"asc"}`, "a", 8},
		{SectionFavorites, `{"media_scope":"episode"}`, "episode", 1},
		{SectionCollection, fmt.Sprintf(`{"user_collection_id":%q}`, unwatched.ID), "a", 7},
	} {
		row, err := fetcher.FetchOne(ctx, ResolvedSection{SectionType: tc.kind, ItemLimit: 1, Config: []byte(tc.config)}, nil, nil, userID, profileID, access)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.kind, tc.config, err)
		}
		if got := contentIDs(row.Items); !slices.Equal(got, []string{prefix + tc.want}) || row.TotalCount != tc.total {
			t.Errorf("%s %s: row = %v of %d, want %s of %d", tc.kind, tc.config, got, row.TotalCount, tc.want, tc.total)
		}
	}
}
