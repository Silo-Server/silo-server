package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/collections/templates"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/usercollections"
)

type PersonalCollectionPosterForm struct {
	Poster    huma.FormFile `form:"poster" contentType:"image/jpeg,image/png,image/webp" required:"false"`
	SourceURL string        `form:"source_url" format:"uri-reference" required:"false"`
}

type PersonalCollectionPosterInput struct {
	ID      ID `path:"id"`
	RawBody huma.MultipartFormFiles[PersonalCollectionPosterForm]
}

type PersonalCollectionIDInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	ID          ID     `path:"id"`
}
type PersonalCollectionUpdate struct {
	Name                       *string         `json:"name,omitempty" nullable:"false" minLength:"1"`
	Description                *string         `json:"description,omitempty" nullable:"false"`
	IsShared                   *bool           `json:"is_shared,omitempty" nullable:"false" doc:"Show the collection to every profile on the login"`
	QueryDefinition            json.RawMessage `json:"query_definition,omitempty"`
	SortConfig                 json.RawMessage `json:"sort_config,omitempty"`
	SourceURL                  *string         `json:"source_url,omitempty" format:"uri-reference" nullable:"false"`
	MaxItems                   *int            `json:"max_items,omitempty" nullable:"false" minimum:"0"`
	LibraryIDs                 *[]ID           `json:"library_ids,omitempty" nullable:"false"`
	DisplayQueryDefinition     json.RawMessage `json:"display_query_definition,omitempty"`
	IncludeInServerCollections *bool           `json:"include_in_server_collections,omitempty" nullable:"false"`
	PosterSourceURL            *string         `json:"poster_source_url,omitempty" format:"uri-reference" nullable:"false"`
	GroupID                    *ID             `json:"group_id,omitempty" nullable:"true" doc:"Omit: personal collection groups are no longer supported, and setting it answers capability_unsupported"`
	SyncSchedule               *string         `json:"sync_schedule,omitempty" nullable:"false" enum:",daily,weekly,monthly" doc:"A synced list's cadence; empty stops scheduled syncs. Cron expressions are refused. Accepted when getCollectionCapabilities reports sync_schedule_editable" example:"weekly"`
}
type PersonalCollectionUpdateInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	ID          ID     `path:"id"`
	Body        PersonalCollectionUpdate
	RawBody     []byte
}
type PersonalCollectionItemInput struct {
	ID     ID `path:"id"`
	ItemID ID `path:"item_id"`
}
type PersonalCollectionAddItemInput struct {
	ID     ID `path:"id"`
	ItemID ID `path:"item_id"`
	Body   struct {
		Position int `json:"position" minimum:"0"`
	}
}
type PersonalCollectionItemsOrderInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	ID          ID     `path:"id"`
	Body        struct {
		OrderedIDs []ID `json:"ordered_ids" maxItems:"10000"`
	}
}
type PersonalCollectionPreviewInput struct {
	Body struct {
		QueryDefinition json.RawMessage `json:"query_definition"`
		Limit           int             `json:"limit" minimum:"1" maximum:"100" default:"20"`
	}
}
type PersonalCollectionPreviewItem struct {
	ContentID ID     `json:"content_id"`
	Title     string `json:"title"`
	Type      string `json:"type"`
	PosterURL string `json:"poster_url,omitempty" format:"uri-reference" doc:"Card-size poster URL; omitted when the item has none"`
}
type PersonalCollectionPreviewOutput struct {
	Body struct {
		Collection[PersonalCollectionPreviewItem]
		Total int `json:"total"`
	}
}
type PersonalCollectionImageInput struct {
	ID   ID     `path:"id"`
	Type string `query:"type" enum:"poster" default:"poster"`
}
type CollectionSortPreference struct {
	CollectionKind string `json:"collection_kind" enum:"library,user,watchlist,favorites"`
	CollectionID   ID     `json:"collection_id,omitempty"`
	Field          string `json:"field"`
	Order          string `json:"order" enum:",asc,desc"`
}
type CollectionSortPreferenceInput struct{ Body CollectionSortPreference }
type CollectionSortPreferenceDeleteInput struct {
	CollectionKind string `query:"collection_kind" required:"true" enum:"library,user,watchlist,favorites"`
	CollectionID   ID     `query:"collection_id"`
}
type CollectionSortPreferenceOutput struct{ Body CollectionSortPreference }
type PersonalCollectionTemplatesOutput struct{ Body templates.Catalog }
type PersonalCollectionSyncOutput struct{ Body CollectionSyncResult }
type ServerCollectionLibrary struct {
	LibraryID   ID                      `json:"library_id"`
	LibraryName string                  `json:"library_name"`
	TotalCount  int                     `json:"total_count"`
	Collections []LibraryCollectionCard `json:"collections"`
}
type ServerCollectionsOutput struct {
	Body struct {
		Libraries []ServerCollectionLibrary `json:"libraries"`
	}
}

