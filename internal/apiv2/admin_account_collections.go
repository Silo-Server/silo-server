package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The administrator's personal collection operations on any account, for a
// tool that holds only an admin credential: list and read an account's
// collections with their definitions and titles, and create or replace a
// collection on one of its profiles under the caller's external reference.
// Reading one account and writing what it read into another replicates a
// collection; the written collection is an ordinary personal collection of
// its profile and does not follow its source. Writes are audited like every
// /admin mutation.

// AdminPersonalCollectionService is the slice of *handlers.CollectionHandler
// the operations use.
type AdminPersonalCollectionService interface {
	AdminCollectionsAvailable() bool
	ListAdminOwnedCollections(ctx context.Context, userID int, profileID string, after *userstore.OwnedCollectionsPageKey, limit int) ([]handlers.AdminCollectionView, *userstore.OwnedCollectionsPageKey, error)
	GetAdminOwnedCollection(ctx context.Context, userID int, collectionID string) (handlers.AdminCollectionView, error)
	PutAdminCollection(ctx context.Context, cmd handlers.AdminCollectionPutCommand) (handlers.AdminCollectionPutView, error)
	DeleteAdminCollectionsByRef(ctx context.Context, userID int, profileID, ref string) (int, error)
}

// externalRefDoc describes the reference in every operation that takes it.
const externalRefDoc = "The caller's opaque name for the collection, limited to characters that address it unescaped in a path segment. It is unique per profile: a write with a reference the profile already has replaces that collection"

// AdminAccountCollection is one personal collection of an account.
type AdminAccountCollection struct {
	ID                         ID              `json:"id" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	ProfileID                  ID              `json:"profile_id" doc:"The profile that owns the collection" example:"p-owner"`
	ProfileName                string          `json:"profile_name" example:"Main"`
	Name                       string          `json:"name" example:"Rainy days"`
	Description                string          `json:"description" example:""`
	CollectionType             string          `json:"collection_type" doc:"manual, smart, or an import source (mdblist, tmdb, synced)" example:"manual"`
	IsShared                   bool            `json:"is_shared" doc:"Every profile on the account sees the collection read-only" example:"false"`
	IncludeInServerCollections bool            `json:"include_in_server_collections" example:"false"`
	QueryDefinition            json.RawMessage `json:"query_definition" doc:"Smart-collection query document; {} otherwise"`
	SortConfig                 json.RawMessage `json:"sort_config" doc:"Default sort document; {} when unset"`
	DisplayQueryDefinition     json.RawMessage `json:"display_query_definition,omitempty" doc:"Display filter fragment; absent when none"`
	SourceURL                  string          `json:"source_url" doc:"Where an imported collection syncs from; empty otherwise; not validated as a URI" example:""`
	ItemCount                  *int            `json:"item_count" nullable:"true" doc:"Titles stored in the collection, whether or not the owner can still see them; null for a smart collection, whose titles are evaluated when it is viewed" example:"12"`
	PosterURL                  string          `json:"poster_url" format:"uri-reference" doc:"The uploaded or imported poster; presigned and short-lived for an uploaded one. Empty when the collection shows a generated collage or has no poster" example:""`
	PosterThumbhash            string          `json:"poster_thumbhash" example:""`
	PosterSource               string          `json:"poster_source" enum:"none,stored,url" doc:"none: no poster, so clients show the generated collage; stored: an image the server keeps for this collection; url: an image URL or bundled poster it points at. Either kind carries over to another collection with putAdminUserCollection poster_from" example:"stored"`
	ExternalRef                *string         `json:"external_ref" nullable:"true" doc:"The reference putAdminUserCollection wrote the collection under; null for a collection the household made" example:"panel:share:42"`
	CreatedAt                  *Instant        `json:"created_at" nullable:"true" example:"2026-01-02T03:04:05.678Z"`
	UpdatedAt                  *Instant        `json:"updated_at" nullable:"true" example:"2026-01-02T03:04:05.678Z"`
}

// AdminAccountCollectionDetail is one collection with its stored titles.
type AdminAccountCollectionDetail struct {
	AdminAccountCollection
	ItemIDs []ID `json:"item_ids" doc:"The stored titles in the collection's order, whether or not the owner can still see them; empty for a smart collection"`
}

// AdminAccountCollectionsInput is the listAdminUserCollections request.
type AdminAccountCollectionsInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `query:"profile_id" maxLength:"128" doc:"Only this profile's collections; 404 not_found when the account has no such profile" example:"p-owner"`
	LimitParam
	Cursor string `query:"cursor"`
}

// AdminAccountCollectionsOutput is the listAdminUserCollections response.
type AdminAccountCollectionsOutput struct {
	Body Collection[AdminAccountCollection]
}

// AdminAccountCollectionInput addresses one collection of an account.
type AdminAccountCollectionInput struct {
	ID           ID     `path:"id" doc:"The account" example:"7"`
	CollectionID string `path:"collection_id" minLength:"1" maxLength:"128" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
}

