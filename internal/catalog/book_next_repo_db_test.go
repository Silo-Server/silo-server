package catalog_test

import (
	"cmp"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
)

// The next book in a series is the first after the ones the profile finished that
// it has not started and may see, whichever editions these are. Skips unless
// SILO_TEST_DATABASE_URL is set.
func TestNextBookInSeriesDB(t *testing.T) {
	shelf := shelftest.New(t)
	// Every title is in one series, in this order. The profile finished the first
	// two through one edition and started the third.
	index := map[string]int{}
	order := slices.Concat(
		[]string{"unrated", "in both libraries", "rating or tag"},
		slices.Sorted(maps.Keys(shelf.Books)), []string{"loose fine", "loose adult", "loose gone"})
	for _, name := range order {
		if _, placed := index[shelf.ID(name)]; placed {
			continue
		}
		index[shelf.ID(name)] = len(index) + 1
		shelf.Exec(t, `INSERT INTO book_series (content_id, series_name, series_index) SELECT content_id, $2, $3 FROM media_items WHERE content_id = $1 AND type = 'book'`, shelf.ID(name), shelf.Prefix+" Saga", index[shelf.ID(name)])
		shelf.Exec(t, `INSERT INTO audiobook_series (content_id, series_name, series_index) SELECT content_id, $2, $3 FROM media_items WHERE content_id = $1 AND type = 'audiobook'`, shelf.ID(name), shelf.Prefix+" saga", index[shelf.ID(name)])
		shelf.Exec(t, `INSERT INTO ebook_series (content_id, series_name, series_index) SELECT content_id, $2, $3 FROM media_items WHERE content_id = $1 AND type = 'ebook'`, shelf.ID(name), shelf.Prefix+" SAGA", index[shelf.ID(name)])
	}
	// An edition of its own series row does not count once it has a book.
	shelf.Exec(t, `INSERT INTO audiobook_series (content_id, series_name, series_index) VALUES ($1, $2, 3.5)`, shelf.Edition("fine", 0), shelf.Prefix+" Saga")
	shelf.Exec(t, `INSERT INTO media_files (content_id, media_folder_id, file_path) SELECT content_id, $2, content_id FROM media_items WHERE content_id LIKE $1 || '%' AND type <> 'book'`, shelf.Prefix, shelf.Libraries["a"])
	progress := func(id string, finished bool) {
		t.Helper()
		shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at)
			SELECT $1, $2, content_id, 0, 600, $4, now() FROM media_items WHERE content_id = $3 AND type = 'audiobook'`, shelf.UserID, shelf.ProfileID, id, finished)
		shelf.Exec(t, `INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
			SELECT $1, $2, mf.content_id, mf.id, '', CASE WHEN $4 THEN 1 ELSE 0.2 END, now()
			FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id AND mi.type = 'ebook' WHERE mf.content_id = $3`, shelf.UserID, shelf.ProfileID, id, finished)
	}
	progress(shelf.Edition("unrated", 0), true)           // an ebook
	progress(shelf.Edition("in both libraries", 0), true) // an audiobook
	progress(shelf.Edition("rating or tag", 1), false)
	started := time.Now()

	repo := catalog.NewAudiobookNextRepository(shelf.Pool)
	for _, viewer := range shelf.Viewers {
		want := slices.DeleteFunc(shelf.Titles(viewer, shelftest.Audiobook, shelftest.Ebook), func(id string) bool { return index[id] <= 3 })
		next, err := repo.ListNextInSeries(t.Context(), catalog.NextInSeriesQuery{UserID: shelf.UserID, ProfileID: shelf.ProfileID, Access: shelf.Filter(viewer)})
		if err != nil {
			t.Fatal(err)
		}
		if len(want) == 0 {
			if len(next) > 0 {
				t.Errorf("%s: next is %+v, want none", viewer.Name, next)
			}
			continue
		}
		first := slices.MinFunc(want, func(a, b string) int { return cmp.Compare(index[a], index[b]) })
		if len(next) != 1 || next[0].ContentID != first || next[0].LastFinishedAt.After(started.Add(time.Minute)) {
			t.Errorf("%s: next is %+v, want %s", viewer.Name, next, first)
		}
	}
}
