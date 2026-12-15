package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
)

// The administrator's management of one profile's personal collections on
// another account: the operations /collections runs for the acting profile,
// addressed instead by account and profile. Bodies, validation, status codes
// and errors match those operations so a client reuses its types.
//
// The administrator holds neither the account nor the profile. Each operation
// resolves the profile's content access (adminProfileTarget with
// ContentAccessOnly: what the profile may open, not the libraries it hides
// from its own browsing) and passes the account, profile and that access to
// the service explicitly. Validators and cursors are bound to the same three
// under an admin binding, so they are never interchangeable with the
// profile's own. Writes follow the Owner rules and are audited.

// AdminPersonalCollectionService is the slice of *handlers.CollectionHandler
// the admin collection operations use: the personal collection reads and
// writes that count titles, compose collages or check a title against the
// profile, each taking the profile's access filter explicitly.
type AdminPersonalCollectionService interface {
	ListPersonalCollectionsWithAccess(ctx context.Context, userID int, profileID string, access catalogsvc.AccessFilter) (handlers.PersonalCollectionListView, error)
	PersonalCollectionsHoldingItemWithAccess(ctx context.Context, userID int, profileID, itemID string, access catalogsvc.AccessFilter) (map[string]bool, error)
	CreatePersonalCollection(ctx context.Context, cmd handlers.PersonalCollectionCreateCommand) (handlers.PersonalCollectionView, error)
	UpdatePersonalCollection(ctx context.Context, cmd handlers.PersonalCollectionUpdateCommand) (handlers.PersonalCollectionView, error)
	DeletePersonalCollection(ctx context.Context, userID int, profileID, collectionID string) error
	ReorderPersonalCollections(ctx context.Context, userID int, profileID string, orderedIDs []string) error
	PersonalCollectionEditorWithAccess(ctx context.Context, userID int, profileID, id string, access catalogsvc.AccessFilter) (handlers.PersonalCollectionEditorView, error)
	PersonalCollectionOrderEditor(ctx context.Context, userID int, profileID string) (handlers.PersonalCollectionOrderView, error)
	PersonalCollectionItemsOrderEditorWithAccess(ctx context.Context, userID int, profileID, id string, access catalogsvc.AccessFilter) (handlers.PersonalCollectionOrderView, error)
	AddPersonalCollectionItemWithAccess(ctx context.Context, userID int, profileID, collectionID, itemID string, position int, access catalogsvc.AccessFilter) error
	RemovePersonalCollectionItemWithAccess(ctx context.Context, userID int, profileID, collectionID, itemID string, access catalogsvc.AccessFilter) error
	ReorderPersonalCollectionItemsWithAccess(ctx context.Context, userID int, profileID, collectionID string, orderedIDs []string, access catalogsvc.AccessFilter) error
	DeletePersonalCollectionImageWithAccess(ctx context.Context, userID int, profileID, collectionID, imageType string, access catalogsvc.AccessFilter) error
	UploadPersonalCollectionPosterWithAccess(ctx context.Context, userID int, profileID, collectionID string, data []byte, access catalogsvc.AccessFilter) (handlers.PersonalCollectionView, error)
	SetPersonalCollectionPosterSourceWithAccess(ctx context.Context, userID int, profileID, id, source string, access catalogsvc.AccessFilter) (handlers.PersonalCollectionView, error)
	AddPersonalCollectionItemsWithAccess(ctx context.Context, userID int, profileID, collectionID string, itemIDs []string, access catalogsvc.AccessFilter) (handlers.PersonalCollectionBatchAddView, error)
	ListPersonalCollectionSortPreferences(ctx context.Context, userID int, profileID string, access catalogsvc.AccessFilter) ([]handlers.CollectionSortPreferenceResponse, error)
	personalCollectionPager
}

// AdminProfileCollectionListInput is the listAdminUserProfileCollections request.
type AdminProfileCollectionListInput struct {
	AdminProfileInput
	ContainsItem string `query:"contains_item" doc:"A title's content id. Each of the profile's own manual collections then carries contains, false for a title the profile cannot access" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q5"`
}

// AdminProfileCollectionCreateInput is the createAdminUserProfileCollection request.
type AdminProfileCollectionCreateInput struct {
	AdminProfileInput
	Body    PersonalCollectionCreate
	RawBody []byte
}

// AdminProfileCollectionInput addresses one collection the profile can see.
type AdminProfileCollectionInput struct {
	AdminProfileInput
	CollectionID ID `path:"collection_id" doc:"A collection the profile can see" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
}

// AdminProfileCollectionGuardInput is a guarded write to one collection.
type AdminProfileCollectionGuardInput struct {
	AdminProfileInput
	CollectionID ID     `path:"collection_id" doc:"A collection the profile created" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	IfMatch      string `header:"If-Match"`
	IfNoneMatch  string `header:"If-None-Match"`
}

// AdminProfileCollectionUpdateInput is the updateAdminUserProfileCollection request.
type AdminProfileCollectionUpdateInput struct {
	AdminProfileInput
	CollectionID ID     `path:"collection_id" doc:"A collection the profile created" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	IfMatch      string `header:"If-Match"`
	IfNoneMatch  string `header:"If-None-Match"`
	Body         PersonalCollectionUpdate
	RawBody      []byte
}

// AdminProfileCollectionOrderInput is the reorderAdminUserProfileCollections request.
type AdminProfileCollectionOrderInput struct {
	AdminProfileInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        CollectionOrder
}

// AdminProfileCollectionItemsInput is the listAdminUserProfileCollectionItems request.
type AdminProfileCollectionItemsInput struct {
	AdminProfileInput
	CollectionID ID `path:"collection_id" doc:"A collection the profile can see" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	LimitParam
	Cursor string `query:"cursor"`
}

// AdminProfileCollectionItemInput addresses one title of a collection.
type AdminProfileCollectionItemInput struct {
	AdminProfileInput
	CollectionID ID `path:"collection_id" doc:"A manual collection the profile created" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	ItemID       ID `path:"item_id" doc:"A title's content id" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q5"`
}

