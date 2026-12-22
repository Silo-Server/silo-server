package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const collectionItemTiebreaker = "media_item_id"

type PersonalCollectionItemsInput struct {
	ID ID `path:"id"`
	LimitParam
	Cursor string `query:"cursor"`
}
type LibraryCollectionItemsInput struct {
	ID           ID `path:"id"`
	CollectionID ID `path:"collection_id"`
	LimitParam
	Cursor string `query:"cursor"`
}
type PersonalCollectionItem struct {
	Title        string  `json:"title,omitempty" doc:"Catalog title when the item is available."`
	CollectionID ID      `json:"collection_id"`
	MediaItemID  ID      `json:"media_item_id"`
	Position     int     `json:"position"`
	AddedAt      Instant `json:"added_at"`
}
type PersonalCollectionItemsOutput struct {
	Body Collection[PersonalCollectionItem]
}
type collectionContinuation struct {
	Query    *catalogsvc.QueryCursor          `json:"q,omitempty"`
	Revision int64                            `json:"r"`
	Position userstore.CollectionItemPosition `json:"p"`
	// Member is Position's member id, sealed, when the page ends on a member
	// the viewer can't open: the cursor must not tell the viewer which title
	// that is. A page ending on a title it showed keeps the id in Position,
	// which every server version reads.
	Member string `json:"m,omitempty"`
}

func registerCollectionPaging(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, Operation{Operation: humaOp(http.MethodGet, Prefix+"/collections/{id}/items", "getCollectionItems", "collections", "Page collection items in stable order. Restart after a collection change."), Class: ClassProfileScoped, ServiceBacked: true, Origins: grantedCollectionRead}, func(ctx context.Context, in *PersonalCollectionItemsInput) (*PersonalCollectionItemsOutput, error) {
		return reg.personalCollectionPage(ctx, cursors, in)
	})
	Register(reg, Operation{Operation: humaOp(http.MethodGet, Prefix+"/library/{id}/collections/{collection_id}/items", "getLibraryCollectionItems", "libraries", "Page visible library collection items in stable order. Restart after a collection change."), Class: ClassProfileScoped, ServiceBacked: true, Origins: grantedLibraryRead}, func(ctx context.Context, in *LibraryCollectionItemsInput) (*CatalogItemCollectionOutput, error) {
		return reg.libraryCollectionPage(ctx, cursors, in)
	})
}
func collectionPageScope(ctx context.Context, operation, filter string) CursorScope {
	return collectionPageScopeFor(requestCollectionBinding(ctx), operation, filter)
}

// collectionPageScopeFor is collectionPageScope bound to binding.
func collectionPageScopeFor(binding, operation, filter string) CursorScope {
	return CursorScope{OperationID: operation, Security: binding, Filter: filter, Sort: "position", Tiebreaker: collectionItemTiebreaker}
}
func collectionPageOptions(c *Cursors, s CursorScope, cursor string, limit int) (userstore.CollectionItemsPageOptions, *Problem) {
	o := userstore.CollectionItemsPageOptions{Limit: limit}
	if cursor != "" {
		var pos collectionContinuation
		if p := c.Decode(s, cursor, &pos); p != nil {
			return o, p
		}
		if pos.Member != "" {
			id, ok := c.open(pos.Member)
			if !ok {
				return o, NewProblem(TypeInvalidCursor, "The cursor is malformed, tampered with, or belongs to a different query.")
			}
			pos.Position.MediaItemID = id
		}
		if pos.Revision <= 0 || (pos.Position.MediaItemID == "" && pos.Query == nil) {
			return o, NewProblem(TypeInvalidCursor, "The continuation has no collection witness.")
		}
		o.Revision = pos.Revision
		if pos.Query == nil {
			o.After = &pos.Position
		}
	}
	return o, nil
}

// collectionPageNext mints the cursor of a page that has more. shown is the
// member id of the last item the page answers, or empty when it answers none;
// a continuation after any other member seals that member's id.
func collectionPageNext(c *Cursors, s CursorScope, more bool, revision int64, last *userstore.CollectionItemPosition, query *catalogsvc.QueryCursor, shown string) (string, error) {
	if !more {
		return "", nil
	}
	if query != nil {
		return c.Encode(s, collectionContinuation{Revision: revision, Query: query})
	}
	if last == nil {
		return "", NewProblem(TypeInternalError, "The page has no continuation witness.")
	}
	if last.MediaItemID == shown {
		return c.Encode(s, collectionContinuation{Revision: revision, Position: *last})
	}
	member, err := c.seal(last.MediaItemID)
	if err != nil {
		return "", err
	}
	return c.Encode(s, collectionContinuation{Revision: revision, Position: userstore.CollectionItemPosition{Position: last.Position}, Member: member})
}

