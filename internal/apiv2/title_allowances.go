package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The title-allowances domain: the household's primary profile allows a
// limited profile specific movies and series above its rating or
// advisory-age limit, one by one or through a personal collection. An
// allowed title is visible and playable for that profile everywhere content
// is reached; a series allowance covers its seasons and episodes. Library
// access still applies. Every operation needs the acting profile to manage
// the household (the verified primary profile).

// TitleAllowanceService is the slice of *handlers.TitleAllowanceHandler the
// title-allowance operations use. Methods return *handlers.APIError on
// failure.
type TitleAllowanceService interface {
	Supported(ctx context.Context, userID int) bool
	ServerCollectionsSupported(ctx context.Context, userID int) bool
	ListAllowedTitles(ctx context.Context, actor handlers.AllowanceActor, profileID string, after *userstore.ListKey, limit int) ([]userstore.TitleAllowance, []handlers.CollectionItemView, error)
	SetTitleAllowance(ctx context.Context, actor handlers.AllowanceActor, profileID, itemID string, allowed bool) error
	PatchTitleAllowances(ctx context.Context, actor handlers.AllowanceActor, profileID string, addIDs, removeIDs []string) error
	TitleAllowanceStates(ctx context.Context, actor handlers.AllowanceActor, itemID string) ([]handlers.ProfileAllowanceState, error)
	ListAllowedCollections(ctx context.Context, actor handlers.AllowanceActor, profileID string) ([]userstore.CollectionAllowance, error)
	SetCollectionAllowance(ctx context.Context, actor handlers.AllowanceActor, profileID, collectionID string, allowed bool) error
	ListAllowedServerCollections(ctx context.Context, actor handlers.AllowanceActor, profileID string) ([]userstore.CollectionAllowance, error)
	SetServerCollectionAllowance(ctx context.Context, actor handlers.AllowanceActor, profileID, collectionID string, allowed bool) error
	AllowCollectionTitles(ctx context.Context, actor handlers.AllowanceActor, profileID, collectionID string) (int, error)
}

// TitleAllowanceCapability reports whether the server keeps title
// allowances for the signed-in account.
type TitleAllowanceCapability struct {
	Capability
	ServerCollections  bool `json:"server_collections" doc:"Whether visible server collections can be allowed live for a limited profile" example:"true"`
	BatchAllowedTitles bool `json:"batch_allowed_titles,omitempty" required:"false" doc:"Whether patchAllowedTitles (PATCH /api/v2/profiles/{id}/allowed-titles) is served to atomically add and/or remove up to 100 title allowances in one request" example:"true"`
}

// TitleAllowanceCapabilityOutput is the getTitleAllowanceCapability response.
type TitleAllowanceCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         TitleAllowanceCapability
}

// AllowedTitlesInput names a profile and the artwork the cards use.
type AllowedTitlesInput struct {
	ArtworkQuery
	LimitParam
	ProfileID ID     `path:"id" doc:"Profile identifier" example:"1"`
	Cursor    string `query:"cursor" doc:"Opaque cursor from page.next_cursor" example:"eyJvIjo1MH0"`
}

// AllowedTitleCollection is the profile's allowed titles as catalog cards,
// newest allowance first. Titles allowed only through a collection are not
// listed; titles the acting profile may not see are omitted.
type AllowedTitleCollection struct {
	Collection[CatalogItem]
}

// AllowedTitleCollectionOutput is the listAllowedTitles response.
type AllowedTitleCollectionOutput struct {
	Body AllowedTitleCollection
}

// AllowedTitleInput names a profile and a movie or series.
type AllowedTitleInput struct {
	ProfileID ID `path:"id" doc:"Profile identifier" example:"1"`
	ItemID    ID `path:"item_id" doc:"Catalog item identifier of a movie or series" example:"movie:heat-1995"`
}