// AdminProfileCollectionAddItemInput is the addAdminUserProfileCollectionItem request.
type AdminProfileCollectionAddItemInput struct {
	AdminProfileInput
	CollectionID ID `path:"collection_id" doc:"A manual collection the profile created" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	ItemID       ID `path:"item_id" doc:"A title's content id the profile can access" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q5"`
	Body         struct {
		Position int `json:"position" minimum:"0"`
	}
}

// AdminProfileCollectionBatchAddInput is the addAdminUserProfileCollectionItems request.
type AdminProfileCollectionBatchAddInput struct {
	AdminProfileInput
	CollectionID ID `path:"collection_id" doc:"A manual collection the profile created" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	Body         CollectionItemsBatchAdd
}

// CollectionItemsBatchAdd is the addAdminUserProfileCollectionItems body.
type CollectionItemsBatchAdd struct {
	ItemIDs []ID `json:"item_ids" minItems:"1" maxItems:"500" doc:"Titles' content ids, added after the collection's last title in this order. Each id at most once; a repeat is a validation failure" example:"[\"01J9Z8C3W4R5T6Y7U8I9O0P1Q5\"]"`
}

// CollectionItemsBatchSkip is a title a batch add left out.
type CollectionItemsBatchSkip struct {
	ItemID ID     `json:"item_id" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q6"`
	Reason string `json:"reason" enum:"not_found" doc:"not_found: the title does not exist or the profile cannot access it; the two are not told apart, as addCollectionItem answers both with 404" example:"not_found"`
}

// CollectionItemsBatchAddResult is a batch add's outcome for each requested
// title; together the three lists name each requested id once, each list in
// request order.
type CollectionItemsBatchAddResult struct {
	Added          []ID                       `json:"added" doc:"Titles this request added, after the collection's last title" example:"[\"01J9Z8C3W4R5T6Y7U8I9O0P1Q5\"]"`
	AlreadyPresent []ID                       `json:"already_present" doc:"Titles the collection already held; their position and added time are unchanged" example:"[]"`
	Skipped        []CollectionItemsBatchSkip `json:"skipped" doc:"Titles left out, each with its reason"`
}

// CollectionItemsBatchAddOutput is the addAdminUserProfileCollectionItems response.
type CollectionItemsBatchAddOutput struct {
	Body CollectionItemsBatchAddResult
}

// CollectionSortPreferenceListOutput is the listAdminUserProfileCollectionSortPreferences response.
type CollectionSortPreferenceListOutput struct {
	Body Collection[CollectionSortPreference]
}

// AdminProfileCollectionItemsOrderInput is the reorderAdminUserProfileCollectionItems request.
type AdminProfileCollectionItemsOrderInput struct {
	AdminProfileInput
	CollectionID ID     `path:"collection_id" doc:"A manual collection the profile created" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	IfMatch      string `header:"If-Match"`
	IfNoneMatch  string `header:"If-None-Match"`
	Body         struct {
		OrderedIDs []ID `json:"ordered_ids" maxItems:"10000"`
	}
}

// AdminProfileCollectionPosterForm is the uploadCollectionPoster form under
// its own schema name, which each multipart operation needs.
type AdminProfileCollectionPosterForm struct {
	Poster    huma.FormFile `form:"poster" contentType:"image/jpeg,image/png,image/webp" required:"false"`
	SourceURL string        `form:"source_url" format:"uri-reference" required:"false"`
}

// AdminProfileCollectionPosterInput is the uploadAdminUserProfileCollectionPoster request.
type AdminProfileCollectionPosterInput struct {
	AdminProfileInput
	CollectionID ID `path:"collection_id" doc:"A collection the profile created" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	RawBody      huma.MultipartFormFiles[AdminProfileCollectionPosterForm]
}

// AdminProfileCollectionImageInput is the deleteAdminUserProfileCollectionImage request.
type AdminProfileCollectionImageInput struct {
	AdminProfileInput
	CollectionID ID     `path:"collection_id" doc:"A collection the profile created" example:"01J9Z8C3W4R5T6Y7U8I9O0P1Q4"`
	Type         string `query:"type" enum:"poster" default:"poster"`
}

// AdminProfileCollectionPreviewInput is the previewAdminUserProfileCollection request.
type AdminProfileCollectionPreviewInput struct {
	AdminProfileInput
	Body struct {
		QueryDefinition json.RawMessage `json:"query_definition"`
		Limit           int             `json:"limit" minimum:"1" maximum:"100" default:"20"`
	}
}

// AdminProfileCollectionSortPreferenceInput is the setAdminUserProfileCollectionSortPreference request.
type AdminProfileCollectionSortPreferenceInput struct {
	AdminProfileInput
	Body CollectionSortPreference
}

// AdminProfileCollectionSortPreferenceDeleteInput is the clearAdminUserProfileCollectionSortPreference request.
type AdminProfileCollectionSortPreferenceDeleteInput struct {
	AdminProfileInput
	CollectionKind string `query:"collection_kind" required:"true" enum:"library,user,watchlist,favorites"`
	CollectionID   ID     `query:"collection_id"`
}

// AdminCollectionImportListing is what the administrator's imports add to
// the profile's own import bodies.
type AdminCollectionImportListing struct {
	IncludeInServerCollections *bool `json:"include_in_server_collections,omitempty" nullable:"false" doc:"List the created collection in the library Collections tab, as include_in_server_collections on updateAdminUserProfileCollection does; false when omitted" example:"true"`
}

// AdminProfileMDBListImport is the importAdminUserProfileMDBListCollection
// body: the importMDBListCollection body and include_in_server_collections.
type AdminProfileMDBListImport struct {
	MDBListCollectionImport
	AdminCollectionImportListing
}

// AdminProfileTMDBImport is the importAdminUserProfileTMDBCollection body:
// the importTMDBCollection body and include_in_server_collections.
type AdminProfileTMDBImport struct {
	TMDBCollectionImport
	AdminCollectionImportListing
}

// AdminProfileTMDBListImport is the importAdminUserProfileTMDBListCollection
// body: the importTMDBListCollection body and include_in_server_collections.
type AdminProfileTMDBListImport struct {
	TMDBListCollectionImport
	AdminCollectionImportListing
}

