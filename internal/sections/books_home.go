package sections

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// booksHomeRowLimit is the most books in one part of a BooksHome.
	booksHomeRowLimit = 20
	// booksHomeSeriesLimit is the most series with a book that waits, and
	// booksHomeNewSeriesLimit the most to start.
	booksHomeSeriesLimit    = 10
	booksHomeNewSeriesLimit = 3
	// booksHomeFinishedShown is how many finished books of a series come with it,
	// and booksHomeSeriesBooks how many others.
	booksHomeFinishedShown = 3
	booksHomeSeriesBooks   = 20
)

// BooksHome is the home page of a books library as one profile reads and listens.
// Every part holds books the viewer may see in that library.
type BooksHome struct {
	// InProgress are the started audiobooks and ebooks, the last one used first.
	InProgress SectionWithItems
	// Current is the series of the first of them, nil when it is in none.
	Current *BooksHomeSeries
	// Next are the series in which the profile finished a book and has another
	// waiting. One with a book among InProgress is left out.
	Next []BooksHomeSeries
	// New are series to start, for a profile that has nothing to go on with.
	New []BooksHomeSeries
	// Suggested holds one book to begin with when nothing is in progress: the first
	// of the watchlist, or else the newest of the library.
	Suggested SectionWithItems
	Watchlist SectionWithItems
	// Finished are the books finished since the time asked for, the last one first.
	Finished SectionWithItems
	// SeriesBooks has the items of all books that the series name.
	SeriesBooks SectionWithItems
}

// BooksHomeSeries is a series with a few of its books: the last finished ones, and
// those that follow.
type BooksHomeSeries struct {
	Name string
	// NextID is the book to go on with: the one in progress, or the first that waits.
	NextID string
	// Books are in the order of the series. HasMore says that later ones are left out.
	Books   []catalog.SeriesPlaceBook
	HasMore bool
	// FinishedCount and BookCount are of the whole series, as far as the viewer sees it.
	FinishedCount, BookCount int
	MissingPositions         []int
}

// BooksHome reads the home page of the books library libraryID. layout is what the
// library's page shows this profile: without a Continue row or Next in Your Series,
// the home leaves out what they show. A format, audiobook or ebook, keeps to the books
// that have it, and to what was done in it.
func (f *Fetcher) BooksHome(ctx context.Context, layout []ResolvedSection, libraryID, userID int, profileID string, filter catalog.AccessFilter, format string, finishedSince time.Time) (*BooksHome, error) {
	row := func(id string, kind SectionType) ResolvedSection {
		return ResolvedSection{ID: "books-home-" + id, SectionType: kind, ItemLimit: booksHomeRowLimit}
	}
	allFormats := rowAccess(filter, &libraryID, nil, nil)
	filter = filter.InBookFormat(format)
	fetch := func(ctx context.Context, section ResolvedSection) (SectionWithItems, error) {
		return f.FetchOne(ctx, section, &libraryID, nil, userID, profileID, filter)
	}
	query := catalog.NextInSeriesQuery{UserID: userID, ProfileID: profileID, Limit: booksHomeRowLimit, Access: allFormats.InBookFormat(format)}
	home := &BooksHome{InProgress: SectionWithItems{ResolvedSection: row("in-progress", SectionContinueWatching), ItemMeta: map[string]SectionItemMeta{}}}

	var started []SectionWithItems
	var next []catalog.NextInSeriesResult
	parts, partsCtx := errgroup.WithContext(ctx)
	parts.Go(func() error {
		for _, section := range layout {
			if section.SectionType != SectionContinueWatching {
				continue
			}
			section.ItemLimit = booksHomeRowLimit
			found, err := fetch(partsCtx, section)
			if err != nil {
				return fmt.Errorf("reading the books in progress: %w", err)
			}
			started = append(started, found)
		}
		return nil
	})
	continuesSeries := slices.ContainsFunc(layout, func(section ResolvedSection) bool { return section.SectionType == SectionNextInSeries })
	if continuesSeries {
		parts.Go(func() (err error) {
			next, err = f.AudiobookNextRepo.ListNextInSeries(partsCtx, query)
			return err
		})
	}
	parts.Go(func() (err error) {
		home.Watchlist, err = fetch(partsCtx, row("watchlist", SectionWatchlist))
		return err
	})
	parts.Go(func() error {
		ids, total, err := f.AudiobookNextRepo.ListFinishedBooks(partsCtx, query, finishedSince)
		if err != nil {
			return err
		}
		home.Finished, err = f.booksInOrder(partsCtx, row("finished", SectionCustomFilter), ids, libraryID, filter)
		home.Finished.TotalCount = total
		return err
	})
	if err := parts.Wait(); err != nil {
		return nil, err
	}
	home.addStarted(started)
	if err := f.addSeries(ctx, home, next, query, libraryID, continuesSeries); err != nil {
		return nil, err
	}
	if len(home.InProgress.Items) == 0 {
		suggested := home.Watchlist
		if len(suggested.Items) == 0 {
			var err error
			newest := row("newest", SectionRecentlyAdded)
			newest.ItemLimit = 1
			if suggested, err = fetch(ctx, newest); err != nil {
				return nil, err
			}
		}
		suggested.ID, suggested.Items = "books-home-suggested", slices.Clip(suggested.Items[:min(len(suggested.Items), 1)])
		home.Suggested = suggested
	}
	if format != "" {
		query.Access = allFormats
		if err := f.countOtherFormat(ctx, home, query); err != nil {
			return nil, err
		}
	}
	var ids []string
	for _, series := range home.series() {
		for _, book := range series.Books {
			ids = append(ids, book.ContentID)
		}
	}
	var err error
	home.SeriesBooks, err = f.booksInOrder(ctx, row("series", SectionCustomFilter), ids, libraryID, filter)
	return home, err
}

