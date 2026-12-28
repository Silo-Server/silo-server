package handlers

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// itemTypeBook is a book, whose editions are audiobooks and ebooks. A favorite,
// watchlist entry, rating or collection entry is the book's; progress and
// history are the editions'.
const itemTypeBook = "book"

// BookEditions reads which editions a book has and which book an edition
// belongs to. A nil one knows no books.
type BookEditions struct {
	pool    *pgxpool.Pool
	works   *bookworks.Service
	details *catalog.DetailService
}

// NewBookEditions returns nil without a pool.
func NewBookEditions(pool *pgxpool.Pool) *BookEditions {
	if pool == nil {
		return nil
	}
	return &BookEditions{
		pool:    pool,
		works:   bookworks.NewService(pool),
		details: catalog.NewDetailService(catalog.NewItemRepository(pool), nil, nil, nil, nil),
	}
}

// shownTo returns a finished page of items as the viewer may read it: a book has
// the title, cover and text of an edition they may see. Every list of cards passes
// here before anything is made of its items, cached rows too. Browse and detail
// pages have this step in the catalog.
func (b *BookEditions) shownTo(ctx context.Context, items []*models.MediaItem, filter catalog.AccessFilter) []*models.MediaItem {
	if b == nil {
		return items
	}
	return b.details.ShowBooksTo(ctx, items, filter)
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

// withVisibleBooks is withBooks for ids that can include editions the viewer may not
// see, which it leaves out: no event may name them.
func (b *BookEditions) withVisibleBooks(ctx context.Context, ids []string, filter catalog.AccessFilter) []string {
	state, err := b.stateOf(ctx, ids)
	if err != nil {
		return nil // Nothing says which are editions. Clients refresh when they next open the item.
	}
	if len(state) == 0 {
		return ids
	}
	books := slices.Compact(slices.Sorted(maps.Values(state)))
	visible, _ := catalog.VisibleEditions(ctx, b.pool, books, filter) // After an error, only the books are named.
	named := slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		book, isEdition := state[id]
		return isEdition && !slices.ContainsFunc(visible[book], func(edition catalog.BookEdition) bool { return edition.ContentID == id })
	})
	return append(named, books...)
}

// ErrBookNotEdition refuses a position, or anything else that belongs to one edition,
// on the ID of a book: no edition would show it.
var ErrBookNotEdition = errors.New("the item is a book, not one of its editions")

// refuseBook returns ErrBookNotEdition when id is a book.
func (b *BookEditions) refuseBook(ctx context.Context, id string) error {
	editions, err := b.editionsOf(ctx, []string{id})
	if err == nil && len(editions[id]) > 0 {
		err = ErrBookNotEdition
	}
	return err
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

// BookRatings reads the rating of a book for callers that may name an edition.
// Writes find the book themselves.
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

// bookTarget is a book in a watched-state operation. A viewer who may see none
// of its editions does not find it.
type bookTarget struct {
	item     *models.MediaItem
	editions []bookEdition
	// offered are the visible editions as the book's page has them, or its card in a list
	// of one format.
	offered []catalog.CardEdition
	// changed are the editions that a mark writes, and played how; see choose.
	changed []bookEdition
	played  bool
}

// bookEdition is an edition of a book. One the viewer may not see counts for
// whether they finished the book, which is their own history, but no answer or
// event may name it.
type bookEdition struct {
	*models.MediaItem
	visible bool
	// finished is set on the changed edition of a mark that it already has.
	finished bool
}

// loadBookTargets resolves the books among ids. Access is decided on each
// edition by itself: a book's own rating and age say nothing. As on its page, a book
// opened from a library offers the editions there, when files are kept to the library
// and it has any.
func (h *ItemsHandler) loadBookTargets(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]*bookTarget, error) {
	if h.books == nil {
		return nil, nil
	}
	offered, err := catalog.PageEditions(ctx, h.books.pool, ids, filter)
	if err != nil {
		return nil, err
	}
	if filter.PresentationLibraryID != nil && filter.ScopeFilesToLibrary {
		elsewhere := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return len(offered[id]) > 0 })
		others, err := catalog.PageEditions(ctx, h.books.pool, elsewhere, filter.WithoutPresentationLibrary())
		if err != nil {
			return nil, err
		}
		if offered == nil {
			offered = others
		} else {
			maps.Copy(offered, others)
		}
	}
	if len(offered) == 0 {
		return nil, nil
	}
	bookIDs := slices.Collect(maps.Keys(offered))
	editions, err := h.books.editionsOf(ctx, bookIDs)
	if err != nil {
		return nil, err
	}
	var editionIDs []string
	for _, of := range editions {
		for _, edition := range of {
			editionIDs = append(editionIDs, edition.ContentID)
		}
	}
	items, err := h.itemRepo.GetByIDs(ctx, slices.Concat(bookIDs, editionIDs))
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, item := range items {
		byID[item.ContentID] = item
	}
	targets := make(map[string]*bookTarget, len(editions))
	for bookID, of := range editions {
		target := &bookTarget{item: byID[bookID]}
		if target.item == nil {
			continue
		}
		target.offered = slices.DeleteFunc(offered[bookID], func(edition catalog.CardEdition) bool { return byID[edition.ContentID] == nil })
		for _, edition := range of {
			if item := byID[edition.ContentID]; item != nil {
				visible := slices.ContainsFunc(target.offered, func(offered catalog.CardEdition) bool { return offered.ContentID == edition.ContentID })
				target.editions = append(target.editions, bookEdition{MediaItem: item, visible: visible})
			}
		}
		if target.offered = editionsInFormat(target.offered, filter.BookFormat); len(target.offered) > 0 {
			targets[bookID] = target
		}
	}
	return targets, nil
}

