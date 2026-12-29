package apiv2

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
)

// LibraryBooksHomeInput is the getLibraryBooksHome query.
type LibraryBooksHomeInput struct {
	ID ID     `path:"id" doc:"Library identifier" example:"1"`
	TZ string `query:"tz" maxLength:"128" default:"UTC" doc:"The viewer's IANA time zone, which decides which calendar year finished covers and when it begins. Local is rejected" example:"Europe/Berlin"`
	BookFormatQuery
	ArtworkQuery
	SectionClient
}

// BooksHome is the home page of a books library for one profile.
type BooksHome struct {
	InProgress    []CatalogItem        `json:"in_progress" doc:"The audiobooks and ebooks the profile has started, the last one used first, at most 40; empty, never null. As on Continue Listening and Continue Reading, a card is an edition with the title and cover of its book, which work_id names, and a book has one card: that of the format used last. Dismissed cards are left out, and so are the cards of a Continue row that the library's layout does not have"`
	CurrentSeries *BooksHomeSeries     `json:"current_series,omitempty" doc:"The series of the first book in in_progress. Absent when it is in none, or the viewer sees no other book of the series"`
	NextInSeries  []BooksHomeSeries    `json:"next_in_series" doc:"The series in which the profile finished a book and has a later one waiting, most recently finished first, at most 10; empty, never null. A series with a book in in_progress is left out. Empty when the library's layout has no next_in_series section"`
	NewSeries     []BooksHomeSeries    `json:"new_series" doc:"Up to 3 series to start, sent only while in_progress and next_in_series are both empty and the library's layout has a next_in_series section: series with at least three visible books starting at or before book 1, of which the profile started none. Empty, never null"`
	Suggested     *BooksHomeSuggestion `json:"suggested,omitempty" doc:"One book to begin with. Present only while in_progress is empty and the library has a book to show"`
	Watchlist     []CatalogItem        `json:"watchlist" doc:"Up to 20 books of the library on the profile's watchlist; empty, never null"`
	Finished      BooksHomeFinished    `json:"finished"`
}

// BooksHomeSeries is a series with the books around the profile's place in it.
type BooksHomeSeries struct {
	Name             string                `json:"name" example:"Sherlock Holmes"`
	Authors          []string              `json:"authors" maxItems:"3" doc:"The authors of the book next_content_id names; empty, never null" example:"[\"Arthur Conan Doyle\"]"`
	NextContentID    string                `json:"next_content_id" doc:"The book to go on with, which is in books: the one in progress, the first unstarted book after the highest-numbered finished one, or the first of a new series"`
	FinishedCount    int                   `json:"finished_count" doc:"How many of its books the profile has finished" example:"3"`
	BookCount        int                   `json:"book_count" doc:"How many of its books the viewer can see in the library. How many books the series has in all is not known" example:"9"`
	MissingPositions []int                 `json:"missing_positions" doc:"The whole numbers between any two visible books of the series that none of them has: books that are not in the library, as far as the viewer can see. With format, a book that the library has only in the other one is not missing. A gap of more than ten consecutive numbers is left out, since such a series is numbered in another way, by year for instance. Empty, never null" example:"[4]"`
	HasMore          bool                  `json:"has_more" doc:"The series goes on after the last of books" example:"false"`
	Books            []BooksHomeSeriesBook `json:"books" doc:"The three finished books furthest on in the series, the book next_content_id names, and up to 19 unfinished ones after it, all in the order of the series. A book finished out of turn can stand after the one next_content_id names"`
}

// BooksHomeSeriesBook is one book of a series.
type BooksHomeSeriesBook struct {
	Position float64     `json:"position" doc:"Its place in the series, which can lie between two books. Several books can share one" example:"4"`
	Finished bool        `json:"finished" doc:"The profile finished it in any edition" example:"false"`
	Item     CatalogItem `json:"item"`
}

// BooksHomeSuggestion is a book to begin with.
type BooksHomeSuggestion struct {
	Reason string      `json:"reason" enum:"watchlist,recently_added" doc:"Where it is from: watchlist is the profile's watchlist, and recently_added the library's newest book, when the watchlist has none" example:"watchlist"`
	Item   CatalogItem `json:"item"`
}

