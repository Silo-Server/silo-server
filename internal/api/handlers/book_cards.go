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
	// PlayContentID is the edition that the card's play button opens, "" when none
	// has a file.
	PlayContentID string
	// Formats are audiobook and ebook, in that order, as far as the book has them.
	Formats []string
	// Format is that of the edition the rest describes (catalog.DescribedEdition).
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
	// Audiobook is the audiobook to play and describe on a device that cannot open
	// the ebook which the rest is about; nil when the rest is about an audiobook, or
	// the book has none with a file.
	Audiobook *BookCardAudiobook
}

// BookCardAudiobook is what a BookCardView says about an audiobook beside the ebook
// it describes. Its members mean what they do there.
type BookCardAudiobook struct {
	ContentID       string
	DurationSeconds int
	ProgressRatio   *float64
}

// bookCards describes the books among items for their cards. An item that is no
// book costs nothing. libraryIDs are the libraries the cards are from, if they
// are from any (see catalog.CardEditions).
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
		cards[bookID] = newBookCard(of, used, access.BookFormat)
	}
	return cards
}

func newBookCard(editions []catalog.CardEdition, progress map[string]editionProgress, format string) *BookCardView {
	card := describeBook(editions, progress, format)
	if slices.ContainsFunc(editions, func(edition catalog.CardEdition) bool { return progress[edition.ContentID].finished() }) {
		return card.withoutProgress()
	}
	return card
}

// describeBook opens and describes an edition in format, for a list about one, when the
// book has any. Such a card opens nothing while the format has no file.
func describeBook(editions []catalog.CardEdition, progress map[string]editionProgress, format string) *BookCardView {
	card := &BookCardView{}
	uses := lastUses(progress)
	among := editionsInFormat(editions, format)
	if opened := catalog.OpenedEdition(among, "", uses); opened != nil {
		card.PlayContentID = opened.ContentID
	}
	for _, format := range []string{itemTypeAudiobook, itemTypeEbook} {
		if slices.ContainsFunc(editions, func(edition catalog.CardEdition) bool { return edition.Type == format }) {
			card.Formats = append(card.Formats, format)
		}
	}
	edition := catalog.DescribedEdition(among, uses)
	card.Format, card.DurationSeconds, card.PageCount = edition.Type, edition.DurationSeconds, edition.PageCount
	card.ProgressRatio = progress[edition.ContentID].ratio()
	if edition.Type == itemTypeAudiobook {
		if card.ProgressRatio != nil {
			at := progress[edition.ContentID].userData
			card.PositionSeconds, card.PositionOfSeconds = new(at.PositionSeconds), new(at.DurationSeconds)
		}
		return card
	}
	if audiobook := catalog.OpenedEdition(editions, itemTypeAudiobook, uses); audiobook != nil {
		card.Audiobook = &BookCardAudiobook{ContentID: audiobook.ContentID, DurationSeconds: audiobook.DurationSeconds, ProgressRatio: progress[audiobook.ContentID].ratio()}
	}
	return card
}

// editionsInFormat are the editions that a card in a list of format is about: those in it,
// or all without a format or when the book has none.
func editionsInFormat(editions []catalog.CardEdition, format string) []catalog.CardEdition {
	in := slices.DeleteFunc(slices.Clone(editions), func(edition catalog.CardEdition) bool { return edition.Type != format })
	if len(in) == 0 {
		return editions
	}
	return in
}

// applyBookCard fills a card that listItemUserStates already gave its state. A
// card is finished or part way, never both: a book finished in any edition has
// no progress.
func (r *itemListResponse) applyBookCard(card *BookCardView) {
	if card = card.unlessPlayed(r.UserState); card != nil {
		r.PlayContentID, r.Book, r.PositionSeconds, r.DurationSeconds = card.PlayContentID, card, card.PositionSeconds, card.PositionOfSeconds
	}
}

// applyBookCard is itemListResponse's for the cards of rows.
func (r *sectionItemResponse) applyBookCard(card *BookCardView) {
	if card = card.unlessPlayed(r.UserState); card != nil {
		r.PlayContentID, r.Book, r.PositionSeconds, r.DurationSeconds = card.PlayContentID, card, card.PositionSeconds, card.PositionOfSeconds
	}
}

func (c *BookCardView) unlessPlayed(state *itemUserStateResponse) *BookCardView {
	if c == nil || state == nil || !state.Played {
		return c
	}
	return c.withoutProgress()
}

// withoutProgress is the card of a book that the profile finished in any edition.
func (c *BookCardView) withoutProgress() *BookCardView {
	finished := *c
	finished.ProgressRatio, finished.PositionSeconds, finished.PositionOfSeconds = nil, nil, nil
	if c.Audiobook != nil {
		audiobook := *c.Audiobook
		audiobook.ProgressRatio = nil
		finished.Audiobook = &audiobook
	}
	return &finished
}

// setBookSortMetrics replaces in metrics the values of the books among items, for
// a sort by what their editions have, in a list of mediaScope. A finished book has no
// progress, as a finished movie has none.
//
// A failed read is logged and leaves the books without a value.
func (h *ItemsHandler) setBookSortMetrics(ctx context.Context, items []*models.MediaItem, sortField, mediaScope string, libraryIDs []int, access catalog.AccessFilter, states map[string]*itemUserStateResponse, metrics map[string]*sortMetricsResponse) {
	bookIDs := booksAmong(items)
	if len(bookIDs) == 0 || !catalog.SortsBooksByEditions(sortField) || h.browseRepo == nil || h.browseRepo.Pool() == nil {
		return
	}
	values, err := catalog.BookSortValues(ctx, h.browseRepo.Pool(), bookIDs, sortField, mediaScope, libraryIDs, access)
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
