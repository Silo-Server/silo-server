package apiv2

import (
	"context"
	"log/slog"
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
	Register(reg, viewerNoContentMutation(humaOp(http.MethodDelete, Prefix+"/watchlist/{item_id}", "deleteWatchlistEntry", "watchlist",
		"Remove the item from the acting profile's watchlist, withdrawing a request the watchlist made for its title while nothing has been sent for it. An absent entry succeeds and changes nothing, so a retry repeats no change or notification; it cannot resend notifications an interrupted earlier call never sent.")),
		reg.deleteWatchlistEntry)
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
	withdraw, p := reg.watchlistItemWithdrawal(ctx, viewer, itemID)
	if p != nil {
		return nil, p
	}
	if withdraw != nil {
		if p := withdraw(); p != nil {
			return nil, p
		}
	}
	if err := reg.deps.PersonalLists.RemoveFromWatchlist(ctx, viewer, itemID); err != nil {
		return nil, serviceProblem(err)
	}
	// An add of the same title can request between the first withdrawal and
	// the removal; with the entry gone, withdrawing again leaves no request
	// behind, as the title delete does.
	if withdraw != nil {
		if p := reg.withdrawAfterRemoval(ctx, viewer, itemID, withdraw); p != nil {
			return nil, p
		}
	}
	return nil, nil
}

// withdrawAfterRemoval withdraws again once the item is off the library
// watchlist. A failed recheck is logged rather than failing the removal that
// already happened.
func (reg *Registry) withdrawAfterRemoval(ctx context.Context, viewer handlers.PersonalListViewer, itemID string, withdraw func() *Problem) *Problem {
	on, err := reg.libraryWatchlistHas(ctx, viewer, itemID)
	if err != nil {
		slog.WarnContext(ctx, "rechecking the library watchlist after a removal failed; its watchlist request may stay open",
			"component", "watchlist", "item_id", itemID, "error", err)
		return nil
	}
	if on {
		return nil
	}
	return withdraw()
}

// watchlistItemWithdrawal returns what withdraws the request the watchlist
// made for a library item's title, as removing the title does: a title held
// only above the viewer's playback quality limit is on the library watchlist
// with a request. It returns nil for an item that is not on the viewer's
// watchlist, so removing it stays a no-op. The removal runs the withdrawal
// first so a failure leaves the entry for a retry.
func (reg *Registry) watchlistItemWithdrawal(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) (func() *Problem, *Problem) {
	if reg.deps.WatchlistTitles == nil || reg.deps.WatchlistRequests == nil {
		return nil, nil
	}
	on, err := reg.libraryWatchlistHas(ctx, viewer, itemID)
	if err != nil {
		return nil, serviceProblem(err)
	}
	if !on {
		return nil, nil
	}
	mediaType, tmdbIDs, err := reg.deps.WatchlistTitles.WatchlistItemTitle(ctx, itemID)
	if err != nil {
		return nil, serviceProblem(err)
	}
	if len(tmdbIDs) == 0 {
		return nil, nil
	}
	// The withdrawal only touches the profile's own unsent watchlist request,
	// so the account and profile are all it needs.
	rv := mediarequests.Viewer{UserID: viewer.UserID, ProfileID: viewer.ProfileID}
	return func() *Problem {
		if err := reg.withdrawWatchlistRequests(ctx, rv, mediaType, tmdbIDs); err != nil {
			return requestProblem(err)
		}
		return nil
	}, nil
}

// libraryWatchlistHas reports whether the item is on the viewer's library
// watchlist. Unlike the entry read, it promotes nothing, so a delete never
// adds first.
func (reg *Registry) libraryWatchlistHas(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) (bool, error) {
	_, onItems, err := reg.deps.WatchlistTitles.WatchlistMembership(ctx, viewer, nil, []string{itemID})
	return onItems[itemID], err
}