// PatchAllowedTitlesInput atomically allows and/or disallows up to 100 movies
// or series for one profile.
type PatchAllowedTitlesInput struct {
	ProfileID ID `path:"id" doc:"Profile identifier" example:"1"`
	Body      struct {
		Add    []ID `json:"add,omitempty" maxItems:"100" doc:"Movie or series IDs to allow above maturity limits (up to 100 combined with remove)"`
		Remove []ID `json:"remove,omitempty" maxItems:"100" doc:"Title IDs whose individual allowance to remove (up to 100 combined with add)"`
	}
}

// TitleAllowanceStatesInput names a movie or series.
type TitleAllowanceStatesInput struct {
	ItemID ID `path:"id" doc:"Catalog item identifier of a movie or series" example:"movie:heat-1995"`
}

// TitleAllowanceProfile is one other household profile's standing for a
// title.
type TitleAllowanceProfile struct {
	ProfileID        ID     `json:"profile_id" example:"2"`
	Name             string `json:"name" example:"Emma"`
	MaxContentRating string `json:"max_content_rating" doc:"The profile's content-rating ceiling; empty means none" example:"PG"`
	MaxAdvisoryAge   *int   `json:"max_advisory_age" nullable:"true" doc:"The profile's advisory-age limit; null means none" example:"10"`
	State            string `json:"state" enum:"within_limits,allowed,allowed_by_collection,above_limit,no_library_access,hidden_by_tag" doc:"within_limits: the profile sees the title without an allowance. allowed: the profile has its own allowance for it. allowed_by_collection: an allowed collection holds it. above_limit: the title is above the profile's limits and can be allowed. no_library_access: the profile cannot see the title's library, so an allowance would not help. hidden_by_tag: the title carries a custom tag the profile excludes, which no allowance lifts" example:"above_limit"`
}

// TitleAllowanceProfileCollection lists every other profile on the account.
type TitleAllowanceProfileCollection struct {
	Collection[TitleAllowanceProfile]
}

// TitleAllowanceProfileCollectionOutput is the listTitleAllowanceProfiles
// response.
type TitleAllowanceProfileCollectionOutput struct {
	Body TitleAllowanceProfileCollection
}

// AllowedCollectionsInput names a profile.
type AllowedCollectionsInput struct {
	ProfileID ID `path:"id" doc:"Profile identifier" example:"1"`
}

// AllowedCollection is a personal or server collection allowed for a profile.
type AllowedCollection struct {
	CollectionID ID      `json:"collection_id" example:"0b9b5c1e-5d0e-4c55-8f5c-2a1d2f3e4b5c"`
	Name         string  `json:"name" example:"Family movie night"`
	ItemCount    int     `json:"item_count" example:"24"`
	Live         bool    `json:"live" doc:"Whether the collection allows its titles now: for a personal collection, true while it is a manual collection the primary profile created; for a server collection, true while its visibility is visible and the account can reach at least one of its libraries. A collection that stops meeting that allows nothing until it does again" example:"true"`
	AllowedAt    Instant `json:"allowed_at" example:"2026-01-02T03:04:05.000Z"`
}

// AllowedCollectionCollection lists a profile's allowed collections, newest
// first.
type AllowedCollectionCollection struct {
	Collection[AllowedCollection]
}

// AllowedCollectionCollectionOutput is the listAllowedCollections response.
type AllowedCollectionCollectionOutput struct {
	Body AllowedCollectionCollection
}

// AllowedCollectionInput names a profile and a personal collection.
type AllowedCollectionInput struct {
	ProfileID    ID `path:"id" doc:"Profile identifier" example:"1"`
	CollectionID ID `path:"collection_id" doc:"Personal collection identifier" example:"0b9b5c1e-5d0e-4c55-8f5c-2a1d2f3e4b5c"`
}