func (home *BooksHome) series() []*BooksHomeSeries {
	var all []*BooksHomeSeries
	if home.Current != nil {
		all = append(all, home.Current)
	}
	for _, some := range [][]BooksHomeSeries{home.Next, home.New} {
		for i := range some {
			all = append(all, &some[i])
		}
	}
	return all
}

// countOtherFormat takes the books that the library has only in the format that home
// does not show off the missing ones. query reads both formats.
func (f *Fetcher) countOtherFormat(ctx context.Context, home *BooksHome, query catalog.NextInSeriesQuery) error {
	byName := map[string]*BooksHomeSeries{}
	var names []string
	for _, series := range home.series() {
		byName[strings.ToLower(series.Name)] = series
		names = append(names, series.Name)
	}
	places, err := f.AudiobookNextRepo.ListSeriesPlaces(ctx, query, names)
	for _, place := range places {
		if series := byName[strings.ToLower(place.Name)]; series != nil {
			series.MissingPositions = place.MissingPositions()
		}
	}
	return err
}

// addStarted merges the Continue rows by when each book was last used. A book has
// one card, that of the format used last.
func (home *BooksHome) addStarted(rows []SectionWithItems) {
	type card struct {
		item *models.MediaItem
		meta SectionItemMeta
	}
	var cards []card
	for _, row := range rows {
		for _, item := range row.Items {
			cards = append(cards, card{item, row.ItemMeta[item.ContentID]})
		}
	}
	slices.SortStableFunc(cards, func(a, b card) int { return b.meta.SortTimestamp.Compare(a.meta.SortTimestamp) })
	seen := map[string]bool{}
	for _, card := range cards {
		if book := cmp.Or(card.meta.WorkID, card.item.ContentID); !seen[book] {
			seen[book] = true
			home.InProgress.Items = append(home.InProgress.Items, card.item)
			home.InProgress.ItemMeta[card.item.ContentID] = card.meta
		}
	}
	home.InProgress.TotalCount = len(home.InProgress.Items)
}

// addSeries fills the series of home. next are those the profile can go on with.
func (f *Fetcher) addSeries(ctx context.Context, home *BooksHome, next []catalog.NextInSeriesResult, query catalog.NextInSeriesQuery, libraryID int, continues bool) error {
	started := make([]string, len(home.InProgress.Items))
	for i, item := range home.InProgress.Items {
		started[i] = cmp.Or(home.InProgress.ItemMeta[item.ContentID].WorkID, item.ContentID)
	}
	seriesOf, err := f.AudiobookNextRepo.SeriesOfBooks(ctx, query, started)
	if err != nil {
		return err
	}
	inProgress := map[string]bool{}
	for _, name := range seriesOf {
		inProgress[strings.ToLower(name)] = true
	}
	current := ""
	if len(started) > 0 {
		current = seriesOf[started[0]]
	}
	var names []string
	upNext := map[string]string{}
	for _, waiting := range next {
		if len(names) < booksHomeSeriesLimit && !inProgress[strings.ToLower(waiting.SeriesName)] {
			names, upNext[waiting.SeriesName] = append(names, waiting.SeriesName), waiting.ContentID
		}
	}
	if current != "" {
		names, upNext[current] = append(names, current), started[0]
	}
	places, err := f.AudiobookNextRepo.ListSeriesPlaces(ctx, query, names)
	if err != nil {
		return err
	}
	for _, place := range places {
		series := booksHomeSeries(place, upNext[place.Name])
		switch {
		case place.Name != current:
			home.Next = append(home.Next, series)
		case len(place.Books) > 1:
			home.Current = &series
		}
	}
	if !continues || len(started)+len(home.Next) > 0 {
		return nil
	}
	query.Limit = booksHomeNewSeriesLimit
	places, err = f.AudiobookNextRepo.ListNewSeries(ctx, query, libraryID)
	for _, place := range places {
		home.New = append(home.New, booksHomeSeries(place, place.Books[0].ContentID))
	}
	return err
}

// booksHomeSeries picks the books of place that the page shows: the last finished
// ones, and nextID with those after it that are not finished.
func booksHomeSeries(place catalog.SeriesPlace, nextID string) BooksHomeSeries {
	series := BooksHomeSeries{Name: place.Name, NextID: nextID, BookCount: len(place.Books), MissingPositions: place.MissingPositions()}
	var finished, ahead []catalog.SeriesPlaceBook
	reached := false
	for _, book := range place.Books {
		if book.Finished {
			series.FinishedCount++
		}
		switch {
		case book.ContentID == nextID:
			reached = true
			ahead = append(ahead, book)
		case book.Finished:
			finished = append(finished, book)
		case reached:
			ahead = append(ahead, book)
		}
	}
	series.HasMore = len(ahead) > booksHomeSeriesBooks
	series.Books = slices.Concat(finished[max(len(finished)-booksHomeFinishedShown, 0):], ahead[:min(len(ahead), booksHomeSeriesBooks)])
	// A book finished out of turn stands after nextID.
	slices.SortStableFunc(series.Books, func(a, b catalog.SeriesPlaceBook) int { return cmp.Compare(a.Position, b.Position) })
	return series
}

// booksInOrder is a row of the books ids, in that order.
func (f *Fetcher) booksInOrder(ctx context.Context, section ResolvedSection, ids []string, libraryID int, filter catalog.AccessFilter) (SectionWithItems, error) {
	items, err := f.fetchItemsInListOrder(ctx, ids, 0, &libraryID, nil, filter)
	return SectionWithItems{ResolvedSection: section, Items: items, TotalCount: len(items)}, err
}