// BooksHomeFinished is what the profile finished in the current year.
type BooksHomeFinished struct {
	Year  int           `json:"year" example:"2026"`
	Count int           `json:"count" doc:"How many books the profile finished in that year, once each. With format, those finished in it" example:"14"`
	Items []CatalogItem `json:"items" doc:"Up to 20 of them, most recently finished first; empty, never null"`
}

// BooksHomeOutput is the getLibraryBooksHome response.
type BooksHomeOutput struct {
	Body BooksHome
}

func registerLibraryBooksHome(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/library/{id}/books-home", "getLibraryBooksHome", "libraries",
		"The home page of a books library for the acting profile: what they are reading and listening to, their place in each series, their watchlist, and what they finished this year. Only a library of type books has one.")), grantedLibraryRead), reg.getLibraryBooksHome)
}

func (reg *Registry) getLibraryBooksHome(ctx context.Context, in *LibraryBooksHomeInput) (*BooksHomeOutput, error) {
	svc, p := reg.librarySections()
	if p != nil {
		return nil, p
	}
	id, p := libraryID(in.ID)
	if p != nil {
		return nil, p
	}
	if _, _, p := viewerIdentity(ctx); p != nil {
		return nil, p
	}
	zone, err := time.LoadLocation(in.TZ)
	if err != nil || in.TZ == "Local" {
		return nil, validationProblem("query.tz", "invalid_timezone", "Unknown time zone.")
	}
	viewer := reg.sectionViewer(ctx, in.Artwork(), in.SectionClient)
	viewer.Access.BookFormat = in.Format
	view, err := svc.LibraryBooksHome(ctx, id, viewer, time.Now().In(zone))
	if err != nil {
		return nil, serviceProblem(err)
	}
	sel := reg.ratingSelection(ctx)
	out := BooksHome{
		InProgress: booksHomeCards(view.InProgress, sel), NextInSeries: booksHomeSeriesOf(view.Next, sel), NewSeries: booksHomeSeriesOf(view.New, sel),
		Watchlist: booksHomeCards(view.Watchlist, sel),
		Finished:  BooksHomeFinished{Year: view.FinishedYear, Count: view.FinishedCount, Items: booksHomeCards(view.Finished, sel)},
	}
	if view.Current != nil {
		out.CurrentSeries = &booksHomeSeriesOf([]handlers.BooksHomeSeriesView{*view.Current}, sel)[0]
	}
	if view.Suggested != nil {
		reason := "recently_added"
		if view.FromWatchlist {
			reason = "watchlist"
		}
		out.Suggested = &BooksHomeSuggestion{Reason: reason, Item: catalogItemOfSection(*view.Suggested, sel)}
	}
	return &BooksHomeOutput{Body: out}, nil
}

func booksHomeCards(items []handlers.SectionItemView, sel ratingsources.Selection) []CatalogItem {
	cards := make([]CatalogItem, 0, len(items))
	for _, item := range items {
		cards = append(cards, catalogItemOfSection(item, sel))
	}
	return cards
}

func booksHomeSeriesOf(views []handlers.BooksHomeSeriesView, sel ratingsources.Selection) []BooksHomeSeries {
	all := make([]BooksHomeSeries, 0, len(views))
	for _, view := range views {
		series := BooksHomeSeries{Name: view.Name, Authors: NonNil(view.Authors), NextContentID: view.NextID, FinishedCount: view.FinishedCount, BookCount: view.BookCount,
			MissingPositions: NonNil(view.MissingPositions), HasMore: view.HasMore, Books: make([]BooksHomeSeriesBook, 0, len(view.Books))}
		for i, book := range view.Books {
			series.Books = append(series.Books, BooksHomeSeriesBook{Position: book.Position, Finished: book.Finished, Item: catalogItemOfSection(view.Cards[i], sel)})
		}
		all = append(all, series)
	}
	return all
}
