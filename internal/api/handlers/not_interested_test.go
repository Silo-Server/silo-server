package handlers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// markItemRepo answers the items it holds; anything else is not found.
type markItemRepo struct {
	items map[string]*models.MediaItem
}

func (r markItemRepo) GetByID(_ context.Context, id string) (*models.MediaItem, error) {
	if item, ok := r.items[id]; ok {
		return item, nil
	}
	return nil, catalog.ErrItemNotFound
}

func (r markItemRepo) GetByIDs(_ context.Context, ids []string) ([]*models.MediaItem, error) {
	var out []*models.MediaItem
	for _, id := range ids {
		if item, ok := r.items[id]; ok {
			out = append(out, item)
		}
	}
	return out, nil
}

func (r markItemRepo) ListSeriesIDs(_ context.Context, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if item, ok := r.items[id]; ok && item.Type == "series" {
			out = append(out, id)
		}
	}
	return out, nil
}

func (r markItemRepo) EnsureAccessible(_ context.Context, id string, _ catalog.AccessFilter) error {
	if _, ok := r.items[id]; ok {
		return nil
	}
	return catalog.ErrItemNotFound
}

func (r markItemRepo) EnsureAccessibleIDs(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = r.EnsureAccessible(ctx, id, filter) == nil
	}
	return out, nil
}

// Favorites and the watchlist can hold episodes, and an episode gets a card
// when its series is visible. The list pages keep such entries by the same
// rule, against the real catalog and with both user stores (SQLite reads
// and checks in batches, PostgreSQL filters in one query): under a TV-only
// restriction the episode and its series are answered and the movie is
// skipped, and under a movies-only restriction only the movie is.
func TestPersonalListPagesKeepVisibleEpisodesDB(t *testing.T) {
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

	prefix := fmt.Sprintf("list-episodes-%d", time.Now().UnixNano())
	series, episode, movie := prefix+"-series", prefix+"-s1e1", prefix+"-movie"
	tv, movies := seedListEpisodeCatalog(t, pool, series, episode, movie)
	// Newest first, on Favorites and the watchlist of both user stores.
	sqliteStore, pgUser, pgStore := seedListEntries(t, pool, prefix, []string{episode, movie, series})

	for _, backend := range []struct {
		name   string
		userID int
		store  userstore.UserStore
	}{
		{"sqlite", 1, sqliteStore},
		{"postgres", pgUser, pgStore},
	} {
		h := NewPersonalDataHandler(testUserStoreProvider{store: backend.store}, catalog.NewItemRepository(pool))
		h.SetEpisodeRepo(catalog.NewEpisodeRepository(pool))
		for _, tc := range []struct {
			name    string
			allowed []int
			want    string
		}{
			{"TV only", []int{tv}, episode + "," + series},
			{"movies only", []int{movies}, movie},
		} {
			viewer := PersonalListViewer{UserID: backend.userID, ProfileID: "p1", Access: catalog.AccessFilter{UserID: backend.userID, ProfileID: "p1", AllowedLibraryIDs: tc.allowed}}
			favorites, favCards, err := h.ListFavoritesPage(ctx, viewer, nil, 10)
			if err != nil {
				t.Fatalf("%s %s favorites: %v", backend.name, tc.name, err)
			}
			watchlist, watchCards, err := h.ListWatchlistPage(ctx, viewer, nil, 10)
			if err != nil {
				t.Fatalf("%s %s watchlist: %v", backend.name, tc.name, err)
			}
			var favIDs, watchIDs []string
			for _, e := range favorites {
				favIDs = append(favIDs, e.MediaItemID)
			}
			for _, e := range watchlist {
				watchIDs = append(watchIDs, e.MediaItemID)
			}
			if strings.Join(favIDs, ",") != tc.want || len(favCards) != len(favorites) {
				t.Errorf("%s %s favorites: entries %v, %d cards; want %s", backend.name, tc.name, favIDs, len(favCards), tc.want)
			}
			if strings.Join(watchIDs, ",") != tc.want || len(watchCards) != len(watchlist) {
				t.Errorf("%s %s watchlist: entries %v, %d cards; want %s", backend.name, tc.name, watchIDs, len(watchCards), tc.want)
			}
			// An episode card names its series and its numbers, so a client
			// can label it "Series · S2:E3" rather than the bare "Pilot".
			for list, cards := range map[string][]CollectionItemView{"favorites": favCards, "watchlist": watchCards} {
				for _, c := range cards {
					if c.ContentID != episode {
						continue
					}
					if got := episodeCardContextOf(c); got != (series + " Series S2E3") {
						t.Errorf("%s %s %s episode card context = %q, want %q", backend.name, tc.name, list, got, series+" Series S2E3")
					}
				}
			}
		}
	}

	// Once an admin clears the episode's title, its card is titled "Episode 3",
	// as the catalog's own episode reads title it, not "".
	if _, err := pool.Exec(ctx, `UPDATE episodes SET title = '' WHERE content_id = $1`, episode); err != nil {
		t.Fatalf("clear episode title: %v", err)
	}
	h := NewPersonalDataHandler(testUserStoreProvider{store: pgStore}, catalog.NewItemRepository(pool))
	h.SetEpisodeRepo(catalog.NewEpisodeRepository(pool))
	viewer := PersonalListViewer{UserID: pgUser, ProfileID: "p1", Access: catalog.AccessFilter{UserID: pgUser, ProfileID: "p1", AllowedLibraryIDs: []int{tv}}}
	_, favCards, favErr := h.ListFavoritesPage(ctx, viewer, nil, 10)
	_, watchCards, watchErr := h.ListWatchlistPage(ctx, viewer, nil, 10)
	if favErr != nil || watchErr != nil {
		t.Fatalf("untitled episode lists: favorites %v, watchlist %v", favErr, watchErr)
	}
	for list, cards := range map[string][]CollectionItemView{"favorites": favCards, "watchlist": watchCards} {
		title := "no card"
		for _, c := range cards {
			if c.ContentID == episode {
				title = c.Title
			}
		}
		if title != "Episode 3" {
			t.Errorf("%s untitled episode card title = %q, want %q", list, title, "Episode 3")
		}
	}
}

