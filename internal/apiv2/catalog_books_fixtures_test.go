package apiv2

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

const fakeEbookID = "1840000000000000002"

// fakeBookCard is the card of a book whose audiobook the profile is part way
// through, in a list sorted by length.
func fakeBookCard() handlers.CollectionItemView {
	card := handlers.CollectionItemView{ContentID: fakeBookID, PlayContentID: fakeEditionID, Type: "book", Title: "The Long Road", Year: 2018, Genres: []string{"Adventure"}, Status: "matched",
		Authors: []string{"Iris Vale"}, PositionSeconds: new(9000.0), DurationSeconds: new(36000.0),
		Book: &handlers.BookCardView{Formats: []string{"audiobook", "ebook"}, Format: "audiobook", DurationSeconds: 36000, ProgressRatio: new(0.25)}}
	// The type of the values is not exported.
	if err := json.Unmarshal([]byte(`{"sort_metrics":{"runtime_minutes":600}}`), &card); err != nil {
		panic(err)
	}
	return card
}

// fakeReadBookCard is the card of a book whose ebook the profile used last.
func fakeReadBookCard() handlers.CollectionItemView {
	card := handlers.CollectionItemView{ContentID: "book-ol-27449", PlayContentID: "1840000000000000005", Type: "book", Title: "A Bridge Between", Year: 2019, Genres: []string{"Adventure"}, Status: "matched",
		Authors: []string{"Iris Vale"},
		Book: &handlers.BookCardView{Formats: []string{"audiobook", "ebook"}, Format: "ebook", PageCount: 280, ProgressRatio: new(0.4),
			Audiobook: &handlers.BookCardAudiobook{ContentID: "1840000000000000004", DurationSeconds: 28800, ProgressRatio: new(0.1)}}}
	if err := json.Unmarshal([]byte(`{"sort_metrics":{"runtime_minutes":480}}`), &card); err != nil {
		panic(err)
	}
	return card
}

