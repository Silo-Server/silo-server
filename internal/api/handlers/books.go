package handlers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// itemTypeBook is a book, whose editions are audiobooks and ebooks. A favorite,
// watchlist entry, rating or collection entry is the book's; progress and
// history are the editions'.
const itemTypeBook = "book"

// BookEditions reads which editions a book has and which book an edition
// belongs to. A nil one knows no books.
type BookEditions struct {
	pool  *pgxpool.Pool
	works *bookworks.Service
}

// NewBookEditions returns nil without a pool.
func NewBookEditions(pool *pgxpool.Pool) *BookEditions {
	if pool == nil {
		return nil
	}
	return &BookEditions{pool: pool, works: bookworks.NewService(pool)}
}

func (b *BookEditions) editionsOf(ctx context.Context, bookIDs []string) (map[string][]catalog.BookEdition, error) {
	if b == nil || len(bookIDs) == 0 {
		return nil, nil
	}
	return catalog.EditionsOfBooks(ctx, b.pool, bookIDs)
}

// stateOf returns which item keeps the favorite, rating and collection entries
// of each of ids.
func (b *BookEditions) stateOf(ctx context.Context, ids []string) (userstore.BookState, error) {
	if b == nil || len(ids) == 0 {
		return nil, nil
	}
	state, _, err := b.works.StateItems(ctx, ids)
	return state, err
}

// onBooks runs a write that names its rows by ID, for stores that do not know
// books. A link that commits meanwhile can move a row away from under it, so it
// runs again when the IDs lead elsewhere afterwards; write must allow that.
func (b *BookEditions) onBooks(ctx context.Context, ids []string, write func(userstore.BookState) error) error {
	state, err := b.stateOf(ctx, ids)
	if err != nil {
		return err
	}
	for range 5 {
		writeErr := write(state)
		now, err := b.stateOf(ctx, ids)
		if err != nil {
			return errors.Join(writeErr, err)
		}
		if maps.Equal(state, now) {
			return writeErr
		}
		state = now
	}
	return fmt.Errorf("books of %q kept changing", ids)
}

// withBooks returns ids followed by the books of the editions among them, for
// telling clients whose state changed: it shows on both.
func (b *BookEditions) withBooks(ctx context.Context, ids ...string) []string {
	state, err := b.stateOf(ctx, ids)
	if err != nil {
		return ids // Clients refresh the book when they next open it.
	}
	out := slices.Clone(ids)
	for _, id := range ids {
		if book := state.Of(id); !slices.Contains(out, book) {
			out = append(out, book)
		}
	}
	return out
}

// playedAfter is the played state an event reports for an item after a mark.
// marked is false for the book of an edition that was marked. That book is
// played when the edition is, but after an unmark another edition may still be
// finished, so the event leaves the state out and clients ask.
func playedAfter(played, marked bool) *bool {
	if !played && !marked {
		return nil
	}
	return &played
}

// BookRatings keeps ratings on books for callers that may name an edition.
// Inserts find the book in the database; a read or delete by ID does not.
type BookRatings struct {
	*catalog.RatingsRepo
	books *BookEditions
}

// NewBookRatings wraps the ratings table for callers that may name an edition
// of a book.
func NewBookRatings(repo *catalog.RatingsRepo, books *BookEditions) *BookRatings {
	return &BookRatings{RatingsRepo: repo, books: books}
}

func (r *BookRatings) Get(ctx context.Context, userID int, profileID, mediaItemID string) (*catalog.UserRating, error) {
	rating, err := r.RatingsRepo.Get(ctx, userID, profileID, mediaItemID)
	if err != nil || rating != nil {
		return rating, err
	}
	state, err := r.books.stateOf(ctx, []string{mediaItemID})
	if err != nil || len(state) == 0 {
		return nil, err
	}
	if rating, err = r.RatingsRepo.Get(ctx, userID, profileID, state.Of(mediaItemID)); rating != nil {
		rating.MediaItemID = mediaItemID
	}
	return rating, err
}

func (r *BookRatings) Delete(ctx context.Context, userID int, profileID, mediaItemID string) error {
	return r.books.onBooks(ctx, []string{mediaItemID}, func(state userstore.BookState) error {
		return r.RatingsRepo.Delete(ctx, userID, profileID, state.Of(mediaItemID))
	})
}