// AdminProfileMDBListImportInput is the importAdminUserProfileMDBListCollection request.
type AdminProfileMDBListImportInput struct {
	AdminProfileInput
	Body    AdminProfileMDBListImport
	RawBody []byte
}

// AdminProfileTMDBImportInput is the importAdminUserProfileTMDBCollection request.
type AdminProfileTMDBImportInput struct {
	AdminProfileInput
	Body    AdminProfileTMDBImport
	RawBody []byte
}

// AdminProfileTMDBListImportInput is the importAdminUserProfileTMDBListCollection request.
type AdminProfileTMDBListImportInput struct {
	AdminProfileInput
	Body    AdminProfileTMDBListImport
	RawBody []byte
}

// AdminProfileMDBListSearchInput is the searchAdminUserProfileMDBListLists request.
type AdminProfileMDBListSearchInput struct {
	AdminProfileInput
	Q string `query:"q" required:"true" minLength:"1" doc:"Free-text list search" example:"top watched"`
}

const adminProfileCollectionsPath = adminProfilePath + "/collections"

// Description fragments every admin collection operation shares.
const (
	adminCollectionsNotFound = " 404 not_found when the account does not exist or the profile does not belong to it."
	adminCollectionsWrite    = " Only the server Owner may change the Owner's account or another admin account (403 permission_denied otherwise). The write is audited."
)

// adminCollectionsOp is an admin collection operation at suffix under the
// profile's collections, its description completed with the shared 404 and,
// on a write, Owner-rule text.
func adminCollectionsOp(method, suffix, id, summary, description string) Operation {
	o := adminAccountOperation(method, adminProfileCollectionsPath+suffix, id, false)
	o.Summary, o.Description = summary, description+adminCollectionsNotFound
	if isMutatingMethod(method) && id != "previewAdminUserProfileCollection" {
		o.Description += adminCollectionsWrite
	}
	return o
}

// adminCollectionsGuardedOp is adminCollectionsOp for a write guarded by
// If-Match.
func adminCollectionsGuardedOp(method, suffix, id, summary, description string) Operation {
	o := adminCollectionsOp(method, suffix, id, summary, description)
	o.Guarded = true
	return o
}

// noContentOp answers o's success as 204.
func noContentOp(o Operation) Operation {
	o.DefaultStatus = http.StatusNoContent
	return o
}

func registerAdminProfileCollections(reg *Registry) {
	registerAdminProfileCollectionSet(reg)
	registerAdminProfileCollectionImports(reg)
	registerAdminProfileCollectionMembers(reg)
}

// registerAdminProfileCollectionSet registers the operations on the
// profile's set of collections: list, create, order, preview, server
// collections and sort preferences.
func registerAdminProfileCollectionSet(reg *Registry) {
	op, guarded, noContent := adminCollectionsOp, adminCollectionsGuardedOp, noContentOp
	Register(reg, op(http.MethodGet, "", "listAdminUserProfileCollections",
		"List a profile's collections.",
		"The profile's own collections in its order, then the collections other profiles on the account share with it, as listCollections answers for the acting profile. Counts and collages follow what the profile can access."),
		reg.listAdminProfileCollections)

	create := op(http.MethodPost, "", "createAdminUserProfileCollection",
		"Create a collection for a profile.",
		"Creates a manual or smart collection the profile owns, with the createCollection body and validation. Not idempotent: a retry after a lost response creates a second collection.")
	create.DefaultStatus = http.StatusCreated
	create.Errors = append(create.Errors, http.StatusNotImplemented)
	Register(reg, create, reg.createAdminProfileCollection)

	Register(reg, op(http.MethodGet, "/order", "getAdminUserProfileCollectionOrder",
		"Read a profile's order of its own collections.",
		"The profile's own collections in its order with their strong validator, as getCollectionOrder answers for the acting profile."),
		reg.getAdminProfileCollectionOrder)

	order := guarded(http.MethodPut, "/order", "reorderAdminUserProfileCollections",
		"Replace a profile's order of its own collections.",
		"Takes the reorderCollections body: each of the profile's own collections exactly once. Needs the validator getAdminUserProfileCollectionOrder answered; one from getCollectionOrder is refused.")
	order.DefaultStatus = http.StatusOK
	Register(reg, order, reg.reorderAdminProfileCollections)

	preview := op(http.MethodPost, "/preview", "previewAdminUserProfileCollection",
		"Preview a smart query as a profile sees it.",
		"Runs a smart-collection query within the profile's access, as previewCollection does for the acting profile. Reads only.")
	// A read sent as POST for its body: nothing to refuse in demo mode, as
	// with queryAdminUserProfileCatalogItems.
	preview.DemoRestricted = false
	preview.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, preview, reg.previewAdminProfileCollection)

	Register(reg, op(http.MethodGet, "/server", "listAdminUserProfileServerCollections",
		"List the server collections a profile can see.",
		"Server collections grouped by library, filtered to the libraries and ratings the profile can access, as listServerCollections answers for the acting profile. Use it to pick the server collections to pin to the profile's home."),
		reg.listAdminProfileServerCollections)

	sortPref := op(http.MethodPut, "/sort-preference", "setAdminUserProfileCollectionSortPreference",
		"Save a profile's collection sort preference.",
		"The setCollectionSortPreference body and validation, saved for the profile. A collection the profile cannot access is 404 not_found.")
	sortPref.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, sortPref, reg.setAdminProfileCollectionSortPreference)

	Register(reg, op(http.MethodGet, "/sort-preferences", "listAdminUserProfileCollectionSortPreferences",
		"List a profile's saved collection sort preferences.",
		"Each sort the profile saved, ordered by collection_kind then collection_id, in the shape setAdminUserProfileCollectionSortPreference takes and answers, so a preference can be copied to another profile. Lists the profile's watchlist and favorites sorts and those on collections it can still open; a sort saved on a collection it can no longer open is kept, unused, and listed again when access returns. A bounded list with no paging."),
		reg.listAdminProfileCollectionSortPreferences)

	clearPref := noContent(op(http.MethodDelete, "/sort-preference", "clearAdminUserProfileCollectionSortPreference",
		"Clear a profile's collection sort preference.",
		"Removes the profile's sort preference for one collection, as clearCollectionSortPreference does for the acting profile."))
	clearPref.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, clearPref, reg.clearAdminProfileCollectionSortPreference)
}

