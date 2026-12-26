package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type PersonalCollectionPageView struct {
	Query    *catalog.QueryCursor
	Items    []PersonalCollectionItemView
	Revision int64
	HasMore  bool
	Last     *userstore.CollectionItemPosition
}
type LibraryCollectionPageView struct {
	Query    *catalog.QueryCursor
	Items    []CollectionItemView
	Revision int64
	HasMore  bool
	Last     *userstore.CollectionItemPosition
}

func collectionPageError(err error) error {
	// A query cursor issued under an older sort order needs the same restart.
	if errors.Is(err, userstore.ErrCollectionChanged) || errors.Is(err, catalog.ErrCatalogCursorChanged) {
		return apiError(http.StatusConflict, "collection_changed", "The collection changed; restart from the first page")
	}
	if errors.Is(err, userstore.ErrCollectionNotFound) || errors.Is(err, catalog.ErrLibraryCollectionNotFound) {
		return apiError(http.StatusNotFound, "not_found", "Collection not found")
	}
	return apiError(http.StatusInternalServerError, "internal_error", "Failed to load collection items")
}
func (h *CollectionHandler) PersonalCollectionItemsPage(ctx context.Context, userID int, profileID, id string, access catalog.AccessFilter, opts userstore.CollectionItemsPageOptions, afterQuery *catalog.QueryCursor) (PersonalCollectionPageView, error) {
	out := PersonalCollectionPageView{Items: []PersonalCollectionItemView{}}
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return out, collectionPageError(err)
	}
	pager, ok := store.(userstore.CollectionItemsPager)
	if !ok {
		return out, apiError(http.StatusServiceUnavailable, "unavailable", "Collection paging is unavailable")
	}
	// The first bounded witness precedes authorization and the content read. The
	// second read must observe the same revision, including on an initial request.
	witness, err := pager.CollectionRevision(ctx, id)
	if err != nil {
		return out, collectionPageError(err)
	}
	_, c, err := h.personalCollectionStore(ctx, userID, profileID, id, false)
	if err != nil {
		return out, err
	}
	// Another profile's collection shows only what its owner can access too.
	access, err = catalog.PersonalCollectionFilter(ctx, h.CollectionOwners, access, userID, profileID, c.CreatorProfileID)
	if err != nil {
		return out, collectionPageError(err)
	}
	if catalog.IsLiveQueryType(c.CollectionType) {
		if opts.Revision != 0 && opts.Revision != witness {
			return out, collectionPageError(userstore.ErrCollectionChanged)
		}
		var def catalog.QueryDefinition
		if err := json.Unmarshal([]byte(c.QueryDefinition), &def); err != nil {
			return out, apiError(400, "bad_request", "Invalid smart collection query")
		}
		def = catalog.ApplySmartCollectionItemLimit(def.Normalize())
		if err := def.ValidateWithOptions(true, true); err != nil {
			return out, apiError(400, "bad_request", err.Error())
		}
		if h.Executor == nil {
			return out, apiError(503, "unavailable", "Catalog queries are unavailable")
		}
		page, err := h.Executor.PreviewCursorPage(ctx, def, access, opts.Limit, afterQuery, false)
		if err != nil {
			return out, collectionPageError(err)
		}
		revision, err := pager.CollectionRevision(ctx, id)
		if err != nil {
			return out, collectionPageError(err)
		}
		if revision != witness {
			return out, collectionPageError(userstore.ErrCollectionChanged)
		}
		consumed := 0
		if afterQuery != nil {
			consumed = afterQuery.Consumed
		}
		for index, item := range h.Books.shownTo(ctx, page.Items, access) {
			out.Items = append(out.Items, PersonalCollectionItemView{CollectionID: id, MediaItemID: item.ContentID, Title: item.Title, Position: consumed + index, AddedAt: c.CreatedAt})
		}
		out.Revision = witness
		out.HasMore = page.HasMore
		out.Query = page.Next
		return out, nil
	}
	if opts.Revision != 0 && opts.Revision != witness {
		return out, collectionPageError(userstore.ErrCollectionChanged)
	}
	opts.Revision = witness
	if h.Executor == nil || h.Executor.Pool == nil {
		return out, apiError(http.StatusServiceUnavailable, "unavailable", "Catalog access is unavailable")
	}
	catalogItems := catalog.NewItemRepository(h.Executor.Pool)
	page, visible, last, err := pageShownMembers(ctx, opts, func(o userstore.CollectionItemsPageOptions) (userstore.CollectionItemsPage, error) {
		return pager.ListCollectionItemsPage(ctx, id, o)
	}, func(ids []string) ([]*models.MediaItem, error) {
		return catalogItems.GetListedByIDsWithAccess(ctx, ids, access)
	})
	if err != nil {
		return out, collectionPageError(err)
	}
	titles := make(map[string]string, len(visible))
	for _, i := range h.Books.shownTo(ctx, visible, access) {
		titles[i.ContentID] = i.Title
	}
	for _, i := range page.Items {
		out.Items = append(out.Items, PersonalCollectionItemView{CollectionID: i.CollectionID, MediaItemID: i.MediaItemID, Title: titles[i.MediaItemID], Position: i.Position, AddedAt: i.AddedAt})
	}
	if _, err = pager.ListCollectionItemsPage(ctx, id, userstore.CollectionItemsPageOptions{Limit: 1, Revision: page.Revision}); err != nil {
		return out, collectionPageError(err)
	}
	out.Revision = page.Revision
	out.HasMore = page.HasMore
	out.Last = last
	return out, nil
}

