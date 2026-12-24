package handlers

import (
	"context"
	"log/slog"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/models"
)

// BookCardView is what the card of a book says about its editions, of those the
// viewer may see.
type BookCardView struct {
	// Formats are audiobook and ebook, in that order, as far as the book has them.
	Formats []string
	// Format is that of the edition the rest describes: the one the profile used
	// last, else the one the book shows its text and cover from, else the first.
	Format string
	// DurationSeconds is an audiobook's length and PageCount an ebook's, 0 when
	// unknown.
	DurationSeconds, PageCount int
	// ProgressRatio is how far the profile is into that edition, nil unless it is
	// part way. A finished book has none.
	ProgressRatio *float64
	// position and positionOf are the place in an audiobook that is part way and
	// the length it was measured against, for the card's own position.
	position, positionOf *float64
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
	var bookIDs []string
	for _, item := range items {
		if item != nil && item.Type == itemTypeBook && !slices.Contains(bookIDs, item.ContentID) {
			bookIDs = append(bookIDs, item.ContentID)
		}
	}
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
	ids := make([]string, len(editions))
	for i, edition := range editions {
		ids[i] = edition.ContentID
	}
	for _, format := range []string{itemTypeAudiobook, itemTypeEbook} {
		if slices.ContainsFunc(editions, func(edition catalog.CardEdition) bool { return edition.Type == format }) {
			card.Formats = append(card.Formats, format)
		}
	}
	described := max(0, slices.IndexFunc(editions, func(edition catalog.CardEdition) bool { return edition.Shown }))
	if last := lastUsed(ids, progress); last != "" {
		described = slices.Index(ids, last)
	}
	edition := editions[described]
	card.Format, card.DurationSeconds, card.PageCount = edition.Type, edition.DurationSeconds, edition.PageCount
	if p, ok := progress[edition.ContentID]; ok && !p.userData.Played && p.userData.PositionSeconds > 0 && p.userData.DurationSeconds > 0 {
		card.ProgressRatio = new(min(p.userData.PositionSeconds/p.userData.DurationSeconds, 1))
		if edition.Type == itemTypeAudiobook {
			card.position, card.positionOf = new(p.userData.PositionSeconds), new(p.userData.DurationSeconds)
		}
	}
	return card
}

// applyBookCard fills a card that listItemUserStates already gave its state. A
// card is finished or part way, never both: a book finished in any edition has
// no progress.
func (r *itemListResponse) applyBookCard(card *BookCardView) {
	if card = card.unlessPlayed(r.UserState); card != nil {
		r.Book, r.PositionSeconds, r.DurationSeconds = card, card.position, card.positionOf
	}
}

// applyBookCard is itemListResponse's for the cards of rows.
func (r *sectionItemResponse) applyBookCard(card *BookCardView) {
	if card = card.unlessPlayed(r.UserState); card != nil {
		r.Book, r.PositionSeconds, r.DurationSeconds = card, card.position, card.positionOf
	}
}

func (c *BookCardView) unlessPlayed(state *itemUserStateResponse) *BookCardView {
	if c == nil || state == nil || !state.Played {
		return c
	}
	finished := *c
	finished.ProgressRatio, finished.position, finished.positionOf = nil, nil, nil
	return &finished
}
