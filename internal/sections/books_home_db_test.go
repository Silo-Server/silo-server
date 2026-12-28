package sections

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// The home of a books library shows a book in progress once and not again as the next
// of its series, and says where a profile is in each series, without the books that the
// viewer may not see. Skips unless SILO_TEST_DATABASE_URL is set.
func TestBooksHomeDB(t *testing.T) {
	shelf := shelftest.New(t)
	library := shelf.Libraries["a"]
	// Places in two series of the library: 1, 2, 3.5, 6 and 1, 2, 3.
	place := func(name, series string, index float64) {
		t.Helper()
		shelf.Exec(t, `INSERT INTO media_items (content_id, type, title, status, genres, content_rating_age) VALUES ($1, 'audiobook', $1, 'matched', '{}', 8)`, shelf.ID(name))
		shelf.Exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, shelf.ID(name), library)
		shelf.Exec(t, `INSERT INTO media_files (content_id, media_folder_id, file_path, duration) VALUES ($1, $2, $1, 600)`, shelf.ID(name), library)
		shelf.Exec(t, `INSERT INTO audiobook_series (content_id, series_name, series_index) VALUES ($1, $2, $3)`, shelf.ID(name), shelf.Prefix+" "+series, index)
	}
	for name, index := range map[string]float64{"one": 1, "two": 2, "three and a half": 3.5, "six": 6} {
		place("saga "+name, "Saga", index)
	}
	for name, index := range map[string]float64{"one": 1, "two": 2, "three": 3} {
		place("tale "+name, "Tale", index)
	}
	place("saga with a broken number", "Saga", 1e17)
	place("saga with no number", "Saga", math.NaN())
	shelf.Exec(t, `UPDATE media_item_libraries SET first_seen_at = now() + interval '1 hour' WHERE content_id = $1`, shelf.ID("tale one"))
	shelf.Exec(t, `UPDATE media_items SET content_rating_age = 17 WHERE content_id = $1`, shelf.ID("saga three and a half"))
	progress := func(name string, finished bool, ago time.Duration) {
		t.Helper()
		shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, CASE WHEN $4 THEN 0 ELSE 300 END, 600, $4, $5)`,
			shelf.UserID, shelf.ProfileID, shelf.ID(name), finished, time.Now().Add(-ago))
	}

	f := NewFetcher(shelf.Pool)
	f.StoreProvider = pgstore.NewPostgresProvider(shelf.Pool)
	f.AudiobookNextRepo = catalog.NewAudiobookNextRepository(shelf.Pool)
	layout := []ResolvedSection{
		{ID: "listening", SectionType: SectionContinueWatching, Config: ContinueTypeConfig(ContinueTypeListening)},
		{ID: "reading", SectionType: SectionContinueWatching, Config: ContinueTypeConfig(ContinueTypeReading)},
		{ID: "next", SectionType: SectionNextInSeries},
	}
	describe := func(series *BooksHomeSeries) string {
		if series == nil {
			return "none"
		}
		var books []string
		for _, book := range series.Books {
			mark := ""
			if book.Finished {
				mark = " finished"
			}
			books = append(books, fmt.Sprintf("%g%s", book.Position, mark))
		}
		return fmt.Sprintf("%s: %s; next %s; %d of %d; missing %v", strings.TrimPrefix(series.Name, shelf.Prefix+" "), strings.Join(books, ", "),
			strings.TrimPrefix(series.NextID, shelf.Prefix+"-"), series.FinishedCount, series.BookCount, series.MissingPositions)
	}
	check := func(when string, layout []ResolvedSection, viewer catalog.AccessFilter, want string) {
		t.Helper()
		viewer.UserID, viewer.ProfileID = shelf.UserID, shelf.ProfileID
		home, err := f.BooksHome(t.Context(), layout, library, shelf.UserID, shelf.ProfileID, viewer, "", time.Now().Add(-24*time.Hour))
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		ids := func(row SectionWithItems) (names []string) {
			for _, item := range row.Items {
				names = append(names, strings.TrimPrefix(item.ContentID, shelf.Prefix+"-"))
			}
			return names
		}
		got := fmt.Sprintf("in progress %v, in %s", ids(home.InProgress), describe(home.Current))
		for _, series := range home.Next {
			got += "\nnext in " + describe(&series)
		}
		// The library has other series that no profile started.
		for _, series := range slices.DeleteFunc(home.New, func(series BooksHomeSeries) bool { return !strings.HasPrefix(series.Name, shelf.Prefix) }) {
			got += "\nstart " + describe(&series)
		}
		got += fmt.Sprintf("\nfinished %v of %d", ids(home.Finished), home.Finished.TotalCount)
		if len(home.InProgress.Items) == 0 != (len(home.Suggested.Items) == 1) {
			t.Errorf("%s: %d books are suggested", when, len(home.Suggested.Items))
		}
		if got != want {
			t.Errorf("%s, the home has\n%s\nwant\n%s", when, got, want)
		}
	}
	everyone, limited := catalog.AccessFilter{}, catalog.AccessFilter{}
	limited.MaxContentRating = "PG-13"

	check("with nothing started", layout, everyone, `in progress [], in none