type personalCollectionLifecycle interface {
	GetPersonalCollection(context.Context, int, string, string) (handlers.PersonalCollectionView, error)
	UpdatePersonalCollection(context.Context, handlers.PersonalCollectionUpdateCommand) (handlers.PersonalCollectionView, error)
	DeletePersonalCollection(context.Context, int, string, string) error
	AddPersonalCollectionItem(context.Context, int, string, string, string, int) error
	RemovePersonalCollectionItem(context.Context, int, string, string, string) error
	ReorderPersonalCollectionItems(context.Context, int, string, string, []string) error
	PreviewPersonalCollection(context.Context, handlers.PersonalCollectionPreviewRequest, catalogsvc.AccessFilter) (handlers.PersonalCollectionPreviewView, error)
	DeletePersonalCollectionImage(context.Context, int, string, string, string) error
	SetPersonalCollectionSortPreference(context.Context, int, string, catalogsvc.AccessFilter, handlers.CollectionSortPreferenceRequest) (handlers.CollectionSortPreferenceResponse, error)
	ClearPersonalCollectionSortPreference(context.Context, int, string, string, string) error
}
type personalCollectionImportLifecycle interface {
	CollectionTemplates() templates.Catalog
	SyncPersonalCollection(context.Context, int, string, string) (*usercollections.SyncResult, error)
}

func (reg *Registry) collectionLifecycle() (personalCollectionLifecycle, *Problem) {
	s, ok := reg.deps.PersonalCollections.(personalCollectionLifecycle)
	if !ok {
		return nil, unavailable("collection lifecycle")
	}
	return s, nil
}

// The 409 answers of the collection item and sync operations, which the
// handlers report as collection_not_manual and sync_in_flight and
// serviceProblem renders as conflict. The admin counterparts declare the same.
const (
	collectionNotManualDescription    = "conflict: the collection is a smart or imported one; only a manual collection's titles can be added or removed"
	collectionSyncInFlightDescription = "conflict: the scheduler on the server that took the request is handling a sync of this collection"
)

// declareConflict adds 409 to o's declared errors with description.
func declareConflict(o Operation, description string) Operation {
	o.Errors = append(o.Errors, http.StatusConflict)
	if o.Responses == nil {
		o.Responses = map[string]*huma.Response{}
	}
	o.Responses[strconv.Itoa(http.StatusConflict)] = &huma.Response{Description: description}
	return o
}

