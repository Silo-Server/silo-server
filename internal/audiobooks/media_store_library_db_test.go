package audiobooks

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// TestABSLibraryAggregatesAndShelvesDB covers the ABS library aggregates and
// the Home shelves that are not a filtered items list: filter data, narrators
// and stats count the library's books, and Discover, Continue Series, Recent
// Series and Newest Authors pick the books and series ABS would for the
// viewer's profile.
func TestABSLibraryAggregatesAndShelvesDB(t *testing.T) {
	f := seedABSItemsFixture(t)
	t.Run("aggregates", func(t *testing.T) { checkABSLibraryAggregates(t, f) })
	t.Run("progress shelves", func(t *testing.T) { checkABSProgressShelves(t, f) })
	t.Run("recent shelves", func(t *testing.T) { checkABSRecentShelves(t, f) })
}

func checkABSLibraryAggregates(t *testing.T, f absItemsFixture) {
	ctx := t.Context()
	store, lib := f.store, int64(f.folderID)
	all := catalog.AccessFilter{}
	authorID := strconv.FormatInt(f.authorID, 10)
	authorName := "Quillon Vexbury " + strconv.FormatInt(f.suffix, 10)

	fd, err := store.LibraryFilterData(ctx, lib, all)
	if err != nil {
		t.Fatalf("LibraryFilterData: %v", err)
	}
	if fd.LoadedAt <= 0 {
		t.Errorf("filter data loadedAt = %d, want the load time", fd.LoadedAt)
	}
	fd.LoadedAt = 0
	for _, list := range [][]string{fd.Genres, fd.Languages, fd.PublishedDecades} {
		slices.Sort(list)
	}
	// The series is spelled two ways; either spelling names it, as in the
	// series list.
	if len(fd.Series) == 1 && strings.EqualFold(fd.Series[0].Name, f.series) {
		fd.Series[0].Name = f.series
	}
	want := abs.FilterData{
		Authors: []abs.NamedID{{ID: authorID, Name: authorName}}, Genres: []string{"Fantasy", "Mystery"}, Tags: []string{},
		Series: []abs.NamedID{{ID: abs.SeriesID(f.series), Name: f.series}}, Narrators: []string{f.narrator},
		// Books without a source language report the metadata language.
		Languages: []string{"en", "fr"}, Publishers: []string{f.publisher}, PublishedDecades: []string{"1990", "2000", "2010"},
		// Charlie has no file and delta only a missing one.
		BookCount: 4, AuthorCount: 1, SeriesCount: 1, NumIssues: 2,
	}
	if !reflect.DeepEqual(fd, want) {
		t.Errorf("filter data = %+v, want %+v", fd, want)
	}

	narrators, err := store.ListLibraryNarrators(ctx, lib, all)
	if err != nil || !slices.Equal(narrators, []abs.NarratorSummary{{Name: f.narrator, NumBooks: 1}}) {
		t.Errorf("narrators = %+v (err %v), want the one narrator of one book", narrators, err)
	}

	st, err := store.LibraryStats(ctx, lib, all)
	if err != nil {
		t.Fatalf("LibraryStats: %v", err)
	}
	// Delta's only file is missing, so it adds no size, time or track. Ties
	// on zero order by content ID.
	wantStats := abs.LibraryStats{
		LargestItems: []abs.StatsItemSize{
			{ID: f.bravo, Title: "Bravo", Size: 500}, {ID: f.alpha, Title: "Alpha", Size: 300},
			{ID: f.charlie, Title: "Charlie"}, {ID: f.delta, Title: "Delta"},
		},
		TotalAuthors:     1,
		AuthorsWithCount: []abs.StatsAuthor{{ID: authorID, Name: authorName, Count: 1}},
		TotalGenres:      2,
		GenresWithCount:  []abs.StatsGenre{{Genre: "Fantasy", Count: 2}, {Genre: "Mystery", Count: 2}},
		TotalItems:       4,
		LongestItems: []abs.StatsItemLength{
			{ID: f.alpha, Title: "Alpha", Duration: 120}, {ID: f.bravo, Title: "Bravo", Duration: 30},
			{ID: f.charlie, Title: "Charlie"}, {ID: f.delta, Title: "Delta"},
		},
		TotalSize: 800, TotalDuration: 150, NumAudioTracks: 3,
	}
	if !reflect.DeepEqual(st, wantStats) {
		t.Errorf("stats = %+v, want %+v", st, wantStats)
	}
	totals, err := store.LibraryTotals(ctx, lib, all)
	if want := (abs.LibraryTotals{TotalSize: 800, TotalDuration: 150, NumAudioFiles: 3, TotalItems: 4}); err != nil || totals != want {
		t.Errorf("LibraryTotals = %+v (err %v), want %+v", totals, err, want)
	}
}

