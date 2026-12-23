package apiv2

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The favorites domain: the acting profile's favorite catalog items. The
// watchlist domain (watchlist.go) is the same pattern over the other list.

// FavoriteListInput is the listFavorites query.
type FavoriteListInput struct {
	ArtworkQuery
	LimitParam
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor" example:"eyJvIjo1MH0"`
}

// FavoriteItemInput names one catalog item of the profile's favorites.
type FavoriteItemInput struct {
	ItemID ID `path:"item_id" doc:"Catalog item identifier" example:"movie:heat-1995"`
}

// FavoriteCollection is the named envelope the contract carries: the
// favorite items as catalog cards, newest favorite first.
type FavoriteCollection struct {
	Collection[CatalogItem]
}

// FavoriteCollectionOutput is the listFavorites response.
type FavoriteCollectionOutput struct {
	Body FavoriteCollection
}

// FavoriteEntry is one item's membership in the profile's favorites.
type FavoriteEntry struct {
	ItemID  ID      `json:"item_id" doc:"The catalog item" example:"movie:heat-1995"`
	AddedAt Instant `json:"added_at" doc:"When the item became a favorite" example:"2026-01-02T03:04:05.000Z"`
}

// FavoriteEntryOutput is the getFavorite response.
type FavoriteEntryOutput struct {
	Body FavoriteEntry
}

// PersonalListMembership answers whether an item the viewer may see is on
// one of the acting profile's lists. Unlike getFavorite and
// getWatchlistEntry, a non-member is a 200 with is_member false, so a client
// checking ordinary items does not produce a stream of 404s that reverse
// proxies count as probing.
type PersonalListMembership struct {
	ItemID   ID       `json:"item_id" doc:"The catalog item" example:"movie:heat-1995"`
	IsMember bool     `json:"is_member" doc:"Whether the item is on the list"`
	AddedAt  *Instant `json:"added_at,omitempty" doc:"When the item joined the list; absent when it is not on it" example:"2026-01-02T03:04:05.000Z"`
}

// PersonalListMembershipOutput is the getFavoriteMembership and
// getWatchlistMembership response.
type PersonalListMembershipOutput struct {
	Body PersonalListMembership
}

// PersonalListCapability lets a client discover the membership reads
// before it relies on them; an older server has neither the reads nor this
// document.
type PersonalListCapability struct {
	Capability
	MembershipSupported bool `json:"membership_supported" doc:"Whether getFavoriteMembership and getWatchlistMembership answer 200 with is_member for every item the viewer may see"`
	BatchFavorites      bool `json:"batch_favorites,omitempty" required:"false" doc:"Whether patchFavorites (PATCH /api/v2/favorites) is served to atomically add and/or remove up to 100 favorites in one request" example:"true"`
	BatchWatchlist      bool `json:"batch_watchlist,omitempty" required:"false" doc:"Whether patchWatchlist (PATCH /api/v2/watchlist) is served to atomically add and/or remove up to 100 watchlist items in one request" example:"true"`
}

// PatchFavoritesInput adds and/or removes up to 100 items on the acting
// profile's favorites list in one atomic request.
type PatchFavoritesInput struct {
	Body struct {
		Add    []ID `json:"add,omitempty" maxItems:"100" doc:"Catalog item IDs to add to favorites (up to 100 combined with remove)"`
		Remove []ID `json:"remove,omitempty" maxItems:"100" doc:"Catalog item IDs to remove from favorites (up to 100 combined with add)"`
	}
}

// PersonalListCapabilityOutput is the getPersonalListCapability response.
type PersonalListCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         PersonalListCapability
}

const opListFavorites = "listFavorites"

