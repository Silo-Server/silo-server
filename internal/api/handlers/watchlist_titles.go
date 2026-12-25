package handlers

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// Watchlist entries for titles the library doesn't have yet. The entries live
// in watchlist.Titles; this handler adds the library-watchlist side: an added
// title the library already has goes onto the library watchlist, promotion
// runs ahead of library watchlist reads, and a promoted entry fires the same
// effects as a manual add.

var _ watchlist.Effects = (*PersonalDataHandler)(nil)

// SetWatchlistTitles wires the service that keeps watchlist entries for
// titles the library doesn't have. Without it the watchlist reads skip
// promotion and the title operations answer 500.
func (h *PersonalDataHandler) SetWatchlistTitles(titles *watchlist.Titles) {
	h.watchlistTitles = titles
}

// WatchlistPromoted implements watchlist.Effects: an entry that moved onto the
// library watchlist notifies the same listeners as a manual add.
func (h *PersonalDataHandler) WatchlistPromoted(ctx context.Context, userID int, profileID, contentID string) {
	h.dispatchLocalListEvent(ctx, watchsync.ListKindWatchlist, watchsync.ListChangeAdded, userID, profileID, contentID)
	notifySignalsChanged(ctx, h.signalsNotifier, userID, profileID)
	publishUserStateEvent(ctx, h.EventsHub, userID, profileID, contentID, "", "watchlist", userStateEventState{
		InWatchlist: boolPtr(true),
	})
}

// watchlistAccess is the viewer's access filter naming the viewer, as the
// watchlist promotion hooks read it.
func (v PersonalListViewer) watchlistAccess() catalog.AccessFilter {
	access := v.Access
	access.UserID, access.ProfileID = v.UserID, v.ProfileID
	return access
}

func (v PersonalListViewer) watchlistViewer() watchlist.Viewer {
	return watchlist.Viewer{UserID: v.UserID, ProfileID: v.ProfileID, Access: v.watchlistAccess()}
}

// promoteWatchlist moves the viewer's entries whose titles the library now
// has onto the library watchlist before a library watchlist read. A failure
// is logged and the read goes on.
func (h *PersonalDataHandler) promoteWatchlist(ctx context.Context, viewer PersonalListViewer) {
	if h.watchlistTitles != nil {
		h.watchlistTitles.PromoteWatchlist(ctx, viewer.watchlistAccess())
	}
}

func (h *PersonalDataHandler) promoteWatchlistItem(ctx context.Context, viewer PersonalListViewer, itemID string) {
	if h.watchlistTitles != nil {
		h.watchlistTitles.PromoteWatchlistItem(ctx, viewer.watchlistAccess(), itemID)
	}
}

func (h *PersonalDataHandler) titlesOrError() (*watchlist.Titles, error) {
	if h.watchlistTitles == nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Watchlist titles are not configured")
	}
	return h.watchlistTitles, nil
}

// ListWatchlistTitlesPage answers at most limit of the viewer's entries for
// titles the library doesn't have, newest first, strictly after the key (nil
// = from the newest). The first page (nil key) first promotes the entries the
// library now has.
func (h *PersonalDataHandler) ListWatchlistTitlesPage(ctx context.Context, viewer PersonalListViewer, after *watchlist.PageKey, limit int) ([]watchlist.Entry, error) {
	titles, err := h.titlesOrError()
	if err != nil {
		return nil, err
	}
	// Promotion scans the whole profile, so a paged read runs it once, on
	// the first page, rather than once per page.
	if after == nil {
		h.promoteWatchlist(ctx, viewer)
	}
	entries, err := titles.ListPage(ctx, viewer.watchlistViewer(), after, limit)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list watchlist titles")
	}
	return entries, nil
}

// FindWatchlistTitle returns the title holding the TMDB ID, current or
// former, or nil when no watchlist tracks it.
func (h *PersonalDataHandler) FindWatchlistTitle(ctx context.Context, mediaType string, tmdbID int) (*watchlist.Title, error) {
	titles, err := h.titlesOrError()
	if err != nil {
		return nil, err
	}
	title, err := titles.Find(ctx, mediaType, tmdbID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to look up the watchlist title")
	}
	return title, nil
}

// WatchlistTitleAdded is where AddWatchlistTitle put a title: on the library
// watchlist (ItemID set) or as an entry for a title the library doesn't have.
type WatchlistTitleAdded struct {
	ItemID  string
	AddedAt time.Time
}

