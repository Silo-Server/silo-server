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
)

// seedSoloSeries adds a single-book series on charlie and a narrator on
// alpha to the items fixture, and returns the series ID.
func seedSoloSeries(t *testing.T, f absItemsFixture) string {
	t.Helper()
	solo := fmt.Sprintf("Zq Solo %d", f.suffix)
	// authorID+1 is the fixture's own narrator.
	narratorID := f.authorID + 2
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO audiobook_series (content_id, series_name, series_index) VALUES ($1, $2, NULL)`, []any{f.charlie, solo}},
		{`INSERT INTO people (id, name) VALUES ($1, $2)`, []any{narratorID, fmt.Sprintf("Noor Reedly %d", f.suffix)}},
		{`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $1, 8)`, []any{narratorID, f.alpha}},
	} {
		if _, err := f.store.Pool.Exec(t.Context(), stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = f.store.Pool.Exec(context.Background(), `DELETE FROM people WHERE id = $1`, narratorID) })
	return abs.SeriesID(solo)
}

// TestABSSeriesListDB covers the Audiobookshelf series list query:
// single-book series are listed, a filter keeps or drops a whole series
// (progress by any or every book, as there), and a request without a limit
// only counts.
func TestABSSeriesListDB(t *testing.T) {
	f := seedABSItemsFixture(t)
	ctx := t.Context()
	store, folderID, uid := f.store, f.folderID, f.uid
	all := catalog.AccessFilter{}
	solo := seedSoloSeries(t, f)
	saga := abs.SeriesID(f.series)

	list := func(q abs.SeriesQuery) ([]string, int) {
		t.Helper()
		q.UserID, q.ProfileID = uid, "a"
		if q.Limit == 0 {
			q.Limit = 10
		}
		page, total, err := store.ListLibrarySeriesPage(ctx, int64(folderID), q, all)
		if err != nil {
			t.Fatalf("ListLibrarySeriesPage(%+v): %v", q, err)
		}
		var got []string
		for _, s := range page {
			got = append(got, s.ID)
		}
		return got, total
	}
	progress := func(v string) abs.Filter { return abs.Filter{Kind: abs.FilterProgress, Value: v} }
	for _, tc := range []struct {
		name string
		q    abs.SeriesQuery
		want []string
	}{
		{"by name, single-book series included", abs.SeriesQuery{Sort: "name"}, []string{saga, solo}},
		{"most books first", abs.SeriesQuery{Sort: "numBooks", Desc: true}, []string{saga, solo}},
		{"genre on any book", abs.SeriesQuery{Sort: "name", Filter: abs.Filter{Kind: abs.FilterGenres, Value: "Mystery"}}, []string{saga, solo}},
		{"genre on no book", abs.SeriesQuery{Filter: abs.Filter{Kind: abs.FilterGenres, Value: "Horror"}}, nil},
		{"in progress: any book", abs.SeriesQuery{Filter: progress(abs.ProgressInProgress)}, []string{saga}},
		{"not started: every book", abs.SeriesQuery{Filter: progress(abs.ProgressNotStarted)}, []string{solo}},
		{"finished: every book", abs.SeriesQuery{Filter: progress(abs.ProgressFinished)}, nil},
		{"progress value the list ignores", abs.SeriesQuery{Sort: "name", Filter: progress(abs.ProgressAudioInProgress)}, []string{saga, solo}},
		{"ignored filter kind", abs.SeriesQuery{Sort: "name", Filter: abs.Filter{Kind: abs.FilterSeries, Value: "x"}}, []string{saga, solo}},
	} {
		if got, total := list(tc.q); !slices.Equal(got, tc.want) || total != len(tc.want) {
			t.Errorf("%s: got %v (total %d), want %v", tc.name, got, total, tc.want)
		}
	}
	page, _, err := store.ListLibrarySeriesPage(ctx, int64(folderID), abs.SeriesQuery{Sort: "name", Limit: 10}, all)
	if err != nil || len(page) != 2 || !slices.Equal(page[0].BookIDs, []string{f.bravo, f.alpha}) || page[0].AddedAt.IsZero() {
		t.Errorf("series books = %+v (err %v), want the saga's books in sequence order with an added date", page, err)
	}
	for _, q := range []abs.SeriesQuery{{}, {Limit: 1, Offset: 5}} {
		if page, total, err := store.ListLibrarySeriesPage(ctx, int64(folderID), q, all); err != nil || len(page) != 0 || total != 2 {
			t.Errorf("%+v = %d series of %d (err %v), want none listed of 2", q, len(page), total, err)
		}
	}
}

// TestABSLibrarySearchDB covers the Audiobookshelf library search queries:
// books match by title but not by author name, single-book series are
// found, and narrators and genres come with their book counts.
func TestABSLibrarySearchDB(t *testing.T) {
	f := seedABSItemsFixture(t)
	ctx := t.Context()
	store, folderID, uid := f.store, f.folderID, f.uid
	all := catalog.AccessFilter{}
	seedSoloSeries(t, f)

	if found, err := store.SearchLibrarySeries(ctx, int64(folderID), fmt.Sprintf("solo %d", f.suffix), 5, all); err != nil || len(found) != 1 || !slices.Equal(found[0].BookIDs, []string{f.charlie}) {
		t.Errorf("single-book series search = %+v (err %v), want Solo with charlie", found, err)
	}
	if books, err := store.SearchAudiobooks(ctx, int64(folderID), "vexbury", 10, all); err != nil || len(books) != 0 {
		t.Errorf("search by author name = %v (err %v), want no book hits", contentIDsOf(books), err)
	}
	if books, err := store.SearchAudiobooks(ctx, int64(folderID), "delt", 10, all); err != nil || !slices.Equal(contentIDsOf(books), []string{f.delta}) {
		t.Errorf("search by title = %v (err %v), want delta", contentIDsOf(books), err)
	}
	if got, err := store.SearchLibraryNarrators(ctx, int64(folderID), "reedly", 5, all); err != nil || len(got) != 1 || got[0].Count != 1 {
		t.Errorf("narrator search = %+v (err %v), want one narrator of one book", got, err)
	}
	if got, err := store.SearchLibraryGenres(ctx, int64(folderID), "fant", 5, all); err != nil || len(got) != 1 || got[0] != (abs.NameCount{Name: "Fantasy", Count: 2}) {
		t.Errorf("genre search = %+v (err %v), want Fantasy on two books", got, err)
	}
	if got, err := store.AudiobooksInLibrary(ctx, int64(folderID), []string{f.alpha, "missing"}, all); err != nil || len(got) != 1 || !got[f.alpha] {
		t.Errorf("books in library = %v (err %v), want alpha only", got, err)
	}
	if got, err := store.FinishedAudiobooks(ctx, uid, "a", []string{f.alpha, f.bravo}); err != nil || len(got) != 1 || !got[f.bravo] {
		t.Errorf("finished = %v (err %v), want bravo only", got, err)
	}
	hidden := catalog.AccessFilter{AllowedLibraryIDs: []int{-1}}
	if _, err := store.GetAuthorByID(ctx, strconv.FormatInt(f.authorID, 10), hidden); !errors.Is(err, abs.ErrNotFound) {
		t.Errorf("author with no visible book: err = %v, want ErrNotFound", err)
	}
}

// seedTwoUsers connects to the test database and adds two accounts.
func seedTwoUsers(t *testing.T) (*pgxpool.Pool, string, string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	ids := make([]int, 2)
	for i := range ids {
		name := fmt.Sprintf("abs-coll-%d-%d", time.Now().UnixNano(), i)
		if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, name).Scan(&ids[i]); err != nil {
			t.Fatalf("seed user: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = ANY($1)`, ids) })
	return pool, strconv.Itoa(ids[0]), strconv.Itoa(ids[1])
}