func registerFavorites(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)

	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/favorites", opListFavorites, "favorites",
		"List the acting profile's favorites as catalog cards, newest favorite first; items the viewer may not see are omitted.")), grantedProfileState),
		func(ctx context.Context, in *FavoriteListInput) (*FavoriteCollectionOutput, error) {
			return reg.listFavorites(ctx, cursors, in)
		})
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/favorites/{item_id}", "getFavorite", "favorites",
		"Answer whether the item is one of the acting profile's favorites: the entry, or 404 when it is not (or the viewer may not see it).")), grantedProfileState),
		reg.getFavorite)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/favorites/{item_id}/membership", "getFavoriteMembership", "favorites",
		"Answer whether the item is one of the acting profile's favorites as is_member, 200 either way; 404 only when the viewer may not see the item.")), grantedProfileState),
		reg.getFavoriteMembership)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/personal-lists", "getPersonalListCapability", "favorites",
		"Discover the favorites and watchlist membership reads.")), grantedCapability),
		reg.getPersonalListCapability)
	Register(reg, withOrigins(viewerNoContentMutation(humaOp(http.MethodPut, Prefix+"/favorites/{item_id}", "addFavorite", "favorites",
		"Add the item to the acting profile's favorites. Adding an item already there succeeds and changes nothing, so a retry repeats no change or notification; it cannot resend notifications an interrupted earlier call never sent.")), grantedProfileState),
		reg.addFavorite)
	Register(reg, withOrigins(viewerNoContentMutation(humaOp(http.MethodDelete, Prefix+"/favorites/{item_id}", "deleteFavorite", "favorites",
		"Remove the item from the acting profile's favorites. An absent entry succeeds and changes nothing, so a retry repeats no change or notification; it cannot resend notifications an interrupted earlier call never sent.")), grantedProfileState),
		reg.deleteFavorite)
	Register(reg, withOrigins(viewerNoContentMutation(humaOp(http.MethodPatch, Prefix+"/favorites", "patchFavorites", "favorites",
		"Atomically add and/or remove up to 100 items on the acting profile's favorites list in one transaction. Adding an inaccessible or unknown item fails atomically with 404 before any write; absent removals succeed as no-ops.")), grantedProfileState),
		reg.patchFavorites)
}

// personalListViewer is the identity a personal-list seam acts as. The v2
// listener does not read a device header, so the access filter carries no
// device id.
func personalListViewer(ctx context.Context, art imagesize.Request) (handlers.PersonalListViewer, *Problem) {
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return handlers.PersonalListViewer{}, p
	}
	return handlers.PersonalListViewer{
		UserID: userID, ProfileID: profileID, Access: handlers.AccessFilterFromContext(ctx, ""),
		ImageSize: art.Size, ImageWidths: art.Widths,
	}, nil
}

// personalListScope binds a personal list's cursor to the profile and the
// viewer policy that filters its cards, and to the keyset it pages by.
func personalListScope(ctx context.Context, operationID string, viewer handlers.PersonalListViewer) CursorScope {
	return CursorScope{
		OperationID: operationID,
		Security:    strconv.Itoa(viewer.UserID) + "/" + viewer.ProfileID + "/" + viewerScopeDigest(ctx),
		Sort:        "-added_at,-item_id",
		Tiebreaker:  tiebreakerItemID,
	}
}

// personalListPosition is the favorites and watchlist cursor payload: the
// keyset (added_at, media_item_id) of the last entry the previous page
// emitted, in the store's own string form. The next page resumes strictly
// after it, so an entry added or removed between pages neither repeats nor
// hides a row, and equal timestamps are ordered by the unique item id.
type personalListPosition struct {
	AddedAt     string `json:"a"`
	MediaItemID string `json:"m"`
}

// decodeListKey reads the keyset a personal list's cursor carries; no
// cursor starts at the newest row.
func decodeListKey(cursors *Cursors, scope CursorScope, cursor string) (*userstore.ListKey, *Problem) {
	if cursor == "" {
		return nil, nil
	}
	var pos personalListPosition
	if p := cursors.Decode(scope, cursor, &pos); p != nil {
		return nil, p
	}
	return &userstore.ListKey{AddedAt: pos.AddedAt, MediaItemID: pos.MediaItemID}, nil
}