// registerAdminProfileCollectionImports registers the imports and the MDBList
// discovery reads.
func registerAdminProfileCollectionImports(reg *Registry) {
	op := adminCollectionsOp
	importOp := func(suffix, id, summary, reuses string) Operation {
		o := op(http.MethodPost, suffix, id, summary,
			"Creates a synced collection the profile owns and runs its first sync, with the "+reuses+" body and validation; the sync matches only titles the profile can access. The body also takes include_in_server_collections, set on the collection as it is created; null is a validation failure, as on updateAdminUserProfileCollection. Not idempotent: a retry after a lost response creates a second collection.")
		o.DefaultStatus = http.StatusCreated
		return o
	}
	Register(reg, importOp("/import/mdblist", "importAdminUserProfileMDBListCollection",
		"Import an MDBList list as a profile's synced collection.", "importMDBListCollection"), reg.importAdminProfileMDBListCollection)
	Register(reg, importOp("/import/tmdb", "importAdminUserProfileTMDBCollection",
		"Import a TMDB preset as a profile's synced collection.", "importTMDBCollection"), reg.importAdminProfileTMDBCollection)
	Register(reg, importOp("/import/tmdb-list", "importAdminUserProfileTMDBListCollection",
		"Import a public TMDB list as a profile's synced collection.", "importTMDBListCollection"), reg.importAdminProfileTMDBListCollection)

	Register(reg, op(http.MethodGet, "/import/mdblist/mine", "listAdminUserProfileMDBListLists",
		"List a profile's own MDBList lists.",
		"The lists of the profile's own MDBList account, private ones included, read with its MDBList watch provider connection, as listMyMDBListLists answers for the acting profile. The read spends that connection's credential, so the Owner rules apply as on a write: only the server Owner may read the lists of the Owner's account or another admin account (403 permission_denied otherwise)."),
		reg.listAdminProfileMDBListLists)
	Register(reg, op(http.MethodGet, "/import/mdblist/search", "searchAdminUserProfileMDBListLists",
		"Search MDBList for lists to import for a profile.",
		"searchMDBListLists on the server's MDBList key; the answer does not depend on the profile, which is addressed so the caller needs no profile of its own."),
		reg.searchAdminProfileMDBListLists)
	Register(reg, op(http.MethodGet, "/import/mdblist/top", "listAdminUserProfileTopMDBListLists",
		"MDBList's most-liked lists, for a profile.",
		"listTopMDBListLists on the server's MDBList key; the answer does not depend on the profile."),
		reg.listAdminProfileTopMDBListLists)
}

// registerAdminProfileCollectionMembers registers the operations on one
// collection: read, update, delete, its items and their order, its poster
// and its sync.
func registerAdminProfileCollectionMembers(reg *Registry) {
	op, guarded, noContent := adminCollectionsOp, adminCollectionsGuardedOp, noContentOp
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, op(http.MethodGet, "/{collection_id}", "getAdminUserProfileCollection",
		"Read one of a profile's collections.",
		"A collection the profile can see, with its strong validator, as getCollection answers for the acting profile. A collection the profile cannot see is 404 not_found."),
		reg.getAdminProfileCollection)

	update := guarded(http.MethodPatch, "/{collection_id}", "updateAdminUserProfileCollection",
		"Update a profile's collection.",
		"The updateCollection body and validation; omitted fields are unchanged. Only the profile's own collection changes; another profile's shared collection is 403 permission_denied. Needs the validator getAdminUserProfileCollection answered; one from getCollection is refused.")
	update.Errors = append(update.Errors, http.StatusNotImplemented)
	Register(reg, update, reg.updateAdminProfileCollection)

	Register(reg, noContent(guarded(http.MethodDelete, "/{collection_id}", "deleteAdminUserProfileCollection",
		"Delete a profile's collection.",
		"Deletes a collection the profile created, as deleteCollection does for the acting profile. Needs the validator getAdminUserProfileCollection answered.")),
		reg.deleteAdminProfileCollection)

	Register(reg, op(http.MethodGet, "/{collection_id}/items", "listAdminUserProfileCollectionItems",
		"Page a profile's collection items.",
		"The collection's titles the profile can access, in stable order, as getCollectionItems pages them for the acting profile. Cursors are bound to the account and profile; restart after a collection change."),
		func(ctx context.Context, in *AdminProfileCollectionItemsInput) (*PersonalCollectionItemsOutput, error) {
			return reg.listAdminProfileCollectionItems(ctx, cursors, in)
		})

	Register(reg, declareConflict(noContent(op(http.MethodPut, "/{collection_id}/items/{item_id}", "addAdminUserProfileCollectionItem",
		"Add a title to a profile's manual collection.",
		"As addCollectionItem for the acting profile; a title the profile cannot access is 404 not_found.")), collectionNotManualDescription),
		reg.addAdminProfileCollectionItem)
	batch := op(http.MethodPut, "/{collection_id}/items/batch", "addAdminUserProfileCollectionItems",
		"Add several titles to a profile's manual collection.",
		"Adds up to 500 titles after the collection's last title, in the order given, in one write, and answers what became of each: added, already_present (left where it is) or skipped. A title that does not exist or that the profile cannot access is skipped with reason not_found instead of failing the rest; addAdminUserProfileCollectionItem refuses it with 404. A repeated id is a validation failure. The collection must be a manual one the profile created, as for addAdminUserProfileCollectionItem: a smart or synced collection is 409 conflict for the whole request, another profile's shared collection 403 permission_denied, and one the profile cannot see 404 not_found. Repeating the request changes nothing; it is not guarded by a validator, as the single add is not.")
	batch.RetrySafety = RetrySafetyNaturalIdempotent
	batch.Errors = append(batch.Errors, http.StatusConflict)
	Register(reg, batch, reg.addAdminProfileCollectionItems)
	Register(reg, declareConflict(noContent(op(http.MethodDelete, "/{collection_id}/items/{item_id}", "removeAdminUserProfileCollectionItem",
		"Remove a title from a profile's manual collection.",
		"As removeCollectionItem for the acting profile.")), collectionNotManualDescription),
		reg.removeAdminProfileCollectionItem)

	Register(reg, op(http.MethodGet, "/{collection_id}/items/order", "getAdminUserProfileCollectionItemsOrder",
		"Read a profile's manual collection item order.",
		"The editable item order and its strong validator, as getCollectionItemsOrder answers for the acting profile."),
		reg.getAdminProfileCollectionItemsOrder)
	Register(reg, guarded(http.MethodPut, "/{collection_id}/items/order", "reorderAdminUserProfileCollectionItems",
		"Replace a profile's manual collection item order.",
		"Takes the reorderCollectionItems body. Needs the validator getAdminUserProfileCollectionItemsOrder answered; one from getCollectionItemsOrder is refused."),
		reg.reorderAdminProfileCollectionItems)

	upload := op(http.MethodPut, "/{collection_id}/poster", "uploadAdminUserProfileCollectionPoster",
		"Upload a profile's collection poster.",
		"The uploadCollectionPoster form: a poster file or a source_url to fetch, not both, on a collection the profile created.")
	upload.MaxBodyBytes = maxPosterBytes + posterFormOverhead
	Register(reg, upload, reg.uploadAdminProfileCollectionPoster)
	Register(reg, noContent(op(http.MethodDelete, "/{collection_id}/image", "deleteAdminUserProfileCollectionImage",
		"Remove a profile's collection poster.",
		"As deleteCollectionImage for the acting profile; the collection shows its collage again.")),
		reg.deleteAdminProfileCollectionImage)

	Register(reg, declareConflict(op(http.MethodPost, "/{collection_id}/sync", "syncAdminUserProfileCollection",
		"Synchronize a profile's imported collection.",
		"As syncCollection for the acting profile. The operation is not retryable and does not provide cluster-wide coalescing."), collectionSyncInFlightDescription),
		reg.syncAdminProfileCollection)
}