// AdminAccountCollectionOutput is the getAdminUserCollection response.
type AdminAccountCollectionOutput struct {
	Body AdminAccountCollectionDetail
}

// AdminAccountCollectionPut is the putAdminUserCollection body: the
// createCollection fields, the profile, and a manual collection's titles.
type AdminAccountCollectionPut struct {
	ProfileID                  string                            `json:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account; another account's profile is 422 validation_failed" example:"p-friend"`
	Name                       string                            `json:"name" minLength:"1" example:"Rainy days"`
	Description                *string                           `json:"description,omitempty" nullable:"false" doc:"Empty when omitted" example:"For wet afternoons"`
	CollectionType             *string                           `json:"collection_type,omitempty" nullable:"false" enum:"manual,smart" doc:"Defaults to manual. An imported collection read from another account is written as manual with its item_ids" example:"manual"`
	IsShared                   *bool                             `json:"is_shared,omitempty" nullable:"false" doc:"Show the collection read-only to every profile on the account; defaults to false" example:"false"`
	IncludeInServerCollections *bool                             `json:"include_in_server_collections,omitempty" nullable:"false" doc:"As on createCollection; defaults to false" example:"false"`
	QueryDefinition            json.RawMessage                   `json:"query_definition,omitempty" doc:"Smart-collection query document, validated as createCollection validates it"`
	SortConfig                 json.RawMessage                   `json:"sort_config,omitempty" doc:"Default sort document"`
	DisplayQueryDefinition     json.RawMessage                   `json:"display_query_definition,omitempty" doc:"Display filter fragment"`
	PosterSourceURL            *string                           `json:"poster_source_url,omitempty" format:"uri-reference" nullable:"false" doc:"An image URL the server fetches and stores as the poster, as on createCollection. Not with poster_from. Without either the collection shows its generated collage, and a replace clears an earlier poster" example:""`
	PosterFrom                 *AdminAccountCollectionPosterFrom `json:"poster_from,omitempty" nullable:"false" doc:"Take the poster of this personal collection: a stored image is copied byte for byte into the collection's own storage, an image URL is reused, and none, or a stored image that is gone, leaves the generated collage. Not with poster_source_url"`
	ItemIDs                    []ID                              `json:"item_ids,omitempty" maxItems:"10000" doc:"A manual collection's titles in order; a smart collection takes none. Titles the profile cannot see are skipped and listed in items_skipped"`
}

