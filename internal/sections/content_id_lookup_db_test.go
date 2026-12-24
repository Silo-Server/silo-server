package sections

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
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
// reads them. It must still leave out titles the viewer cannot open, from the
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

	// Added to the lists in this order and to the catalog in reverse.
	titles := []string{"closed", "tagged", "d", "a", "series", "c", "b"}
	for i := range 11 {
		titles = append(titles, fmt.Sprintf("other-%02d", i))
	}
	for _, id := range slices.Backward(titles) {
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
	exec(`UPDATE media_items SET custom_tags = '{hidden}' WHERE content_id = $1`, prefix+"tagged")
	seedScopeEpisodes(t, pool, prefix+"series", library, 1, prefix+"episode")

	// Favorites list the last one added first.
	profileID := prefix + "profile"
	oldestFirst := append(slices.Clone(titles), "episode")
	slices.Reverse(oldestFirst)
	provider := seedFavorites(t, pool, userID, profileID, prefix, oldestFirst...)
	store, err := provider.ForUser(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	collection := func(displayQuery string) string {
		created, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{
			CreatorProfileID: profileID, Name: "Manual", CollectionType: "manual", DisplayQueryDefinition: displayQuery,
		})
		if err != nil {
			t.Fatal(err)
		}
		for i, id := range titles {
			if err := store.AddCollectionItem(ctx, created.ID, prefix+id, i); err != nil {
				t.Fatal(err)
			}
		}
		return fmt.Sprintf(`{"user_collection_id":%q}`, created.ID)
	}
	manual := collection("")
	unwatched := collection(`{"match":"all","groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":false}]}]}`)
	exec(`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, completed) VALUES ($1, $2, $3, TRUE)`, userID, profileID, prefix+"d")

	fetcher := NewFetcher(pool)
	fetcher.StoreProvider = provider
	viewer := catalog.AccessFilter{UserID: userID, ProfileID: profileID, AllowedLibraryIDs: []int{library}}
	viewer.ExcludedTags = []string{"hidden"}
	for _, tc := range []struct {
		kind   SectionType
		config string
		want   []string
		total  int
	}{
		{SectionFavorites, `{}`, []string{"d", "a"}, 16},
		{SectionFavorites, `{"filter_type":"series"}`, []string{"series"}, 1},
		{SectionFavorites, `{"sort":"title","order":"asc"}`, []string{"a", "b"}, 16},
		{SectionFavorites, `{"media_scope":"episode"}`, []string{"episode"}, 1},
		{SectionCollection, manual, []string{"d", "a"}, 16},
		{SectionCollection, unwatched, []string{"a", "series"}, 15},
	} {
		row, err := fetcher.FetchOne(ctx, ResolvedSection{SectionType: tc.kind, ItemLimit: 2, Config: []byte(tc.config)}, nil, nil, userID, profileID, viewer)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.kind, tc.config, err)
		}
		got := contentIDs(row.Items)
		for i := range got {
			got[i] = strings.TrimPrefix(got[i], prefix)
		}
		if !slices.Equal(got, tc.want) || row.TotalCount != tc.total {
			t.Errorf("%s %s: row = %v of %d, want %v of %d", tc.kind, tc.config, got, row.TotalCount, tc.want, tc.total)
		}
	}
}