// adminCollections is one admin collection operation's resolved target: the
// service, the account and profile with their validator binding, and the
// profile's access filter.
type adminCollections struct {
	svc    AdminPersonalCollectionService
	owner  collectionOwner
	access catalogsvc.AccessFilter
}

// editors reads the target profile's editor state under its access.
func (a adminCollections) editors() collectionEditorReads {
	return adminCollectionEditors(a)
}

// adminCollectionEditors is collectionEditorReads for the target profile:
// counts and visibility follow its access, not the administrator's.
type adminCollectionEditors adminCollections

func (e adminCollectionEditors) PersonalCollectionEditor(ctx context.Context, userID int, profileID, id string) (handlers.PersonalCollectionEditorView, error) {
	return e.svc.PersonalCollectionEditorWithAccess(ctx, userID, profileID, id, e.access)
}

func (e adminCollectionEditors) PersonalCollectionOrderEditor(ctx context.Context, userID int, profileID string) (handlers.PersonalCollectionOrderView, error) {
	return e.svc.PersonalCollectionOrderEditor(ctx, userID, profileID)
}

func (e adminCollectionEditors) PersonalCollectionItemsOrderEditor(ctx context.Context, userID int, profileID, id string) (handlers.PersonalCollectionOrderView, error) {
	return e.svc.PersonalCollectionItemsOrderEditorWithAccess(ctx, userID, profileID, id, e.access)
}

// adminCollectionTarget resolves the addressed account and profile with the
// profile's content access: what it may open, ignoring the libraries it hides
// from its own browsing, as the collection's content is. A write applies the
// Owner rules.
func (reg *Registry) adminCollectionTarget(ctx context.Context, in AdminProfileInput, write bool) (adminTarget, *Problem) {
	return reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminTargetOptions{Write: write, ContentAccessOnly: true})
}

// adminCollectionsFor resolves the service and the target of an operation on
// the profile's own collections.
func (reg *Registry) adminCollectionsFor(ctx context.Context, in AdminProfileInput, write bool) (adminCollections, *Problem) {
	svc, ok := reg.deps.PersonalCollections.(AdminPersonalCollectionService)
	if !ok {
		return adminCollections{}, unavailable("personal collections")
	}
	t, p := reg.adminCollectionTarget(ctx, in, write)
	if p != nil {
		return adminCollections{}, p
	}
	return adminCollections{svc: svc, owner: adminCollectionOwner(t), access: t.Filter()}, nil
}

// adminCollectionOwner binds validators and cursors to the target account,
// profile and access scope, under a prefix no acting profile's binding
// (which starts with its account number) can produce.
func adminCollectionOwner(t adminTarget) collectionOwner {
	return collectionOwner{
		userID: t.UserID, profileID: t.ProfileID,
		binding: "admin:" + strconv.Itoa(t.UserID) + ":" + t.ProfileID + ":" + scopeDigest(t.Scope),
	}
}

// adminCollectionsLocation is the resource path under which the target
// profile's collections are addressed.
func adminCollectionsLocation(userID int, profileID string) string {
	return Prefix + "/admin/users/" + strconv.Itoa(userID) + "/profiles/" + url.PathEscape(profileID) + "/collections/"
}

func (reg *Registry) listAdminProfileCollections(ctx context.Context, in *AdminProfileCollectionListInput) (*PersonalCollectionCollectionOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, false)
	if p != nil {
		return nil, p
	}
	// Marked as /api/v2, the read shows collections' collages, as
	// listCollections does.
	view, err := a.svc.ListPersonalCollectionsWithAccess(handlers.WithNativeAPIV2(ctx), a.owner.userID, a.owner.profileID, a.access)
	if err != nil {
		return nil, collectionProblem(err)
	}
	marking := in.ContainsItem != ""
	var holding map[string]bool
	if marking {
		if holding, err = a.svc.PersonalCollectionsHoldingItemWithAccess(ctx, a.owner.userID, a.owner.profileID, in.ContainsItem, a.access); err != nil {
			return nil, collectionProblem(err)
		}
	}
	return personalCollectionListOutput(view, a.owner.profileID, marking, holding), nil
}