// AdminAccountCollectionPosterFrom names the collection whose poster a write
// takes, as listAdminUserCollections and getAdminUserCollection address it.
type AdminAccountCollectionPosterFrom struct {
	UserID       ID     `json:"user_id" doc:"The account that owns the collection" example:"7"`
	CollectionID string `json:"collection_id" minLength:"1" maxLength:"128" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
}

// AdminAccountCollectionPutInput is the putAdminUserCollection request.
type AdminAccountCollectionPutInput struct {
	ID          ID     `path:"id" doc:"The account that receives the collection" example:"9"`
	ExternalRef string `path:"external_ref" minLength:"1" maxLength:"255" pattern:"^[A-Za-z0-9._:~-]+$" example:"panel:share:42"`
	Body        AdminAccountCollectionPut
	RawBody     []byte
}

// AdminAccountCollectionItemSkip is a requested title the write left out.
type AdminAccountCollectionItemSkip struct {
	ItemID ID     `json:"item_id" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q5"`
	Reason string `json:"reason" enum:"not_visible" doc:"not_visible: the profile cannot see the title, or it is not in the catalog" example:"not_visible"`
}

// AdminAccountCollectionItemsSkipped counts and lists the titles left out.
type AdminAccountCollectionItemsSkipped struct {
	Count int                              `json:"count" example:"1"`
	Items []AdminAccountCollectionItemSkip `json:"items"`
}

// AdminAccountCollectionWrite is the putAdminUserCollection result.
type AdminAccountCollectionWrite struct {
	ID           ID                                 `json:"id" doc:"The collection, a personal collection of the profile" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q6"`
	Created      bool                               `json:"created" doc:"Whether this call created the collection; false when it replaced the one the profile already had under external_ref" example:"true"`
	ItemsAdded   int                                `json:"items_added" doc:"Titles stored in the collection; 0 for a smart collection" example:"11"`
	ItemsSkipped AdminAccountCollectionItemsSkipped `json:"items_skipped"`
}

// AdminAccountCollectionWriteOutput is the putAdminUserCollection response.
type AdminAccountCollectionWriteOutput struct {
	Body AdminAccountCollectionWrite
}

// AdminAccountCollectionRefInput is the deleteAdminUserCollection request.
type AdminAccountCollectionRefInput struct {
	ID          ID     `path:"id" doc:"The account that holds the collections" example:"9"`
	ExternalRef string `path:"external_ref" minLength:"1" maxLength:"255" pattern:"^[A-Za-z0-9._:~-]+$" example:"panel:share:42"`
	ProfileID   string `query:"profile_id" maxLength:"128" doc:"Delete only this profile's collection under external_ref; every profile's when omitted" example:"p-friend"`
}

func (reg *Registry) adminPersonalCollections(ctx context.Context, raw ID) (AdminPersonalCollectionService, int, *Problem) {
	svc := reg.deps.AdminPersonalCollections
	if svc == nil || !svc.AdminCollectionsAvailable() {
		return nil, 0, unavailable("personal collection administration")
	}
	accounts, p := reg.adminAccounts()
	if p != nil {
		return nil, 0, p
	}
	id, p := adminAccountID(raw)
	if p != nil {
		return nil, 0, p
	}
	if _, err := accounts.GetAdminAccount(ctx, id); err != nil {
		return nil, 0, adminAccountError(err)
	}
	return svc, id, nil
}

func adminAccountCollectionOf(v handlers.AdminCollectionView) AdminAccountCollection {
	out := AdminAccountCollection{
		ID: ID(v.ID), ProfileID: ID(v.ProfileID), ProfileName: v.ProfileName, Name: v.Name,
		Description: v.Description, CollectionType: v.CollectionType, IsShared: v.IsShared, IncludeInServerCollections: v.IncludeInServerCollections,
		QueryDefinition: jsonDocument(json.RawMessage(v.QueryDefinition)), SortConfig: jsonDocument(json.RawMessage(v.SortConfig)),
		SourceURL: v.SourceURL, ItemCount: v.ItemCount, PosterURL: v.PosterURL, PosterThumbhash: v.PosterThumbhash, PosterSource: v.PosterSource,
		CreatedAt: instantOfStamp(v.CreatedAt), UpdatedAt: instantOfStamp(v.UpdatedAt),
	}
	if v.DisplayQueryDefinition != "" {
		out.DisplayQueryDefinition = json.RawMessage(v.DisplayQueryDefinition)
	}
	if v.ExternalRef != "" {
		out.ExternalRef = new(v.ExternalRef)
	}
	return out
}