// episodeCardContextOf renders the series and numbers an episode card
// carries, "<series id> <series title> S<season>E<episode>".
func episodeCardContextOf(c CollectionItemView) string {
	num := func(n *int) string {
		if n == nil {
			return "?"
		}
		return strconv.Itoa(*n)
	}
	return c.SeriesID + " " + c.SeriesTitle + " S" + num(c.SeasonNumber) + "E" + num(c.EpisodeNumber)
}

// Cards for a list's episodes check their series' access in one statement,
// however many episodes there are, and an episode of a series the viewer
// cannot open still gets no card.
func TestEpisodeCardsCheckSeriesAccessOnceDB(t *testing.T) {
	setup, traced, counter := newCountedPools(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("card-access-%d", time.Now().UnixNano())
	series, episode, movie := prefix+"-series", prefix+"-s2e3", prefix+"-movie"
	hidden, hiddenEpisode := prefix+"-hidden", prefix+"-hidden-e1"
	tv, movies := seedListEpisodeCatalog(t, setup, series, episode, movie)
	t.Cleanup(func() {
		_, _ = setup.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})
	second := prefix + "-s2e4"
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Hidden')`, []any{hidden}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, []any{hidden, movies}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 2, 4, ''), ($3, $4, 1, 1, '')`, []any{second, series, hiddenEpisode, hidden}},
	} {
		if _, err := setup.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	h := NewPersonalDataHandler(nil, catalog.NewItemRepository(traced))
	h.SetEpisodeRepo(catalog.NewEpisodeRepository(traced))
	viewer := PersonalListViewer{Access: catalog.AccessFilter{AllowedLibraryIDs: []int{tv}}}
	statements := func(ids, want []string) int {
		t.Helper()
		counter.reset()
		cards, err := h.ResolveCards(ctx, viewer, ids)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, card := range cards {
			got = append(got, card.ContentID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("cards of %v = %v, want %v", ids, got, want)
		}
		return counter.reset()
	}
	one := statements([]string{episode}, []string{episode})
	three := statements([]string{episode, hiddenEpisode, second}, []string{episode, second})
	if one != three {
		t.Errorf("three episodes took %d statements, one took %d; want the same", three, one)
	}
}

// An item the file removal grace holds is in no library. An unrestricted
// viewer's Favorites, watchlist and not-interested pages leave it out, and an
// episode whose series is held, with both user stores: only the movie that is
// still in its library is answered.
func TestPersonalListPagesLeaveOutHeldItemsDB(t *testing.T) {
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

	prefix := fmt.Sprintf("list-held-%d", time.Now().UnixNano())
	series, episode, movie, book := prefix+"-series", prefix+"-s1e1", prefix+"-movie", prefix+"-book"
	seedListEpisodeCatalog(t, pool, series, episode, movie)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, book) })
	for _, q := range []struct {
		sql  string
		args []any
	}{
		// A held ebook and a held series: rows kept, memberships gone.
		{`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'ebook', 'Book')`, []any{book}},
		{`DELETE FROM media_item_libraries WHERE content_id = $1`, []any{series}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed held items: %v", err)
		}
	}
	sqliteStore, pgUser, pgStore := seedListEntries(t, pool, prefix, []string{book, episode, movie, series})

	for _, backend := range []struct {
		name   string
		userID int
		store  userstore.UserStore
	}{
		{"sqlite", 1, sqliteStore},
		{"postgres", pgUser, pgStore},
	} {
		h := NewPersonalDataHandler(testUserStoreProvider{store: backend.store}, catalog.NewItemRepository(pool))
		h.SetEpisodeRepo(catalog.NewEpisodeRepository(pool))
		viewer := PersonalListViewer{UserID: backend.userID, ProfileID: "p1", Access: catalog.AccessFilter{UserID: backend.userID, ProfileID: "p1"}}
		check := func(list string, ids []string, cards int, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s %s: %v", backend.name, list, err)
			}
			if strings.Join(ids, ",") != movie || cards != 1 {
				t.Errorf("%s %s: entries %v, %d cards; want only %s", backend.name, list, ids, cards, movie)
			}
		}
		favorites, favCards, err := h.ListFavoritesPage(ctx, viewer, nil, 10)
		var ids []string
		for _, e := range favorites {
			ids = append(ids, e.MediaItemID)
		}
		check("favorites", ids, len(favCards), err)
		watchlist, watchCards, err := h.ListWatchlistPage(ctx, viewer, nil, 10)
		ids = nil
		for _, e := range watchlist {
			ids = append(ids, e.MediaItemID)
		}
		check("watchlist", ids, len(watchCards), err)
		marks, markCards, err := h.ListNotInterestedPage(ctx, viewer, nil, 10)
		ids = nil
		for _, e := range marks {
			ids = append(ids, e.MediaItemID)
		}
		check("not interested", ids, len(markCards), err)
	}
}