// AllowedServerCollectionInput names a profile and a server collection.
type AllowedServerCollectionInput struct {
	ProfileID    ID `path:"id" doc:"Profile identifier" example:"1"`
	CollectionID ID `path:"collection_id" doc:"Server collection identifier" example:"0b9b5c1e-5d0e-4c55-8f5c-2a1d2f3e4b5c"`
}

// AllowCollectionTitlesInput is the allowCollectionTitles request.
type AllowCollectionTitlesInput struct {
	ProfileID ID `path:"id" doc:"Profile identifier" example:"1"`
	Body      AllowCollectionTitlesInputBody
}

// AllowCollectionTitlesInputBody names the collection to copy; its type name
// is the schema name the contract has always published for this body.
type AllowCollectionTitlesInputBody struct {
	CollectionID ID `json:"collection_id" doc:"A personal collection the acting profile can see" example:"0b9b5c1e-5d0e-4c55-8f5c-2a1d2f3e4b5c"`
}

// AllowCollectionTitlesResult reports how many title allowances were added.
type AllowCollectionTitlesResult struct {
	Added int `json:"added" doc:"Movies and series newly allowed; titles already allowed are not counted" example:"12"`
}

// AllowCollectionTitlesOutput is the allowCollectionTitles response.
type AllowCollectionTitlesOutput struct {
	Body AllowCollectionTitlesResult
}

const opListAllowedTitles = "listAllowedTitles"