// TestABSCollectionStoreDB covers the Audiobookshelf collection store: a
// collection keeps its library and book order, appends skip books already
// in it, a reorder puts unnamed books first and moves the update time only
// when the order changes, a private collection stays with its creator, and
// deleting removes the books too.
func TestABSCollectionStoreDB(t *testing.T) {
	pool, ownerID, otherID := seedTwoUsers(t)
	ctx := t.Context()
	colls := &ABSCollectionStore{Pool: pool}
	books := func(id string) []string {
		t.Helper()
		items, err := colls.ListCollectionItems(ctx, id)
		if err != nil {
			t.Fatalf("ListCollectionItems: %v", err)
		}
		var out []string
		for _, it := range items {
			out = append(out, it.LibraryItemID)
		}
		return out
	}
	suffix := time.Now().UnixNano()
	shared := abs.Collection{ID: fmt.Sprintf("c-%d", suffix), UserID: ownerID, LibraryID: 42, Name: "Shared", IsPublic: true, Books: []string{"x", "y"}}
	private := abs.Collection{ID: fmt.Sprintf("p-%d", suffix), UserID: ownerID, Name: "Private"}
	for _, c := range []abs.Collection{shared, private} {
		if err := colls.CreateCollection(ctx, c); err != nil {
			t.Fatalf("CreateCollection: %v", err)
		}
	}
	got, err := colls.GetCollection(ctx, shared.ID)
	if err != nil || got.LibraryID != 42 || !got.IsPublic || !slices.Equal(books(shared.ID), []string{"x", "y"}) {
		t.Fatalf("created collection = %+v %v (err %v)", got, books(shared.ID), err)
	}
	if err := colls.AddCollectionItems(ctx, shared.ID, []string{"y", "z"}); err != nil || !slices.Equal(books(shared.ID), []string{"x", "y", "z"}) {
		t.Errorf("append = %v (err %v), want x, y, z", books(shared.ID), err)
	}
	for _, step := range []struct {
		order   []string
		changed bool
		want    []string
	}{
		{[]string{"z"}, false, []string{"x", "y", "z"}},
		{[]string{"z", "y", "x"}, true, []string{"z", "y", "x"}},
	} {
		if changed, err := colls.ReorderCollectionItems(ctx, shared.ID, step.order); err != nil || changed != step.changed || !slices.Equal(books(shared.ID), step.want) {
			t.Errorf("reorder %v = %v changed=%v (err %v), want %v changed=%v", step.order, books(shared.ID), changed, err, step.want, step.changed)
		}
	}
	if after, _ := colls.GetCollection(ctx, shared.ID); !after.UpdatedAt.After(got.UpdatedAt) {
		t.Errorf("collection reorder left updated_at at %v", after.UpdatedAt)
	}
	if err := colls.RemoveCollectionItems(ctx, shared.ID, []string{"y", "nope"}); err != nil || !slices.Equal(books(shared.ID), []string{"z", "x"}) {
		t.Errorf("remove = %v (err %v), want z, x", books(shared.ID), err)
	}
	for uid, want := range map[string][]string{ownerID: {shared.ID, private.ID}, otherID: {shared.ID}} {
		rows, err := colls.ListVisibleCollections(ctx, uid, "")
		var seen []string
		for _, c := range rows {
			if c.ID == shared.ID || c.ID == private.ID {
				seen = append(seen, c.ID)
			}
		}
		if err != nil || !slices.Equal(seen, want) {
			t.Errorf("user %s sees %v (err %v), want %v", uid, seen, err, want)
		}
	}
	if err := colls.DeleteCollection(ctx, shared.ID); err != nil || len(books(shared.ID)) != 0 {
		t.Errorf("delete left items %v (err %v)", books(shared.ID), err)
	}
	if _, err := colls.GetCollection(ctx, shared.ID); !errors.Is(err, abs.ErrNotFound) {
		t.Errorf("get after delete: err = %v, want ErrNotFound", err)
	}
}