// editionProgress is what a profile did with one edition.
type editionProgress struct {
	userData *catalog.SeasonUserData
	usedAt   time.Time
}

// ratio is how far the profile is into the edition, nil unless it is part way.
func (p editionProgress) ratio() *float64 {
	at := p.userData
	if at == nil || at.Played || at.PositionSeconds <= 0 || at.DurationSeconds <= 0 {
		return nil
	}
	return new(min(at.PositionSeconds/at.DurationSeconds, 1))
}

func (p editionProgress) finished() bool { return p.userData != nil && p.userData.Played }

// editionProgressStore is where a profile's progress on editions is. Without
// audiobooks there is no profile.
type editionProgressStore struct {
	userID     int
	profileID  string
	audiobooks userstore.UserStore
	ebooks     EbookReaderProgressLister
}

func (h *ItemsHandler) editionProgressStore(ctx context.Context, userID int, profileID string) editionProgressStore {
	store, _ := h.userStoreFor(ctx, userID, profileID)
	return editionProgressStore{userID: userID, profileID: profileID, audiobooks: store, ebooks: h.ebookProgressStore}
}

func (h *ItemsHandler) readEditionProgress(ctx context.Context, userID int, profileID string, editions []catalog.BookEdition) (map[string]editionProgress, error) {
	return h.editionProgressStore(ctx, userID, profileID).read(ctx, editions)
}

