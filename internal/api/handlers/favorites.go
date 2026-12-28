package handlers

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
	"github.com/Silo-Server/silo-server/internal/watchstate"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

type personalDataItemRepository interface {
	GetByID(ctx context.Context, contentID string) (*models.MediaItem, error)
	GetByIDs(ctx context.Context, contentIDs []string) ([]*models.MediaItem, error)
	ListSeriesIDs(ctx context.Context, contentIDs []string) ([]string, error)
	EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
	EnsureAccessibleIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) (map[string]bool, error)
}

// listedIDsChecker is the listing form of EnsureAccessibleIDs: it also leaves
// out an item in no library (catalog.ItemRepository.EnsureListedIDs).
type listedIDsChecker interface {
	EnsureListedIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) (map[string]bool, error)
}

type LocalListEventDispatcher interface {
	HandleLocalListEvent(ctx context.Context, event watchsync.LocalListEvent) error
}

// PersonalDataHandler handles favorites, watchlist, and history endpoints.
type PersonalDataHandler struct {
	storeProvider       userstore.UserStoreProvider
	itemRepo            personalDataItemRepository
	episodeRepo         *catalog.EpisodeRepository
	seasonRepo          *catalog.SeasonRepository
	detailSvc           *catalog.DetailService
	EventsHub           *evt.Hub
	localListDispatcher LocalListEventDispatcher
	signalsNotifier     SignalsChangedNotifier
	ebookProgressStore  EbookReaderProgressLister
	books               *BookEditions
	watchlistTitles     *watchlist.Titles
}

// NewPersonalDataHandler creates a new PersonalDataHandler.
func NewPersonalDataHandler(provider userstore.UserStoreProvider, itemRepo personalDataItemRepository) *PersonalDataHandler {
	return &PersonalDataHandler{
		storeProvider: provider,
		itemRepo:      itemRepo,
	}
}

// SetDetailService configures the detail service for image URL resolution.
func (h *PersonalDataHandler) SetDetailService(svc *catalog.DetailService) {
	h.detailSvc = svc
}

// SetBookEditions configures how the handler finds a book's editions.
func (h *PersonalDataHandler) SetBookEditions(books *BookEditions) {
	h.books = books
}

func (h *PersonalDataHandler) SetEbookReaderProgressStore(store EbookReaderProgressLister) {
	h.ebookProgressStore = store
}

// SetSignalsChangedNotifier configures where changes to a profile's
// recommendation signals are reported. Without it they are not reported.
func (h *PersonalDataHandler) SetSignalsChangedNotifier(notifier SignalsChangedNotifier) {
	h.signalsNotifier = notifier
}

func (h *PersonalDataHandler) SetEpisodeRepo(repo *catalog.EpisodeRepository) {
	h.episodeRepo = repo
}

func (h *PersonalDataHandler) SetSeasonRepo(repo *catalog.SeasonRepository) {
	h.seasonRepo = repo
}

func (h *PersonalDataHandler) SetLocalListEventDispatcher(dispatcher LocalListEventDispatcher) {
	h.localListDispatcher = dispatcher
}

// --- Response types ---

type historyRemovalTargetRequest struct {
	ContentID string `json:"content_id"`
	Scope     string `json:"scope"`
}

const (
	historyRemovalScopeItem = "item"
	historyRemovalScopeShow = "show"
)

// --- Favorites ---

// PersonalListViewer is the identity a personal-list seam acts as: the
// account and profile the list belongs to, the viewer access filter that
// hides items the profile may not see, and the artwork size of the cards.
type PersonalListViewer struct {
	UserID    int
	ProfileID string
	Access    catalog.AccessFilter
	ImageSize imagesize.Size
	// ImageWidths are per-slot target widths overriding ImageSize; only the
	// native v2 API carries them.
	ImageWidths imagesize.Widths
}

// Artwork is the viewer's artwork preference.
func (v PersonalListViewer) Artwork() imagesize.Request {
	return imagesize.Request{Size: v.ImageSize, Widths: v.ImageWidths}
}

// ListFavoritesPage is the keyset form of ListFavorites the v2 listing
// uses: at most limit of the entries the viewer may see, ordered by
// (added_at DESC, media_item_id DESC) strictly after the key (nil = from the
// newest row), and their cards in the same order, resolved exactly as
// ListFavorites resolves them. See visibleListPage for why hidden entries
// are skipped rather than returned.
func (h *PersonalDataHandler) ListFavoritesPage(ctx context.Context, viewer PersonalListViewer, after *userstore.ListKey, limit int) ([]userstore.Favorite, []CollectionItemView, error) {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	favorites, err := visibleListPage(ctx, h, viewer, after, limit, personalListSource[userstore.Favorite]{
		list: catalog.PersonalListFavorites, store: store, failure: "Failed to list favorites",
		read: func(after *userstore.ListKey, n int) ([]userstore.Favorite, error) {
			return store.ListFavoritesPage(ctx, viewer.ProfileID, after, n)
		},
		keyOf: func(f userstore.Favorite) userstore.ListKey {
			return userstore.ListKey{AddedAt: f.AddedAt, MediaItemID: f.MediaItemID}
		},
		fromRow: func(r catalog.PersonalListRow) userstore.Favorite {
			return userstore.Favorite{ProfileID: r.ProfileID, MediaItemID: r.MediaItemID, AddedAt: r.AddedAt}
		},
	})
	if err != nil {
		return nil, nil, err
	}
	items, err := resolveItems(h, ctx, viewer, favorites, func(f userstore.Favorite) string { return f.MediaItemID })
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve favorite items")
	}
	return favorites, items, nil
}