func (reg *Registry) createAdminProfileCollection(ctx context.Context, in *AdminProfileCollectionCreateInput) (*PersonalCollectionCreatedOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	req, p := personalCollectionCreateRequest(in.Body, in.RawBody)
	if p != nil {
		return nil, p
	}
	view, err := a.svc.CreatePersonalCollection(ctx, handlers.PersonalCollectionCreateCommand{
		UserID: a.owner.userID, ProfileID: a.owner.profileID, Request: req, Access: &a.access,
	})
	if err != nil {
		return nil, collectionProblem(err)
	}
	c := personalCollectionOf(view)
	return &PersonalCollectionCreatedOutput{Location: adminCollectionsLocation(a.owner.userID, a.owner.profileID) + string(c.ID), Body: c}, nil
}

func (reg *Registry) getAdminProfileCollectionOrder(ctx context.Context, in *AdminProfileInput) (*CollectionOrderOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, *in, false)
	if p != nil {
		return nil, p
	}
	return readCollectionOrder(ctx, a.editors(), a.owner)
}

func (reg *Registry) reorderAdminProfileCollections(ctx context.Context, in *AdminProfileCollectionOrderInput) (*CollectionOrderOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	if in.Body.GroupID != nil {
		return nil, collectionGroupScopeProblem(locationBody + ".group_id")
	}
	guarded, _, p := prepareCollectionGuardFor(ctx, a.editors(), a.owner, "order", "", CollectionPreconditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch})
	if p != nil {
		return nil, p
	}
	if err := a.svc.ReorderPersonalCollections(guarded, a.owner.userID, a.owner.profileID, stringsOfIDs(in.Body.OrderedIDs)); err != nil {
		return nil, guardedCollectionErrorFor(ctx, a.editors(), a.owner, "order", "", err)
	}
	return readCollectionOrder(ctx, a.editors(), a.owner)
}

func (reg *Registry) previewAdminProfileCollection(ctx context.Context, in *AdminProfileCollectionPreviewInput) (*PersonalCollectionPreviewOutput, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	t, p := reg.adminCollectionTarget(ctx, in.AdminProfileInput, false)
	if p != nil {
		return nil, p
	}
	return previewPersonalCollectionUnder(ctx, s, in.Body.QueryDefinition, in.Body.Limit, t.Filter())
}

func (reg *Registry) listAdminProfileServerCollections(ctx context.Context, in *AdminProfileInput) (*ServerCollectionsOutput, error) {
	t, p := reg.adminCollectionTarget(ctx, *in, false)
	if p != nil {
		return nil, p
	}
	return reg.serverCollectionsUnder(ctx, t.Filter())
}