func registerPersonalCollectionLifecycle(reg *Registry) {
	op := func(method, path, id, summary string) Operation {
		o := Operation{Operation: humaOp(method, Prefix+path, id, "collections", summary), Class: ClassProfileScoped, ServiceBacked: true}
		if method != http.MethodGet {
			o.DemoRestricted = true
			o.RetrySafety = RetrySafetyNonRetryable
			o.Guarded = id == "updateCollection" || id == "deleteCollection" || id == "reorderCollectionItems"
		}
		return o
	}
	upload := op(http.MethodPut, "/collections/{id}/poster", "uploadCollectionPoster", "Upload the creator's collection poster.")
	upload.MaxBodyBytes = maxPosterBytes + posterFormOverhead
	Register(reg, withOrigins(upload, grantedCollectionWrite), reg.uploadPersonalCollectionPoster)
	Register(reg, withOrigins(op(http.MethodGet, "/collections/{id}", "getCollection", "Read a collection visible to the acting profile."), grantedCollectionRead), reg.getPersonalCollection)
	update := op(http.MethodPatch, "/collections/{id}", "updateCollection", "Update the creator's collection; omitted fields are unchanged. Another profile's shared collection answers permission_denied.")
	update.Errors = append(update.Errors, http.StatusNotImplemented) // group_id, or a feature the account's store lacks
	Register(reg, withOrigins(update, grantedCollectionWrite), reg.updatePersonalCollection)
	noContent := func(method, path, id, summary string) Operation {
		o := op(method, path, id, summary)
		o.DefaultStatus = http.StatusNoContent
		return o
	}
	Register(reg, withOrigins(noContent(http.MethodDelete, "/collections/{id}", "deleteCollection", "Delete the creator's collection."), grantedCollectionWrite), reg.deletePersonalCollection)
	Register(reg, withOrigins(declareConflict(noContent(http.MethodPut, "/collections/{id}/items/{item_id}", "addCollectionItem", "Add an item to the creator's manual collection."), collectionNotManualDescription), grantedCollectionWrite), reg.addPersonalCollectionItem)
	Register(reg, withOrigins(declareConflict(noContent(http.MethodDelete, "/collections/{id}/items/{item_id}", "removeCollectionItem", "Remove an item from the creator's manual collection."), collectionNotManualDescription), grantedCollectionWrite), reg.removePersonalCollectionItem)
	patch := noContent(http.MethodPatch, "/collections/{id}/items", "patchCollectionItems", "Atomically add and remove items on the creator's manual personal collection.")
	patch.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, withOrigins(declareConflict(patch, collectionNotManualDescription), grantedCollectionWrite), reg.patchPersonalCollectionItems)
	Register(reg, withOrigins(op(http.MethodPut, "/collections/{id}/items/order", "reorderCollectionItems", "Replace the manual collection item order."), grantedCollectionWrite), reg.reorderPersonalCollectionItems)
	preview := op(http.MethodPost, "/collections/preview", "previewCollection", "Preview a smart query within the acting profile's access.")
	preview.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, withOrigins(preview, grantedCollectionRead), reg.previewPersonalCollection)
	Register(reg, withOrigins(noContent(http.MethodDelete, "/collections/{id}/image", "deleteCollectionImage", "Remove the creator's collection poster."), grantedCollectionWrite), reg.deletePersonalCollectionImage)
	Register(reg, withOrigins(op(http.MethodPut, "/collections/sort-preference", "setCollectionSortPreference", "Save the acting profile's collection sort preference."), grantedCollectionWrite), reg.setPersonalCollectionSortPreference)
	Register(reg, withOrigins(noContent(http.MethodDelete, "/collections/sort-preference", "clearCollectionSortPreference", "Clear the acting profile's collection sort preference."), grantedCollectionWrite), reg.clearPersonalCollectionSortPreference)
	Register(reg, withOrigins(op(http.MethodGet, "/collections/templates", "listCollectionTemplates", "List supported collection import templates."), grantedCollectionRead), reg.listPersonalCollectionTemplates)
	Register(reg, withOrigins(declareConflict(op(http.MethodPost, "/collections/{id}/sync", "syncCollection", "Synchronize the creator's imported collection. The operation is not retryable and does not provide cluster-wide coalescing."), collectionSyncInFlightDescription), grantedCollectionWrite), reg.syncPersonalCollection)
	Register(reg, withOrigins(op(http.MethodGet, "/collections/server", "listServerCollections", "List visible server collections grouped by library."), grantedCollectionRead), reg.listServerCollections)
}
func (reg *Registry) getPersonalCollection(ctx context.Context, in *PersonalCollectionIDInput) (*PersonalCollectionOutput, error) {
	svc, p := reg.collectionEditors()
	if p != nil {
		return nil, p
	}
	return readPersonalCollection(ctx, svc, requestCollectionOwner(ctx), string(in.ID))
}

