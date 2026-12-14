package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type CollectionPreconditions struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type CollectionOrderReadInput struct {
	GroupID string `query:"group_id" doc:"Omit: personal collection groups are no longer supported, and any value is a validation failure"`
}
type CollectionOrderOutput struct {
	ETag string `header:"ETag"`
	Body CollectionOrder
}
type CollectionGroupsOrderOutput struct {
	ETag string `header:"ETag"`
	Body CollectionGroupOrder
}
type CollectionItemsOrder struct {
	OrderedIDs []ID `json:"ordered_ids"`
	HasMore    bool `json:"has_more" doc:"True when this collection exceeds the 200-item editable order window"`
}
type CollectionItemsOrderOutput struct {
	ETag string `header:"ETag"`
	Body CollectionItemsOrder
}

// collectionEditorReads reads one profile's collection editor state: a
// collection, the profile's order of its own collections, and a manual
// collection's item order.
type collectionEditorReads interface {
	PersonalCollectionEditor(context.Context, int, string, string) (handlers.PersonalCollectionEditorView, error)
	PersonalCollectionOrderEditor(context.Context, int, string) (handlers.PersonalCollectionOrderView, error)
	PersonalCollectionItemsOrderEditor(context.Context, int, string, string) (handlers.PersonalCollectionOrderView, error)
}
type collectionEditors interface {
	collectionEditorReads
	PersonalCollectionGroupsEditor(context.Context, int) ([]handlers.CollectionGroupView, int64, error)
	PersonalCollectionGroupEditor(context.Context, int, string) (handlers.PersonalCollectionGroupEditorView, error)
}

// collectionOwner is the account and profile whose personal collections an
// operation reads or changes, and the binding of the validators and cursors
// it mints: the account, profile and viewer scope they are valid for.
type collectionOwner struct {
	userID    int
	profileID string
	binding   string
}

// requestCollectionOwner is the acting account and profile, bound to the
// request's viewer scope.
func requestCollectionOwner(ctx context.Context) collectionOwner {
	return collectionOwner{userID: claimsFrom(ctx).UserID, profileID: profileFrom(ctx), binding: requestCollectionBinding(ctx)}
}

// requestCollectionBinding binds a validator or cursor to the acting account,
// profile and viewer scope.
func requestCollectionBinding(ctx context.Context) string {
	return strconv.Itoa(claimsFrom(ctx).UserID) + ":" + profileFrom(ctx) + ":" + viewerScopeDigest(ctx)
}

func (reg *Registry) collectionEditors() (collectionEditors, *Problem) {
	s, ok := reg.deps.PersonalCollections.(collectionEditors)
	if !ok {
		return nil, unavailable("collection editor")
	}
	return s, nil
}
func collectionEditorTag(ctx context.Context, kind, id string, revision int64) EntityTag {
	return collectionEditorTagFor(requestCollectionBinding(ctx), kind, id, revision)
}

// collectionEditorTagFor is collectionEditorTag bound to binding.
func collectionEditorTagFor(binding, kind, id string, revision int64) EntityTag {
	return RenderETag("collections:"+kind+":"+binding, id, revision)
}

// personalCollectionEditorTag includes the live count, which can change when
// catalog contents or watch state change without a collection edit. The
// collection revision still fences stored edits in the mutation transaction.
func personalCollectionEditorTag(binding, id string, view handlers.PersonalCollectionEditorView) EntityTag {
	return collectionEditorTagFor(binding, "collection:count:"+strconv.Itoa(view.Collection.ItemCount), id, view.Revision)
}