// AddWatchlistTitle puts a title on the viewer's watchlist. When exactly one
// library item has the title and the viewer may see it, the item goes onto
// the library watchlist through the normal add, with its effects; otherwise
// the title is kept as an entry until the library has it. Adding a title
// already there keeps its original added_at.
func (h *PersonalDataHandler) AddWatchlistTitle(ctx context.Context, viewer PersonalListViewer, snap watchlist.Snapshot) (WatchlistTitleAdded, error) {
	titles, err := h.titlesOrError()
	if err != nil {
		return WatchlistTitleAdded{}, err
	}
	tmdbIDs := append([]int{snap.TMDBID}, snap.FormerTMDBIDs...)
	itemID, _, err := h.accessibleLibraryItem(ctx, viewer, titles, snap.MediaType, tmdbIDs, snap.IMDbID, snap.TVDBID)
	if err != nil {
		return WatchlistTitleAdded{}, err
	}
	if itemID != "" {
		if err := h.AddToWatchlist(ctx, viewer, itemID); err != nil {
			return WatchlistTitleAdded{}, err
		}
		entry, found, err := h.GetWatchlistEntry(ctx, viewer, itemID)
		if err != nil {
			return WatchlistTitleAdded{}, err
		}
		added := time.Now().UTC()
		if found {
			if parsed, err := time.Parse(time.RFC3339Nano, entry.AddedAt); err == nil {
				added = parsed
			}
		}
		// Not found: a concurrent remove won, and the add itself succeeded.
		return WatchlistTitleAdded{ItemID: itemID, AddedAt: added}, nil
	}
	entry, _, err := titles.AddSnapshot(ctx, viewer.watchlistViewer(), snap, time.Now().UTC())
	if err != nil {
		return WatchlistTitleAdded{}, apiError(http.StatusInternalServerError, "internal_error", "Failed to add to watchlist")
	}
	return WatchlistTitleAdded{AddedAt: entry.AddedAt}, nil
}

// ObserveWatchlistTitle reads the title and the viewer's entry together. The
// title's own IDs matter only while no watchlist tracks it: a tracked title
// keeps its own. matched reports whether the viewer may see a library item that
// has the title, listed or not.
func (h *PersonalDataHandler) ObserveWatchlistTitle(ctx context.Context, viewer PersonalListViewer, title watchlist.TitleIDs) (observed *watchlist.Observation, matched bool, err error) {
	titles, err := h.titlesOrError()
	if err != nil {
		return nil, false, err
	}
	entry, err := titles.Observe(ctx, viewer.watchlistViewer(), title.MediaType, title.TMDBID)
	if err != nil {
		return nil, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to look up the watchlist title")
	}
	untracked := &watchlist.Observation{Title: watchlist.Title{
		MediaType: title.MediaType, TMDBID: title.TMDBID, IMDbID: title.IMDbID, TVDBID: title.TVDBID,
	}}
	itemID, matched, err := h.observedLibraryItem(ctx, viewer, titles, title.MediaType, title.TMDBID, cmp.Or(entry, untracked))
	if err != nil || itemID == "" {
		return entry, matched, err
	}
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return nil, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	library, err := store.GetWatchlistEntry(ctx, viewer.ProfileID, itemID)
	if err != nil {
		return nil, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist")
	}
	if entry == nil {
		if library == nil {
			return nil, matched, nil
		}
		// A promotion may already have removed the last shared title.
		entry = untracked
	}
	entry.Library = library
	return entry, matched, nil
}

// ListsItemWithoutTMDBID reports whether the viewer's library watchlist has an
// item of the media type known only by its IMDb or TVDB ID.
func (h *PersonalDataHandler) ListsItemWithoutTMDBID(ctx context.Context, viewer PersonalListViewer, mediaType string) (bool, error) {
	titles, err := h.titlesOrError()
	if err != nil {
		return false, err
	}
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	entries, err := store.ListWatchlist(ctx, viewer.ProfileID, math.MaxInt32, 0)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist")
	}
	itemIDs := make([]string, len(entries))
	for i, entry := range entries {
		itemIDs[i] = entry.MediaItemID
	}
	lists, err := titles.HasItemWithoutTMDBID(ctx, mediaType, itemIDs)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist")
	}
	return lists, nil
}

