package handlers

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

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
	// shown is the edition the viewer is shown the book's text and cover from.
	shown string
	// playable are the editions with a file they may play.
	playable []string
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
}

// loadBookTargets resolves the books among ids. Access is decided on each
// edition by itself: a book's own rating and age say nothing.
func (h *ItemsHandler) loadBookTargets(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]*bookTarget, error) {
	if h.books == nil {
		return nil, nil
	}
	visible, err := catalog.VisibleEditions(ctx, h.books.pool, ids, filter)
	if err != nil || len(visible) == 0 {
		return nil, err
	}
	bookIDs := slices.Collect(maps.Keys(visible))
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
	shown, err := catalog.ShownEditions(ctx, h.books.pool, bookIDs, filter)
	if err != nil {
		return nil, err
	}
	playable, err := catalog.PlayableEditions(ctx, h.books.pool, bookIDs, filter)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]*bookTarget, len(editions))
	for bookID, of := range editions {
		target := &bookTarget{item: byID[bookID], shown: shown[bookID], playable: playable[bookID]}
		if target.item == nil {
			continue
		}
		for _, edition := range of {
			if item := byID[edition.ContentID]; item != nil {
				target.editions = append(target.editions, bookEdition{item, slices.Contains(visible[bookID], edition)})
			}
		}
		if slices.ContainsFunc(target.editions, func(edition bookEdition) bool { return edition.visible }) {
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

// playOf is the edition that the play button of a book opens, for what describes
// or marks the book: of the visible ones, one that is playable. A book without a
// file has no such button, and any visible edition stands in.
func playOf(visible []catalog.BookEdition, playable []string, shown string, progress map[string]editionProgress) string {
	noFile := func(edition catalog.BookEdition) bool { return !slices.Contains(playable, edition.ContentID) }
	if having := slices.DeleteFunc(slices.Clone(visible), noFile); len(having) > 0 {
		visible = having
	}
	return catalog.PlayEdition(visible, shown, lastUses(progress))
}

// playEdition is playOf for the book.
func (t *bookTarget) playEdition(progress map[string]editionProgress) bookEdition {
	var visible []catalog.BookEdition
	for _, edition := range t.editions {
		if edition.visible {
			visible = append(visible, catalog.BookEdition{ContentID: edition.ContentID, Type: edition.Type})
		}
	}
	play := playOf(visible, t.playable, t.shown, progress)
	return t.editions[slices.IndexFunc(t.editions, func(edition bookEdition) bool { return edition.ContentID == play })]
}

// choose sets the editions that marking the book writes: the one its play
// button opens, or every finished one when unmarking, also those the viewer may
// not see. Otherwise nobody could undo a book they finished in a library or
// format that was switched off since.
func (t *bookTarget) choose(played bool, progress map[string]editionProgress) {
	t.played = played
	if played {
		t.changed = []bookEdition{t.playEdition(progress)}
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

// bookUserData is the profile's progress on a book. It is finished when any
// edition is. Everything else comes from the editions the viewer may see: in
// progress when any is, and the position in the one that its play button opens.
func (h *ItemsHandler) bookUserData(ctx context.Context, v ItemViewer, bookID string) *catalog.SeasonUserData {
	editions, err := h.books.editionsOf(ctx, []string{bookID})
	if err != nil {
		return nil
	}
	progress, err := h.readEditionProgress(ctx, v.accountID(ctx), v.ProfileID, editions[bookID])
	if err != nil || len(progress) == 0 {
		return nil
	}
	visible, err := catalog.VisibleEditions(ctx, h.books.pool, []string{bookID}, v.Access)
	if err != nil {
		return nil
	}
	playable, err := catalog.PlayableEditions(ctx, h.books.pool, []string{bookID}, v.Access)
	if err != nil {
		return nil
	}
	var seen []catalog.BookEdition
	finished, inProgress, usedAny := false, false, false
	for _, edition := range editions[bookID] {
		p, used := progress[edition.ContentID]
		finished = finished || used && p.userData.Played
		if slices.Contains(visible[bookID], edition) {
			seen = append(seen, edition)
			usedAny = usedAny || used
			inProgress = inProgress || used && p.userData.IsInProgress
		}
	}
	if !usedAny && !finished {
		return nil
	}
	userData := catalog.SeasonUserData{}
	if p, used := progress[playOf(seen, playable[bookID], "", progress)]; used {
		userData = *p.userData
	}
	userData.Played, userData.IsInProgress = finished, inProgress
	return &userData
}