func registerTitleAllowances(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/title-allowances", "getTitleAllowanceCapability", "profiles",
		"Whether the household's primary profile can allow limited profiles specific titles above their rating limits.")), grantedCapability), reg.getTitleAllowanceCapability)

	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/profiles/{id}/allowed-titles", opListAllowedTitles, "profiles",
		"List the movies and series allowed for a profile above its limits, as catalog cards, newest first, paged by cursor. Titles allowed only through a collection are not listed, and titles the acting profile may not see are omitted, so a page can hold fewer cards than its limit. Household managers only.")), grantedRefusedOtherProfiles),
		func(ctx context.Context, in *AllowedTitlesInput) (*AllowedTitleCollectionOutput, error) {
			return reg.listAllowedTitles(ctx, cursors, in)
		})
	Register(reg, withOrigins(allowanceMutation(humaOp(http.MethodPut, Prefix+"/profiles/{id}/allowed-titles/{item_id}", "allowTitle", "profiles",
		"Allow a profile a movie or series above its rating or advisory-age limit. A series allowance covers its seasons and episodes. The profile must have a limit and reach the title's library, and the item must be a movie or series; otherwise it answers 422 validation_failed with field code no_maturity_limits (at path.id), no_library_access or not_a_title (at path.item_id). A profile sees at most 10,000 of its allowed titles; the rest stay hidden. Allowing an allowed title succeeds and changes nothing. Household managers only.")), grantedRefusedHousehold),
		func(ctx context.Context, in *AllowedTitleInput) (*struct{}, error) {
			return reg.setTitleAllowance(ctx, in, true)
		})
	Register(reg, withOrigins(allowanceMutation(humaOp(http.MethodDelete, Prefix+"/profiles/{id}/allowed-titles/{item_id}", "disallowTitle", "profiles",
		"Remove a profile's allowance for a title. An absent allowance succeeds and changes nothing. A title an allowed collection holds stays allowed. Household managers only.")), grantedRefusedHousehold),
		func(ctx context.Context, in *AllowedTitleInput) (*struct{}, error) {
			return reg.setTitleAllowance(ctx, in, false)
		})
	Register(reg, withOrigins(allowanceMutation(humaOp(http.MethodPatch, Prefix+"/profiles/{id}/allowed-titles", "patchAllowedTitles", "profiles",
		"Atomically allow and/or disallow up to 100 movies or series for a limited profile in one transaction. Every added title is validated for maturity limits, title type, manager visibility and profile library access before any write; absent removals succeed as no-ops. Household managers only.")), grantedRefusedHousehold),
		reg.patchAllowedTitles)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}/title-allowances", "listTitleAllowanceProfiles", "profiles",
		"For a movie or series, the standing of every other profile on the account: within its limits, allowed, or above its limits and allowable. An episode or season answers 422 validation_failed with field code not_a_title at path.id. Household managers only.")), grantedRefusedOtherProfiles),
		reg.listTitleAllowanceProfiles)

	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/profiles/{id}/allowed-collections", "listAllowedCollections", "profiles",
		"List the personal collections allowed for a profile, newest first. Household managers only.")), grantedRefusedOtherProfiles),
		reg.listAllowedCollections)
	Register(reg, withOrigins(allowanceMutation(humaOp(http.MethodPut, Prefix+"/profiles/{id}/allowed-collections/{collection_id}", "allowCollection", "profiles",
		"Allow a profile every title in a personal collection, including titles added later. The profile must have a limit (422 validation_failed, field code no_maturity_limits at path.id), and only a manual collection the acting primary profile created can be allowed (field code collection_not_live at path.collection_id); copy other collections' titles with allowCollectionTitles. A profile sees at most 10,000 of its allowed titles, from its own allowances and its live collections together, and at most 50,000 entries of its live collections together are read; the rest stay hidden. Household managers only.")), grantedRefusedHousehold),
		func(ctx context.Context, in *AllowedCollectionInput) (*struct{}, error) {
			return reg.setCollectionAllowance(ctx, in, true)
		})
	Register(reg, withOrigins(allowanceMutation(humaOp(http.MethodDelete, Prefix+"/profiles/{id}/allowed-collections/{collection_id}", "disallowCollection", "profiles",
		"Stop allowing a profile a personal collection. An absent allowance succeeds and changes nothing. Household managers only.")), grantedRefusedHousehold),
		func(ctx context.Context, in *AllowedCollectionInput) (*struct{}, error) {
			return reg.setCollectionAllowance(ctx, in, false)
		})
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/profiles/{id}/allowed-server-collections", "listAllowedServerCollections", "profiles",
		"List the server collections allowed for a profile, newest first. Household managers only.")), grantedRefusedOtherProfiles),
		reg.listAllowedServerCollections)
	Register(reg, withOrigins(allowanceMutation(humaOp(http.MethodPut, Prefix+"/profiles/{id}/allowed-server-collections/{collection_id}", "allowServerCollection", "profiles",
		"Allow a profile every movie and series in a visible server collection the account can access, within the profile's permitted libraries, including updates as the collection changes (manual edits, list syncs, and smart-collection refreshes). Library restrictions still apply ahead of allowances. The profile must have a limit (422 validation_failed, field code no_maturity_limits at path.id). A profile sees at most 10,000 of its allowed titles, from its own allowances and its live collections together, and at most 50,000 entries of its live collections together are read; the rest stay hidden. Household managers only.")), grantedRefusedHousehold),
		func(ctx context.Context, in *AllowedServerCollectionInput) (*struct{}, error) {
			return reg.setServerCollectionAllowance(ctx, in, true)
		})
	Register(reg, withOrigins(allowanceMutation(humaOp(http.MethodDelete, Prefix+"/profiles/{id}/allowed-server-collections/{collection_id}", "disallowServerCollection", "profiles",
		"Stop allowing a profile a server collection. An absent allowance succeeds and changes nothing. Household managers only.")), grantedRefusedHousehold),
		func(ctx context.Context, in *AllowedServerCollectionInput) (*struct{}, error) {
			return reg.setServerCollectionAllowance(ctx, in, false)
		})
	copyOp := humaOp(http.MethodPost, Prefix+"/profiles/{id}/allowed-titles/copy-collection", "allowCollectionTitles", "profiles",
		"Allow a profile every movie and series a personal collection holds now, as individual title allowances, up to 10,000 titles per copy; a stored collection's copy reads at most its first 100,000 entries not yet allowed. Only titles the acting profile can see, in libraries the target profile can reach, are copied; for a smart collection, what its query matches for the acting profile. Titles added to the collection later are not allowed. A profile with no limit answers 422 validation_failed with field code no_maturity_limits at path.id. Not retryable: a repeated copy of a stored collection with more titles than one copy takes continues with the next ones, so after an uncertain response read listAllowedTitles before copying again. Household managers only.")
	Register(reg, Operation{
		Operation:      copyOp,
		Class:          ClassProfileScoped,
		DemoRestricted: true,
		// A repeated copy of a stored collection longer than one copy's cap
		// continues with the next titles rather than converging.
		RetrySafety:   RetrySafetyNonRetryable,
		ServiceBacked: true,
		Audited:       true,
		Origins:       grantedRefusedHousehold,
	}, reg.allowCollectionTitles)
}