func (reg *Registry) setAdminProfileCollectionSortPreference(ctx context.Context, in *AdminProfileCollectionSortPreferenceInput) (*CollectionSortPreferenceOutput, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	t, p := reg.adminCollectionTarget(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	return setCollectionSortPreferenceFor(ctx, s, t.UserID, t.ProfileID, t.Filter(), in.Body)
}

func (reg *Registry) clearAdminProfileCollectionSortPreference(ctx context.Context, in *AdminProfileCollectionSortPreferenceDeleteInput) (*struct{}, error) {
	s, p := reg.collectionLifecycle()
	if p != nil {
		return nil, p
	}
	t, p := reg.adminCollectionTarget(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	if err := s.ClearPersonalCollectionSortPreference(ctx, t.UserID, t.ProfileID, in.CollectionKind, string(in.CollectionID)); err != nil {
		return nil, collectionProblem(err)
	}
	return nil, nil
}

func (reg *Registry) listAdminProfileCollectionSortPreferences(ctx context.Context, in *AdminProfileInput) (*CollectionSortPreferenceListOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, *in, false)
	if p != nil {
		return nil, p
	}
	prefs, err := a.svc.ListPersonalCollectionSortPreferences(ctx, a.owner.userID, a.owner.profileID, a.access)
	if err != nil {
		return nil, collectionProblem(err)
	}
	items := make([]CollectionSortPreference, 0, len(prefs))
	for _, v := range prefs {
		items = append(items, CollectionSortPreference{CollectionKind: v.CollectionKind, CollectionID: ID(v.CollectionID), Field: v.Field, Order: v.Order})
	}
	return &CollectionSortPreferenceListOutput{Body: NewCollection(items)}, nil
}

// adminCollectionImports resolves the import service and the target of an
// import, which writes.
func (reg *Registry) adminCollectionImports(ctx context.Context, in AdminProfileInput) (CollectionImportService, adminTarget, *Problem) {
	svc, p := reg.collectionImports()
	if p != nil {
		return nil, adminTarget{}, p
	}
	t, p := reg.adminCollectionTarget(ctx, in, true)
	if p != nil {
		return nil, adminTarget{}, p
	}
	return svc, t, nil
}

// adminImportListing applies an admin import's include_in_server_collections
// to shared. An explicit null is refused, as updateAdminUserProfileCollection
// refuses it; the profile's own import members keep that body's rules.
func adminImportListing(raw []byte, b AdminCollectionImportListing, shared *handlers.UserImportSharedFields) *Problem {
	const member = "include_in_server_collections"
	var members map[string]json.RawMessage
	_ = json.Unmarshal(raw, &members)
	if value, ok := members[member]; ok && bytes.Equal(bytes.TrimSpace(value), jsonNull) {
		return validationProblem(locationBody+"."+member, codeInvalidType, "null is not a value for this member; omit it")
	}
	shared.IncludeInServerCollections = b.IncludeInServerCollections != nil && *b.IncludeInServerCollections
	return nil
}

func (reg *Registry) importAdminProfileMDBListCollection(ctx context.Context, in *AdminProfileMDBListImportInput) (*CollectionImportOutput, error) {
	svc, t, p := reg.adminCollectionImports(ctx, in.AdminProfileInput)
	if p != nil {
		return nil, p
	}
	shared, p := importSharedFields(in.Body.CollectionImportBase)
	if p != nil {
		return nil, p
	}
	if p := adminImportListing(in.RawBody, in.Body.AdminCollectionImportListing, &shared); p != nil {
		return nil, p
	}
	view, err := svc.ImportMDBList(ctx, t.UserID, t.ProfileID, handlers.UserImportMDBListRequest{UserImportSharedFields: shared, URL: in.Body.URL})
	if err != nil {
		return nil, collectionProblem(err)
	}
	return importOutputAt(adminCollectionsLocation(t.UserID, t.ProfileID), view), nil
}

func (reg *Registry) importAdminProfileTMDBCollection(ctx context.Context, in *AdminProfileTMDBImportInput) (*CollectionImportOutput, error) {
	svc, t, p := reg.adminCollectionImports(ctx, in.AdminProfileInput)
	if p != nil {
		return nil, p
	}
	req, p := tmdbImportRequest(in.Body.TMDBCollectionImport)
	if p != nil {
		return nil, p
	}
	if p := adminImportListing(in.RawBody, in.Body.AdminCollectionImportListing, &req.UserImportSharedFields); p != nil {
		return nil, p
	}
	view, err := svc.ImportTMDB(ctx, t.UserID, t.ProfileID, req)
	if err != nil {
		return nil, collectionProblem(err)
	}
	return importOutputAt(adminCollectionsLocation(t.UserID, t.ProfileID), view), nil
}

func (reg *Registry) importAdminProfileTMDBListCollection(ctx context.Context, in *AdminProfileTMDBListImportInput) (*CollectionImportOutput, error) {
	svc, t, p := reg.adminCollectionImports(ctx, in.AdminProfileInput)
	if p != nil {
		return nil, p
	}
	shared, p := importSharedFields(in.Body.CollectionImportBase)
	if p != nil {
		return nil, p
	}
	if p := adminImportListing(in.RawBody, in.Body.AdminCollectionImportListing, &shared); p != nil {
		return nil, p
	}
	view, err := svc.ImportTMDBList(ctx, t.UserID, t.ProfileID, handlers.UserImportTMDBListRequest{UserImportSharedFields: shared, URL: in.Body.URL})
	if err != nil {
		return nil, collectionProblem(err)
	}
	return importOutputAt(adminCollectionsLocation(t.UserID, t.ProfileID), view), nil
}

func (reg *Registry) listAdminProfileMDBListLists(ctx context.Context, in *AdminProfileInput) (*MDBListAccountListCollectionOutput, error) {
	// The lists are read with the profile's own MDBList credential, which
	// another admin account's profile keeps from every administrator but
	// the Owner, as its writes do.
	t, p := reg.adminCollectionTarget(ctx, *in, true)
	if p != nil {
		return nil, p
	}
	return reg.profileMDBListLists(ctx, t.UserID, t.ProfileID)
}

func (reg *Registry) searchAdminProfileMDBListLists(ctx context.Context, in *AdminProfileMDBListSearchInput) (*MDBListListCollectionOutput, error) {
	if _, p := reg.adminCollectionTarget(ctx, in.AdminProfileInput, false); p != nil {
		return nil, p
	}
	return reg.searchMDBListLists(ctx, &MDBListSearchInput{Q: in.Q})
}

func (reg *Registry) listAdminProfileTopMDBListLists(ctx context.Context, in *AdminProfileInput) (*MDBListListCollectionOutput, error) {
	if _, p := reg.adminCollectionTarget(ctx, *in, false); p != nil {
		return nil, p
	}
	return reg.listTopMDBListLists(ctx, &struct{}{})
}

func (reg *Registry) getAdminProfileCollection(ctx context.Context, in *AdminProfileCollectionInput) (*PersonalCollectionOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, false)
	if p != nil {
		return nil, p
	}
	return readPersonalCollection(ctx, a.editors(), a.owner, string(in.CollectionID))
}

func (reg *Registry) updateAdminProfileCollection(ctx context.Context, in *AdminProfileCollectionUpdateInput) (*PersonalCollectionOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	if p := rejectNonNullableNulls(in.RawBody, map[string]bool{"group_id": true}); p != nil {
		return nil, p
	}
	id := string(in.CollectionID)
	guarded, _, p := prepareCollectionGuardFor(ctx, a.editors(), a.owner, "collection", id, CollectionPreconditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch})
	if p != nil {
		return nil, p
	}
	r, p := personalCollectionUpdateRequest(in.Body, in.RawBody)
	if p != nil {
		return nil, p
	}
	if _, err := a.svc.UpdatePersonalCollection(guarded, handlers.PersonalCollectionUpdateCommand{
		UserID: a.owner.userID, ProfileID: a.owner.profileID, CollectionID: id, Request: r, Access: &a.access,
	}); err != nil {
		return nil, guardedCollectionErrorFor(ctx, a.editors(), a.owner, "collection", id, err)
	}
	return readPersonalCollection(ctx, a.editors(), a.owner, id)
}

func (reg *Registry) deleteAdminProfileCollection(ctx context.Context, in *AdminProfileCollectionGuardInput) (*struct{}, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	id := string(in.CollectionID)
	guarded, _, p := prepareCollectionGuardFor(ctx, a.editors(), a.owner, "collection", id, CollectionPreconditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch})
	if p != nil {
		return nil, p
	}
	if err := a.svc.DeletePersonalCollection(guarded, a.owner.userID, a.owner.profileID, id); err != nil {
		return nil, guardedCollectionErrorFor(ctx, a.editors(), a.owner, "collection", id, err)
	}
	return nil, nil
}

func (reg *Registry) listAdminProfileCollectionItems(ctx context.Context, c *Cursors, in *AdminProfileCollectionItemsInput) (*PersonalCollectionItemsOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, false)
	if p != nil {
		return nil, p
	}
	return pagePersonalCollection(ctx, a.svc, c, a.owner, a.access, "listAdminUserProfileCollectionItems",
		&PersonalCollectionItemsInput{ID: in.CollectionID, LimitParam: in.LimitParam, Cursor: in.Cursor})
}