// readPersonalCollection reads collection id as owner sees it, with its
// validator.
func readPersonalCollection(ctx context.Context, s collectionEditorReads, o collectionOwner, id string) (*PersonalCollectionOutput, error) {
	v, err := s.PersonalCollectionEditor(ctx, o.userID, o.profileID, id)
	if err != nil {
		return nil, collectionProblem(err)
	}
	return &PersonalCollectionOutput{ETag: personalCollectionEditorTag(o.binding, id, v).String(), Body: personalCollectionOf(v.Collection)}, nil
}
func (reg *Registry) updatePersonalCollection(ctx context.Context, in *PersonalCollectionUpdateInput) (*PersonalCollectionOutput, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	u, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	if p := rejectNonNullableNulls(in.RawBody, map[string]bool{"group_id": true}); p != nil {
		return nil, p
	}
	guarded, _, p := reg.prepareCollectionGuard(ctx, "collection", string(in.ID), CollectionPreconditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch})
	if p != nil {
		return nil, p
	}
	r, p := personalCollectionUpdateRequest(in.Body, in.RawBody)
	if p != nil {
		return nil, p
	}
	_, e := s.UpdatePersonalCollection(guarded, handlers.PersonalCollectionUpdateCommand{UserID: u, ProfileID: profileFrom(ctx), CollectionID: string(in.ID), Request: r})
	if e != nil {
		return nil, reg.guardedCollectionError(ctx, "collection", string(in.ID), e)
	}
	return reg.getPersonalCollection(ctx, &PersonalCollectionIDInput{ID: in.ID})
}

// personalCollectionUpdateRequest lowers an updateCollection body onto the
// service request; raw is the body as sent, for group_id's presence.
func personalCollectionUpdateRequest(b PersonalCollectionUpdate, raw []byte) (handlers.PersonalCollectionUpdateRequest, *Problem) {
	if b.PosterSourceURL != nil {
		return handlers.PersonalCollectionUpdateRequest{}, NewProblem(TypeValidationFailed, "Update artwork using the separate poster operation.")
	}
	r := handlers.PersonalCollectionUpdateRequest{Name: b.Name, Description: b.Description, IsShared: b.IsShared, QueryDefinition: b.QueryDefinition, SortConfig: b.SortConfig, SourceURL: b.SourceURL, MaxItems: b.MaxItems, DisplayQueryDefinition: b.DisplayQueryDefinition, IncludeInServerCollections: b.IncludeInServerCollections, PosterSourceURL: b.PosterSourceURL, SyncSchedule: b.SyncSchedule}
	if b.LibraryIDs != nil {
		ids, p := intsOfIDs(*b.LibraryIDs, "library_ids")
		if p != nil {
			return r, p
		}
		r.LibraryIDs = &ids
	}
	var fields map[string]json.RawMessage
	if e := json.Unmarshal(raw, &fields); e != nil {
		return r, collectionProblem(e)
	}
	if rawGroup, ok := fields["group_id"]; ok {
		if e := json.Unmarshal(rawGroup, &r.GroupID); e != nil {
			return r, collectionProblem(e)
		}
	}
	return r, nil
}

