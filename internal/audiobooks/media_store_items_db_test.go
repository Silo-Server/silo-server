package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// absItemsFixture is four audiobooks in one library: alpha and bravo in one
// series spelled two ways, one author on delta, a narrator on bravo, progress
// for profiles "a" and "b" on one account, two files on alpha, one on bravo,
// a missing one on delta, a publisher and an open feed on charlie, and a cover
// on alpha.
type absItemsFixture struct {
	store                        *ABSMediaStore
	folderID                     int
	uid                          string
	alpha, bravo, charlie, delta string
	series, narrator, publisher  string
	authorID                     int64
	suffix                       int64
	now                          time.Time
}

func seedABSItemsFixture(t *testing.T) absItemsFixture {
	t.Helper()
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

	suffix := time.Now().UnixNano()
	name := fmt.Sprintf("abs-items-%d", suffix)
	id := func(s string) string { return fmt.Sprintf("%s-%s", name, s) }
	alpha, bravo, charlie, delta := id("alpha"), id("bravo"), id("charlie"), id("delta")
	books := []string{alpha, bravo, charlie, delta}
	series := fmt.Sprintf("Zq Saga %d", suffix)
	authorID := suffix % 1_000_000_000_000
	narrator := fmt.Sprintf("Noor Reader %d", suffix)
	publisher := fmt.Sprintf("Pub House %d", suffix)

	var folderID, userID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('books', $1, true) RETURNING id`, name).Scan(&folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, name).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = ANY($1)`, books)
		_, _ = pool.Exec(ctx, `DELETE FROM people WHERE id IN ($1::bigint, $1::bigint + 1)`, authorID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
	})
	now := time.Now()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		// Titles sort alpha < bravo < charlie < delta; the added dates run the
		// other way, so the addedAt sort is distinguishable from title order.
		{`INSERT INTO media_items (content_id, type, title, status, genres, year, original_language, studios, poster_path) VALUES
			($1, 'audiobook', 'Alpha', 'local', '{Fantasy}', 2001, 'fr', '{}', 'covers/alpha.webp'),
			($2, 'audiobook', 'Bravo', 'local', '{Mystery}', 1999, '', '{}', ''),
			($3, 'audiobook', 'Charlie', 'local', '{Fantasy,Mystery}', 2010, '', ARRAY[$5], ''),
			($4, 'audiobook', 'Delta', 'local', '{}', 0, '', '{}', '')`, []any{alpha, bravo, charlie, delta, publisher}},
		{`INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at)
			SELECT b, $2, $3::timestamptz - (ord * interval '1 hour') FROM unnest($1::text[]) WITH ORDINALITY AS t(b, ord)`, []any{books, folderID, now}},
		{`INSERT INTO people (id, name) VALUES ($1, $2)`, []any{authorID, fmt.Sprintf("Quillon Vexbury %d", suffix)}},
		{`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $1, 7)`, []any{authorID, delta}},
		{`INSERT INTO people (id, name) VALUES ($1::bigint + 1, $2)`, []any{authorID, narrator}},
		{`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1::bigint + 1, $2, $1::bigint + 1, 8)`, []any{authorID, bravo}},
		// Alpha has two files, bravo one; delta's only file is missing.
		{`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, duration, missing_since) VALUES
			($1, $4, $5 || '/alpha-1.mp3', 100, 60, NULL),
			($1, $4, $5 || '/alpha-2.mp3', 200, 60, NULL),
			($2, $4, $5 || '/bravo.m4b', 500, 30, NULL),
			($3, $4, $5 || '/delta.mp3', 900, 90, now())`, []any{alpha, bravo, delta, folderID, name}},
		{`INSERT INTO abs_rss_feeds (id, user_id, entity_type, entity_id, library_item_id, slug) VALUES ($1, $2, 'libraryItem', $3, $3, $1)`, []any{name, userID, charlie}},
		// One series spelled two ways.
		{`INSERT INTO audiobook_series (content_id, series_name, series_index) VALUES ($1, $3, 2), ($2, lower($3), 1)`, []any{alpha, bravo, series}},
		// Profile "a" is listening to alpha and finished bravo; profile "b"
		// on the same account is listening to charlie.
		{`INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES
			($1, 'a', $2, 60, 3600, false, now()),
			($1, 'a', $3, 0, 3600, true, now() - interval '1 hour'),
			($1, 'b', $4, 60, 3600, false, now())`, []any{userID, alpha, bravo, charlie}},
	} {
		if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	return absItemsFixture{
		store: &ABSMediaStore{Items: catalog.NewItemRepository(pool), Pool: pool}, folderID: folderID, uid: strconv.Itoa(userID),
		alpha: alpha, bravo: bravo, charlie: charlie, delta: delta, series: series, narrator: narrator, publisher: publisher,
		authorID: authorID, suffix: suffix, now: now,
	}
}

