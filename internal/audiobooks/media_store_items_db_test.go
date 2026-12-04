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
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('audiobooks', $1, true) RETURNING id`, name).Scan(&folderID); err != nil {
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

// TestABSLibraryItemsFiltersAndSortDB covers the ABS library items query:
// every filter group returns the books ABS would, progress filters read only
// the viewer's profile, and sorts order the page with ABS null placement.
func TestABSLibraryItemsFiltersAndSortDB(t *testing.T) {
	f := seedABSItemsFixture(t)
	ctx := t.Context()
	store, folderID, uid, series := f.store, f.folderID, f.uid, f.series
	alpha, bravo, charlie, delta := f.alpha, f.bravo, f.charlie, f.delta
	all := catalog.AccessFilter{}
	books := []string{alpha, bravo, charlie, delta}
	list := func(q abs.ItemsQuery) []string {
		t.Helper()
		q.UserID, q.ProfileID = uid, "a"
		items, total, err := store.ListAudiobooks(ctx, int64(folderID), 0, 0, all, q)
		if err != nil {
			t.Fatalf("ListAudiobooks(%+v): %v", q, err)
		}
		got := contentIDsOf(items)
		if total != len(got) {
			t.Errorf("ListAudiobooks(%+v) total = %d, want %d", q, total, len(got))
		}
		return got
	}
	filter := func(kind abs.FilterKind, value string) abs.ItemsQuery {
		return abs.ItemsQuery{Filter: abs.Filter{Kind: kind, Value: value}}
	}

	for _, tc := range []struct {
		name string
		q    abs.ItemsQuery
		want []string
	}{
		{"no filter", abs.ItemsQuery{}, books},
		{"genre", filter(abs.FilterGenres, "Fantasy"), []string{alpha, charlie}},
		{"language", filter(abs.FilterLanguages, "fr"), []string{alpha}},
		{"publisher", filter(abs.FilterPublishers, f.publisher), []string{charlie}},
		{"decade", filter(abs.FilterPublishedDecades, "2000"), []string{alpha}},
		{"narrator", filter(abs.FilterNarrators, f.narrator), []string{bravo}},
		{"author", filter(abs.FilterAuthors, strconv.FormatInt(f.authorID, 10)), []string{delta}},
		{"tags match nothing", filter(abs.FilterTags, "Fantasy"), nil},
		{"in progress", filter(abs.FilterProgress, abs.ProgressInProgress), []string{alpha}},
		{"finished", filter(abs.FilterProgress, abs.ProgressFinished), []string{bravo}},
		{"not finished", filter(abs.FilterProgress, abs.ProgressNotFinished), []string{alpha, charlie, delta}},
		{"not started", filter(abs.FilterProgress, abs.ProgressNotStarted), []string{charlie, delta}},
		{"unknown progress value", filter(abs.FilterProgress, "someday"), books},
		{"series by ID in sequence order", filter(abs.FilterSeries, abs.SeriesID(series)), []string{bravo, alpha}},
		{"no series", filter(abs.FilterSeries, abs.SentinelNoSeries), []string{charlie, delta}},
		{"missing authors", filter(abs.FilterMissing, "authors"), []string{alpha, bravo, charlie}},
		{"missing narrators", filter(abs.FilterMissing, "narrators"), []string{alpha, charlie, delta}},
		{"missing cover", filter(abs.FilterMissing, "cover"), []string{bravo, charlie, delta}},
		{"missing published year", filter(abs.FilterMissing, "publishedYear"), []string{delta}},
		{"missing publisher", filter(abs.FilterMissing, "publisher"), []string{alpha, bravo, delta}},
		{"missing genres", filter(abs.FilterMissing, "genres"), []string{delta}},
		{"missing series", filter(abs.FilterMissing, "series"), []string{charlie, delta}},
		{"missing asin", filter(abs.FilterMissing, "asin"), books},
		{"single track", filter(abs.FilterTracks, "single"), []string{bravo}},
		{"multi track", filter(abs.FilterTracks, "multi"), []string{alpha}},
		{"issues", abs.ItemsQuery{Filter: abs.Filter{Kind: abs.FilterIssues}}, []string{charlie, delta}},
		{"open feed", abs.ItemsQuery{Filter: abs.Filter{Kind: abs.FilterFeedOpen}}, []string{charlie}},
		{"recently added", abs.ItemsQuery{Filter: abs.Filter{Kind: abs.FilterRecent}}, books},
		{"explicit", abs.ItemsQuery{Filter: abs.Filter{Kind: abs.FilterExplicit}}, nil},
		{"ebook", filter(abs.FilterEbooks, "ebook"), nil},
		{"unknown group", abs.ItemsQuery{Filter: abs.Filter{Kind: "something-else"}}, books},
		{"title desc", abs.ItemsQuery{Sort: abs.SortTitle, Desc: true}, []string{delta, charlie, bravo, alpha}},
		{"added desc", abs.ItemsQuery{Sort: abs.SortAddedAt, Desc: true}, []string{alpha, bravo, charlie, delta}},
		{"added asc", abs.ItemsQuery{Sort: abs.SortAddedAt}, []string{delta, charlie, bravo, alpha}},
		{"published year puts none first", abs.ItemsQuery{Sort: abs.SortPublishedYear}, []string{delta, bravo, alpha, charlie}},
		{"published year desc puts none last", abs.ItemsQuery{Sort: abs.SortPublishedYear, Desc: true}, []string{charlie, alpha, bravo, delta}},
		{"sequence in series", abs.ItemsQuery{Filter: abs.Filter{Kind: abs.FilterSeries, Value: series}, Sort: abs.SortSequence}, []string{bravo, alpha}},
		{"progress", abs.ItemsQuery{Sort: abs.SortProgress, Desc: true}, []string{alpha, bravo, charlie, delta}},
		{"author name", abs.ItemsQuery{Sort: abs.SortAuthorNameLF}, []string{alpha, bravo, charlie, delta}},
		{"author name desc", abs.ItemsQuery{Sort: abs.SortAuthorName, Desc: true}, []string{delta, charlie, bravo, alpha}},
		{"size counts active files", abs.ItemsQuery{Sort: abs.SortSize, Desc: true}, []string{bravo, alpha, charlie, delta}},
		{"duration", abs.ItemsQuery{Sort: abs.SortDuration, Desc: true}, []string{alpha, bravo, charlie, delta}},
	} {
		if got := list(tc.q); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// birthtimeMs and mtimeMs sort by a book's oldest and newest file
	// modification time, the times its items report: alpha's first file is
	// older than bravo's, its second newer. Charlie and delta have no files,
	// so no time, and come first ascending.
	day := func(n int) time.Time { return time.Date(2020, 1, n, 0, 0, 0, 0, time.UTC) }
	for _, set := range []struct {
		id          string
		first, rest time.Time
	}{{alpha, day(1), day(3)}, {bravo, day(2), day(2)}} {
		if _, err := store.Pool.Exec(ctx, `UPDATE media_files SET file_modified_at =
			CASE WHEN id = (SELECT MIN(id) FROM media_files WHERE content_id = $1) THEN $2::timestamptz ELSE $3::timestamptz END
			WHERE content_id = $1`, set.id, set.first, set.rest); err != nil {
			t.Fatal(err)
		}
	}
	if got := list(abs.ItemsQuery{Sort: abs.SortBirthtime}); !slices.Equal(got[2:], []string{alpha, bravo}) {
		t.Errorf("birthtime order = %v, want alpha then bravo, by oldest file", got)
	}
	if got := list(abs.ItemsQuery{Sort: abs.SortMtime}); !slices.Equal(got[2:], []string{bravo, alpha}) {
		t.Errorf("mtime order = %v, want bravo then alpha, by newest file", got)
	}

	// A title sort keeps a leading article (Silo reports sortingIgnorePrefix
	// false): "The Echo" sorts under T, after Delta.
	if _, err := store.Pool.Exec(ctx, `UPDATE media_items SET title = 'The Echo', sort_title = 'Echo, The' WHERE content_id = $1`, alpha); err != nil {
		t.Fatal(err)
	}
	if got := list(abs.ItemsQuery{Sort: abs.SortTitle}); !slices.Equal(got, []string{bravo, charlie, delta, alpha}) {
		t.Errorf("title order with a leading article = %v, want The Echo last", got)
	}

	// Without a route library, a copy in a library the viewer cannot see does
	// not decide where a book sorts. Alpha joined a hidden library long ago.
	var hiddenFolder int
	if err := store.Pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('audiobooks', $1, true) RETURNING id`, alpha).Scan(&hiddenFolder); err != nil {
		t.Fatalf("seed hidden folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = store.Pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, hiddenFolder)
	})
	if _, err := store.Pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) VALUES ($1, $2, now() - interval '10 years')`, alpha, hiddenFolder); err != nil {
		t.Fatalf("seed hidden membership: %v", err)
	}
	visible := catalog.AccessFilter{AllowedLibraryIDs: []int{folderID}}
	oldest, _, err := store.ListAudiobooks(ctx, 0, 0, 0, visible, abs.ItemsQuery{Sort: abs.SortAddedAt})
	if got := contentIDsOf(oldest); err != nil || !slices.Equal(got, []string{delta, charlie, bravo, alpha}) {
		t.Errorf("added order across the viewer's libraries = %v (err %v), want delta first and alpha by its visible date", got, err)
	}

	page, _, err := store.ListAudiobooks(ctx, int64(folderID), 1, 0, all, abs.ItemsQuery{Sort: abs.SortAddedAt, Desc: true})
	if err != nil || len(page) != 1 || page[0].AddedAt == nil || !page[0].AddedAt.Equal(f.now.Add(-time.Hour).Truncate(time.Microsecond)) {
		t.Errorf("newest book added date = %+v (err %v), want %v", page, err, f.now.Add(-time.Hour))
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