// allowanceMutation is a bodiless 204 allowance write. Repeating it changes
// no row, so it is naturally idempotent.
func allowanceMutation(op huma.Operation) Operation {
	operation := viewerNoContentMutation(op)
	operation.DemoRestricted = true
	operation.Audited = true
	return operation
}

func (reg *Registry) allowanceActor(ctx context.Context, art imagesize.Request) (handlers.AllowanceActor, *Problem) {
	viewer, p := personalListViewer(ctx, art)
	if p != nil {
		return handlers.AllowanceActor{}, p
	}
	return handlers.AllowanceActor{
		UserID:          viewer.UserID,
		ActiveProfileID: viewer.ProfileID,
		VerifyProfile:   verifyHouseholdProfile(ctx),
		Viewer:          viewer,
	}, nil
}

// allowanceProblem renders a title-allowance failure for household routes.
func allowanceProblem(err error, item string) *Problem {
	return allowanceProblemFor(err, locationPathID, "path.collection_id", item)
}

// allowanceProblemFor renders a title-allowance failure. A refusal the service
// explains by code becomes a validation failure with that code at the request
// location it is about: the profile at profileLocation, the collection at
// collectionLocation, and the title at itemLocation (empty when the operation
// names none). Anything else is a serviceProblem.
func allowanceProblemFor(err error, profileLocation, collectionLocation, itemLocation string) *Problem {
	if apiErr, ok := errors.AsType[*handlers.APIError](err); ok && apiErr.Status == http.StatusUnprocessableEntity {
		location := ""
		code := apiErr.Code
		switch apiErr.Code {
		case codeNoMaturityLimits:
			location = profileLocation
		case codeCollectionNotLive:
			location = collectionLocation
		case "invalid_query":
			location = collectionLocation
			code = codeInvalid
		case codeNoLibraryAccess, codeNotATitle:
			location = itemLocation
		}
		if location != "" {
			return validationProblem(location, code, apiErr.Message)
		}
	}
	return serviceProblem(err)
}

func (reg *Registry) getTitleAllowanceCapability(ctx context.Context, _ *CapabilityInput) (*TitleAllowanceCapabilityOutput, error) {
	state := StateUnsupported
	serverCollections := false
	if reg.deps.TitleAllowances != nil {
		if claims := claimsFrom(ctx); claims != nil && reg.deps.TitleAllowances.Supported(ctx, claims.UserID) {
			state = StateAvailable
			serverCollections = reg.deps.TitleAllowances.ServerCollectionsSupported(ctx, claims.UserID)
		}
	}
	return &TitleAllowanceCapabilityOutput{
		CacheControl: cacheControlPrivateNoCache,
		Body: TitleAllowanceCapability{
			Capability:         Capability{State: state},
			ServerCollections:  serverCollections,
			BatchAllowedTitles: state == StateAvailable,
		},
	}, nil
}