start Tale: 1, 2, 3; next tale-one; 0 of 3; missing []
start Saga: 1, 2, 3.5, 6; next saga-one; 0 of 4; missing [3 4 5]
finished [] of 0`)

	// The book that comes first of the two spellings is hidden, and it was added last.
	shelf.Exec(t, `UPDATE audiobook_series SET series_name = $2 WHERE content_id = $1`, shelf.ID("saga three and a half"), shelf.Prefix+" SAGA")
	shelf.Exec(t, `UPDATE media_item_libraries SET first_seen_at = now() + interval '1 day' WHERE content_id = $1`, shelf.ID("saga three and a half"))
	const unread = `in progress [], in none
start Tale: 1, 2, 3; next tale-one; 0 of 3; missing []
start Saga: 1, 2, 6; next saga-one; 0 of 3; missing [3 4 5]
finished [] of 0`
	check("with nothing started, for a viewer who may not see one of the books", layout, limited, unread)
	progress("saga three and a half", true, 0)
	check("after finishing only the book that is hidden now", layout, limited, unread)
	shelf.Exec(t, `DELETE FROM user_watch_progress WHERE media_item_id = $1`, shelf.ID("saga three and a half"))
	// However many newer books there are that they may not see, or that are editions of
	// books which came long before.
	shelf.Exec(t, `INSERT INTO media_items (content_id, type, title, status, genres, content_rating_age)
		SELECT $1 || i, 'audiobook', $1 || i, 'matched', '{}', CASE WHEN i % 2 = 0 THEN 17 ELSE 8 END FROM generate_series(1, 3200) i`, shelf.ID("newer"))
	shelf.Exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) SELECT $1 || i, $2, now() + interval '2 days' FROM generate_series(1, 3200) i`, shelf.ID("newer"), library)
	shelf.Exec(t, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'book', $1, 'matched', '{}')`, shelf.ID("much recorded"))
	shelf.Exec(t, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) SELECT $1 || i, $2, 'manual' FROM generate_series(1, 3200, 2) i`, shelf.ID("newer"), shelf.ID("much recorded"))
	check("with many newer books that are hidden or editions of an old one", layout, limited, unread)
	shelf.Exec(t, `DELETE FROM media_items WHERE content_id LIKE $1 || '%' OR content_id = $2`, shelf.ID("newer"), shelf.ID("much recorded"))
	shelf.Exec(t, `UPDATE audiobook_series SET series_name = $2 WHERE content_id = $1`, shelf.ID("saga three and a half"), shelf.Prefix+" Saga")

	progress("saga one", true, 48*time.Hour)
	progress("tale one", true, 2*time.Hour)
	progress("saga two", true, time.Hour)
	check("with books finished in two series", layout, everyone, `in progress [], in none
next in Saga: 1 finished, 2 finished, 3.5, 6; next saga-three-and-a-half; 2 of 4; missing [3 4 5]
next in Tale: 1 finished, 2, 3; next tale-two; 1 of 3; missing []
finished [saga-two tale-one] of 2`)
	check("for a viewer who may not see one of the books", layout, limited, `in progress [], in none
next in Saga: 1 finished, 2 finished, 6; next saga-six; 2 of 3; missing [3 4 5]
next in Tale: 1 finished, 2, 3; next tale-two; 1 of 3; missing []
finished [saga-two tale-one] of 2`)

	progress("saga three and a half", false, 0)
	check("with a book in progress", layout, everyone, `in progress [saga-three-and-a-half], in Saga: 1 finished, 2 finished, 3.5, 6; next saga-three-and-a-half; 2 of 4; missing [3 4 5]
next in Tale: 1 finished, 2, 3; next tale-two; 1 of 3; missing []
finished [saga-two tale-one] of 2`)
	progress("saga six", true, 72*time.Hour)
	check("with a later book finished out of turn", layout, everyone, `in progress [saga-three-and-a-half], in Saga: 1 finished, 2 finished, 3.5, 6 finished; next saga-three-and-a-half; 3 of 4; missing [3 4 5]
next in Tale: 1 finished, 2, 3; next tale-two; 1 of 3; missing []
finished [saga-two tale-one] of 2`)
	check("without the rows that show these", layout[1:2], everyone, `in progress [], in none
finished [saga-two tale-one] of 2`)
}