func collectionGuard(ctx context.Context, headers CollectionPreconditions, tag EntityTag, revision int64) (context.Context, *Problem) {
	if p := EvaluateGuardedPreconditions(headers.IfMatch, headers.IfNoneMatch, tag); p != nil {
		return ctx, p
	}
	if headers.IfMatch == "*" {
		revision = -1
	}
	return handlers.WithCollectionExpectedRevision(ctx, revision), nil
}
func registerCollectionEditors(reg *Registry) {
	op := func(path, id string) Operation {
		return Operation{Operation: humaOp(http.MethodGet, Prefix+path, id, "collections", "Read the canonical collection editor state and its strong validator."), Class: ClassProfileScoped, ServiceBacked: true}
	}
	Register(reg, withOrigins(op("/collections/order", "getCollectionOrder"), grantedCollectionRead), reg.getCollectionOrder)
	// Personal collection groups were removed (#1615): these answer 501.
	groupOp := func(path, id string) Operation {
		o := op(path, id)
		o.Summary = groupsRemovedSummary
		o.Errors = append(o.Errors, http.StatusNotImplemented)
		return o
	}
	Register(reg, withOrigins(groupOp("/collections/groups/order", "getCollectionGroupsOrder"), grantedCollectionRead), reg.getCollectionGroupsOrder)
	Register(reg, withOrigins(groupOp("/collections/groups/{id}", "getCollectionGroup"), grantedCollectionRead), reg.getCollectionGroup)
	Register(reg, withOrigins(op("/collections/{id}/items/order", "getCollectionItemsOrder"), grantedCollectionRead), reg.getCollectionItemsOrder)
}
func (reg *Registry) getCollectionOrder(ctx context.Context, in *CollectionOrderReadInput) (*CollectionOrderOutput, error) {
	s, p := reg.collectionEditors()
	if p != nil {
		return nil, p
	}
	if in.GroupID != "" {
		return nil, collectionGroupScopeProblem("query.group_id")
	}
	return readCollectionOrder(ctx, s, requestCollectionOwner(ctx))
}

// readCollectionOrder reads owner's order of its own collections and its
// validator.
func readCollectionOrder(ctx context.Context, s collectionEditorReads, o collectionOwner) (*CollectionOrderOutput, error) {
	v, e := s.PersonalCollectionOrderEditor(ctx, o.userID, o.profileID)
	if e != nil {
		return nil, collectionProblem(e)
	}
	ids := make([]ID, 0, len(v.OrderedIDs))
	for _, id := range v.OrderedIDs {
		ids = append(ids, ID(id))
	}
	return &CollectionOrderOutput{ETag: collectionEditorTagFor(o.binding, "order", "", v.Revision).String(), Body: CollectionOrder{OrderedIDs: ids}}, nil
}
func (reg *Registry) getCollectionGroupsOrder(ctx context.Context, _ *struct{}) (*CollectionGroupsOrderOutput, error) {
	s, p := reg.collectionEditors()
	if p != nil {
		return nil, p
	}
	groups, rev, e := s.PersonalCollectionGroupsEditor(ctx, claimsFrom(ctx).UserID)
	if e != nil {
		return nil, collectionProblem(e)
	}
	ids := make([]ID, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, ID(g.ID))
	}
	return &CollectionGroupsOrderOutput{ETag: collectionEditorTag(ctx, "groups-order", "", rev).String(), Body: CollectionGroupOrder{OrderedIDs: ids}}, nil
}
func (reg *Registry) getCollectionGroup(ctx context.Context, in *CollectionGroupIDInput) (*CollectionGroupOutput, error) {
	s, p := reg.collectionEditors()
	if p != nil {
		return nil, p
	}
	v, e := s.PersonalCollectionGroupEditor(ctx, claimsFrom(ctx).UserID, string(in.ID))
	if e != nil {
		return nil, collectionProblem(e)
	}
	return &CollectionGroupOutput{ETag: collectionEditorTag(ctx, "group", string(in.ID), v.Revision).String(), Body: collectionGroupOf(v.Group)}, nil
}
func (reg *Registry) getCollectionItemsOrder(ctx context.Context, in *PersonalCollectionIDInput) (*CollectionItemsOrderOutput, error) {
	s, p := reg.collectionEditors()
	if p != nil {
		return nil, p
	}
	return readCollectionItemsOrder(ctx, s, requestCollectionOwner(ctx), string(in.ID))
}