// read returns the profile's progress on audiobooks and ebooks. Editions it
// never opened are left out.
func (s editionProgressStore) read(ctx context.Context, editions []catalog.BookEdition) (map[string]editionProgress, error) {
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
		if s.audiobooks == nil {
			return nil, errors.New("user store not found")
		}
		listened, err := userstore.ListProgressWithCompletedHistory(ctx, s.audiobooks, s.profileID, audiobooks)
		if err != nil {
			return nil, err
		}
		for id, p := range listened {
			usedAt, _ := time.Parse(time.RFC3339, p.UpdatedAt)
			progress[id] = editionProgress{userData: leafUserDataFromProgress(&p), usedAt: usedAt}
		}
	}
	if len(ebooks) > 0 && s.ebooks != nil {
		read, err := s.ebooks.ListByContentIDs(ctx, s.userID, s.profileID, ebooks)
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

// lastUses is when the profile last used each edition in progress.
func lastUses(progress map[string]editionProgress) map[string]time.Time {
	uses := make(map[string]time.Time, len(progress))
	for id, p := range progress {
		uses[id] = p.usedAt
	}
	return uses
}

// choose sets the editions that marking the book writes: the one its page describes
// (catalog.DescribedEdition), or every finished one when unmarking, also those the
// viewer may not see. Otherwise nobody could undo a book they finished in a library or
// format that was switched off since.
func (t *bookTarget) choose(played bool, progress map[string]editionProgress) {
	t.played = played
	if played {
		described := catalog.DescribedEdition(t.offered, lastUses(progress))
		t.changed = slices.DeleteFunc(slices.Clone(t.editions), func(edition bookEdition) bool { return edition.ContentID != described.ContentID })
		for i := range t.changed {
			t.changed[i].finished = progress[described.ContentID].finished()
		}
		return
	}
	for _, edition := range t.editions {
		if p, used := progress[edition.ContentID]; used && p.userData.Played {
			t.changed = append(t.changed, edition)
		}
	}
}

// named returns the IDs of the changed editions that an answer or event may
// name.
func (t *bookTarget) named() []string {
	var ids []string
	for _, edition := range t.changed {
		if edition.visible {
			ids = append(ids, edition.ContentID)
		}
	}
	return ids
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
	ebooks, err := h.prepareBookEbooks(ctx, userID, profileID, book, filter)
	if err != nil {
		return err
	}
	var listened []watchstate.LeafWatchTarget
	var cleared []string
	for _, edition := range book.changed {
		switch {
		case edition.Type == itemTypeEbook:
		case played:
			duration, err := h.audiobookDurationSeconds(ctx, edition.ContentID, edition.Runtime, filter)
			if err != nil {
				return err
			}
			listened = append(listened, watchstate.LeafWatchTarget{MediaItemID: edition.ContentID, DurationSeconds: duration, RecordRewatch: recordRewatch})
		default:
			cleared = append(cleared, edition.ContentID)
		}
	}
	var unwatched userstore.ResolveUnwatched
	if len(cleared) > 0 {
		unwatched = userstore.UnwatchIDs(cleared...)
	}
	return h.applyWatchedMarks(ctx, userID, profileID, listened, unwatched, ebooks)
}

// prepareBookEbooks returns the marks of the ebooks that choose chose, and finds out
// all that can refuse one. An ebook that is finished already stays as it is, with the
// time it was finished.
func (h *ItemsHandler) prepareBookEbooks(ctx context.Context, userID int, profileID string, book *bookTarget, filter catalog.AccessFilter) ([]EbookMark, error) {
	var marks []EbookMark
	for _, edition := range book.changed {
		if edition.Type != itemTypeEbook || edition.finished {
			continue
		}
		mark, err := h.prepareEbookMark(ctx, userID, profileID, edition.ContentID, book.played, filter)
		if err != nil {
			return nil, err
		}
		marks = append(marks, mark)
	}
	return marks, nil
}

// applyWatchedMarks writes the marks of a request together (see userstore.AlsoWrite for
// the ebooks), and then tells who follows them.
func (h *ItemsHandler) applyWatchedMarks(ctx context.Context, userID int, profileID string, watched []watchstate.LeafWatchTarget, unwatched userstore.ResolveUnwatched, ebooks []EbookMark) error {
	var also userstore.AlsoWrite
	ebooksStored := false
	if len(ebooks) > 0 {
		also = func(ctx context.Context, tx pgx.Tx) error {
			err := h.ebookReadStateStore.WriteMarks(ctx, tx, ebooks)
			ebooksStored = err == nil && tx == nil
			return err
		}
	}
	result, err := h.watchState.ApplyManualWatchedBatch(ctx, userID, profileID, watched, unwatched, time.Now().UTC(), also)
	if err == nil || ebooksStored {
		var read []string
		for _, mark := range ebooks {
			if !mark.Cleared {
				read = append(read, mark.Progress.ContentID)
			}
		}
		h.watchState.NotifyCompleted(ctx, userID, profileID, read...)
	}
	if err != nil {
		return err
	}
	if len(result.Entries) > 0 {
		h.dispatchLocalWatchEvent(ctx, watchsync.LocalWatchEventMarkedWatched, userID, profileID, result)
	}
	return nil
}

// bookUserData is the profile's progress on a book. It is finished when any
// edition is. Everything else comes from the editions the viewer may see: in
// progress when any is, and the position in the one that its page describes. That
// is a time, so there is none when that one is an ebook.
func (h *ItemsHandler) bookUserData(ctx context.Context, v ItemViewer, bookID string) *catalog.SeasonUserData {
	editions, err := h.books.editionsOf(ctx, []string{bookID})
	if err != nil {
		return nil
	}
	progress, err := h.readEditionProgress(ctx, v.accountID(ctx), v.ProfileID, editions[bookID])
	if err != nil || len(progress) == 0 {
		return nil
	}
	offered, err := catalog.PageEditions(ctx, h.books.pool, []string{bookID}, v.Access)
	if err != nil {
		return nil
	}
	finished, inProgress, usedAny := false, false, false
	for _, p := range progress {
		finished = finished || p.userData.Played
	}
	for _, edition := range offered[bookID] {
		if p, used := progress[edition.ContentID]; used {
			usedAny = true
			inProgress = inProgress || p.userData.IsInProgress
		}
	}
	if !usedAny && !finished {
		return nil
	}
	userData := catalog.SeasonUserData{}
	if described := catalog.DescribedEdition(offered[bookID], lastUses(progress)); described != nil {
		if p, used := progress[described.ContentID]; used {
			userData = *p.userData
		}
		if described.Type == itemTypeEbook {
			userData.PositionSeconds, userData.DurationSeconds = 0, 0
		}
	}
	userData.Played, userData.IsInProgress = finished, inProgress
	return &userData
}