// listFavorites answers from the same listing v1 GET /favorites uses, paged
// by keyset; a limit+1 probe decides has_more. The seam answers only entries
// the viewer may see, so the probe and the cursor row are visible items and a
// cursor never names a hidden title.
func (reg *Registry) listFavorites(ctx context.Context, cursors *Cursors, in *FavoriteListInput) (*FavoriteCollectionOutput, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("favorites")
	}
	viewer, p := personalListViewer(ctx, in.Artwork())
	if p != nil {
		return nil, p
	}
	scope := personalListScope(ctx, opListFavorites, viewer)
	after, p := decodeListKey(cursors, scope, in.Cursor)
	if p != nil {
		return nil, p
	}
	entries, cards, err := reg.deps.PersonalLists.ListFavoritesPage(ctx, viewer, after, in.Limit+1)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items, next, p := personalListPage(cursors, scope, in.Limit, entries, cards, reg.ratingSelection(ctx), func(e userstore.Favorite) userstore.ListKey {
		return userstore.ListKey{AddedAt: e.AddedAt, MediaItemID: e.MediaItemID}
	})
	if p != nil {
		return nil, p
	}
	reg.attachCustomOverlaysFromContext(ctx, catalogItemPtrs(items)...)
	return &FavoriteCollectionOutput{Body: FavoriteCollection{Collection: Paginated(items, next)}}, nil
}

// personalListPage renders the cards of a limit+1 probe as the page and
// mints the next cursor, the keyset of the last entry of the page, when a
// probe row followed. The cards preserve entry order and omit unresolved
// entries, so the probe row's card, when it has one, can only be the last
// card.
func personalListPage[E any](cursors *Cursors, scope CursorScope, limit int, entries []E, cards []handlers.CollectionItemView, sel ratingsources.Selection, keyOf func(E) userstore.ListKey) ([]CatalogItem, string, *Problem) {
	next := ""
	if len(entries) > limit {
		probe := keyOf(entries[limit])
		if n := len(cards); n > 0 && cards[n-1].ContentID == probe.MediaItemID {
			cards = cards[:n-1]
		}
		last := keyOf(entries[limit-1])
		var err error
		if next, err = cursors.Encode(scope, personalListPosition{AddedAt: last.AddedAt, MediaItemID: last.MediaItemID}); err != nil {
			return nil, "", NewProblem(TypeInternalError, "An unexpected error occurred.")
		}
	}
	items := make([]CatalogItem, 0, len(cards))
	for _, card := range cards {
		items = append(items, catalogItemOfListing(card, sel))
	}
	return items, next, nil
}

func (reg *Registry) getFavorite(ctx context.Context, in *FavoriteItemInput) (*FavoriteEntryOutput, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("favorites")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	entry, found, err := reg.deps.PersonalLists.GetFavorite(ctx, viewer, string(in.ItemID))
	if err != nil {
		return nil, serviceProblem(err)
	}
	if !found {
		return nil, NewProblem(TypeNotFound, "The item is not one of the profile's favorites.")
	}
	added, p := storeInstant(entry.AddedAt)
	if p != nil {
		return nil, p
	}
	return &FavoriteEntryOutput{Body: FavoriteEntry{ItemID: ID(entry.MediaItemID), AddedAt: added}}, nil
}

func (reg *Registry) getFavoriteMembership(ctx context.Context, in *FavoriteItemInput) (*PersonalListMembershipOutput, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("favorites")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	entry, found, err := reg.deps.PersonalLists.GetFavorite(ctx, viewer, string(in.ItemID))
	if err != nil {
		return nil, serviceProblem(err)
	}
	return personalListMembership(in.ItemID, found, entry.AddedAt)
}

// personalListMembership renders a membership read: the entry's added_at
// when the item is on the list, is_member false otherwise.
func personalListMembership(itemID ID, found bool, addedAt string) (*PersonalListMembershipOutput, error) {
	out := &PersonalListMembershipOutput{Body: PersonalListMembership{ItemID: itemID, IsMember: found}}
	if found {
		added, p := storeInstant(addedAt)
		if p != nil {
			return nil, p
		}
		out.Body.AddedAt = &added
	}
	return out, nil
}