// fakeBookDetail is the page of that book: two recordings, one of them in two
// files, and an ebook in two formats.
func fakeBookDetail() *catalogpkg.ItemDetail {
	person := func(id, name string) catalogpkg.BookPerson { return catalogpkg.BookPerson{PersonID: id, Name: name} }
	at := func(day int) *time.Time { return new(time.Date(2026, 1, day, 20, 30, 0, 0, time.UTC)) }
	file := func(id int, name, container string, size int64, duration, library int) catalogpkg.FileVersion {
		return catalogpkg.FileVersion{FileID: id, FileName: name, Container: container, FileSize: size, Duration: duration, LibraryID: library}
	}
	reed, okoro := person("41", "Nell Reed"), person("42", "Sam Okoro")
	detail := &catalogpkg.ItemDetail{
		ContentID: fakeBookID, PlayContentID: fakeEditionID, Type: "book", Title: "The Long Road", Year: 2018, Genres: []string{"Adventure"}, Overview: "Two sisters walk home across a country without trains.",
		Crew:           []catalogpkg.CrewCredit{{Name: "Iris Vale", Job: "author", PersonID: "40"}, {Name: "Nell Reed", Job: "narrator", PersonID: "41"}, {Name: "Sam Okoro", Job: "narrator", PersonID: "42"}},
		SeasonUserData: &catalogpkg.SeasonUserData{PositionSeconds: 9000, DurationSeconds: 36000, IsInProgress: true, InProgressCount: 1},
		UserState:      &catalogpkg.ItemUserState{IsFavorite: true},
		Book: &catalogpkg.BookDetailExtension{
			Authors: []catalogpkg.BookPerson{person("40", "Iris Vale")}, Narrators: []catalogpkg.BookPerson{reed, okoro},
			SeriesName: "The Vale Roads", SeriesIndex: new(2.0),
			Series: &catalogpkg.AudiobookSeriesGroup{Name: "The Vale Roads", Entries: []catalogpkg.AudiobookRelatedItem{
				{ContentID: "book-ol-27447", Title: "The Short Road", Year: 2016, SeriesPosition: new(1.0), DurationSeconds: 28800, Played: true},
				{ContentID: fakeBookID, Title: "The Long Road", Year: 2018, SeriesPosition: new(2.0), DurationSeconds: 36000, ProgressRatio: new(0.25)},
				{ContentID: "book-ol-27449", Title: "A Bridge Between", Year: 2019, SeriesPosition: new(2.5)},
			}},
			Related: catalogpkg.AudiobookRelatedContent{Similar: []catalogpkg.AudiobookRelatedItem{{ContentID: "book-ol-31002", Title: "Salt and Lanterns", Year: 2020, DurationSeconds: 25200}}},
			Editions: []catalogpkg.BookEditionDetail{
				{ContentID: fakeEditionID, Format: "audiobook", Narrators: []catalogpkg.BookPerson{reed}, Language: "en", Publisher: "Harbour Audio", Year: 2019, ASIN: "B000000001",
					Versions: []catalogpkg.FileVersion{file(301, "The Long Road, part 1.m4b", "m4b", 288000000, 18000, 2), file(302, "The Long Road, part 2.m4b", "m4b", 288000000, 18000, 2)},
					Chapters: []catalogpkg.BookChapter{
						{Title: "The Gate", StartSeconds: 0, EndSeconds: 8400, FileID: 301}, {Title: "The River", StartSeconds: 8400, EndSeconds: 18000, FileID: 301},
						{StartSeconds: 18000, EndSeconds: 36000, FileID: 302},
					},
					DurationSeconds: 36000, ProgressRatio: new(0.25), PositionSeconds: 9000, LastUsedAt: at(2)},
				{ContentID: "1840000000000000003", Format: "audiobook", Title: "The Long Road: A Reading", Narrators: []catalogpkg.BookPerson{okoro}, Language: "en", Publisher: "Vale Stories", Year: 2008,
					Versions: []catalogpkg.FileVersion{file(303, "The Long Road (reading).mp3", "mp3", 92000000, 11520, 2)}, DurationSeconds: 11520, ProgressRatio: new(0.5), PositionSeconds: 5760, LastUsedAt: at(1)},
				{ContentID: fakeEbookID, Format: "ebook", Language: "en", Publisher: "Northlight Press", Year: 2018, ISBN: "9780000000002",
					Versions:  []catalogpkg.FileVersion{file(304, "The Long Road.epub", "epub", 1200000, 307, 3), file(305, "The Long Road.mobi", "mobi", 1500000, 307, 3)},
					PageCount: 307},
			},
		},
	}
	detail.Book.PlayContentIDs = map[string]string{"audiobook": fakeEditionID, "ebook": fakeEbookID}
	detail.Book.Described = &detail.Book.Editions[0]
	return detail
}

func catalogBooksFixtureCases() []fixtureCase {
	reader := with(bearer(memberToken), "X-Profile-Id", "p-owner")
	content := []string{"Content-Type", "Cache-Control"}
	return []fixtureCase{
		{name: "get_catalog_item_book", operationID: "getCatalogItem", method: http.MethodGet, path: Prefix + "/catalog/items/" + fakeBookID, headers: reader, status: http.StatusOK, assertHeaders: content,
			schema: "#/components/schemas/CatalogItemDetail", scenario: "The page of a book in a series: two recordings with narrators, files, chapters and progress, and an ebook in two formats."},
		{name: "list_catalog_items_books", operationID: "listCatalogItems", method: http.MethodGet, path: Prefix + "/catalog?type=book&sort=-runtime&limit=2", headers: reader, status: http.StatusOK, assertHeaders: content,
			schema: "#/components/schemas/CatalogBrowseCollection", scenario: "A book's card names its formats and describes the edition that its play button opens; where that is an ebook, it names the audiobook for devices that cannot open it. Sorted by length, it names its longest recording's."},
	}
}
