package handlers

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/models"
)

// BookCardView is what the card of a book says about its editions, of those the
// viewer may see.
type BookCardView struct {
	// Formats are audiobook and ebook, in that order, as far as the book has them.
	Formats []string
	// Format is that of the edition the rest describes, the one that the card's
	// play button opens (playOf).
	Format string
	// DurationSeconds is an audiobook's length and PageCount an ebook's, 0 when
	// unknown.
	DurationSeconds, PageCount int
	// ProgressRatio is how far the profile is into that edition, nil unless it is
	// part way. A finished book has none.
	ProgressRatio *float64
	// PositionSeconds and PositionOfSeconds are the place in an audiobook that is
	// part way and the length it was measured against, for the card's own position.
	PositionSeconds, PositionOfSeconds *float64
}

// bookCards describes the books among items for their cards. An item that is no
// book costs nothing. libraryIDs are the libraries the cards are from, if they
// are from any.
//
// A failed read is logged and leaves the cards without it.
func (b *BookEditions) bookCards(ctx context.Context, items []*models.MediaItem, libraryIDs []int, access catalog.AccessFilter, progress editionProgressStore) map[string]*BookCardView {
	if b == nil {
		return nil
	}
	bookIDs := booksAmong(items)
	if len(bookIDs) == 0 {
		return nil
	}
	editions, err := catalog.CardEditions(ctx, b.pool, bookIDs, libraryIDs, access)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "describing the editions on book cards failed", "component", "api", "error", err)
		return nil
	}
	var all []catalog.BookEdition
	for _, of := range editions {
		for _, edition := range of {
			all = append(all, edition.BookEdition)
		}
	}
	var used map[string]editionProgress
	if progress.audiobooks != nil {
		if used, err = progress.read(ctx, all); err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "reading the progress on book cards failed", "component", "api", "error", err)
		}
	}
	cards := make(map[string]*BookCardView, len(editions))
	for bookID, of := range editions {
		cards[bookID] = newBookCard(of, used)
	}
	return cards
}

func newBookCard(editions []catalog.CardEdition, progress map[string]editionProgress) *BookCardView {
	card := &BookCardView{}
	var all []catalog.BookEdition
	var playable []string
	shown := ""
	for _, edition := range editions {
		all = append(all, catalog.BookEdition{ContentID: edition.ContentID, Type: edition.Type})
		if edition.Playable {
			playable = append(playable, edition.ContentID)
		}
		if edition.Shown {
			shown = edition.ContentID
		}
	}
	for _, format := range []string{itemTypeAudiobook, itemTypeEbook} {
		if slices.ContainsFunc(editions, func(edition catalog.CardEdition) bool { return edition.Type == format }) {
			card.Formats = append(card.Formats, format)
		}
	}
	play := playOf(all, playable, shown, progress)
	edition := editions[slices.IndexFunc(editions, func(edition catalog.CardEdition) bool { return edition.ContentID == play })]
	card.Format, card.DurationSeconds, card.PageCount = edition.Type, edition.DurationSeconds, edition.PageCount
	if p, ok := progress[edition.ContentID]; ok && !p.userData.Played && p.userData.PositionSeconds > 0 && p.userData.DurationSeconds > 0 {
		card.ProgressRatio = new(min(p.userData.PositionSeconds/p.userData.DurationSeconds, 1))
		if edition.Type == itemTypeAudiobook {
			card.PositionSeconds, card.PositionOfSeconds = new(p.userData.PositionSeconds), new(p.userData.DurationSeconds)
		}
	}
	return card
}

// applyBookCard fills a card that listItemUserStates already gave its state. A
// card is finished or part way, never both: a book finished in any edition has
// no progress.
func (r *itemListResponse) applyBookCard(card *BookCardView) {
	if card = card.unlessPlayed(r.UserState); card != nil {
		r.Book, r.PositionSeconds, r.DurationSeconds = card, card.PositionSeconds, card.PositionOfSeconds
	}
}

// applyBookCard is itemListResponse's for the cards of rows.
func (r *sectionItemResponse) applyBookCard(card *BookCardView) {
	if card = card.unlessPlayed(r.UserState); card != nil {
		r.Book, r.PositionSeconds, r.DurationSeconds = card, card.PositionSeconds, card.PositionOfSeconds
	}
}

func (c *BookCardView) unlessPlayed(state *itemUserStateResponse) *BookCardView {
	if c == nil || state == nil || !state.Played {
		return c
	}
	finished := *c
	finished.ProgressRatio, finished.PositionSeconds, finished.PositionOfSeconds = nil, nil, nil
	return &finished
}

// setBookSortMetrics replaces in metrics the values of the books among items, for
// a sort by what their editions have. A finished book has no progress, as a
// finished movie has none.
//
// A failed read is logged and leaves the books without a value.
func (h *ItemsHandler) setBookSortMetrics(ctx context.Context, items []*models.MediaItem, sortField string, libraryIDs []int, access catalog.AccessFilter, states map[string]*itemUserStateResponse, metrics map[string]*sortMetricsResponse) {
	bookIDs := booksAmong(items)
	if len(bookIDs) == 0 || !catalog.SortsBooksByEditions(sortField) || h.browseRepo == nil || h.browseRepo.Pool() == nil {
		return
	}
	values, err := catalog.BookSortValues(ctx, h.browseRepo.Pool(), bookIDs, sortField, libraryIDs, access)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "reading what books are sorted by failed", "component", "api", "sort", sortField, "error", err)
	}
	for _, id := range bookIDs {
		delete(metrics, id)
		value, ok := values[id]
		if !ok {
			continue
		}
		state := states[id]
		switch whole := int(value.Number); {
		case sortField == "date_viewed":
			metrics[id] = &sortMetricsResponse{ViewedAt: value.At.UTC().Format(time.RFC3339)}
		case sortField == "progress" && (state == nil || !state.Played):
			metrics[id] = &sortMetricsResponse{ProgressRatio: new(min(value.Number, 1))}
		case sortField == "runtime" && whole > 0:
			metrics[id] = &sortMetricsResponse{RuntimeMinutes: &whole}
		case sortField == "bitrate" && whole > 0:
			metrics[id] = &sortMetricsResponse{BitrateKbps: &whole}
		case sortField == "plays":
			metrics[id] = &sortMetricsResponse{PlayCount: &whole}
		}
	}
}

// booksAmong returns the IDs of the books among items, each once.
func booksAmong(items []*models.MediaItem) []string {
	var ids []string
	for _, item := range items {
		if item != nil && item.Type == itemTypeBook && !slices.Contains(ids, item.ContentID) {
			ids = append(ids, item.ContentID)
		}
	}
	return ids
}