// WatchlistTitleChanged reports whether an entry the observation saw, in
// either form, has been removed or replaced since. A request found after that
// may belong to the replacement.
func (h *PersonalDataHandler) WatchlistTitleChanged(ctx context.Context, viewer PersonalListViewer, observed *watchlist.Observation) (bool, error) {
	if observed.Library != nil {
		store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
		if err != nil {
			return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
		}
		changed, err := userstore.WatchlistEntryChanged(ctx, store, viewer.ProfileID, observed.Library)
		if err != nil {
			return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist")
		}
		if changed {
			return true, nil
		}
	}
	if observed.EntryVersion == "" {
		return false, nil
	}
	titles, err := h.titlesOrError()
	if err != nil {
		return false, err
	}
	current, err := titles.Observe(ctx, viewer.watchlistViewer(), observed.Title.MediaType, observed.Title.TMDBID)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to look up the watchlist title")
	}
	return current == nil || current.EntryVersion != observed.EntryVersion, nil
}

// RemoveWatchlistTitle removes the observed library row before the title can
// lose its aliases. Check for the observed title's promotion even when the
// delete won the lock: an interrupted promotion may have left both rows.
func (h *PersonalDataHandler) RemoveWatchlistTitle(ctx context.Context, viewer PersonalListViewer, mediaType string, tmdbID int, observed *watchlist.Observation) error {
	if observed == nil {
		return nil
	}
	if observed.Library != nil {
		if err := h.removeWatchlistEntry(ctx, viewer, observed.Library); err != nil {
			return err
		}
	}
	if observed.EntryVersion == "" {
		return nil
	}
	titles, err := h.titlesOrError()
	if err != nil {
		return err
	}
	_, err = titles.RemoveObserved(ctx, viewer.watchlistViewer(), observed)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to remove from watchlist")
	}
	// The library may have acquired the title since observation.
	itemID, _, err := h.observedLibraryItem(ctx, viewer, titles, mediaType, tmdbID, observed)
	if err != nil || itemID == "" {
		return err
	}
	return h.removeWatchlistEntry(ctx, viewer, &userstore.WatchlistEntry{MediaItemID: itemID, Version: observed.PromotionSource()})
}

func (h *PersonalDataHandler) observedLibraryItem(ctx context.Context, viewer PersonalListViewer, titles *watchlist.Titles, mediaType string, tmdbID int, entry *watchlist.Observation) (itemID string, matched bool, err error) {
	tmdbIDs, known := []int{tmdbID}, entry.Title
	for _, id := range append([]int{known.TMDBID}, known.FormerTMDBIDs...) {
		if !slices.Contains(tmdbIDs, id) {
			tmdbIDs = append(tmdbIDs, id)
		}
	}
	return h.accessibleLibraryItem(ctx, viewer, titles, mediaType, tmdbIDs, known.IMDbID, known.TVDBID)
}

// removeWatchlistEntry removes the library entry a title deletion observed
// before request withdrawal.
func (h *PersonalDataHandler) removeWatchlistEntry(ctx context.Context, viewer PersonalListViewer, observed *userstore.WatchlistEntry) error {
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	removed, err := userstore.RemoveObservedWatchlistItem(ctx, store, viewer.ProfileID, observed)
	return h.watchlistRemoved(ctx, viewer, observed.MediaItemID, removed, err)
}

// watchlistRemoved ends the removal of a library entry: it answers the
// removal's error as the API does and announces an entry that was removed.
func (h *PersonalDataHandler) watchlistRemoved(ctx context.Context, viewer PersonalListViewer, itemID string, removed bool, err error) error {
	if errors.Is(err, userstore.ErrWatchlistChanged) {
		return apiError(http.StatusConflict, "conflict", "The watchlist changed. Refresh and try again.")
	}
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to remove from watchlist")
	}
	if removed {
		h.notifyListChange(ctx, watchsync.ListKindWatchlist, watchsync.ListChangeRemoved, viewer, itemID)
	}
	return nil
}

// accessibleLibraryItem returns the library item that has the title when
// exactly one does and the viewer may see it, else "". Several matches are
// left alone until the library merges them, as promotion leaves them. matched
// reports whether the viewer may see any item that has the title.
func (h *PersonalDataHandler) accessibleLibraryItem(ctx context.Context, viewer PersonalListViewer, titles *watchlist.Titles, mediaType string, tmdbIDs []int, imdbID string, tvdbID int) (itemID string, matched bool, err error) {
	matches, err := titles.LibraryMatches(ctx, mediaType, tmdbIDs, imdbID, tvdbID)
	if err != nil {
		return "", false, apiError(http.StatusInternalServerError, "internal_error", "Failed to match the title to the library")
	}
	// Only the copies this viewer may see count: duplicates in libraries the
	// viewer can't open don't make the title ambiguous for them.
	visible := make([]string, 0, len(matches))
	for _, id := range matches {
		if h.itemRepo != nil {
			if err := h.itemRepo.EnsureAccessible(ctx, id, viewer.watchlistAccess()); err != nil {
				if errors.Is(err, catalog.ErrItemNotFound) {
					continue
				}
				return "", false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check item access")
			}
		}
		visible = append(visible, id)
	}
	if len(visible) != 1 {
		if len(visible) > 1 {
			slog.InfoContext(ctx, "watchlist title matches several library items; keeping it as a title entry",
				"component", "watchlist", "media_type", mediaType, "tmdb_ids", tmdbIDs, "content_ids", visible)
		}
		return "", len(visible) > 0, nil
	}
	return visible[0], true, nil
}