// GetFavorite answers the profile's favorite entry for an item the viewer
// may see. found is false when the item is not a favorite; an item the
// viewer may not see is a 404 error, as v1 answers it.
func (h *PersonalDataHandler) GetFavorite(ctx context.Context, viewer PersonalListViewer, itemID string) (entry userstore.Favorite, found bool, err error) {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return userstore.Favorite{}, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := h.ensureAccessibleItem(ctx, itemID, viewer.Access); err != nil {
		return userstore.Favorite{}, false, itemLookupError(ctx, itemID, err)
	}
	fav, err := store.GetFavorite(ctx, viewer.ProfileID, itemID)
	if err != nil {
		return userstore.Favorite{}, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check favorite")
	}
	if fav == nil {
		return userstore.Favorite{}, false, nil
	}
	return *fav, true, nil
}

// AddFavorite adds an item the viewer may see to the profile's favorites.
// Listeners hear only about an add that inserted the row: adding an item
// that is already a favorite succeeds and notifies nobody, so a retried add
// repeats no side effect.
func (h *PersonalDataHandler) AddFavorite(ctx context.Context, viewer PersonalListViewer, itemID string) error {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := h.ensureAccessibleItem(ctx, itemID, viewer.Access); err != nil {
		return itemLookupError(ctx, itemID, err)
	}
	added, err := store.AddFavorite(ctx, viewer.ProfileID, itemID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to add favorite")
	}
	if added {
		h.notifyListChange(ctx, watchsync.ListKindFavorites, watchsync.ListChangeAdded, viewer, itemID)
	}
	return nil
}

// RemoveFavorite removes an item from the profile's favorites. Removing an
// item that is not a favorite succeeds and notifies nobody, so a retried
// remove converges and repeats no side effect. No access check runs: the
// item may have left the viewer's scope since it was added, and the profile
// must still be able to drop it.
func (h *PersonalDataHandler) RemoveFavorite(ctx context.Context, viewer PersonalListViewer, itemID string) error {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	removed, err := store.RemoveFavorite(ctx, viewer.ProfileID, itemID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to remove favorite")
	}
	if removed {
		h.notifyListChange(ctx, watchsync.ListKindFavorites, watchsync.ListChangeRemoved, viewer, itemID)
	}
	return nil
}

// listChangeNoticeTimeout bounds the notices for one committed favorites or
// watchlist change, which no longer end with the request.
const listChangeNoticeTimeout = 30 * time.Second

// notifyListChange tells every listener about a favorites or watchlist row a
// write inserted or deleted: connected watch providers, the profile's
// recommendations, and the profile's clients. The row is already committed,
// so the notices run on a context the request's cancellation does not reach.
// A client that disconnects now would retry, and its retry changes no row and
// sends nothing.
func (h *PersonalDataHandler) notifyListChange(ctx context.Context, list watchsync.ListKind, change watchsync.ListChange, viewer PersonalListViewer, itemID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listChangeNoticeTimeout)
	defer cancel()
	h.dispatchLocalListEvent(ctx, list, change, viewer.UserID, viewer.ProfileID, itemID)
	notifySignalsChanged(ctx, h.signalsNotifier, viewer.UserID, viewer.ProfileID)
	member := change == watchsync.ListChangeAdded
	state, stateChange := userStateEventState{IsFavorite: &member}, "favorite"
	if list == watchsync.ListKindWatchlist {
		state, stateChange = userStateEventState{InWatchlist: &member}, "watchlist"
	}
	for _, id := range h.books.withBooks(ctx, itemID) {
		publishUserStateEvent(ctx, h.EventsHub, viewer.UserID, viewer.ProfileID, id, "", stateChange, state)
	}
}

func (h *PersonalDataHandler) dispatchLocalListEvent(ctx context.Context, list watchsync.ListKind, change watchsync.ListChange, userID int, profileID string, itemID string) {
	if h == nil || h.localListDispatcher == nil || h.itemRepo == nil {
		return
	}
	item, err := h.itemRepo.GetByID(ctx, itemID)
	if err != nil || item == nil {
		return
	}
	listItem := watchsync.LocalFavorite{
		MediaItemID: item.ContentID,
		Kind:        item.Type,
		Title:       item.Title,
		Year:        item.Year,
		IMDbID:      item.ImdbID,
		TMDBID:      item.TmdbID,
		TVDBID:      item.TvdbID,
		FavoritedAt: time.Now().UTC(),
	}
	_ = h.localListDispatcher.HandleLocalListEvent(ctx, watchsync.LocalListEvent{
		List:      list,
		Change:    change,
		UserID:    userID,
		ProfileID: profileID,
		Items:     []watchsync.LocalFavorite{listItem},
	})
}

// --- Watchlist ---

