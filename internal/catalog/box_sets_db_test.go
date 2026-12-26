package catalog

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// boxSetFixture is a movie library with box sets on: a collection with three
// movies the viewer sees (Zulu Kappa One, Alpha Kappa Two, Mike Three in
// collection order), one more hidden by the viewer's rating limit and one
// whose lookup is stale, a collection with one local movie, and a standalone
// movie.
type boxSetFixture struct {
	pool      *pgxpool.Pool
	repo      *BoxSetRepository
	prefix    string
	lib       int
	franchise int64
	single    int64
	viewer    AccessFilter
}

func (f boxSetFixture) id(name string) string { return f.prefix + "-" + name }

func (f boxSetFixture) def(sort QuerySort) QueryDefinition {
	return QueryDefinition{MediaScope: playableTypeMovie, LibraryIDs: []int{f.lib}, Sort: sort}
}

// seedBoxSets seeds the fixture. Set SILO_TEST_DATABASE_URL to a migrated
// disposable database; every inserted row is removed on completion.
func seedBoxSets(t *testing.T) boxSetFixture {
	t.Helper()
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	stamp := time.Now().UnixNano()
	f := boxSetFixture{pool: pool, repo: NewBoxSetRepository(pool), prefix: fmt.Sprintf("tmdb-franchise-%d", stamp)}
	f.franchise = stamp%1_000_000_000 + 1_000_000_000
	f.single = f.franchise + 1
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled,box_sets_enabled) VALUES('movies',$1,true,true) RETURNING id`, f.prefix).Scan(&f.lib); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, f.prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM tmdb_movie_collections WHERE tmdb_collection_id = ANY($1)`, []int64{f.franchise, f.single})
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, f.lib)
	})
	// Titles sort against collection order, so an order assertion cannot pass
	// by accident: the collection lists 101, 102, 103, 104, 105.
	movies := []struct {
		id, title, rating string
		year              int
		tmdb, checked     int64
		collection        int64
	}{
		{"second", "Alpha Kappa Two", "PG", 2003, 102, 102, f.franchise},
		{"first", "Zulu Kappa One", "PG", 2001, 101, 101, f.franchise},
		{"third", "Mike Three", "PG", 2005, 103, 103, f.franchise},
		{"hidden", "Bravo Three Four", "R", 2007, 104, 104, f.franchise},
		{"stale", "Charlie Stale", "PG", 2009, 105, 999, f.franchise},
		{"lonely", "Lonely Kappa Sequel", "PG", 2010, 201, 201, f.single},
		{"solo", "Standalone", "PG", 2012, 301, 301, 0},
	}
	for _, m := range movies {
		exec(`INSERT INTO media_items(content_id,type,title,status,genres,content_rating,content_rating_age,tmdb_id,year,created_at) VALUES($1,'movie',$2,'matched','{}',$3,$4,$5,$6,'2025-01-01'::timestamptz)`,
			f.id(m.id), m.title, m.rating, map[string]int{"PG": 8, "R": 17}[m.rating], strconv.FormatInt(m.tmdb, 10), m.year)
		exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.id(m.id), f.lib)
		var collection *int64
		if m.collection != 0 {
			collection = new(m.collection)
		}
		exec(`INSERT INTO media_item_tmdb_collections(content_id,checked_tmdb_id,tmdb_collection_id) VALUES($1,$2,$3)`, f.id(m.id), m.checked, collection)
	}
	for _, c := range []TMDBMovieCollection{
		{ID: f.franchise, Name: f.prefix + " Saga Collection", MemberTMDBIDs: []int64{101, 102, 103, 104, 105}, Language: "en"},
		{ID: f.single, Name: f.prefix + " Lonely Collection", MemberTMDBIDs: []int64{200, 201}, Language: "en"},
	} {
		if err := f.repo.UpsertCollection(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	f.viewer = AccessFilter{AllowedLibraryIDs: []int{f.lib}, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG"}}
	return f
}

func TestBoxSetGroupsDB(t *testing.T) {
	f := seedBoxSets(t)
	executor := &QueryExecutor{Pool: f.pool}
	groups, err := executor.boxSetGroups(t.Context(), f.def(QuerySort{}), f.viewer, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].CollectionID != f.franchise {
		t.Fatalf("groups = %+v, want only the franchise", groups)
	}
	if want := []string{f.id("first"), f.id("second"), f.id("third")}; !slices.Equal(groups[0].MemberContentIDs, want) {
		t.Fatalf("members = %v, want visible current members in collection order %v", groups[0].MemberContentIDs, want)
	}
	if groups[0].FirstYear != 2001 || groups[0].LastYear != 2005 {
		t.Fatalf("years = %d-%d, want 2001-2005", groups[0].FirstYear, groups[0].LastYear)
	}
	groups, err = executor.boxSetGroups(t.Context(), f.def(QuerySort{}), f.viewer, 4, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 0 {
		t.Fatalf("groups = %+v, want none above the visible member count", groups)
	}
}

// TestMovieBoxSetDB checks which box set a movie's page shows: the box set
// the viewer sees in a library with box sets on, and none for a movie the
// viewer cannot see, a stale lookup, a collection below the minimum, a
// standalone movie, or a library with box sets off.
func TestMovieBoxSetDB(t *testing.T) {
	f := seedBoxSets(t)
	ctx := t.Context()
	executor := &QueryExecutor{Pool: f.pool}
	lookup := func(name string, libraryID int) (MovieBoxSet, bool) {
		t.Helper()
		got, ok, err := executor.movieBoxSet(ctx, f.id(name), libraryID, f.viewer)
		if err != nil {
			t.Fatal(err)
		}
		return got, ok
	}
	got, ok := lookup("second", 0)
	if !ok || got.LibraryID != f.lib || got.CollectionID != f.franchise {
		t.Fatalf("box set of a member = %+v, %v; want the franchise in library %d", got, ok, f.lib)
	}
	if want := []string{f.id("first"), f.id("second"), f.id("third")}; !slices.Equal(got.MemberContentIDs, want) {
		t.Fatalf("members = %v, want visible current members in collection order %v", got.MemberContentIDs, want)
	}
	if _, ok := lookup("second", f.lib); !ok {
		t.Fatal("no box set when the movie's own library is named")
	}
	if _, ok := lookup("second", f.lib+1_000_000); ok {
		t.Fatal("a box set from a library that does not hold the movie")
	}
	for _, name := range []string{"hidden", "stale", "lonely", "solo"} {
		if got, ok := lookup(name, 0); ok {
			t.Fatalf("box set of %s = %+v, want none", name, got)
		}
	}
	if _, err := f.pool.Exec(ctx, `UPDATE media_folders SET box_sets_enabled = false WHERE id = $1`, f.lib); err != nil {
		t.Fatal(err)
	}
	if got, ok := lookup("second", 0); ok {
		t.Fatalf("box set with box sets off = %+v, want none", got)
	}
}

// TestBoxSetSearchDB checks a search that first narrows to matching
// collections: it finds a box set by its name or by two of its titles, and a
// title the viewer cannot see counts for neither.
func TestBoxSetSearchDB(t *testing.T) {
	f := seedBoxSets(t)
	ctx := t.Context()
	minTitles := boxSetSearchMinTitles
	boxSetSearchMinTitles = 0
	t.Cleanup(func() { boxSetSearchMinTitles = minTitles })
	// A search narrows only when under a tenth of the collections match.
	if _, err := f.pool.Exec(ctx, `INSERT INTO tmdb_movie_collections (tmdb_collection_id, name) SELECT $1::bigint + n, 'Filler ' || n FROM generate_series(1, 40) n`, f.single); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tmdb_movie_collections WHERE tmdb_collection_id > $1 AND tmdb_collection_id <= $1::bigint + 40`, f.single)
	})
	executor := &QueryExecutor{Pool: f.pool}
	kappa := []string{"%kappa%"}
	if ids, narrow, err := executor.boxSetSearchMatches(ctx, []int{f.lib}, []string{"kappa"}, kappa, kappa, []string{}); err != nil || !narrow || !slices.Contains(ids, f.franchise) {
		t.Fatalf("matches = %v, narrow = %v, %v; want the franchise, narrowed", ids, narrow, err)
	}
	everything := AccessFilter{AllowedLibraryIDs: []int{f.lib}}
	for _, tc := range []struct {
		name, query string
		viewer      AccessFilter
		want        []int64
	}{
		{"name with a suffix word", f.prefix + " saga box set", f.viewer, []int64{f.franchise}},
		{"names of two sets, shorter first", f.prefix, f.viewer, []int64{f.franchise, f.single}},
		{"two visible titles", "kappa", f.viewer, []int64{f.franchise}},
		{"one of two matching titles hidden", "three", f.viewer, nil},
		{"both titles visible", "three", everything, []int64{f.franchise}},
	} {
		got, err := executor.searchBoxSetCollections(ctx, tc.query, []int{f.lib}, tc.viewer, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: search = %v, want %v", tc.name, got, tc.want)
		}
	}
}
