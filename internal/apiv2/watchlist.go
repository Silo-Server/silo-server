package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The watchlist domain: the acting profile's watchlist, the same pattern as
// favorites.go over the other list.

// WatchlistListInput is the listWatchlist query.
type WatchlistListInput struct {
	ArtworkQuery
	LimitParam
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor" example:"eyJvIjo1MH0"`
}

// WatchlistItemInput names one catalog item of the profile's watchlist.
type WatchlistItemInput struct {
	ItemID ID `path:"item_id" doc:"Catalog item identifier" example:"movie:heat-1995"`
}

// WatchlistCollection is the named envelope the contract carries: the
// watchlist items as catalog cards, newest entry first.
type WatchlistCollection struct {
	Collection[CatalogItem]
}

// WatchlistCollectionOutput is the listWatchlist response.
type WatchlistCollectionOutput struct {
	Body WatchlistCollection
}

// WatchlistEntry is one item's membership in the profile's watchlist.
type WatchlistEntry struct {
	ItemID  ID      `json:"item_id" doc:"The catalog item" example:"movie:heat-1995"`
	AddedAt Instant `json:"added_at" doc:"When the item joined the watchlist" example:"2026-01-02T03:04:05.000Z"`
}

// WatchlistEntryOutput is the getWatchlistEntry response.
type WatchlistEntryOutput struct {
	Body WatchlistEntry
}

const opListWatchlist = "listWatchlist"

func registerWatchlist(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)

	Register(reg, viewerOperation(humaOp(http.MethodGet, Prefix+"/watchlist", opListWatchlist, "watchlist",
		"List the acting profile's watchlist as catalog cards, newest entry first; fully-watched series and items the viewer may not see are omitted.")),
		func(ctx context.Context, in *WatchlistListInput) (*WatchlistCollectionOutput, error) {
			return reg.listWatchlist(ctx, cursors, in)
		})
	Register(reg, viewerOperation(humaOp(http.MethodGet, Prefix+"/watchlist/{item_id}", "getWatchlistEntry", "watchlist",
		"Answer whether the item is on the acting profile's watchlist: the entry, or 404 when it is not (or the viewer may not see it).")),
		reg.getWatchlistEntry)
	Register(reg, viewerOperation(humaOp(http.MethodGet, Prefix+"/watchlist/{item_id}/membership", "getWatchlistMembership", "watchlist",
		"Answer whether the item is on the acting profile's watchlist as is_member, 200 either way; 404 only when the viewer may not see the item.")),
		reg.getWatchlistMembership)
	Register(reg, viewerNoContentMutation(humaOp(http.MethodPut, Prefix+"/watchlist/{item_id}", "addToWatchlist", "watchlist",
		"Add the item to the acting profile's watchlist. Adding an item already there succeeds and changes nothing, so a retry repeats no change or notification; it cannot resend notifications an interrupted earlier call never sent.")),
		reg.addToWatchlist)
	remove := humaOp(http.MethodDelete, Prefix+"/watchlist/{item_id}", "deleteWatchlistEntry", "watchlist",
		"Remove the item from the acting profile's watchlist and withdraw any unsent request the watchlist made for it. An absent entry succeeds without repeating changes or notifications. A retry cannot resend notifications an interrupted call never sent. If the server cannot distinguish a reorder from a new entry with the same added time, it keeps the entry and returns 409 conflict. The request may already have been withdrawn. Refresh the watchlist and retry only if the viewer still wants to remove the item.")
	remove.Errors = []int{http.StatusConflict}
	Register(reg, viewerNoContentMutation(remove), reg.deleteWatchlistEntry)
}