// ListWatchlistPage is the keyset form of ListWatchlist the v2 listing
// uses: at most limit of the entries the viewer may see, ordered by
// (added_at DESC, media_item_id DESC) strictly after the key (nil = from the
// newest row), and their cards (fully-watched series hidden) in the same
// order. See visibleListPage for why hidden entries are skipped rather than
// returned. A fully-watched series stays an entry without a card: the
// profile can see it, so a cursor naming it reveals nothing.
func (h *PersonalDataHandler) ListWatchlistPage(ctx context.Context, viewer PersonalListViewer, after *userstore.ListKey, limit int) ([]userstore.WatchlistEntry, []CollectionItemView, error) {
	// Once per traversal, on the first page; see ListWatchlist.
	if after == nil {
		h.promoteWatchlist(ctx, viewer)
	}
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	entries, err := visibleListPage(ctx, h, viewer, after, limit, personalListSource[userstore.WatchlistEntry]{
		list: catalog.PersonalListWatchlist, store: store, failure: "Failed to list watchlist",
		read: func(after *userstore.ListKey, n int) ([]userstore.WatchlistEntry, error) {
			return store.ListWatchlistPage(ctx, viewer.ProfileID, after, n)
		},
		keyOf: func(e userstore.WatchlistEntry) userstore.ListKey {
			return userstore.ListKey{AddedAt: e.AddedAt, MediaItemID: e.MediaItemID}
		},
		fromRow: func(r catalog.PersonalListRow) userstore.WatchlistEntry {
			return userstore.WatchlistEntry{ProfileID: r.ProfileID, MediaItemID: r.MediaItemID, AddedAt: r.AddedAt}
		},
	})
	if err != nil {
		return nil, nil, err
	}
	visible, err := h.filterHiddenWatchlistSeries(ctx, store, viewer.ProfileID, append([]userstore.WatchlistEntry(nil), entries...))
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to filter watchlist")
	}
	items, err := resolveItems(h, ctx, viewer, visible, func(e userstore.WatchlistEntry) string { return e.MediaItemID })
	if err != nil {
		return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve watchlist items")
	}
	return entries, items, nil
}

// listScanBatchMax caps how many store rows visibleListPage reads in one
// query once it starts reading past hidden entries.
const listScanBatchMax = 400

// personalListSource is how visibleListPage reads one personal list: its
// table for the single-query path, and the user store's own keyset read
// for the fallback.
type personalListSource[E any] struct {
	list    catalog.PersonalList
	store   userstore.UserStore
	failure string
	read    func(after *userstore.ListKey, n int) ([]E, error)
	keyOf   func(E) userstore.ListKey
	fromRow func(catalog.PersonalListRow) E
}

// visiblePersonalListReader answers a page of visible list entries in one
// query. *catalog.ItemRepository implements it.
type visiblePersonalListReader interface {
	ListVisiblePersonalPage(ctx context.Context, list catalog.PersonalList, userID int, profileID string, filter catalog.AccessFilter, after *userstore.ListKey, limit int) ([]catalog.PersonalListRow, error)
}

// visibleListPage answers at most limit entries of a personal list that the
// viewer may see, after the key, in store order. An entry is kept by the
// rule the cards use (a catalog item the viewer may see, or an episode of a
// series the viewer may see), so every entry answered has a card unless a
// later filter (the watchlist's fully-watched series) drops it.
//
// The v2 listings build their next cursor from the last entry of a page and
// decide has_more from a limit+1 probe. A cursor payload is signed but not
// encrypted, so a cursor built from a hidden entry would name a title the
// viewer may not see, and a page of hidden entries would come back empty
// with has_more true. Skipping hidden entries here closes both.
//
// With the PostgreSQL user store the lists sit beside the catalog, and one
// query applies the access filter (ListVisiblePersonalPage), so a page is a
// single index-ordered read however many hidden entries come before it.
// A SQLite user store has no catalog to join, so there the store's keyset
// pages are read and checked in batches: the first asks for limit rows,
// each further one is four times larger up to listScanBatchMax, and the
// total is bounded by the list's length. Either way an empty library
// allowlist reads nothing. The store's own list queries stay unfiltered
// because recommendations read the same lists without an access filter.
func visibleListPage[E any](ctx context.Context, h *PersonalDataHandler, viewer PersonalListViewer, after *userstore.ListKey, limit int, src personalListSource[E]) ([]E, error) {
	if h.itemRepo == nil {
		// No catalog to check against: answer the store page as is.
		rows, err := src.read(after, limit)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", src.failure)
		}
		return rows, nil
	}
	if viewer.Access.AllowedLibraryIDs != nil && len(viewer.Access.AllowedLibraryIDs) == 0 {
		return nil, nil
	}
	if reader, ok := h.itemRepo.(visiblePersonalListReader); ok && userstore.HasCatalogSQLState(src.store) {
		rows, err := reader.ListVisiblePersonalPage(ctx, src.list, viewer.UserID, viewer.ProfileID, viewer.Access, after, limit)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", src.failure)
		}
		out := make([]E, len(rows))
		for i, row := range rows {
			out[i] = src.fromRow(row)
		}
		return out, nil
	}
	kept := make([]E, 0, limit)
	batch := limit
	for len(kept) < limit {
		rows, err := src.read(after, batch)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", src.failure)
		}
		if len(rows) == 0 {
			break
		}
		ids := make([]string, len(rows))
		for i, row := range rows {
			ids[i] = src.keyOf(row).MediaItemID
		}
		visible, err := h.listEntriesVisible(ctx, ids, viewer.Access)
		if err != nil {
			return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to check item access")
		}
		for _, row := range rows {
			if len(kept) < limit && visible[src.keyOf(row).MediaItemID] {
				kept = append(kept, row)
			}
		}
		if len(rows) < batch {
			break
		}
		last := src.keyOf(rows[len(rows)-1])
		after = &last
		batch = min(max(batch*4, limit), max(limit, listScanBatchMax))
	}
	return kept, nil
}