func registerAdminAccountCollections(reg *Registry) {
	registerAdminAccountCollectionReads(reg)
	registerAdminAccountCollectionWrites(reg)
}

func registerAdminAccountCollectionReads(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	list := adminAccountOperation(http.MethodGet, "/{id}/collections", "listAdminUserCollections", false)
	list.Summary = "List an account's personal collections."
	list.Description = "The native personal collections the account's profiles made, oldest first, of one profile when profile_id is sent. A collection other profiles see through is_shared is listed once, under its owner. getAdminAccountCapabilities reports personal_collection_management."
	Register(reg, list, func(ctx context.Context, in *AdminAccountCollectionsInput) (*AdminAccountCollectionsOutput, error) {
		svc, id, p := reg.adminPersonalCollections(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		scope := adminPolicyListScope(ctx, "listAdminUserCollections", strconv.Itoa(id)+"/"+in.ProfileID+"/"+strconv.Itoa(in.Limit), "created_at,id", "id")
		var after *userstore.OwnedCollectionsPageKey
		if in.Cursor != "" {
			after = new(userstore.OwnedCollectionsPageKey)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
		}
		rows, nextKey, err := svc.ListAdminOwnedCollections(ctx, id, in.ProfileID, after, in.Limit)
		if err != nil {
			return nil, collectionProblem(err)
		}
		items := make([]AdminAccountCollection, 0, len(rows))
		for _, row := range rows {
			items = append(items, adminAccountCollectionOf(row))
		}
		next := ""
		if nextKey != nil {
			if next, err = cursors.Encode(scope, *nextKey); err != nil {
				return nil, serviceProblem(err)
			}
		}
		return &AdminAccountCollectionsOutput{Body: Paginated(items, next)}, nil
	})

	get := adminAccountOperation(http.MethodGet, "/{id}/collections/{collection_id}", "getAdminUserCollection", false)
	get.Summary = "Get one personal collection of an account with its titles."
	get.Description = "The collection as listAdminUserCollections reports it, with its stored titles in order: what putAdminUserCollection needs to write the same collection on another account. 404 not_found when the account has no such collection."
	Register(reg, get, func(ctx context.Context, in *AdminAccountCollectionInput) (*AdminAccountCollectionOutput, error) {
		svc, id, p := reg.adminPersonalCollections(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		view, err := svc.GetAdminOwnedCollection(ctx, id, in.CollectionID)
		if err != nil {
			return nil, collectionProblem(err)
		}
		detail := AdminAccountCollectionDetail{AdminAccountCollection: adminAccountCollectionOf(view), ItemIDs: make([]ID, 0, len(view.ItemIDs))}
		for _, item := range view.ItemIDs {
			detail.ItemIDs = append(detail.ItemIDs, ID(item))
		}
		return &AdminAccountCollectionOutput{Body: detail}, nil
	})
}

func registerAdminAccountCollectionWrites(reg *Registry) {
	put := adminAccountOperation(http.MethodPut, "/{id}/collections/by-ref/{external_ref}", "putAdminUserCollection", false)
	put.Summary = "Create or replace a personal collection on an account's profile."
	put.Description = "Writes the profile's collection named external_ref in one transaction: creates it, or replaces the definition and titles of the one the profile already has under that reference and keeps its id, so an immediate repeat changes nothing more. It stays non_retryable: a delayed retry would undo a newer write under the same reference. " +
		"The body takes the createCollection fields with the same validation. A manual collection stores the item_ids the profile can see, in order; the rest are skipped, not failed, and listed in items_skipped. A smart collection takes no item_ids and is evaluated with the profile's access. " +
		"external_ref: " + externalRefDoc + ". 404 not_found when the account does not exist; 422 validation_failed when profile_id is not a profile of the account."
	put.Errors = append(put.Errors, http.StatusUnprocessableEntity)
	Register(reg, put, reg.putAdminAccountCollection)

	del := adminAccountOperation(http.MethodDelete, "/{id}/collections/by-ref/{external_ref}", "deleteAdminUserCollection", false)
	del.Summary = "Delete an account's personal collections by reference."
	del.Description = "Deletes the personal collections on the account that putAdminUserCollection wrote under external_ref, on profile_id only when it is sent, else on every profile, with their artwork. A reference with no collection left is also 204. It stays non_retryable: a delayed retry would delete a collection written again under the same reference."
	del.DefaultStatus = http.StatusNoContent
	Register(reg, del, func(ctx context.Context, in *AdminAccountCollectionRefInput) (*struct{}, error) {
		svc, id, p := reg.adminPersonalCollections(ctx, in.ID)
		if p != nil {
			return nil, p
		}
		if _, err := svc.DeleteAdminCollectionsByRef(ctx, id, in.ProfileID, in.ExternalRef); err != nil {
			return nil, collectionProblem(err)
		}
		return &struct{}{}, nil
	})
}

func (reg *Registry) putAdminAccountCollection(ctx context.Context, in *AdminAccountCollectionPutInput) (*AdminAccountCollectionWriteOutput, error) {
	svc, id, p := reg.adminPersonalCollections(ctx, in.ID)
	if p != nil {
		return nil, p
	}
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	b := in.Body
	req := handlers.PersonalCollectionCreateRequest{Name: b.Name, QueryDefinition: b.QueryDefinition, SortConfig: b.SortConfig, DisplayQueryDefinition: b.DisplayQueryDefinition}
	if b.Description != nil {
		req.Description = *b.Description
	}
	if b.CollectionType != nil {
		req.CollectionType = *b.CollectionType
	}
	if b.IsShared != nil {
		req.IsShared = *b.IsShared
	}
	if b.IncludeInServerCollections != nil {
		req.IncludeInServerCollections = *b.IncludeInServerCollections
	}
	if b.PosterSourceURL != nil {
		req.PosterSourceURL = *b.PosterSourceURL
	}
	cmd := handlers.AdminCollectionPutCommand{
		UserID: id, ProfileID: b.ProfileID, ExternalRef: in.ExternalRef, Request: req, ItemIDs: stringsOfIDs(b.ItemIDs),
	}
	if cmd.PosterFrom, p = adminPosterFromOf(b); p != nil {
		return nil, p
	}
	view, err := svc.PutAdminCollection(ctx, cmd)
	if err != nil {
		return nil, collectionProblem(err)
	}
	skipped := make([]AdminAccountCollectionItemSkip, 0, len(view.Skipped))
	for _, s := range view.Skipped {
		skipped = append(skipped, AdminAccountCollectionItemSkip{ItemID: ID(s.ItemID), Reason: s.Reason})
	}
	return &AdminAccountCollectionWriteOutput{Body: AdminAccountCollectionWrite{
		ID: ID(view.ID), Created: view.Created, ItemsAdded: view.ItemsAdded,
		ItemsSkipped: AdminAccountCollectionItemsSkipped{Count: len(skipped), Items: skipped},
	}}, nil
}

// adminPosterFromOf lowers poster_from: the account id must be one, and
// poster_source_url, even empty, must not come with it.
func adminPosterFromOf(b AdminAccountCollectionPut) (*handlers.AdminCollectionPosterFrom, *Problem) {
	if b.PosterFrom == nil {
		return nil, nil
	}
	invalid := func(member, detail string) *Problem {
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody + "." + member, Code: codeInvalid, Detail: detail})
	}
	if b.PosterSourceURL != nil {
		return nil, invalid("poster_from", "Send poster_from or poster_source_url, not both")
	}
	owner, err := intOfID(b.PosterFrom.UserID)
	if err != nil {
		return nil, invalid("poster_from.user_id", "Expected a positive account identifier.")
	}
	return &handlers.AdminCollectionPosterFrom{UserID: owner, CollectionID: b.PosterFrom.CollectionID}, nil
}