// listWatchlist answers from the same listing v1 GET /watchlist uses, paged
// by keyset; a limit+1 probe decides has_more. The seam answers only entries
// the viewer may see, so the probe and the cursor row are visible items and a
// cursor never names a hidden title. A fully-watched series is still an
// entry without a card, so it never hides the rows behind it.
func (reg *Registry) listWatchlist(ctx context.Context, cursors *Cursors, in *WatchlistListInput) (*WatchlistCollectionOutput, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("watchlist")
	}
	viewer, p := personalListViewer(ctx, in.Artwork())
	if p != nil {
		return nil, p
	}
	scope := personalListScope(ctx, opListWatchlist, viewer)
	after, p := decodeListKey(cursors, scope, in.Cursor)
	if p != nil {
		return nil, p
	}
	entries, cards, err := reg.deps.PersonalLists.ListWatchlistPage(ctx, viewer, after, in.Limit+1)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items, next, p := personalListPage(cursors, scope, in.Limit, entries, cards, reg.ratingSelection(ctx), func(e userstore.WatchlistEntry) userstore.ListKey {
		return userstore.ListKey{AddedAt: e.AddedAt, MediaItemID: e.MediaItemID}
	})
	if p != nil {
		return nil, p
	}
	return &WatchlistCollectionOutput{Body: WatchlistCollection{Collection: Paginated(items, next)}}, nil
}

func (reg *Registry) getWatchlistEntry(ctx context.Context, in *WatchlistItemInput) (*WatchlistEntryOutput, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("watchlist")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	entry, found, err := reg.deps.PersonalLists.GetWatchlistEntry(ctx, viewer, string(in.ItemID))
	if err != nil {
		return nil, serviceProblem(err)
	}
	if !found {
		return nil, NewProblem(TypeNotFound, "The item is not on the profile's watchlist.")
	}
	added, p := storeInstant(entry.AddedAt)
	if p != nil {
		return nil, p
	}
	return &WatchlistEntryOutput{Body: WatchlistEntry{ItemID: ID(entry.MediaItemID), AddedAt: added}}, nil
}

func (reg *Registry) getWatchlistMembership(ctx context.Context, in *WatchlistItemInput) (*PersonalListMembershipOutput, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("watchlist")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	entry, found, err := reg.deps.PersonalLists.GetWatchlistEntry(ctx, viewer, string(in.ItemID))
	if err != nil {
		return nil, serviceProblem(err)
	}
	return personalListMembership(in.ItemID, found, entry.AddedAt)
}

func (reg *Registry) addToWatchlist(ctx context.Context, in *WatchlistItemInput) (*struct{}, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("watchlist")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	if err := reg.deps.PersonalLists.AddToWatchlist(ctx, viewer, string(in.ItemID)); err != nil {
		return nil, serviceProblem(err)
	}
	return nil, nil
}

func (reg *Registry) deleteWatchlistEntry(ctx context.Context, in *WatchlistItemInput) (*struct{}, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("watchlist")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	itemID := string(in.ItemID)
	requests := reg.deps.WatchlistRequests
	linked := reg.deps.WatchlistTitles != nil && requests != nil
	listed := func() (bool, error) { return reg.libraryWatchlistHas(ctx, viewer, itemID) }
	rv := mediarequests.Viewer{UserID: viewer.UserID, ProfileID: viewer.ProfileID}
	var withdraw userstore.WatchlistWithdrawal
	if linked {
		withdraw = func(changed func() (bool, error)) error {
			return requests.WithdrawLibraryWatchlistRequests(ctx, rv, itemID, changed)
		}
	}
	removed, err := reg.deps.PersonalLists.RemoveFromWatchlist(ctx, viewer, itemID, withdraw)
	if err != nil {
		return nil, serviceProblem(err)
	}
	if linked && removed {
		// Catch requests created during removal. Snapshot the candidates
		// before rechecking membership so a later add keeps its request.
		if err := requests.WithdrawLibraryWatchlistRequests(ctx, rv, itemID, listed); err != nil {
			return nil, requestProblem(err)
		}
	}
	return nil, nil
}

// libraryWatchlistHas reports whether the item is on the viewer's library
// watchlist. Unlike the entry read, it promotes nothing, so a delete never
// adds first.
func (reg *Registry) libraryWatchlistHas(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) (bool, error) {
	_, onItems, err := reg.deps.WatchlistTitles.WatchlistMembership(ctx, viewer, nil, []string{itemID})
	return onItems[itemID], err
}