// listEntriesVisible reports which of a personal list's item IDs get a card
// for the viewer, by the rule resolveItemsByIDs applies: a catalog item the
// access filter admits, or an episode whose parent series it admits.
// Favorites and the watchlist can hold episodes (jellycompat clients
// favorite them), and an episode card stands for the episode itself. As in
// ListVisiblePersonalPage, the item or series must also be in a library, so
// one the file removal grace holds is left out.
func (h *PersonalDataHandler) listEntriesVisible(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]bool, error) {
	visible, err := h.ensureListedIDs(ctx, ids, filter)
	if err != nil {
		return nil, err
	}
	if visible == nil {
		visible = map[string]bool{}
	}
	if h.episodeRepo == nil {
		return visible, nil
	}
	var rest []string
	for _, id := range ids {
		if !visible[id] {
			rest = append(rest, id)
		}
	}
	if len(rest) == 0 {
		return visible, nil
	}
	episodes, err := h.episodeRepo.GetByIDs(ctx, rest)
	if err != nil {
		return nil, err
	}
	if len(episodes) == 0 {
		return visible, nil
	}
	// Several episodes of one series share its access check.
	seriesIDs := make([]string, 0, len(episodes))
	seen := make(map[string]bool, len(episodes))
	for _, ep := range episodes {
		if !seen[ep.SeriesID] {
			seen[ep.SeriesID] = true
			seriesIDs = append(seriesIDs, ep.SeriesID)
		}
	}
	seriesVisible, err := h.ensureListedIDs(ctx, seriesIDs, filter)
	if err != nil {
		return nil, err
	}
	for _, ep := range episodes {
		if seriesVisible[ep.SeriesID] {
			visible[ep.ContentID] = true
		}
	}
	return visible, nil
}

// ensureListedIDs applies the item repository's listing check when it has
// one, and its by-ID check otherwise (test doubles without a catalog).
func (h *PersonalDataHandler) ensureListedIDs(ctx context.Context, ids []string, filter catalog.AccessFilter) (map[string]bool, error) {
	if listed, ok := h.itemRepo.(listedIDsChecker); ok {
		return listed.EnsureListedIDs(ctx, ids, filter)
	}
	return h.itemRepo.EnsureAccessibleIDs(ctx, ids, filter)
}

// VisibleItemIDs reports which of the given catalog items the viewer may see.
func (h *PersonalDataHandler) VisibleItemIDs(ctx context.Context, viewer PersonalListViewer, ids []string) (map[string]bool, error) {
	visible, err := h.itemRepo.EnsureAccessibleIDs(ctx, ids, viewer.Access)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to check item access")
	}
	return visible, nil
}

// ResolveCards answers the cards of the given catalog items the viewer may
// see, in the order given. Items the catalog no longer has or the viewer may
// not see have no card.
func (h *PersonalDataHandler) ResolveCards(ctx context.Context, viewer PersonalListViewer, ids []string) ([]CollectionItemView, error) {
	items, err := resolveItemsByIDs(h, ctx, viewer, ids)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve items")
	}
	return items, nil
}

// filterHiddenWatchlistSeries drops fully-watched series from a watchlist page.
// The entries stay in the store (and on synced providers) so a newly added
// episode makes the series reappear; only the display surface hides them.
func (h *PersonalDataHandler) filterHiddenWatchlistSeries(ctx context.Context, store userstore.UserStore, profileID string, entries []userstore.WatchlistEntry) ([]userstore.WatchlistEntry, error) {
	if h.episodeRepo == nil || len(entries) == 0 {
		return entries, nil
	}
	entryIDs := make([]string, 0, len(entries))
	for _, entry := range entries {
		entryIDs = append(entryIDs, entry.MediaItemID)
	}
	visibility := catalog.NewWatchlistVisibility(h.itemRepo, h.episodeRepo)
	hidden, err := visibility.HiddenSeriesIDs(ctx, store, profileID, entryIDs)
	if err != nil {
		return nil, err
	}
	if len(hidden) == 0 {
		return entries, nil
	}
	filtered := entries[:0]
	for _, entry := range entries {
		if _, ok := hidden[entry.MediaItemID]; !ok {
			filtered = append(filtered, entry)
		}
	}
	return filtered, nil
}

// GetWatchlistEntry answers the profile's watchlist entry for an item the
// viewer may see. found is false when the item is not on the watchlist; an
// item the viewer may not see is a 404 error, as v1 answers it.
func (h *PersonalDataHandler) GetWatchlistEntry(ctx context.Context, viewer PersonalListViewer, itemID string) (entry userstore.WatchlistEntry, found bool, err error) {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return userstore.WatchlistEntry{}, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := h.ensureAccessibleItem(ctx, itemID, viewer.Access); err != nil {
		return userstore.WatchlistEntry{}, false, itemLookupError(ctx, itemID, err)
	}
	h.promoteWatchlistItem(ctx, viewer, itemID)
	e, err := store.GetWatchlistEntry(ctx, viewer.ProfileID, itemID)
	if err != nil {
		return userstore.WatchlistEntry{}, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist")
	}
	if e == nil {
		return userstore.WatchlistEntry{}, false, nil
	}
	return *e, true, nil
}

// AddToWatchlist adds an item the viewer may see to the profile's
// watchlist. Listeners hear only about an add that inserted the row: adding
// an item that is already on it succeeds and notifies nobody, so a retried
// add repeats no side effect.
func (h *PersonalDataHandler) AddToWatchlist(ctx context.Context, viewer PersonalListViewer, itemID string) error {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := h.ensureAccessibleItem(ctx, itemID, viewer.Access); err != nil {
		return itemLookupError(ctx, itemID, err)
	}
	added, err := store.AddToWatchlist(ctx, viewer.ProfileID, itemID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to add to watchlist")
	}
	if added {
		h.notifyListChange(ctx, watchsync.ListKindWatchlist, watchsync.ListChangeAdded, viewer, itemID)
	}
	return nil
}

// RemoveFromWatchlist removes an item from the profile's watchlist.
// Removing an item that is not on it succeeds and notifies nobody, so a
// retried remove converges and repeats no side effect. No access check
// runs: the item may have left the viewer's scope since it was added, and
// the profile must still be able to drop it.
func (h *PersonalDataHandler) RemoveFromWatchlist(ctx context.Context, viewer PersonalListViewer, itemID string) error {
	return h.removeWatchlistEntry(ctx, viewer, itemID, "")
}