// maxMembersWindow is the most members one membership read may return
// (userstore.CollectionItemsPageOptions.Validate). maxSkippedMembers bounds
// how many members outside the viewer's access one request reads past.
const (
	maxMembersWindow  = 500
	maxSkippedMembers = 5000
)

// pageShownMembers reads windows of a manual collection's members from opts
// until one holds a member the viewer is shown or the collection ends, and
// answers at most opts.Limit of that window's shown members with their
// catalog items. visible looks up the catalog items of a window's titles that
// the viewer may see. The page continues from the last member it shows, and a
// window of only titles outside the viewer's access moves on instead of
// answering an empty page.
//
// Each window after one of only such titles reads twice as many members, up
// to maxMembersWindow, so a short run of them costs a short lookahead rather
// than a full window of catalog lookups the page then discards. A request
// that has read past maxSkippedMembers of them answers an empty page that
// continues after the last member it read. That member is
// one the viewer can't open, so the API seals its id in the cursor.
func pageShownMembers(ctx context.Context, opts userstore.CollectionItemsPageOptions, read func(userstore.CollectionItemsPageOptions) (userstore.CollectionItemsPage, error), visible func(ids []string) ([]*models.MediaItem, error)) (userstore.CollectionItemsPage, []*models.MediaItem, *userstore.CollectionItemPosition, error) {
	limit := opts.Limit
	skipped := 0
	for {
		page, err := read(opts)
		if err != nil {
			return page, nil, nil, err
		}
		ids := make([]string, 0, len(page.Items))
		for _, i := range page.Items {
			ids = append(ids, i.MediaItemID)
		}
		items, err := visible(ids)
		if err != nil {
			return page, nil, nil, err
		}
		shown := make(map[string]bool, len(items))
		for _, i := range items {
			shown[i.ContentID] = true
		}
		kept := make([]userstore.CollectionItem, 0, len(page.Items))
		for _, i := range page.Items {
			if shown[i.MediaItemID] {
				kept = append(kept, i)
			}
		}
		if len(kept) > 0 || !page.HasMore || len(page.Items) == 0 {
			if len(kept) > limit {
				kept, page.HasMore = kept[:limit], true
			}
			page.Items = kept
			return page, itemsOfMembers(items, kept), lastShownMember(page), nil
		}
		if err := ctx.Err(); err != nil {
			return page, nil, nil, err
		}
		read := page.Items[len(page.Items)-1]
		last := &userstore.CollectionItemPosition{Position: read.Position, MediaItemID: read.MediaItemID}
		skipped += len(page.Items)
		if skipped >= maxSkippedMembers {
			page.Items = nil
			return page, nil, last, nil
		}
		opts.After = last
		opts.Revision = page.Revision
		opts.Limit = min(maxMembersWindow, 2*len(page.Items))
	}
}

// itemsOfMembers keeps the catalog items of members, so a page builds cards
// only for the titles it answers.
func itemsOfMembers(items []*models.MediaItem, members []userstore.CollectionItem) []*models.MediaItem {
	ids := make(map[string]bool, len(members))
	for _, m := range members {
		ids[m.MediaItemID] = true
	}
	out := make([]*models.MediaItem, 0, len(members))
	for _, i := range items {
		if ids[i.ContentID] {
			out = append(out, i)
		}
	}
	return out
}