// PatchBatch rates a book once when set names several of its editions: the
// last one counts.
func (r *BookRatings) PatchBatch(ctx context.Context, userID int, profileID string, set []catalog.RatingBatchEntry, removeIDs []string) error {
	ids := slices.Clone(removeIDs)
	for _, entry := range set {
		ids = append(ids, entry.MediaItemID)
	}
	return r.books.onBooks(ctx, ids, func(state userstore.BookState) error {
		if len(state) == 0 {
			return r.RatingsRepo.PatchBatch(ctx, userID, profileID, set, removeIDs)
		}
		scores := make(map[string]int, len(set))
		for _, entry := range set {
			scores[state.Of(entry.MediaItemID)] = entry.Score
		}
		entries := make([]catalog.RatingBatchEntry, 0, len(scores))
		for id, score := range scores {
			entries = append(entries, catalog.RatingBatchEntry{MediaItemID: id, Score: score})
		}
		return r.RatingsRepo.PatchBatch(ctx, userID, profileID, entries, state.All(removeIDs))
	})
}

// bookTarget is a book in a watched-state operation, with the editions the
// viewer may see. A book none of whose editions they may see is not found.
type bookTarget struct {
	item     *models.MediaItem
	editions []*models.MediaItem
	// shown is the edition the book shows its text and cover from.
	shown string
	// changed are the editions that a mark writes, and played how; see choose.
	changed []*models.MediaItem
	played  bool
}

// loadBookTargets resolves the books among ids. Access is decided on each
// edition by itself: a book's own rating and age say nothing.
func (h *ItemsHandler) loadBookTargets(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]*bookTarget, error) {
	editions, err := h.books.editionsOf(ctx, ids)
	if err != nil || len(editions) == 0 {
		return nil, err
	}
	bookIDs := slices.Collect(maps.Keys(editions))
	var editionIDs []string
	for _, of := range editions {
		for _, edition := range of {
			editionIDs = append(editionIDs, edition.ContentID)
		}
	}
	visible, err := h.itemRepo.EnsureAccessibleIDs(ctx, editionIDs, filter)
	if err != nil {
		return nil, err
	}
	items, err := h.itemRepo.GetByIDs(ctx, slices.Concat(bookIDs, editionIDs))
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		byID[item.ContentID] = item
	}
	shown, err := h.books.shownEditions(ctx, bookIDs)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]*bookTarget, len(editions))
	for bookID, of := range editions {
		target := &bookTarget{item: byID[bookID], shown: shown[bookID]}
		for _, edition := range of {
			if item := byID[edition.ContentID]; item != nil && visible[edition.ContentID] {
				target.editions = append(target.editions, item)
			}
		}
		if target.item != nil && len(target.editions) > 0 {
			targets[bookID] = target
		}
	}
	return targets, nil
}

func (b *BookEditions) shownEditions(ctx context.Context, bookIDs []string) (map[string]string, error) {
	rows, err := b.pool.Query(ctx, `
		SELECT work_content_id, source_edition_id FROM book_works
		WHERE work_content_id = ANY($1::text[]) AND source_edition_id IS NOT NULL`, bookIDs)
	if err != nil {
		return nil, fmt.Errorf("reading the editions books show: %w", err)
	}
	works, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Book, Edition string }])
	if err != nil {
		return nil, fmt.Errorf("reading the editions books show: %w", err)
	}
	shown := make(map[string]string, len(works))
	for _, work := range works {
		shown[work.Book] = work.Edition
	}
	return shown, nil
}

// editionProgress is what a profile did with one edition.
type editionProgress struct {
	userData *catalog.SeasonUserData
	usedAt   time.Time
}

// readEditionProgress reads the profile's progress on audiobooks and ebooks.
// Editions it never opened are left out.
func (h *ItemsHandler) readEditionProgress(ctx context.Context, userID int, profileID string, editions []catalog.BookEdition) (map[string]editionProgress, error) {
	var audiobooks, ebooks []string
	for _, edition := range editions {
		if edition.Type == itemTypeEbook {
			ebooks = append(ebooks, edition.ContentID)
		} else {
			audiobooks = append(audiobooks, edition.ContentID)
		}
	}
	progress := make(map[string]editionProgress, len(editions))
	if len(audiobooks) > 0 {
		store, ok := h.userStoreFor(ctx, userID, profileID)
		if !ok {
			return nil, errors.New("user store not found")
		}
		listened, err := userstore.ListProgressWithCompletedHistory(ctx, store, profileID, audiobooks)
		if err != nil {
			return nil, err
		}
		for id, p := range listened {
			usedAt, _ := time.Parse(time.RFC3339, p.UpdatedAt)
			progress[id] = editionProgress{userData: leafUserDataFromProgress(&p), usedAt: usedAt}
		}
	}
	if len(ebooks) > 0 && h.ebookProgressStore != nil {
		read, err := h.ebookProgressStore.ListByContentIDs(ctx, userID, profileID, ebooks)
		if err != nil {
			return nil, err
		}
		for id, p := range read {
			if userData := ebookUserData(p); userData != nil {
				progress[id] = editionProgress{userData: userData, usedAt: p.UpdatedAt}
			}
		}
	}
	return progress, nil
}