// --- History ---

// History seams: the v1 handlers and the v2 history operations share them.
// Each returns an *APIError on failure.

// HistoryRemovalTarget is one thing to hide from history: an item, or a
// season/episode widened to its show.
type HistoryRemovalTarget = historyRemovalTargetRequest

// HistoryCardView is one history card: the catalog card rendered for the
// display item (an episode collapses to its series) and the most recent
// watch record behind it.
type HistoryCardView struct {
	Item  CollectionItemView
	Entry userstore.WatchHistoryEntry
}

// HistoryPage is the keyset form of HistoryEntries: at most limit visible
// history rows strictly after the key in (watched_at DESC, id DESC) order,
// nil starting at the most recent watch. The v2 listHistory operation pages
// with it so a watch recorded or hidden mid-pagination never repeats or
// skips a row.
func (h *PersonalDataHandler) HistoryPage(ctx context.Context, userID int, profileID string, after *userstore.HistoryKey, limit int) ([]userstore.WatchHistoryEntry, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	entries, err := store.ListHistoryPage(ctx, profileID, after, limit)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list history")
	}
	return entries, nil
}

// HistoryPageCards keeps only the newest visible watch of each display card.
// Witnesses are selected across the whole group, not just the bounded raw
// page, so older repeats on later pages cannot emit that card again. The card
// sits on the witness's own row, which need not be the card's first row on
// the page: a completed play wins a same-second tie it can sort after.
func (h *PersonalDataHandler) HistoryPageCards(ctx context.Context, viewer SectionViewer, entries []userstore.WatchHistoryEntry) ([]HistoryCardView, error) {
	display, err := catalog.ResolveHistoryDisplayRows(ctx, entries, h.episodeRepo)
	if err != nil {
		return nil, err
	}
	groups, err := catalog.HistoryDisplayGroups(ctx, display, h.episodeRepo)
	if err != nil {
		return nil, err
	}
	store, err := h.storeProvider.ForUser(ctx, viewer.Access.UserID)
	if err != nil {
		return nil, err
	}
	witnesses, err := store.LatestHistoryIDs(ctx, viewer.Access.ProfileID, groups)
	if err != nil {
		return nil, err
	}
	latest := display[:0]
	for _, d := range display {
		if witnesses[d.DisplayID] == d.Entry.ID {
			latest = append(latest, d)
		}
	}
	return h.historyDisplayCards(ctx, viewer, latest)
}

func (h *PersonalDataHandler) historyDisplayCards(ctx context.Context, viewer SectionViewer, display []catalog.HistoryDisplayEntry) ([]HistoryCardView, error) {
	ids := make([]string, 0, len(display))
	for _, d := range display {
		ids = append(ids, d.DisplayID)
	}
	items, err := resolveItemsByIDs(h, ctx, PersonalListViewer{UserID: apimw.GetUserID(ctx), ProfileID: apimw.GetProfileID(ctx), Access: viewer.Access, ImageSize: viewer.ImageSize, ImageWidths: viewer.ImageWidths}, ids)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve history items")
	}
	byID := make(map[string]itemListResponse, len(items))
	for _, item := range items {
		byID[item.ContentID] = item
	}
	cards := make([]HistoryCardView, 0, len(items))
	for _, d := range display {
		item, ok := byID[d.DisplayID]
		if !ok {
			continue
		}
		cards = append(cards, HistoryCardView{Item: item, Entry: d.Entry})
	}
	if err := h.hideEditionsPlayed(ctx, viewer.Access, cards); err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve history items")
	}
	return cards, nil
}

// hideEditionsPlayed names the book in place of an edition that the profile played
// and may not see now.
func (h *PersonalDataHandler) hideEditionsPlayed(ctx context.Context, access catalog.AccessFilter, cards []HistoryCardView) error {
	var bookIDs []string
	for _, card := range cards {
		if card.Item.Type == itemTypeBook {
			bookIDs = append(bookIDs, card.Item.ContentID)
		}
	}
	if len(bookIDs) == 0 || h.books == nil {
		return nil
	}
	visible, err := catalog.VisibleEditions(ctx, h.books.pool, bookIDs, access)
	if err != nil {
		return err
	}
	for i, card := range cards {
		if card.Item.Type == itemTypeBook && !slices.ContainsFunc(visible[card.Item.ContentID], func(edition catalog.BookEdition) bool { return edition.ContentID == card.Entry.MediaItemID }) {
			cards[i].Entry.MediaItemID = card.Item.ContentID
		}
	}
	return nil
}

// RemoveHistory hides every watch of the targets from the profile's history
// and notifies the profile's sessions. Removing an already hidden item is a
// no-op, so a replay converges. A target the viewer can't reach, such as a
// title since deleted, is skipped; it is not found only when no target is left.
func (h *PersonalDataHandler) RemoveHistory(ctx context.Context, userID int, profileID string, filter catalog.AccessFilter, targets []HistoryRemovalTarget) error {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}

	mediaItemSet := make(map[string]struct{})
	mediaItemIDs := make([]string, 0, len(targets))
	addMediaItems := func(ids []string) {
		for _, mediaItemID := range ids {
			if _, ok := mediaItemSet[mediaItemID]; ok {
				continue
			}
			mediaItemSet[mediaItemID] = struct{}{}
			mediaItemIDs = append(mediaItemIDs, mediaItemID)
		}
	}
	var filelessIDs []string
	found := false
	for _, target := range targets {
		resolvedIDs, fileless, resolveErr := h.resolveHistoryRemovalMediaItemIDs(ctx, target, filter)
		if isNotFound(resolveErr) {
			continue
		}
		if resolveErr != nil {
			return fieldError("targets", resolveErr.Error())
		}
		found = true
		addMediaItems(resolvedIDs)
		filelessIDs = append(filelessIDs, fileless...)
	}
	if !found {
		return apiError(http.StatusNotFound, "not_found", "History target not found")
	}
	watchedFileless, err := watchstate.WatchedItemIDs(ctx, store, profileID, filelessIDs)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to remove history")
	}
	// Include every targeted missing episode in the party cleanup. Only
	// episodes with personal progress or plays need a personal cutoff.
	partyIDs := append(filelessIDs, mediaItemIDs...)
	addMediaItems(watchedFileless)
	if err := store.RemoveHistoryWithBookmarks(ctx, profileID, mediaItemIDs, partyIDs, time.Now().UTC()); err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to remove history")
	}

	notifySignalsChanged(ctx, h.signalsNotifier, userID, profileID)
	for _, mediaItemID := range h.books.withVisibleBooks(ctx, mediaItemIDs, filter) {
		publishUserStateEvent(
			ctx,
			h.EventsHub,
			userID,
			profileID,
			mediaItemID,
			"",
			"history",
			userStateEventState{},
		)
	}
	return nil
}