// LibraryWatchlistTitles reports which titles have a library item the viewer
// may open on their library watchlist, matched as the add matches one. A
// request card for a title held only above the viewer's playback quality limit
// carries no library item, so it learns its membership this way.
func (h *PersonalDataHandler) LibraryWatchlistTitles(ctx context.Context, viewer PersonalListViewer, wanted []watchlist.TitleIDs) (map[watchlist.TitleKey]bool, error) {
	titles, err := h.titlesOrError()
	if err != nil {
		return nil, err
	}
	on, err := titles.OnLibraryWatchlist(ctx, viewer.watchlistViewer(), wanted)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist")
	}
	return on, nil
}

// WatchlistItemTitle returns a library movie or series' media type and every
// TMDB ID it has carried, so removing the item can withdraw its title's
// watchlist request. Any other item, or no watchlist titles, returns nothing.
func (h *PersonalDataHandler) WatchlistItemTitle(ctx context.Context, itemID string) (string, []int, error) {
	if h.watchlistTitles == nil {
		return "", nil, nil
	}
	mediaType, tmdbIDs, err := h.watchlistTitles.ItemTMDBIDs(ctx, itemID)
	if err != nil {
		return "", nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to read the item's provider IDs")
	}
	return mediaType, tmdbIDs, nil
}

// WatchlistTitleOff reports whether the title is off the viewer's watchlist
// in both forms: no entry for it outside the library, and no library
// watchlist entry for the one library item the viewer may see that has it.
// A title the library received while it was on the watchlist was promoted,
// not removed, so it still counts as on.
func (h *PersonalDataHandler) WatchlistTitleOff(ctx context.Context, viewer PersonalListViewer, snap watchlist.Snapshot) (bool, error) {
	titles, err := h.titlesOrError()
	if err != nil {
		return false, err
	}
	key := watchlist.TitleKey{MediaType: snap.MediaType, TMDBID: snap.TMDBID}
	on, err := titles.OnWatchlist(ctx, viewer.watchlistViewer(), []watchlist.TitleKey{key})
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist titles")
	}
	if on[key] {
		return false, nil
	}
	tmdbIDs := append([]int{snap.TMDBID}, snap.FormerTMDBIDs...)
	itemID, _, err := h.accessibleLibraryItem(ctx, viewer, titles, snap.MediaType, tmdbIDs, snap.IMDbID, snap.TVDBID)
	if err != nil || itemID == "" {
		return itemID == "" && err == nil, err
	}
	store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	entry, err := store.GetWatchlistEntry(ctx, viewer.ProfileID, itemID)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist")
	}
	return entry == nil, nil
}

// WatchlistMembership reports which titles and which library items are on
// the viewer's watchlist: titles by any TMDB ID their entry has held, items
// through the library watchlist. It makes two reads whatever the page size.
func (h *PersonalDataHandler) WatchlistMembership(ctx context.Context, viewer PersonalListViewer, keys []watchlist.TitleKey, itemIDs []string) (map[watchlist.TitleKey]bool, map[string]bool, error) {
	titles, err := h.titlesOrError()
	if err != nil {
		return nil, nil, err
	}
	onTitles := map[watchlist.TitleKey]bool{}
	if len(keys) > 0 {
		if onTitles, err = titles.OnWatchlist(ctx, viewer.watchlistViewer(), keys); err != nil {
			return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist titles")
		}
	}
	onItems := map[string]bool{}
	if len(itemIDs) > 0 {
		store, err := h.storeProvider.ForUser(ctx, viewer.UserID)
		if err != nil {
			return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
		}
		if onItems, err = store.ListWatchlistByMediaItems(ctx, viewer.ProfileID, itemIDs); err != nil {
			return nil, nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to check watchlist")
		}
	}
	return onTitles, onItems, nil
}