func (reg *Registry) addAdminProfileCollectionItem(ctx context.Context, in *AdminProfileCollectionAddItemInput) (*struct{}, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	if err := a.svc.AddPersonalCollectionItemWithAccess(ctx, a.owner.userID, a.owner.profileID, string(in.CollectionID), string(in.ItemID), in.Body.Position, a.access); err != nil {
		return nil, collectionProblem(err)
	}
	return nil, nil
}

func (reg *Registry) addAdminProfileCollectionItems(ctx context.Context, in *AdminProfileCollectionBatchAddInput) (*CollectionItemsBatchAddOutput, error) {
	ids := stringsOfIDs(in.Body.ItemIDs)
	if p := refuseRepeatedItemIDs(ids); p != nil {
		return nil, p
	}
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	v, err := a.svc.AddPersonalCollectionItemsWithAccess(ctx, a.owner.userID, a.owner.profileID, string(in.CollectionID), ids, a.access)
	if err != nil {
		return nil, collectionProblem(err)
	}
	out := CollectionItemsBatchAddResult{Added: idsOf(v.Added), AlreadyPresent: idsOf(v.AlreadyPresent), Skipped: make([]CollectionItemsBatchSkip, 0, len(v.Skipped))}
	for _, s := range v.Skipped {
		out.Skipped = append(out.Skipped, CollectionItemsBatchSkip{ItemID: ID(s.ItemID), Reason: s.Reason})
	}
	return &CollectionItemsBatchAddOutput{Body: out}, nil
}

// refuseRepeatedItemIDs refuses a batch add that names a title twice: each
// requested id gets exactly one result, and a repeat means the caller's list
// is not the one it meant to send. The schema cannot say it: huma's
// uniqueItems is unsafe on some element types, so it is checked here.
func refuseRepeatedItemIDs(ids []string) *Problem {
	seen := make(map[string]bool, len(ids))
	for i, id := range ids {
		if seen[id] {
			return validationProblem(locationBody+".item_ids["+strconv.Itoa(i)+"]", codeDuplicate, "repeats an earlier item id; send each title once")
		}
		seen[id] = true
	}
	return nil
}

// idsOf renders ids as wire identifiers, never null.
func idsOf(ids []string) []ID {
	out := make([]ID, 0, len(ids))
	for _, id := range ids {
		out = append(out, ID(id))
	}
	return out
}

func (reg *Registry) removeAdminProfileCollectionItem(ctx context.Context, in *AdminProfileCollectionItemInput) (*struct{}, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	if err := a.svc.RemovePersonalCollectionItemWithAccess(ctx, a.owner.userID, a.owner.profileID, string(in.CollectionID), string(in.ItemID), a.access); err != nil {
		return nil, collectionProblem(err)
	}
	return nil, nil
}

func (reg *Registry) getAdminProfileCollectionItemsOrder(ctx context.Context, in *AdminProfileCollectionInput) (*CollectionItemsOrderOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, false)
	if p != nil {
		return nil, p
	}
	return readCollectionItemsOrder(ctx, a.editors(), a.owner, string(in.CollectionID))
}

func (reg *Registry) reorderAdminProfileCollectionItems(ctx context.Context, in *AdminProfileCollectionItemsOrderInput) (*CollectionItemsOrderOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	id := string(in.CollectionID)
	guarded, _, p := prepareCollectionGuardFor(ctx, a.editors(), a.owner, "items-order", id, CollectionPreconditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch})
	if p != nil {
		return nil, p
	}
	if err := a.svc.ReorderPersonalCollectionItemsWithAccess(guarded, a.owner.userID, a.owner.profileID, id, stringsOfIDs(in.Body.OrderedIDs), a.access); err != nil {
		return nil, guardedCollectionErrorFor(ctx, a.editors(), a.owner, "items-order", id, err)
	}
	return readCollectionItemsOrder(ctx, a.editors(), a.owner, id)
}

func (reg *Registry) uploadAdminProfileCollectionPoster(ctx context.Context, in *AdminProfileCollectionPosterInput) (*PersonalCollectionOutput, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	var form *PersonalCollectionPosterForm
	if sent := in.RawBody.Data(); sent != nil {
		form = new(PersonalCollectionPosterForm(*sent))
	}
	sourceURL, data, p := collectionPosterFormOf(form)
	if p != nil {
		return nil, p
	}
	id := string(in.CollectionID)
	var v handlers.PersonalCollectionView
	var err error
	if sourceURL != "" {
		v, err = a.svc.SetPersonalCollectionPosterSourceWithAccess(ctx, a.owner.userID, a.owner.profileID, id, sourceURL, a.access)
	} else {
		v, err = a.svc.UploadPersonalCollectionPosterWithAccess(ctx, a.owner.userID, a.owner.profileID, id, data, a.access)
	}
	if err != nil {
		return nil, collectionProblem(err)
	}
	return &PersonalCollectionOutput{Body: personalCollectionOf(v)}, nil
}

func (reg *Registry) deleteAdminProfileCollectionImage(ctx context.Context, in *AdminProfileCollectionImageInput) (*struct{}, error) {
	a, p := reg.adminCollectionsFor(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	if err := a.svc.DeletePersonalCollectionImageWithAccess(ctx, a.owner.userID, a.owner.profileID, string(in.CollectionID), in.Type, a.access); err != nil {
		return nil, collectionProblem(err)
	}
	return nil, nil
}

func (reg *Registry) syncAdminProfileCollection(ctx context.Context, in *AdminProfileCollectionInput) (*PersonalCollectionSyncOutput, error) {
	s, ok := reg.deps.CollectionImports.(personalCollectionImportLifecycle)
	if !ok {
		return nil, unavailable("collection sync")
	}
	t, p := reg.adminCollectionTarget(ctx, in.AdminProfileInput, true)
	if p != nil {
		return nil, p
	}
	return personalSyncOutput(s.SyncPersonalCollection(ctx, t.UserID, t.ProfileID, string(in.CollectionID)))
}