// --- Helpers ---

// resolveItems fetches full media item data for a list of entries.
// It preserves the order of the input slice and silently omits items not found in the catalog.
func resolveItems[T any](h *PersonalDataHandler, ctx context.Context, viewer PersonalListViewer, entries []T, getID func(T) string) ([]itemListResponse, error) {
	if len(entries) == 0 || h.itemRepo == nil {
		return []itemListResponse{}, nil
	}

	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = getID(e)
	}
	return resolveItemsByIDs(h, ctx, viewer, ids)
}

func resolveItemsByIDs(h *PersonalDataHandler, ctx context.Context, viewer PersonalListViewer, ids []string) ([]itemListResponse, error) {
	if len(ids) == 0 || h.itemRepo == nil {
		return []itemListResponse{}, nil
	}
	mediaItems, err := h.itemRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	// Index by content ID for order-preserving lookup.
	byID := make(map[string]*itemListResponse, len(mediaItems))
	filter := viewer.Access
	// Parsed once for the whole list; the calling handler has already rejected
	// an unrecognized value. Unset keeps the per-slot defaults below, which are
	// deliberately asymmetric (a featured poster beside a card backdrop); an
	// explicit size applies to every image in the response instead.
	art := viewer.Artwork()
	posterHint := requestVariantHint("featured", art.For(imagesize.SlotPoster))
	cardHint := requestVariantHint("card", art.For(imagesize.SlotBackdrop))
	itemIDs := make([]string, len(mediaItems))
	for i, mi := range mediaItems {
		itemIDs[i] = mi.ContentID
	}
	accessible, err := h.itemRepo.EnsureAccessibleIDs(ctx, itemIDs, filter)
	if err != nil {
		return nil, err
	}
	accessibleItems := make([]*models.MediaItem, 0, len(mediaItems))
	for _, mi := range mediaItems {
		if accessible[mi.ContentID] {
			accessibleItems = append(accessibleItems, mi)
		}
	}

	accessibleItems = h.books.shownTo(ctx, accessibleItems, filter)

	userStates := map[string]*itemUserStateResponse{}
	progress := editionProgressStore{userID: viewer.UserID, profileID: viewer.ProfileID, ebooks: h.ebookProgressStore}
	if store, profileID, ok := h.userStoreFor(ctx, viewer.UserID, viewer.ProfileID); ok {
		progress.audiobooks = store
		if resolvedStates, err := resolveItemUserStatesWithOptions(ctx, store, profileID, h.episodeRepo, accessibleItems, itemUserStateOptions{
			UserID:             viewer.UserID,
			EbookProgressStore: h.ebookProgressStore,
			Books:              h.books,
		}); err == nil {
			userStates = resolvedStates
		}
	}

	books := h.books.bookCards(ctx, accessibleItems, nil, filter, progress)
	// Card images resolve together once every card is built, in one batch per
	// hint, rather than one lookup each.
	var images listCardImages
	for _, mi := range accessibleItems {
		resp := itemListResponse{
			ContentID:         mi.ContentID,
			Type:              mi.Type,
			Title:             mi.Title,
			Year:              mi.Year,
			Genres:            mi.Genres,
			ContentRating:     mi.ContentRating,
			AdvisoryAge:       mi.AdvisoryAge,
			AdvisorySource:    mi.AdvisorySource,
			RatingIMDB:        mi.RatingIMDB,
			ImdbID:            mi.ImdbID,
			TmdbID:            mi.TmdbID,
			TvdbID:            mi.TvdbID,
			Overview:          mi.Overview,
			PosterThumbhash:   mi.PosterThumbhash,
			BackdropThumbhash: mi.BackdropThumbhash,
			EpisodeLabels:     mi.EpisodeLabels,
			UserState:         userStates[mi.ContentID],
		}
		resp.applyBookCard(books[mi.ContentID])
		images.add(&resp.PosterURL, sizedPosterPath(mi.PosterPath, art.For(imagesize.SlotPoster)), posterHint)
		images.add(&resp.BackdropURL, sizedCardBackdropPath(mi.BackdropPath, art.For(imagesize.SlotBackdrop)), cardHint)
		byID[mi.ContentID] = &resp
	}
	logoPaths := localizedLogoPaths(ctx, h.detailSvc, accessibleItems, filter)

	// Resolve any remaining IDs as episodes.
	if h.episodeRepo != nil {
		var unresolvedIDs []string
		for _, id := range ids {
			if _, ok := byID[id]; !ok {
				unresolvedIDs = append(unresolvedIDs, id)
			}
		}
		if len(unresolvedIDs) > 0 {
			episodes, epErr := h.episodeRepo.GetByIDs(ctx, unresolvedIDs)
			if epErr == nil && len(episodes) > 0 {
				// Gather parent series for poster/metadata fallback.
				seriesIDs := make([]string, 0, len(episodes))
				for _, ep := range episodes {
					seriesIDs = append(seriesIDs, ep.SeriesID)
				}
				parentItems, _ := h.itemRepo.GetByIDs(ctx, seriesIDs)
				parentByID := make(map[string]*models.MediaItem, len(parentItems))
				for _, mi := range parentItems {
					parentByID[mi.ContentID] = mi
				}
				parentLogoPaths := localizedLogoPaths(ctx, h.detailSvc, parentItems, filter)
				accessibleSeries, err := h.itemRepo.EnsureAccessibleIDs(ctx, seriesIDs, filter)
				if err != nil {
					return nil, err
				}

				for _, ep := range episodes {
					// Verify the parent series is accessible.
					if !accessibleSeries[ep.SeriesID] {
						continue
					}
					parent := parentByID[ep.SeriesID]
					resp := itemListResponse{
						ContentID:     ep.ContentID,
						Type:          itemTypeEpisode,
						Title:         ep.DisplayTitle(),
						SeriesID:      ep.SeriesID,
						SeasonNumber:  new(ep.SeasonNumber),
						EpisodeNumber: new(ep.EpisodeNumber),
						RatingIMDB:    ep.RatingIMDB,
						Overview:      ep.Overview,
					}
					// Use episode still as backdrop, fall back to parent series images.
					if ep.StillPath != "" {
						images.add(&resp.BackdropURL, sizedCardPath(ep.StillPath, artworkkey.ImageStill, art.For(imagesize.SlotBackdrop)), cardHint)
						resp.BackdropThumbhash = ep.StillThumbhash
					} else if parent != nil {
						images.add(&resp.BackdropURL, sizedCardBackdropPath(parent.BackdropPath, art.For(imagesize.SlotBackdrop)), cardHint)
						resp.BackdropThumbhash = parent.BackdropThumbhash
					}
					if parent != nil {
						images.add(&resp.PosterURL, sizedPosterPath(parent.PosterPath, art.For(imagesize.SlotPoster)), posterHint)
						resp.PosterThumbhash = parent.PosterThumbhash
						resp.SeriesTitle = parent.Title
						resp.Year = parent.Year
						resp.Genres = parent.Genres
						resp.ContentRating = parent.ContentRating
						resp.EpisodeLabels = parent.EpisodeLabels
						if parent.EpisodeLabels != "" && ep.AirDate != nil {
							resp.AirDate = ep.AirDate.Format(time.DateOnly)
						}
						if path := parentLogoPaths[parent.ContentID]; path != "" {
							logoPaths[ep.ContentID] = path
						}
					}
					byID[ep.ContentID] = &resp
				}
			}
		}
	}

	images.resolve(ctx, h.detailSvc)
	for contentID, url := range signListingLogos(ctx, h.detailSvc, logoPaths, art.For(imagesize.SlotLogo)) {
		if item, ok := byID[contentID]; ok {
			item.LogoURL = url
		}
	}

	// Preserve input order.
	result := make([]itemListResponse, 0, len(ids))
	for _, id := range ids {
		if item, ok := byID[id]; ok {
			result = append(result, *item)
		}
	}

	return result, nil
}