func (reg *Registry) deletePersonalCollection(ctx context.Context, in *PersonalCollectionIDInput) (*struct{}, error) {
	svc, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	guarded, _, p := reg.prepareCollectionGuard(ctx, "collection", string(in.ID), CollectionPreconditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch})
	if p != nil {
		return nil, p
	}
	if err := svc.DeletePersonalCollection(guarded, claimsFrom(ctx).UserID, profileFrom(ctx), string(in.ID)); err != nil {
		return nil, reg.guardedCollectionError(ctx, "collection", string(in.ID), err)
	}
	return nil, nil
}
func (reg *Registry) addPersonalCollectionItem(ctx context.Context, in *PersonalCollectionAddItemInput) (*struct{}, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	u, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	if e := s.AddPersonalCollectionItem(ctx, u, profileFrom(ctx), string(in.ID), string(in.ItemID), in.Body.Position); e != nil {
		return nil, collectionProblem(e)
	}
	return nil, nil
}
func (reg *Registry) removePersonalCollectionItem(ctx context.Context, in *PersonalCollectionItemInput) (*struct{}, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	u, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	if e := s.RemovePersonalCollectionItem(ctx, u, profileFrom(ctx), string(in.ID), string(in.ItemID)); e != nil {
		return nil, collectionProblem(e)
	}
	return nil, nil
}
func (reg *Registry) reorderPersonalCollectionItems(ctx context.Context, in *PersonalCollectionItemsOrderInput) (*CollectionItemsOrderOutput, error) {
	svc, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	guarded, _, p := reg.prepareCollectionGuard(ctx, "items-order", string(in.ID), CollectionPreconditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch})
	if p != nil {
		return nil, p
	}
	if err := svc.ReorderPersonalCollectionItems(guarded, claimsFrom(ctx).UserID, profileFrom(ctx), string(in.ID), stringsOfIDs(in.Body.OrderedIDs)); err != nil {
		return nil, reg.guardedCollectionError(ctx, "items-order", string(in.ID), err)
	}
	return reg.getCollectionItemsOrder(ctx, &PersonalCollectionIDInput{ID: in.ID})
}
func (reg *Registry) previewPersonalCollection(ctx context.Context, in *PersonalCollectionPreviewInput) (*PersonalCollectionPreviewOutput, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	return previewPersonalCollectionUnder(ctx, s, in.Body.QueryDefinition, in.Body.Limit, handlers.AccessFilterFromContext(ctx, ""))
}

// previewPersonalCollectionUnder previews up to limit titles of a smart
// query within access.
func previewPersonalCollectionUnder(ctx context.Context, s personalCollectionLifecycle, queryDefinition json.RawMessage, limit int, access catalogsvc.AccessFilter) (*PersonalCollectionPreviewOutput, error) {
	v, e := s.PreviewPersonalCollection(ctx, handlers.PersonalCollectionPreviewRequest{QueryDefinition: queryDefinition, Limit: limit, WithPosters: true}, access)
	if e != nil {
		return nil, collectionProblem(e)
	}
	items := make([]PersonalCollectionPreviewItem, 0, len(v.Items))
	for _, i := range v.Items {
		items = append(items, PersonalCollectionPreviewItem{ContentID: ID(i.ContentID), Title: i.Title, Type: i.Type, PosterURL: i.PosterURL})
	}
	out := &PersonalCollectionPreviewOutput{}
	out.Body.Collection = NewCollection(items)
	out.Body.Total = v.Total
	return out, nil
}
func (reg *Registry) deletePersonalCollectionImage(ctx context.Context, in *PersonalCollectionImageInput) (*struct{}, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	u, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	if e := s.DeletePersonalCollectionImage(ctx, u, profileFrom(ctx), string(in.ID), in.Type); e != nil {
		return nil, collectionProblem(e)
	}
	return nil, nil
}
func (reg *Registry) setPersonalCollectionSortPreference(ctx context.Context, in *CollectionSortPreferenceInput) (*CollectionSortPreferenceOutput, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	u, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	return setCollectionSortPreferenceFor(ctx, s, u, profileFrom(ctx), handlers.AccessFilterFromContext(ctx, ""), in.Body)
}