// listAllowedTitles pages the target profile's own allowances by keyset
// (created_at, content_id), newest first; a limit+1 probe decides has_more.
// The cursor is bound to the account, the acting and target profiles, and
// the viewer policy that filters the cards.
func (reg *Registry) listAllowedTitles(ctx context.Context, cursors *Cursors, in *AllowedTitlesInput) (*AllowedTitleCollectionOutput, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, in.Artwork())
	if p != nil {
		return nil, p
	}
	scope := CursorScope{
		OperationID: opListAllowedTitles,
		Security:    strconv.Itoa(actor.UserID) + "/" + actor.ActiveProfileID + "/" + string(in.ProfileID) + "/" + viewerScopeDigest(ctx),
		Sort:        "-created_at,-item_id",
		Tiebreaker:  tiebreakerItemID,
	}
	after, p := decodeListKey(cursors, scope, in.Cursor)
	if p != nil {
		return nil, p
	}
	entries, cards, err := reg.deps.TitleAllowances.ListAllowedTitles(ctx, actor, string(in.ProfileID), after, in.Limit+1)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items, next, p := personalListPage(cursors, scope, in.Limit, entries, cards, reg.ratingSelection(ctx), func(e userstore.TitleAllowance) userstore.ListKey {
		return userstore.ListKey{AddedAt: e.CreatedAt, MediaItemID: e.ContentID}
	})
	if p != nil {
		return nil, p
	}
	reg.attachCustomOverlaysFromContext(ctx, catalogItemPtrs(items)...)
	return &AllowedTitleCollectionOutput{Body: AllowedTitleCollection{Collection: Paginated(items, next)}}, nil
}

func (reg *Registry) setTitleAllowance(ctx context.Context, in *AllowedTitleInput, allowed bool) (*struct{}, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	if err := reg.deps.TitleAllowances.SetTitleAllowance(ctx, actor, string(in.ProfileID), string(in.ItemID), allowed); err != nil {
		return nil, allowanceProblem(err, "path.item_id")
	}
	return nil, nil
}

func (reg *Registry) patchAllowedTitles(ctx context.Context, in *PatchAllowedTitlesInput) (*struct{}, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	addIDs, removeIDs, valErr := validateAllowedTitlesDelta(in.Body.Add, in.Body.Remove, handlers.MaxAllowedTitlesBatchItems)
	if valErr != nil {
		return nil, valErr
	}
	if err := reg.deps.TitleAllowances.PatchTitleAllowances(ctx, actor, string(in.ProfileID), addIDs, removeIDs); err != nil {
		return nil, allowanceProblem(err, "body.add")
	}
	return nil, nil
}

const (
	allowBatchErrProvideOne = "Provide at least one item in add or remove."
	allowBatchErrEmptyID    = "Item ID must not be empty."
	allowBatchErrDupAdd     = "Duplicate item ID in add."
	allowBatchErrDupRemove  = "Duplicate item ID in remove."
	allowBatchErrOverlap    = "Item ID cannot appear in both add and remove."
)

func validateAllowedTitlesDelta(add, remove []ID, maxTotal int) ([]string, []string, *Problem) {
	total := len(add) + len(remove)
	if total == 0 {
		return nil, nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody, Code: codeInvalid, Detail: allowBatchErrProvideOne})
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
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: allowBatchErrEmptyID})
			continue
		}
		if _, dup := addSet[id]; dup {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: allowBatchErrDupAdd})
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
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: allowBatchErrEmptyID})
			continue
		}
		if _, dup := removeSet[id]; dup {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: allowBatchErrDupRemove})
			continue
		}
		if _, overlap := addSet[id]; overlap {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: allowBatchErrOverlap})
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

func (reg *Registry) listTitleAllowanceProfiles(ctx context.Context, in *TitleAllowanceStatesInput) (*TitleAllowanceProfileCollectionOutput, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	states, err := reg.deps.TitleAllowances.TitleAllowanceStates(ctx, actor, string(in.ItemID))
	if err != nil {
		return nil, allowanceProblem(err, locationPathID)
	}
	return titleAllowanceProfilesOutput(states), nil
}