// resolveHistoryRemovalMediaItemIDs returns the media item IDs a target
// hides and, for a series or season, its file-less episodes as candidates
// (see seriesHistoryIDs).
func (h *PersonalDataHandler) resolveHistoryRemovalMediaItemIDs(
	ctx context.Context,
	target historyRemovalTargetRequest,
	filter catalog.AccessFilter,
) ([]string, []string, error) {
	contentID := strings.TrimSpace(target.ContentID)
	scope := strings.TrimSpace(target.Scope)
	if contentID == "" {
		return nil, nil, errors.New("content_id is required")
	}
	switch scope {
	case "", historyRemovalScopeItem:
		scope = historyRemovalScopeItem
	case historyRemovalScopeShow:
	default:
		return nil, nil, errors.New("scope must be \"item\" or \"show\"")
	}

	if h.itemRepo != nil {
		item, err := h.itemRepo.GetByID(ctx, contentID)
		switch {
		case err == nil && item != nil && item.Type == itemTypeBook:
			ids, err := h.playedEditions(ctx, contentID, filter)
			return ids, nil, err
		case err == nil && item != nil:
			if err := h.itemRepo.EnsureAccessible(ctx, item.ContentID, filter); err != nil {
				return nil, nil, err
			}
			switch item.Type {
			case itemTypeMovie, itemTypeEbook, itemTypeAudiobook, "manga":
				// Hiding an ebook gates ebook_reader_progress reads via
				// user_history_hidden_items (updated_at <= hidden_before)
				// without deleting the progress row, so the reader position
				// survives: hidden is not the same as unread.
				return []string{item.ContentID}, nil, nil
			case "series", "podcast":
				return h.seriesHistoryIDs(ctx, item.ContentID)
			}
		case err != nil && !errors.Is(err, catalog.ErrItemNotFound):
			return nil, nil, err
		}
	}

	if h.seasonRepo != nil {
		season, err := h.seasonRepo.GetByID(ctx, contentID)
		switch {
		case err == nil && season != nil:
			if err := h.itemRepo.EnsureAccessible(ctx, season.SeriesID, filter); err != nil {
				return nil, nil, err
			}
			if scope == historyRemovalScopeShow {
				return h.seriesHistoryIDs(ctx, season.SeriesID)
			}
			return h.seasonEpisodeIDs(ctx, season.ContentID)
		case err != nil && !errors.Is(err, catalog.ErrSeasonNotFound):
			return nil, nil, err
		}
	}

	if h.episodeRepo == nil {
		return nil, nil, catalog.ErrItemNotFound
	}

	episode, err := h.episodeRepo.GetByID(ctx, contentID)
	if err != nil {
		return nil, nil, err
	}
	if err := h.itemRepo.EnsureAccessible(ctx, episode.SeriesID, filter); err != nil {
		return nil, nil, err
	}
	if scope == historyRemovalScopeShow {
		return h.seriesHistoryIDs(ctx, episode.SeriesID)
	}
	return []string{episode.ContentID}, nil, nil
}

