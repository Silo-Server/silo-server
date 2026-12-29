package sections

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/shelftest"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// The home of a books library shown in one format holds only books that have it, goes
// on from a book that was finished in the other one, and does not call a book missing
// that the library has in the other one. A row and its See All page keep to the format
// too. Skips unless SILO_TEST_DATABASE_URL is set.
func TestBooksHomeInOneFormatDB(t *testing.T) {
	shelf := shelftest.New(t)
	library := shelf.Libraries["a"]
	shelf.Exec(t, `DELETE FROM media_item_libraries WHERE media_folder_id = $1`, library)
	edition := func(book, format string) string { return shelf.ID(book + " " + format) }
	for book, formats := range map[string][]string{"1": {"audiobook", "ebook"}, "2": {"audiobook"}, "3": {"ebook"}, "4": {"audiobook", "ebook"}, "6": {"audiobook"}} {
		id := shelf.ID(book)
		shelf.Exec(t, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, 'book', $1, 'matched', '{}')`, id)
		shelf.Exec(t, `INSERT INTO book_series (content_id, series_name, series_index) VALUES ($1, $2, $3::int)`, id, shelf.Prefix+" Saga", book)
		for _, format := range formats {
			shelf.Exec(t, `INSERT INTO media_items (content_id, type, title, status, genres) VALUES ($1, $2, $1, 'matched', '{}')`, edition(book, format), format)
			shelf.Exec(t, `INSERT INTO `+format+`_series (content_id, series_name, series_index) VALUES ($1, $2, $3::int)`, edition(book, format), shelf.Prefix+" Saga", book)
			shelf.Exec(t, `INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, edition(book, format), id)
			shelf.Exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, edition(book, format), library)
			shelf.Exec(t, `INSERT INTO media_files (content_id, media_folder_id, file_path, duration) VALUES ($1, $2, $1, 600)`, edition(book, format), library)
		}
	}
	read := func(book string, progress float64, ago time.Duration) {
		t.Helper()
		shelf.Exec(t, `INSERT INTO ebook_reader_progress (user_id, profile_id, content_id, file_id, location, progress, updated_at)
			SELECT $1, $2, content_id, id, 'here', $4, $5 FROM media_files WHERE content_id = $3`, shelf.UserID, shelf.ProfileID, edition(book, "ebook"), progress, time.Now().Add(-ago))
	}
	listen := func(book string, ago time.Duration) {
		t.Helper()
		shelf.Exec(t, `INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at) VALUES ($1, $2, $3, 300, 600, false, $4)`,
			shelf.UserID, shelf.ProfileID, edition(book, "audiobook"), time.Now().Add(-ago))
	}

	f := NewFetcher(shelf.Pool)
	f.StoreProvider = pgstore.NewPostgresProvider(shelf.Pool)
	f.AudiobookNextRepo = catalog.NewAudiobookNextRepository(shelf.Pool)
	layout := []ResolvedSection{
		{ID: "listening", SectionType: SectionContinueWatching, Config: ContinueTypeConfig(ContinueTypeListening)},
		{ID: "reading", SectionType: SectionContinueWatching, Config: ContinueTypeConfig(ContinueTypeReading)},
		{ID: "next", SectionType: SectionNextInSeries},
	}
	viewer := catalog.AccessFilter{UserID: shelf.UserID, ProfileID: shelf.ProfileID}
	names := func(row SectionWithItems) (names []string) {
		for _, item := range row.Items {
			names = append(names, strings.TrimPrefix(item.ContentID, shelf.Prefix+"-"))
		}
		return names
	}
	check := func(when string, wants map[string]string) {
		t.Helper()
		for format, want := range wants {
			home, err := f.BooksHome(t.Context(), layout, library, shelf.UserID, shelf.ProfileID, viewer, format, time.Now().Add(-24*time.Hour))
			if err != nil {
				t.Fatalf("%s, in %q: %v", when, format, err)
			}
			got := fmt.Sprintf("in progress %v", names(home.InProgress))
			for _, series := range home.series() {
				var books []string
				for _, book := range series.Books {
					books = append(books, strings.TrimPrefix(book.ContentID, shelf.Prefix+"-"))
				}
				got += fmt.Sprintf("; series %v next %s, %d of %d, missing %v", books, strings.TrimPrefix(series.NextID, shelf.Prefix+"-"), series.FinishedCount, series.BookCount, series.MissingPositions)
			}
			if got += fmt.Sprintf("; finished %v of %d", names(home.Finished), home.Finished.TotalCount); got != want {
				t.Errorf("%s, the home in %q has\n%s\nwant\n%s", when, format, got, want)
			}
		}
	}

	read("1", 1, time.Hour)
	check("after finishing the first ebook", map[string]string{
		"":          "in progress []; series [1 2 3 4 6] next 2, 1 of 5, missing [5]; finished [1] of 1",
		"audiobook": "in progress []; series [1 2 4 6] next 2, 1 of 4, missing [5]; finished [] of 0",
		"ebook":     "in progress []; series [1 3 4] next 3, 1 of 3, missing [5]; finished [1] of 1",
	})
	read("4", 0.5, 2*time.Minute)
	listen("4", time.Minute)
	check("with a book in progress in both formats", map[string]string{
		"":          "in progress [4-audiobook]; series [1 4 6] next 4, 1 of 5, missing [5]; finished [1] of 1",
		"audiobook": "in progress [4-audiobook]; series [1 4 6] next 4, 1 of 4, missing [5]; finished [] of 0",
		"ebook":     "in progress [4-ebook]; series [1 4] next 4, 1 of 3, missing [5]; finished [1] of 1",
	})

	added := ResolvedSection{ID: "added", SectionType: SectionRecentlyAdded, ItemLimit: 100}
	resolver := catalog.NewCatalogResolver(catalog.NewBrowseRepository(shelf.Pool), catalog.NewItemRepository(shelf.Pool)).WithSectionResolver(seeAllSection{sectionType: SectionRecentlyAdded})
	for format, want := range map[string][]string{"": {"1", "2", "3", "4", "6"}, "audiobook": {"1", "2", "4", "6"}, "ebook": {"1", "3", "4"}} {
		row, err := f.FetchOne(t.Context(), added, &library, nil, shelf.UserID, shelf.ProfileID, viewer.InBookFormat(format))
		if err != nil {
			t.Fatal(err)
		}
		req, err := catalog.ParseCatalogRequest(map[string][]string{"source": {"section"}, "library_id": {fmt.Sprint(library)}, "section_id": {"added"}, "type": {format}, "limit": {"100"}})
		if format == "" {
			req, err = catalog.ParseCatalogRequest(map[string][]string{"source": {"section"}, "library_id": {fmt.Sprint(library)}, "section_id": {"added"}, "limit": {"100"}})
		}
		if err != nil {
			t.Fatal(err)
		}
		req.CursorPaging = true
		page, err := resolver.Resolve(t.Context(), req, viewer)
		if err != nil {
			t.Fatal(err)
		}
		for where, got := range map[string][]string{"row": names(row), "See All page": names(SectionWithItems{Items: page.Items})} {
			if slices.Sort(got); !slices.Equal(got, want) {
				t.Errorf("in %q, the %s has %q, want %q", format, where, got, want)
			}
		}
	}
}