// TestABSSeriesIdentityAndContinueListeningDB covers a series spelled two
// ways being one series in the list, detail, and search, visible only through
// books the viewer may see, and Continue Listening reading only the viewer's
// profile.
func TestABSSeriesIdentityAndContinueListeningDB(t *testing.T) {
	f := seedABSItemsFixture(t)
	ctx := t.Context()
	store, folderID, uid, series := f.store, f.folderID, f.uid, f.series
	alpha, bravo := f.alpha, f.bravo
	all := catalog.AccessFilter{}

	continueListening := func(profileID string) ([]string, int, error) {
		q := abs.ItemsQuery{
			Filter: abs.Filter{Kind: abs.FilterProgress, Value: abs.ProgressInProgress}, Sort: abs.SortProgress, Desc: true,
			UserID: uid, ProfileID: profileID, SkipHiddenProgress: true,
		}
		items, total, err := store.ListAudiobooks(ctx, int64(folderID), 10, 0, all, q)
		return contentIDsOf(items), total, err
	}
	if got, total, err := continueListening("a"); err != nil || total != 1 || !slices.Equal(got, []string{alpha}) {
		t.Errorf("continue listening for profile a = %v (total %d, err %v), want only its own book", got, total, err)
	}
	// An empty profile ID reads the account's profile-less rows, not every
	// profile's.
	if got, _, err := continueListening(""); err != nil || len(got) != 0 {
		t.Errorf("continue listening without a profile = %v (err %v), want none", got, err)
	}
	// A book hidden from Continue Listening leaves the shelf but still
	// matches the in-progress filter.
	if _, err := store.Pool.Exec(ctx, `UPDATE user_watch_progress SET hide_from_continue = true WHERE media_item_id = $1`, alpha); err != nil {
		t.Fatal(err)
	}
	if got, total, err := continueListening("a"); err != nil || total != 0 || len(got) != 0 {
		t.Errorf("continue listening with its book hidden = %v (total %d, err %v), want none", got, total, err)
	}
	if got := filterIDs(t, store, folderID, uid, abs.Filter{Kind: abs.FilterProgress, Value: abs.ProgressInProgress}); !slices.Equal(got, []string{alpha}) {
		t.Errorf("in-progress filter with the book hidden = %v, want it still listed", got)
	}

	got, err := store.GetSeriesByName(ctx, abs.SeriesID(series), all)
	if err != nil || got.ID != abs.SeriesID(series) || !slices.Equal(contentIDsOf(got.Books), []string{bravo, alpha}) {
		t.Errorf("series detail = %+v (err %v), want both spellings in sequence order", got, err)
	}
	listed, _, err := store.ListLibrarySeries(ctx, int64(folderID), 0, 0, all)
	if err != nil || len(listed) != 1 || listed[0].ID != abs.SeriesID(series) || listed[0].NumBooks != 2 {
		t.Errorf("series list = %+v (err %v), want one series of two books", listed, err)
	}
	hidden := catalog.AccessFilter{AllowedLibraryIDs: []int{-1}}
	if _, err := store.GetSeriesByName(ctx, series, hidden); !errors.Is(err, abs.ErrNotFound) {
		t.Errorf("series detail outside the viewer's libraries: err = %v, want ErrNotFound", err)
	}

	foundSeries, err := store.SearchLibrarySeries(ctx, int64(folderID), fmt.Sprintf("saga %d", f.suffix), 5, all)
	if err != nil || len(foundSeries) != 1 || foundSeries[0].NumBooks != 2 {
		t.Errorf("series search = %+v (err %v), want the series once", foundSeries, err)
	}
	foundAuthors, err := store.SearchLibraryAuthors(ctx, int64(folderID), "vexbury", 5, all)
	if err != nil || len(foundAuthors) != 1 || foundAuthors[0].ID != strconv.FormatInt(f.authorID, 10) {
		t.Errorf("author search = %+v (err %v), want the author", foundAuthors, err)
	}
	if found, err := store.SearchLibraryAuthors(ctx, int64(folderID), "vexbury", 5, hidden); err != nil || len(found) != 0 {
		t.Errorf("author search outside the viewer's libraries = %+v (err %v), want none", found, err)
	}
}

// filterIDs lists the fixture library's books matching filter for profile "a".
func filterIDs(t *testing.T, store *ABSMediaStore, folderID int, uid string, filter abs.Filter) []string {
	t.Helper()
	items, _, err := store.ListAudiobooks(t.Context(), int64(folderID), 0, 0, catalog.AccessFilter{}, abs.ItemsQuery{Filter: filter, UserID: uid, ProfileID: "a"})
	if err != nil {
		t.Fatalf("ListAudiobooks(%+v): %v", filter, err)
	}
	return contentIDsOf(items)
}

func contentIDsOf(items []*models.MediaItem) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.ContentID)
	}
	return out
}

// Audiobookshelf clients see a books library only while it holds audiobooks.
func TestListAudiobookLibrariesByFormatDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var ids []int
	for _, library := range []struct{ kind, formats string }{
		{"books", "{audiobook,ebook}"}, {"books", "{audiobook}"}, {"books", "{ebook}"}, {"movies", "{audiobook,ebook}"},
	} {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, book_formats, name, enabled) VALUES ($1, $2::text[], 'ABS formats', true) RETURNING id`,
			library.kind, library.formats).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, ids) })
	libraries, err := (&ABSMediaStore{Pool: pool}).ListAudiobookLibraries(ctx, catalog.AccessFilter{AllowedLibraryIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, library := range libraries {
		got = append(got, int(library.ID))
	}
	if !slices.Equal(got, ids[:2]) {
		t.Fatalf("Audiobookshelf libraries %v, want %v", got, ids[:2])
	}
}