// setCollectionSortPreferenceFor saves b as profile profileID's sort
// preference on account userID; access decides which collections it may
// name.
func setCollectionSortPreferenceFor(ctx context.Context, s personalCollectionLifecycle, userID int, profileID string, access catalogsvc.AccessFilter, b CollectionSortPreference) (*CollectionSortPreferenceOutput, error) {
	v, e := s.SetPersonalCollectionSortPreference(ctx, userID, profileID, access, handlers.CollectionSortPreferenceRequest{CollectionKind: b.CollectionKind, CollectionID: string(b.CollectionID), Field: b.Field, Order: b.Order})
	if e != nil {
		return nil, collectionProblem(e)
	}
	return &CollectionSortPreferenceOutput{Body: CollectionSortPreference{CollectionKind: v.CollectionKind, CollectionID: ID(v.CollectionID), Field: v.Field, Order: v.Order}}, nil
}
func (reg *Registry) clearPersonalCollectionSortPreference(ctx context.Context, in *CollectionSortPreferenceDeleteInput) (*struct{}, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	u, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	if e := s.ClearPersonalCollectionSortPreference(ctx, u, profileFrom(ctx), in.CollectionKind, string(in.CollectionID)); e != nil {
		return nil, collectionProblem(e)
	}
	return nil, nil
}
func (reg *Registry) listPersonalCollectionTemplates(_ context.Context, _ *struct{}) (*PersonalCollectionTemplatesOutput, error) {
	s, ok := reg.deps.CollectionImports.(personalCollectionImportLifecycle)
	if !ok {
		return nil, unavailable("collection templates")
	}
	return &PersonalCollectionTemplatesOutput{Body: creatableCollectionTemplates(s.CollectionTemplates())}, nil
}

// creatableCollectionTemplates keeps the templates whose source is one of
// importableCollectionSources (mdblist, tmdb, tmdb_list), the set a single
// collection can be created from. The shared catalog also lists TMDB Discover and
// franchise templates, which only admin template bundles can apply; a
// category left with no templates is dropped.
func creatableCollectionTemplates(catalog templates.Catalog) templates.Catalog {
	out := templates.Catalog{Categories: make([]templates.CategoryGroup, 0, len(catalog.Categories))}
	for _, group := range catalog.Categories {
		kept := make([]templates.Template, 0, len(group.Templates))
		for _, template := range group.Templates {
			if slices.Contains(importableCollectionSources[:], string(template.Source)) {
				kept = append(kept, template)
			}
		}
		if len(kept) > 0 {
			group.Templates = kept
			out.Categories = append(out.Categories, group)
		}
	}
	return out
}
func (reg *Registry) syncPersonalCollection(ctx context.Context, in *PersonalCollectionIDInput) (*PersonalCollectionSyncOutput, error) {
	s, ok := reg.deps.CollectionImports.(personalCollectionImportLifecycle)
	if !ok {
		return nil, unavailable("collection sync")
	}
	u, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	return personalSyncOutput(s.SyncPersonalCollection(ctx, u, profileFrom(ctx), string(in.ID)))
}

// personalSyncOutput renders a syncCollection outcome.
func personalSyncOutput(v *usercollections.SyncResult, e error) (*PersonalCollectionSyncOutput, error) {
	if e != nil {
		return nil, personalSyncProblem(e)
	}
	if v == nil {
		return nil, NewProblem(TypeInternalError, "The sync returned no result.")
	}
	return &PersonalCollectionSyncOutput{Body: *collectionSyncResultOf(v)}, nil
}

// personalSyncProblem answers a sync whose source list refused or did not
// answer as dependency_unavailable with the reason, which the sync also
// recorded on the collection. Any other failure is a collection problem.
func personalSyncProblem(err error) *Problem {
	if sourceErr, ok := errors.AsType[*usercollections.SourceError](err); ok {
		return NewProblem(TypeDependencyUnavailable, "Sync failed: "+logredact.SanitizeURLError(sourceErr).Error())
	}
	return collectionProblem(err)
}
func (reg *Registry) listServerCollections(ctx context.Context, _ *struct{}) (*ServerCollectionsOutput, error) {
	return reg.serverCollectionsUnder(ctx, handlers.AccessFilterFromContext(ctx, ""))
}