// lastUsed returns which of editions the profile used last, "" when it used
// none of them.
func lastUsed(editions []catalog.BookEdition, progress map[string]editionProgress) string {
	last := ""
	for _, edition := range editions {
		p, used := progress[edition.ContentID]
		if used && (last == "" || p.usedAt.After(progress[last].usedAt)) {
			last = edition.ContentID
		}
	}
	return last
}

// playEdition is the edition a book's play button opens: the one the profile
// used last, else the one the book shows its text and cover from, else its
// first, among those the viewer may see.
func (t *bookTarget) playEdition(progress map[string]editionProgress) *models.MediaItem {
	for _, id := range []string{lastUsed(t.refs(), progress), t.shown} {
		for _, edition := range t.editions {
			if edition.ContentID == id {
				return edition
			}
		}
	}
	return t.editions[0]
}

// choose sets the editions that marking the book writes: the one its play
// button opens, or every finished one when unmarking.
func (t *bookTarget) choose(played bool, progress map[string]editionProgress) {
	t.played = played
	if played {
		t.changed = []*models.MediaItem{t.playEdition(progress)}
		return
	}
	for _, edition := range t.editions {
		if p, used := progress[edition.ContentID]; used && p.userData.Played {
			t.changed = append(t.changed, edition)
		}
	}
}

func (t *bookTarget) refs() []catalog.BookEdition {
	refs := make([]catalog.BookEdition, len(t.editions))
	for i, edition := range t.editions {
		refs[i] = catalog.BookEdition{ContentID: edition.ContentID, Type: edition.Type}
	}
	return refs
}

// setBookWatchedState marks a book finished or not, on its editions.
func (h *ItemsHandler) setBookWatchedState(ctx context.Context, userID int, profileID string, book *bookTarget, played, recordRewatch bool, filter catalog.AccessFilter) error {
	progress, err := h.readEditionProgress(ctx, userID, profileID, book.refs())
	if err != nil {
		return err
	}
	book.choose(played, progress)
	var audiobooks []watchedLeafTarget
	for _, edition := range book.changed {
		if edition.Type == itemTypeEbook {
			if err := h.setEbookReadState(ctx, userID, profileID, edition.ContentID, played, filter); err != nil {
				return err
			}
			continue
		}
		leaf := watchedLeafTarget{ContentID: edition.ContentID}
		if played {
			if leaf.DurationSeconds, err = h.audiobookDurationSeconds(ctx, edition.ContentID, edition.Runtime, filter); err != nil {
				return err
			}
		}
		audiobooks = append(audiobooks, leaf)
	}
	if len(audiobooks) == 0 {
		return nil
	}
	if played {
		return h.markLeafTargetsWatched(ctx, userID, profileID, audiobooks, recordRewatch)
	}
	return h.markLeafTargetsUnwatched(ctx, userID, profileID, audiobooks)
}

// bookUserData is the profile's progress on a book: finished when any edition
// is, in progress when any is, and the position in the edition used last.
func (h *ItemsHandler) bookUserData(ctx context.Context, userID int, profileID, bookID string) *catalog.SeasonUserData {
	editions, err := h.books.editionsOf(ctx, []string{bookID})
	if err != nil {
		return nil
	}
	progress, err := h.readEditionProgress(ctx, userID, profileID, editions[bookID])
	if err != nil || len(progress) == 0 {
		return nil
	}
	userData := *progress[lastUsed(editions[bookID], progress)].userData
	for _, p := range progress {
		userData.Played = userData.Played || p.userData.Played
		userData.IsInProgress = userData.IsInProgress || p.userData.IsInProgress
	}
	return &userData
}