// titleAllowanceProfilesOutput maps the profiles' standings for a title.
func titleAllowanceProfilesOutput(states []handlers.ProfileAllowanceState) *TitleAllowanceProfileCollectionOutput {
	out := make([]TitleAllowanceProfile, 0, len(states))
	for _, s := range states {
		out = append(out, TitleAllowanceProfile{
			ProfileID:        ID(s.Profile.ID),
			Name:             s.Profile.Name,
			MaxContentRating: s.Profile.MaxContentRating,
			MaxAdvisoryAge:   advisoryAgeOf(s.Profile.MaxAdvisoryAge),
			State:            s.State,
		})
	}
	return &TitleAllowanceProfileCollectionOutput{Body: TitleAllowanceProfileCollection{Collection: NewCollection(out)}}
}

func (reg *Registry) listAllowedCollections(ctx context.Context, in *AllowedCollectionsInput) (*AllowedCollectionCollectionOutput, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	rows, err := reg.deps.TitleAllowances.ListAllowedCollections(ctx, actor, string(in.ProfileID))
	if err != nil {
		return nil, serviceProblem(err)
	}
	return allowedCollectionsOutput(rows)
}

// allowedCollectionsOutput maps a profile's collection allowances.
func allowedCollectionsOutput(rows []userstore.CollectionAllowance) (*AllowedCollectionCollectionOutput, error) {
	out := make([]AllowedCollection, 0, len(rows))
	for _, row := range rows {
		allowedAt, p := storeInstant(row.CreatedAt)
		if p != nil {
			return nil, p
		}
		out = append(out, AllowedCollection{
			CollectionID: ID(row.CollectionID), Name: row.Name, ItemCount: row.ItemCount, Live: row.Live, AllowedAt: allowedAt,
		})
	}
	return &AllowedCollectionCollectionOutput{Body: AllowedCollectionCollection{Collection: NewCollection(out)}}, nil
}

func (reg *Registry) setCollectionAllowance(ctx context.Context, in *AllowedCollectionInput, allowed bool) (*struct{}, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	if err := reg.deps.TitleAllowances.SetCollectionAllowance(ctx, actor, string(in.ProfileID), string(in.CollectionID), allowed); err != nil {
		return nil, allowanceProblem(err, "")
	}
	return nil, nil
}

func (reg *Registry) listAllowedServerCollections(ctx context.Context, in *AllowedCollectionsInput) (*AllowedCollectionCollectionOutput, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	rows, err := reg.deps.TitleAllowances.ListAllowedServerCollections(ctx, actor, string(in.ProfileID))
	if err != nil {
		return nil, serviceProblem(err)
	}
	return allowedCollectionsOutput(rows)
}

func (reg *Registry) setServerCollectionAllowance(ctx context.Context, in *AllowedServerCollectionInput, allowed bool) (*struct{}, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	if err := reg.deps.TitleAllowances.SetServerCollectionAllowance(ctx, actor, string(in.ProfileID), string(in.CollectionID), allowed); err != nil {
		return nil, allowanceProblem(err, "")
	}
	return nil, nil
}

func (reg *Registry) allowCollectionTitles(ctx context.Context, in *AllowCollectionTitlesInput) (*AllowCollectionTitlesOutput, error) {
	if reg.deps.TitleAllowances == nil {
		return nil, unavailable("title allowances")
	}
	actor, p := reg.allowanceActor(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	added, err := reg.deps.TitleAllowances.AllowCollectionTitles(ctx, actor, string(in.ProfileID), string(in.Body.CollectionID))
	if err != nil {
		return nil, allowanceProblemFor(err, locationPathID, "body.collection_id", "")
	}
	return &AllowCollectionTitlesOutput{Body: AllowCollectionTitlesResult{Added: added}}, nil
}