// lastShownMember is the position of a page's last member, if it has one.
func lastShownMember(page userstore.CollectionItemsPage) *userstore.CollectionItemPosition {
	if len(page.Items) == 0 {
		return nil
	}
	last := page.Items[len(page.Items)-1]
	return &userstore.CollectionItemPosition{Position: last.Position, MediaItemID: last.MediaItemID}
}
func (h *LibraryCollectionHandler) LibraryCollectionItemsPage(ctx context.Context, libraryID int, id string, access catalog.AccessFilter, opts userstore.CollectionItemsPageOptions, afterQuery *catalog.QueryCursor) (LibraryCollectionPageView, error) {
	out := LibraryCollectionPageView{Items: []CollectionItemView{}}
	if err := h.requireViewableLibrary(ctx, libraryID); err != nil {
		return out, err
	}
	witness, err := h.repo.CollectionRevision(ctx, id)
	if err != nil {
		return out, collectionPageError(err)
	}
	c, err := h.repo.GetByID(ctx, id)
	if err != nil || !collectionSpansLibrary(c, libraryID) || c.Visibility != catalog.LibraryCollectionVisibilityVisible {
		return out, apiError(http.StatusNotFound, "not_found", "Collection not found")
	}
	display := catalog.LibraryCollectionDisplayFor(c, access)
	if catalog.IsLiveQueryType(c.CollectionType) {
		if opts.Revision != 0 && opts.Revision != witness {
			return out, collectionPageError(userstore.ErrCollectionChanged)
		}
		var def catalog.QueryDefinition
		if err := json.Unmarshal(c.QueryDefinition, &def); err != nil {
			return out, apiError(400, "bad_request", "Invalid smart collection query")
		}
		def = catalog.ApplySmartCollectionItemLimit(def.Normalize())
		if err := def.ValidateWithOptions(false, false); err != nil {
			return out, apiError(400, "bad_request", err.Error())
		}
		if h.Executor == nil {
			return out, apiError(503, "unavailable", "Catalog queries are unavailable")
		}
		page, err := catalog.PreviewLibraryCollectionCursorPage(ctx, h.Executor, def, display, access, opts.Limit, afterQuery)
		if err != nil {
			return out, collectionPageError(err)
		}
		revision, err := h.repo.CollectionRevision(ctx, id)
		if err != nil {
			return out, collectionPageError(err)
		}
		if revision != witness {
			return out, collectionPageError(userstore.ErrCollectionChanged)
		}
		out.Items = append(out.Items, h.itemListResponsesOf(ctx, page.Items, access)...)
		h.setListingLogos(ctx, out.Items, page.Items, access)
		out.Revision = witness
		out.HasMore = page.HasMore
		out.Query = page.Next
		return out, nil
	}
	if opts.Revision != 0 && opts.Revision != witness {
		return out, collectionPageError(userstore.ErrCollectionChanged)
	}
	opts.Revision = witness
	// A collection that hides watched titles shows the viewer only the
	// members it has not watched, so a page reads past watched members as it
	// reads past those outside the viewer's access.
	page, items, last, err := pageShownMembers(ctx, opts, func(o userstore.CollectionItemsPageOptions) (userstore.CollectionItemsPage, error) {
		return h.repo.ListItemsPage(ctx, id, o)
	}, func(ids []string) ([]*models.MediaItem, error) {
		items, err := h.itemRepo.GetListedByIDsWithAccess(ctx, ids, access)
		if err != nil || display == "" || h.Executor == nil {
			return items, err
		}
		return catalog.FilterCollectionItemsByDisplayQuery(ctx, h.Executor.Pool, items, display, access)
	})
	if err != nil {
		return out, collectionPageError(err)
	}
	byID := make(map[string]CollectionItemView, len(items))
	for _, card := range h.itemListResponsesOf(ctx, items, access) {
		byID[card.ContentID] = card
	}
	for _, i := range page.Items {
		if v, ok := byID[i.MediaItemID]; ok {
			out.Items = append(out.Items, v)
		}
	}
	h.setListingLogos(ctx, out.Items, items, access)
	if _, err = h.repo.ListItemsPage(ctx, id, userstore.CollectionItemsPageOptions{Limit: 1, Revision: page.Revision}); err != nil {
		return out, collectionPageError(err)
	}
	out.Revision = page.Revision
	out.HasMore = page.HasMore
	out.Last = last
	return out, nil
}