// TestABSPlaylistStoreDB covers the Audiobookshelf playlist store: a
// playlist keeps its library and entry order, appends skip entries already
// present, a reorder leaves the update time alone as Audiobookshelf's does,
// and deleting removes the entries too.
func TestABSPlaylistStoreDB(t *testing.T) {
	pool, ownerID, _ := seedTwoUsers(t)
	ctx := t.Context()
	plays := &ABSPlaylistStore{Pool: pool}
	pl := abs.Playlist{ID: fmt.Sprintf("pl-%d", time.Now().UnixNano()), UserID: ownerID, LibraryID: 42, Name: "Road",
		Items: []abs.PlaylistEntry{{LibraryItemID: "x"}, {LibraryItemID: "y"}}}
	if err := plays.CreatePlaylist(ctx, pl); err != nil {
		t.Fatalf("CreatePlaylist: %v", err)
	}
	entries := func() []string {
		t.Helper()
		items, err := plays.ListPlaylistItems(ctx, pl.ID)
		if err != nil {
			t.Fatalf("ListPlaylistItems: %v", err)
		}
		var out []string
		for _, it := range items {
			out = append(out, it.LibraryItemID)
		}
		return out
	}
	before, err := plays.GetPlaylist(ctx, pl.ID)
	if err != nil || before.LibraryID != 42 || !slices.Equal(entries(), []string{"x", "y"}) {
		t.Fatalf("created playlist = %+v %v (err %v)", before, entries(), err)
	}
	if err := plays.AddPlaylistItems(ctx, pl.ID, []abs.PlaylistEntry{{LibraryItemID: "x"}, {LibraryItemID: "z"}}); err != nil || !slices.Equal(entries(), []string{"x", "y", "z"}) {
		t.Errorf("append = %v (err %v), want x, y, z", entries(), err)
	}
	order := []abs.PlaylistEntry{{LibraryItemID: "z"}, {LibraryItemID: "x"}, {LibraryItemID: "y"}}
	if changed, err := plays.ReorderPlaylistItems(ctx, pl.ID, order); err != nil || !changed || !slices.Equal(entries(), []string{"z", "x", "y"}) {
		t.Errorf("reorder = %v changed=%v (err %v), want z, x, y", entries(), changed, err)
	}
	if after, _ := plays.GetPlaylist(ctx, pl.ID); !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("playlist reorder moved updated_at from %v to %v", before.UpdatedAt, after.UpdatedAt)
	}
	if err := plays.DeletePlaylist(ctx, pl.ID); err != nil || len(entries()) != 0 {
		t.Errorf("delete left entries %v (err %v)", entries(), err)
	}
}