// playedEditions returns the editions of a book whose plays its history card stands
// for: all of them, also one the viewer may not see now. It is their own history, and
// they could not remove that play otherwise. A viewer who may see none does not find
// the book.
func (h *PersonalDataHandler) playedEditions(ctx context.Context, bookID string, filter catalog.AccessFilter) ([]string, error) {
	editions, err := h.books.editionsOf(ctx, []string{bookID})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(editions[bookID]))
	for _, edition := range editions[bookID] {
		ids = append(ids, edition.ContentID)
	}
	visible, err := h.itemRepo.EnsureAccessibleIDs(ctx, ids, filter)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(ids, func(id string) bool { return visible[id] }) {
		return nil, catalog.ErrItemNotFound
	}
	return ids, nil
}

// A split file can still be waiting for an episode link. Its plays and
// file cutoff belong to the series itself until the episode is known.
func (h *PersonalDataHandler) seriesHistoryIDs(ctx context.Context, seriesID string) ([]string, []string, error) {
	if h.episodeRepo == nil {
		return nil, nil, catalog.ErrItemNotFound
	}
	withFile, fileless, err := h.episodeRepo.PartitionIDsBySeries(ctx, seriesID)
	if err != nil {
		return nil, nil, err
	}
	return append(withFile, seriesID), fileless, nil
}

// Unlinked files have no known season and stay outside a season-only removal.
func (h *PersonalDataHandler) seasonEpisodeIDs(ctx context.Context, seasonID string) ([]string, []string, error) {
	if h.episodeRepo == nil {
		return nil, nil, catalog.ErrItemNotFound
	}
	return h.episodeRepo.PartitionIDsBySeason(ctx, seasonID)
}

func (h *PersonalDataHandler) userStoreFor(ctx context.Context, userID int, profileID string) (userstore.UserStore, string, bool) {
	if h.storeProvider == nil || userID == 0 || profileID == "" {
		return nil, "", false
	}
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil || store == nil {
		return nil, "", false
	}
	return store, profileID, true
}

func (h *PersonalDataHandler) ensureAccessibleItem(ctx context.Context, itemID string, access catalog.AccessFilter) error {
	if h.itemRepo == nil {
		return nil
	}
	// An ID Postgres refuses as text names no item; querying with it would
	// fail with an encoding error that reads as a server fault.
	if !auth.ValidTextKey(itemID) {
		return catalog.ErrItemNotFound
	}
	err := h.itemRepo.EnsureAccessible(ctx, itemID, access)
	if err == nil {
		return nil
	}
	// If not found in media_items, check if it's an episode and verify its parent series is accessible.
	if errors.Is(err, catalog.ErrItemNotFound) && h.episodeRepo != nil {
		ep, epErr := h.episodeRepo.GetByID(ctx, itemID)
		if epErr == nil {
			return h.itemRepo.EnsureAccessible(ctx, ep.SeriesID, access)
		}
		if !errors.Is(epErr, catalog.ErrEpisodeNotFound) {
			return epErr
		}
	}
	return err
}

// itemLookupError answers a failed item lookup or access check: 404 when the
// item is missing or outside the viewer's scope, 500 when the query itself
// failed, so a database fault never tells a client a visible item is gone.
func itemLookupError(ctx context.Context, itemID string, err error) *APIError {
	if isNotFound(err) {
		return apiError(http.StatusNotFound, "not_found", "Item not found")
	}
	if !errors.Is(err, context.Canceled) {
		slog.ErrorContext(ctx, "personal list: item lookup failed", "component", "api", "content_id", itemID, "error", err)
	}
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to check item access")
}

// listCardImages collects a listing's card image fields for batch resolution.
type listCardImages struct {
	pending []listCardImage
}

type listCardImage struct {
	dst        *string
	path, hint string
}

// add queues path to fill *dst, resolved at hint. Empty paths and the "-"
// placeholder leave *dst empty.
func (l *listCardImages) add(dst *string, path, hint string) {
	if path == "" || path == "-" {
		return
	}
	l.pending = append(l.pending, listCardImage{dst: dst, path: path, hint: hint})
}

// resolve fills every queued field, one batch per hint.
func (l *listCardImages) resolve(ctx context.Context, svc *catalog.DetailService) {
	if svc == nil || len(l.pending) == 0 {
		return
	}
	byHint := make(map[string][]string)
	type pathAtHint struct{ path, hint string }
	seen := make(map[pathAtHint]struct{}, len(l.pending))
	for _, image := range l.pending {
		key := pathAtHint{path: image.path, hint: image.hint}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		byHint[image.hint] = append(byHint[image.hint], image.path)
	}
	resolved := make(map[string]map[string]catalog.ResolvedImageURL, len(byHint))
	for _, hint := range slices.Sorted(maps.Keys(byHint)) {
		resolved[hint] = svc.PresignURLsWithExpiry(ctx, byHint[hint], hint)
	}
	for _, image := range l.pending {
		*image.dst = resolved[image.hint][image.path].URL
	}
}