func checkABSProgressShelves(t *testing.T, f absItemsFixture) {
	ctx := t.Context()
	store, lib := f.store, int64(f.folderID)
	all := catalog.AccessFilter{}

	// Profile "a" started both series books, so Discover draws only from the
	// books in no series it has not started. Profile "b" started charlie and
	// no series book, so the series adds its first book.
	for profile, want := range map[string][]string{"a": {f.charlie, f.delta}, "b": {f.bravo, f.delta}} {
		discover, total, err := store.ListDiscoverShelf(ctx, lib, f.uid, profile, 10, all)
		if got := sorted(contentIDsOf(discover)); err != nil || total != 2 || !slices.Equal(got, sorted(want)) {
			t.Errorf("discover for profile %s = %v (total %d, err %v), want %v", profile, got, total, err, want)
		}
	}

	// Alpha is in progress, so the series is not continued yet.
	if entries, total, err := store.ListContinueSeriesShelf(ctx, lib, f.uid, "a", 10, all); err != nil || total != 0 || len(entries) != 0 {
		t.Errorf("continue series while a book is in progress = %+v (total %d, err %v), want none", entries, total, err)
	}
	if _, err := store.Pool.Exec(ctx, `UPDATE user_watch_progress SET position_seconds = 0 WHERE media_item_id = $1`, f.alpha); err != nil {
		t.Fatal(err)
	}
	entries, total, err := store.ListContinueSeriesShelf(ctx, lib, f.uid, "a", 10, all)
	if err != nil || total != 1 || len(entries) != 1 {
		t.Fatalf("continue series = %+v (total %d, err %v), want one series", entries, total, err)
	}
	if e := entries[0]; e.Item.ContentID != f.alpha || e.SeriesID != abs.SeriesID(f.series) || e.Sequence != "2" {
		t.Errorf("continue series entry = %+v, want alpha as book 2", e)
	}

	// A series removed from Continue Listening leaves the shelf.
	if _, err := store.Pool.Exec(ctx, `INSERT INTO abs_hidden_continue_series (user_id, profile_id, series_id) VALUES ($1, 'a', $2)`,
		f.uid, abs.SeriesID(f.series)); err != nil {
		t.Fatal(err)
	}
	if entries, total, err := store.ListContinueSeriesShelf(ctx, lib, f.uid, "a", 10, all); err != nil || total != 0 || len(entries) != 0 {
		t.Errorf("continue series after hiding it = %+v (total %d, err %v), want none", entries, total, err)
	}
}

func checkABSRecentShelves(t *testing.T, f absItemsFixture) {
	ctx := t.Context()
	store, lib := f.store, int64(f.folderID)
	all := catalog.AccessFilter{}

	series, total, err := store.ListRecentSeriesShelf(ctx, lib, 5, all)
	if err != nil || total != 1 || len(series) != 1 || !slices.Equal(contentIDsOf(series[0].Books), []string{f.bravo, f.alpha}) {
		t.Errorf("recent series = %+v (total %d, err %v), want the series with bravo then alpha", series, total, err)
	}
	if _, err := store.Pool.Exec(ctx, `UPDATE media_item_libraries SET first_seen_at = now() - interval '90 days' WHERE content_id = $1`, f.bravo); err != nil {
		t.Fatal(err)
	}
	if series, total, err := store.ListRecentSeriesShelf(ctx, lib, 5, all); err != nil || total != 0 || len(series) != 0 {
		t.Errorf("recent series whose first book is older than 60 days = %+v (total %d, err %v), want none", series, total, err)
	}

	authors, total, err := store.ListNewestAuthorsShelf(ctx, lib, 10, all)
	if err != nil || total != 1 || len(authors) != 1 || authors[0].ID != strconv.FormatInt(f.authorID, 10) || authors[0].NumBooks != 1 {
		t.Errorf("newest authors = %+v (total %d, err %v), want delta's author", authors, total, err)
	}
	hidden := catalog.AccessFilter{AllowedLibraryIDs: []int{-1}}
	if authors, total, err := store.ListNewestAuthorsShelf(ctx, lib, 10, hidden); err != nil || total != 0 || len(authors) != 0 {
		t.Errorf("newest authors outside the viewer's libraries = %+v (total %d, err %v), want none", authors, total, err)
	}
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}