// readCollectionItemsOrder reads the item order of owner's manual collection
// id and its validator.
func readCollectionItemsOrder(ctx context.Context, s collectionEditorReads, o collectionOwner, id string) (*CollectionItemsOrderOutput, error) {
	v, e := s.PersonalCollectionItemsOrderEditor(ctx, o.userID, o.profileID, id)
	if e != nil {
		return nil, collectionProblem(e)
	}
	ids := make([]ID, 0, len(v.OrderedIDs))
	for _, id := range v.OrderedIDs {
		ids = append(ids, ID(id))
	}
	return &CollectionItemsOrderOutput{ETag: collectionEditorTagFor(o.binding, "items-order", id, v.Revision).String(), Body: CollectionItemsOrder{OrderedIDs: ids, HasMore: v.HasMore}}, nil
}

func (reg *Registry) prepareCollectionGuard(ctx context.Context, kind, id string, headers CollectionPreconditions) (context.Context, EntityTag, *Problem) {
	s, p := reg.collectionEditors()
	if p != nil {
		return ctx, EntityTag{}, p
	}
	return prepareCollectionGuardFor(ctx, s, requestCollectionOwner(ctx), kind, id, headers)
}

// prepareCollectionGuardFor evaluates headers against owner's current editor
// state of kind and id, read through s, and returns the context that carries
// the expected revision into the write.
func prepareCollectionGuardFor(ctx context.Context, s collectionEditorReads, o collectionOwner, kind, id string, headers CollectionPreconditions) (context.Context, EntityTag, *Problem) {
	var rev int64
	var err error
	var tag EntityTag
	switch kind {
	case "collection":
		var v handlers.PersonalCollectionEditorView
		v, err = s.PersonalCollectionEditor(ctx, o.userID, o.profileID, id)
		if err == nil && v.Collection.CreatorProfileID != o.profileID {
			return ctx, EntityTag{}, NewProblem(TypePermissionDenied, "Only the creator can edit this collection.")
		}
		rev = v.Revision
		tag = personalCollectionEditorTag(o.binding, id, v)
	case "items-order":
		var v handlers.PersonalCollectionOrderView
		v, err = s.PersonalCollectionItemsOrderEditor(ctx, o.userID, o.profileID, id)
		rev = v.Revision
	case "group", "groups-order":
		groups, ok := s.(collectionEditors)
		if !ok {
			return ctx, EntityTag{}, unavailable("collection editor")
		}
		if kind == "group" {
			var v handlers.PersonalCollectionGroupEditorView
			v, err = groups.PersonalCollectionGroupEditor(ctx, o.userID, id)
			rev = v.Revision
		} else {
			_, rev, err = groups.PersonalCollectionGroupsEditor(ctx, o.userID)
		}
	case "order":
		var v handlers.PersonalCollectionOrderView
		v, err = s.PersonalCollectionOrderEditor(ctx, o.userID, o.profileID)
		rev = v.Revision
	}
	if err != nil {
		return ctx, EntityTag{}, collectionProblem(err)
	}
	if tag.IsZero() {
		tag = collectionEditorTagFor(o.binding, kind, id, rev)
	}
	next, p := collectionGuard(ctx, headers, tag, rev)
	return next, tag, p
}
func (reg *Registry) guardedCollectionError(ctx context.Context, kind, id string, err error) error {
	if !errors.Is(err, userstore.ErrCollectionRevisionMismatch) {
		return collectionProblem(err)
	}
	s, p := reg.collectionEditors()
	if p != nil {
		return p
	}
	return guardedCollectionErrorFor(ctx, s, requestCollectionOwner(ctx), kind, id, err)
}

// guardedCollectionErrorFor renders a guarded write's failure: a revision
// the store refused is 412 with owner's current validator.
func guardedCollectionErrorFor(ctx context.Context, s collectionEditorReads, o collectionOwner, kind, id string, err error) error {
	if !errors.Is(err, userstore.ErrCollectionRevisionMismatch) {
		return collectionProblem(err)
	}
	_, tag, p := prepareCollectionGuardFor(ctx, s, o, kind, id, CollectionPreconditions{IfMatch: "*"})
	if p != nil {
		return p
	}
	return StaleVersionProblem(tag)
}