// personalCollectionPager pages a personal collection's items under an
// explicit access filter.
type personalCollectionPager interface {
	PersonalCollectionItemsPage(context.Context, int, string, string, catalogsvc.AccessFilter, userstore.CollectionItemsPageOptions, *catalogsvc.QueryCursor) (handlers.PersonalCollectionPageView, error)
}

func (reg *Registry) personalCollectionPage(ctx context.Context, c *Cursors, in *PersonalCollectionItemsInput) (*PersonalCollectionItemsOutput, error) {
	s, ok := reg.deps.PersonalCollections.(personalCollectionPager)
	if !ok {
		return nil, unavailable("collection paging")
	}
	if _, p := actingUserID(ctx); p != nil {
		return nil, p
	}
	return pagePersonalCollection(ctx, s, c, requestCollectionOwner(ctx), handlers.AccessFilterFromContext(ctx, ""), "getCollectionItems", in)
}

// pagePersonalCollection pages owner's collection in.ID under access, with
// cursors bound to owner and operationID.
func pagePersonalCollection(ctx context.Context, s personalCollectionPager, c *Cursors, o collectionOwner, access catalogsvc.AccessFilter, operationID string, in *PersonalCollectionItemsInput) (*PersonalCollectionItemsOutput, error) {
	scope := collectionPageScopeFor(o.binding, operationID, string(in.ID))
	opts, p := collectionPageOptions(c, scope, in.Cursor, in.Limit)
	if p != nil {
		return nil, p
	}
	v, e := s.PersonalCollectionItemsPage(ctx, o.userID, o.profileID, string(in.ID), access, opts, collectionQueryPosition(c, scope, in.Cursor))
	if e != nil {
		return nil, collectionProblem(e)
	}
	items := make([]PersonalCollectionItem, 0, len(v.Items))
	for _, i := range v.Items {
		stamp := instantOfStamp(i.AddedAt)
		if stamp == nil {
			return nil, NewProblem(TypeInternalError, "The membership has an invalid timestamp.")
		}
		items = append(items, PersonalCollectionItem{CollectionID: ID(i.CollectionID), MediaItemID: ID(i.MediaItemID), Title: i.Title, Position: i.Position, AddedAt: *stamp})
	}
	shown := ""
	if len(v.Items) > 0 {
		shown = v.Items[len(v.Items)-1].MediaItemID
	}
	next, e := collectionPageNext(c, scope, v.HasMore, v.Revision, v.Last, v.Query, shown)
	if e != nil {
		return nil, e
	}
	return &PersonalCollectionItemsOutput{Body: Paginated(items, next)}, nil
}
func (reg *Registry) libraryCollectionPage(ctx context.Context, c *Cursors, in *LibraryCollectionItemsInput) (*CatalogItemCollectionOutput, error) {
	s, ok := reg.deps.LibraryCollections.(interface {
		LibraryCollectionItemsPage(context.Context, int, string, catalogsvc.AccessFilter, userstore.CollectionItemsPageOptions, *catalogsvc.QueryCursor) (handlers.LibraryCollectionPageView, error)
	})
	if !ok {
		return nil, unavailable("collection paging")
	}
	id, p := libraryID(in.ID)
	if p != nil {
		return nil, p
	}
	scope := collectionPageScope(ctx, "getLibraryCollectionItems", string(in.ID)+":"+string(in.CollectionID))
	opts, p := collectionPageOptions(c, scope, in.Cursor, in.Limit)
	if p != nil {
		return nil, p
	}
	filter := handlers.AccessFilterFromContext(ctx, "")
	v, e := s.LibraryCollectionItemsPage(ctx, id, string(in.CollectionID), filter, opts, collectionQueryPosition(c, scope, in.Cursor))
	if e != nil {
		return nil, collectionProblem(e)
	}
	items := make([]CatalogItem, 0, len(v.Items))
	sel := reg.ratingSelection(ctx)
	for _, i := range v.Items {
		items = append(items, catalogItemOfListing(i, sel))
	}
	reg.attachCustomOverlays(ctx, filter, catalogItemPtrs(items)...)
	shown := ""
	if len(v.Items) > 0 {
		shown = v.Items[len(v.Items)-1].ContentID
	}
	next, e := collectionPageNext(c, scope, v.HasMore, v.Revision, v.Last, v.Query, shown)
	if e != nil {
		return nil, e
	}
	return &CatalogItemCollectionOutput{Body: CatalogItemCollection{Collection: Paginated(items, next)}}, nil
}

func collectionQueryPosition(c *Cursors, s CursorScope, cursor string) *catalogsvc.QueryCursor {
	if cursor == "" {
		return nil
	}
	var p collectionContinuation
	if c.Decode(s, cursor, &p) != nil {
		return nil
	}
	return p.Query
}