// serverCollectionsUnder lists the server collections access can see,
// grouped by library.
func (reg *Registry) serverCollectionsUnder(ctx context.Context, access catalogsvc.AccessFilter) (*ServerCollectionsOutput, error) {
	s, ok := reg.deps.LibraryCollections.(interface {
		ListServerCollections(context.Context, catalogsvc.AccessFilter) (handlers.ServerCollectionsView, error)
	})
	if !ok {
		return nil, unavailable("server collections")
	}
	v, e := s.ListServerCollections(ctx, access)
	if e != nil {
		return nil, collectionProblem(e)
	}
	out := &ServerCollectionsOutput{}
	out.Body.Libraries = make([]ServerCollectionLibrary, 0, len(v.Libraries))
	for _, l := range v.Libraries {
		out.Body.Libraries = append(out.Body.Libraries, ServerCollectionLibrary{LibraryID: IDFromInt(int64(l.LibraryID)), LibraryName: l.LibraryName, TotalCount: l.TotalCount, Collections: collectionCardsOf(l.Collections)})
	}
	return out, nil
}

func (reg *Registry) uploadPersonalCollectionPoster(ctx context.Context, in *PersonalCollectionPosterInput) (*PersonalCollectionOutput, error) {
	s, ok := reg.deps.PersonalCollections.(interface {
		UploadPersonalCollectionPoster(context.Context, int, string, string, []byte) (handlers.PersonalCollectionView, error)
	})
	if !ok {
		return nil, unavailable("collection artwork")
	}
	u, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	sourceURL, data, p := collectionPosterFormOf(in.RawBody.Data())
	if p != nil {
		return nil, p
	}
	if sourceURL != "" {
		source, ok := reg.deps.PersonalCollections.(interface {
			SetPersonalCollectionPosterSource(context.Context, int, string, string, string) (handlers.PersonalCollectionView, error)
		})
		if !ok {
			return nil, unavailable("collection artwork")
		}
		v, err := source.SetPersonalCollectionPosterSource(ctx, u, profileFrom(ctx), string(in.ID), sourceURL)
		if err != nil {
			return nil, collectionProblem(err)
		}
		return &PersonalCollectionOutput{Body: personalCollectionOf(v)}, nil
	}
	v, e := s.UploadPersonalCollectionPoster(ctx, u, profileFrom(ctx), string(in.ID), data)
	if e != nil {
		return nil, collectionProblem(e)
	}
	return &PersonalCollectionOutput{Body: personalCollectionOf(v)}, nil
}

// collectionPosterFormOf validates an uploadCollectionPoster form: it names
// an image URL to fetch (sourceURL) or carries the image (data), not both.
func collectionPosterFormOf(form *PersonalCollectionPosterForm) (sourceURL string, data []byte, p *Problem) {
	if form != nil && form.SourceURL != "" {
		if form.Poster.IsSet {
			return "", nil, NewProblem(TypeValidationFailed, "Supply either poster or source_url, not both.")
		}
		return form.SourceURL, nil, nil
	}
	if form == nil || !form.Poster.IsSet {
		return "", nil, NewProblem(TypeValidationFailed, "A poster file is required.")
	}
	if form.Poster.Size > maxPosterBytes {
		return "", nil, NewProblem(TypePayloadTooLarge, "The poster exceeds the 10 MiB limit.")
	}
	data, e := io.ReadAll(io.LimitReader(form.Poster, maxPosterBytes+1))
	if e != nil {
		return "", nil, NewProblem(TypeInternalError, "Failed to read the poster.")
	}
	if len(data) > maxPosterBytes {
		return "", nil, NewProblem(TypePayloadTooLarge, "The poster exceeds the 10 MiB limit.")
	}
	return "", data, nil
}