// seedListEpisodeCatalog adds a TV library holding a series with one
// episode, and a movie library holding a movie, and answers the two library
// IDs.
func seedListEpisodeCatalog(t *testing.T, pool *pgxpool.Pool, series, episode, movie string) (tv, movies int) {
	t.Helper()
	ctx := context.Background()
	for _, lib := range []struct {
		kind string
		id   *int
	}{{"series", &tv}, {"movies", &movies}} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`, lib.kind, series+"-"+lib.kind).Scan(lib.id); err != nil {
			t.Fatalf("seed %s folder: %v", lib.kind, err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM episodes WHERE content_id = $1`, episode)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{series, movie})
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{tv, movies})
	})
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Series'), ($2, 'movie', 'Movie')`, []any{series, movie}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2), ($3, $4)`, []any{series, tv, movie, movies}},
		{`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 2, 3, 'Pilot')`, []any{episode, series}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed catalog: %v", err)
		}
	}
	return tv, movies
}

// seedListEntries puts the items, newest first, on profile p1's Favorites,
// watchlist and not-interested list in a SQLite user store and in the
// PostgreSQL user store of a new account, and answers both stores and that
// account's ID.
func seedListEntries(t *testing.T, pool *pgxpool.Pool, username string, ids []string) (sqliteStore userstore.UserStore, pgUser int, pgStore userstore.UserStore) {
	t.Helper()
	ctx := context.Background()
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	db, err := userdb.NewUserDB(filepath.Join(t.TempDir(), "user.db"), 1)
	if err != nil {
		t.Fatalf("open user database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, table := range []string{"favorites", "watchlist", "not_interested"} {
		for i, id := range ids {
			if _, err := db.DB.Exec(`INSERT INTO `+table+` (profile_id, media_item_id, added_at) VALUES ('p1', ?, ?)`,
				id, start.Add(-time.Duration(i)*time.Minute).Format(time.RFC3339)); err != nil {
				t.Fatalf("seed %s: %v", table, err)
			}
		}
	}

	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, username).Scan(&pgUser); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, pgUser) })
	for _, table := range []string{"user_favorites", "user_watchlist", "user_not_interested"} {
		for i, id := range ids {
			if _, err := pool.Exec(ctx, `INSERT INTO `+table+` (user_id, profile_id, media_item_id, added_at) VALUES ($1, 'p1', $2, $3)`,
				pgUser, id, start.Add(-time.Duration(i)*time.Minute)); err != nil {
				t.Fatalf("seed %s: %v", table, err)
			}
		}
	}
	pgStore, err = pgstore.NewPostgresProvider(pool).ForUser(ctx, pgUser)
	if err != nil {
		t.Fatalf("open postgres user store: %v", err)
	}
	return userdb.NewSQLiteUserStore(db.DB), pgUser, pgStore
}