func (reg *Registry) getPersonalListCapability(_ context.Context, _ *CapabilityInput) (*PersonalListCapabilityOutput, error) {
	configured := reg.deps.PersonalLists != nil
	doc := PersonalListCapability{Capability: Capability{State: configuredCapabilityState(configured)}, MembershipSupported: configured, BatchFavorites: configured, BatchWatchlist: configured}
	return &PersonalListCapabilityOutput{Body: doc}, nil
}

func (reg *Registry) addFavorite(ctx context.Context, in *FavoriteItemInput) (*struct{}, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("favorites")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	if err := reg.deps.PersonalLists.AddFavorite(ctx, viewer, string(in.ItemID)); err != nil {
		return nil, serviceProblem(err)
	}
	return nil, nil
}

func (reg *Registry) deleteFavorite(ctx context.Context, in *FavoriteItemInput) (*struct{}, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("favorites")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	if err := reg.deps.PersonalLists.RemoveFavorite(ctx, viewer, string(in.ItemID)); err != nil {
		return nil, serviceProblem(err)
	}
	return nil, nil
}

func (reg *Registry) patchFavorites(ctx context.Context, in *PatchFavoritesInput) (*struct{}, error) {
	if reg.deps.PersonalLists == nil {
		return nil, unavailable("favorites")
	}
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	addIDs, removeIDs, valErr := validateIDSetDelta(in.Body.Add, in.Body.Remove, handlers.MaxPersonalListBatchItems)
	if valErr != nil {
		return nil, valErr
	}
	if err := reg.deps.PersonalLists.PatchFavorites(ctx, viewer, addIDs, removeIDs); err != nil {
		return nil, serviceProblem(err)
	}
	return nil, nil
}

const (
	favBatchErrProvideOne = "Provide at least one item in add or remove."
	favBatchErrEmptyID    = "Item ID must not be empty."
	favBatchErrDupAdd     = "Duplicate item ID in add."
	favBatchErrDupRemove  = "Duplicate item ID in remove."
	favBatchErrOverlap    = "Item ID cannot appear in both add and remove."
)

func validateIDSetDelta(add, remove []ID, maxTotal int) ([]string, []string, *Problem) {
	total := len(add) + len(remove)
	if total == 0 {
		return nil, nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody, Code: codeInvalid, Detail: favBatchErrProvideOne})
	}
	if total > maxTotal {
		return nil, nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody, Code: codeInvalid, Detail: "Combined add and remove items must not exceed " + strconv.Itoa(maxTotal) + "."})
	}

	var errs []ProblemError
	addSet := make(map[string]struct{}, len(add))
	addOut := make([]string, 0, len(add))
	for i, raw := range add {
		id := strings.TrimSpace(string(raw))
		loc := "body.add[" + strconv.Itoa(i) + "]"
		if id == "" {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: favBatchErrEmptyID})
			continue
		}
		if _, dup := addSet[id]; dup {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: favBatchErrDupAdd})
			continue
		}
		addSet[id] = struct{}{}
		addOut = append(addOut, id)
	}

	removeSet := make(map[string]struct{}, len(remove))
	removeOut := make([]string, 0, len(remove))
	for i, raw := range remove {
		id := strings.TrimSpace(string(raw))
		loc := "body.remove[" + strconv.Itoa(i) + "]"
		if id == "" {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: favBatchErrEmptyID})
			continue
		}
		if _, dup := removeSet[id]; dup {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: favBatchErrDupRemove})
			continue
		}
		if _, overlap := addSet[id]; overlap {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: favBatchErrOverlap})
			continue
		}
		removeSet[id] = struct{}{}
		removeOut = append(removeOut, id)
	}
	if len(errs) > 0 {
		return nil, nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").WithErrors(errs...)
	}
	return addOut, removeOut, nil
}
