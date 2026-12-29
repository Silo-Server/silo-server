package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
)

// BooksHomeView is the home page of a books library with its cards.
type BooksHomeView struct {
	InProgress []SectionItemView
	Current    *BooksHomeSeriesView
	Next, New  []BooksHomeSeriesView
	// Suggested is nil unless nothing is in progress. FromWatchlist says where it is
	// from: the profile's watchlist, or else the library's newest books.
	Suggested     *SectionItemView
	FromWatchlist bool
	Watchlist     []SectionItemView
	// Finished are the last books that the profile finished in FinishedYear, of
	// FinishedCount.
	Finished                    []SectionItemView
	FinishedYear, FinishedCount int
}

// BooksHomeSeriesView is a sections.BooksHomeSeries with cards.
type BooksHomeSeriesView struct {
	sections.BooksHomeSeries
	Authors []string
	// Cards line up with Books.
	Cards []SectionItemView
}

// LibraryBooksHome answers the home page of a books library for the profile on the
// context. now decides which year is the current one, in its own time zone.
func (h *SectionHandler) LibraryBooksHome(ctx context.Context, libraryID int, viewer SectionViewer, now time.Time) (BooksHomeView, error) {
	if err := h.requireViewableLibrary(ctx, libraryID); err != nil {
		return BooksHomeView{}, err
	}
	failed := func(err error) (BooksHomeView, error) {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "loading the home of a books library", "component", "api", "library_id", libraryID, "error", err)
		return BooksHomeView{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to load the books home")
	}
	if h.FolderRepo != nil {
		folder, err := h.FolderRepo.GetByID(ctx, libraryID)
		if err != nil {
			return failed(err)
		}
		if !librarykind.IsBooks(folder.Type) {
			return BooksHomeView{}, apiError(http.StatusNotFound, "not_found", "Library not found")
		}
	}
	layout, access, profileID, err := h.loadResolvedLibrarySections(ctx, libraryID)
	if err != nil {
		return failed(err)
	}
	year := time.Date(now.Year(), time.January, 1, 0, 0, 0, 0, now.Location())
	home, err := h.fetcher.BooksHome(ctx, sections.ForClient(layout, viewer.Web), libraryID, viewer.Access.UserID, profileID, access, viewer.Access.BookFormat, year)
	if err != nil {
		return failed(err)
	}
	return h.booksHomeView(ctx, home, libraryID, viewer, now.Year()), nil
}

func (h *SectionHandler) booksHomeView(ctx context.Context, home *sections.BooksHome, libraryID int, viewer SectionViewer, year int) BooksHomeView {
	parts := []sections.SectionWithItems{home.InProgress, home.Suggested, home.Watchlist, home.Finished, home.SeriesBooks}
	built := h.buildSections(ctx, parts, &libraryID, viewer.Access, viewer.Artwork(), false).Sections
	h.addBookAuthors(ctx, parts, built, viewer.Access)
	view := BooksHomeView{
		InProgress: built[0].Items, FromWatchlist: len(home.Watchlist.Items) > 0, Watchlist: built[2].Items,
		Finished: built[3].Items, FinishedYear: year, FinishedCount: home.Finished.TotalCount,
	}
	if len(built[1].Items) > 0 {
		view.Suggested = &built[1].Items[0]
	}
	cards := make(map[string]SectionItemView, len(built[4].Items))
	for _, card := range built[4].Items {
		cards[card.ContentID] = card
	}
	withCards := func(series sections.BooksHomeSeries) BooksHomeSeriesView {
		out := BooksHomeSeriesView{BooksHomeSeries: series, Authors: cards[series.NextID].Authors}
		out.Books = nil
		for _, book := range series.Books {
			if card, ok := cards[book.ContentID]; ok {
				out.Books, out.Cards = append(out.Books, book), append(out.Cards, card)
			}
		}
		return out
	}
	if home.Current != nil {
		view.Current = new(withCards(*home.Current))
	}
	for _, series := range home.Next {
		view.Next = append(view.Next, withCards(series))
	}
	for _, series := range home.New {
		view.New = append(view.New, withCards(series))
	}
	return view
}

// addBookAuthors puts the authors on the cards of books. A failed read is logged and
// leaves the cards without them.
func (h *SectionHandler) addBookAuthors(ctx context.Context, parts []sections.SectionWithItems, built []SectionView, access catalog.AccessFilter) {
	if h.Books == nil {
		return
	}
	var items []*models.MediaItem
	for _, part := range parts {
		items = append(items, part.Items...)
	}
	authors, err := catalog.ListBookAuthors(ctx, h.Books.pool, items, maxCardAuthors, access)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "reading the authors of the books home", "component", "api", "error", err)
		return
	}
	for _, section := range built {
		for i := range section.Items {
			section.Items[i].Authors = authors[section.Items[i].ContentID]
		}
	}
}
