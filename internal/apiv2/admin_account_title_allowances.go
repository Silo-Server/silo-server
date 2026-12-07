package apiv2

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The administrator's management of one account's title allowances: the
// movies, series and collections a limited profile is allowed above its
// rating or advisory-age limit, with the same bodies, answers and rules as
// the household operations (listAllowedTitles and the rest), addressed by
// account and profile. The household-manager check and its PIN do not apply;
// the acting-admin check and, on writes, the Owner rules replace them.
// Whether a title can be allowed is judged by the account's libraries and
// the profile's own access, never by the administrator's library access.

// AdminAllowedTitlesInput names a profile of an account and the artwork the
// cards use.
type AdminAllowedTitlesInput struct {
	ArtworkQuery
	LimitParam
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-kid"`
	Cursor    string `query:"cursor" doc:"Opaque cursor from page.next_cursor" example:"eyJvIjo1MH0"`
}

// AdminAllowedTitleInput names a profile of an account and a movie or series.
type AdminAllowedTitleInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-kid"`
	ItemID    ID     `path:"item_id" doc:"Catalog item identifier of a movie or series" example:"movie:heat-1995"`
}

// AdminAllowedCollectionInput names a profile of an account and a personal
// collection.
type AdminAllowedCollectionInput struct {
	ID           ID     `path:"id" doc:"The account" example:"7"`
	ProfileID    string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-kid"`
	CollectionID ID     `path:"collection_id" doc:"Personal collection identifier" example:"0b9b5c1e-5d0e-4c55-8f5c-2a1d2f3e4b5c"`
}

// AdminAllowedServerCollectionInput names a profile of an account and a server
// collection.
type AdminAllowedServerCollectionInput struct {
	ID           ID     `path:"id" doc:"The account" example:"7"`
	ProfileID    string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-kid"`
	CollectionID ID     `path:"collection_id" doc:"Server collection identifier" example:"0b9b5c1e-5d0e-4c55-8f5c-2a1d2f3e4b5c"`
}

// AdminAllowCollectionTitlesInput is the
// allowAdminUserProfileCollectionTitles request.
type AdminAllowCollectionTitlesInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-kid"`
	Body      AllowCollectionTitlesInputBody
}

// AdminTitleAllowanceStatesInput names an account and a movie or series.
type AdminTitleAllowanceStatesInput struct {
	ID     ID `path:"id" doc:"The account" example:"7"`
	ItemID ID `path:"item_id" doc:"Catalog item identifier of a movie or series" example:"movie:heat-1995"`
}

const (
	opListAdminUserProfileAllowedTitles = "listAdminUserProfileAllowedTitles"
	adminAllowedTitlesPath              = adminProfilePath + "/allowed-titles"
	adminAllowedCollectionsPath         = adminProfilePath + "/allowed-collections"
	adminAllowedServerCollectionsPath   = adminProfilePath + "/allowed-server-collections"
	adminAllowanceOwnerRule             = " Only the server Owner may change the Owner's or another admin account's profiles (403 permission_denied otherwise)."
)

func registerAdminTitleAllowances(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)

	list := adminAccountOperation(http.MethodGet, adminAllowedTitlesPath, opListAdminUserProfileAllowedTitles, false)
	list.Summary = "List the titles allowed for one profile above its limits."
	list.Description = "The profile's own title allowances as catalog cards, newest first, paged by cursor, as listAllowedTitles answers them for the household. Titles allowed only through a collection are not listed, and the cards are what the profile itself sees, so a title it cannot reach is omitted and a page can hold fewer cards than its limit. 404 not_found when the profile does not belong to the account."
	Register(reg, list, func(ctx context.Context, in *AdminAllowedTitlesInput) (*AllowedTitleCollectionOutput, error) {
		return reg.listAdminAllowedTitles(ctx, cursors, in)
	})

	allow := adminAccountOperation(http.MethodPut, adminAllowedTitlesPath+"/{item_id}", "allowAdminUserProfileTitle", false)
	allow.Summary = "Allow one profile a movie or series above its limits."
	allow.Description = "As allowTitle does for the household: a series allowance covers its seasons and episodes, the profile must have a limit (422 no_maturity_limits) and reach the title's library (422 no_library_access), and episodes and seasons are refused with 422. A title outside the account's libraries is 404 not_found, as it is for the household manager; the administrator's own library access does not count. Allowing an allowed title succeeds and changes nothing. 404 not_found when the profile does not belong to the account." + adminAllowanceOwnerRule
	registerAdminAllowanceWrite(reg, allow, "path.item_id", adminAllowedTitleTarget, func(ctx context.Context, svc TitleAllowanceService, actor handlers.AllowanceActor, profileID string, in *AdminAllowedTitleInput) error {
		return svc.SetTitleAllowance(ctx, actor, profileID, string(in.ItemID), true)
	})

	disallow := adminAccountOperation(http.MethodDelete, adminAllowedTitlesPath+"/{item_id}", "disallowAdminUserProfileTitle", false)
	disallow.Summary = "Remove one profile's allowance for a title."
	disallow.Description = "As disallowTitle does for the household: an absent allowance succeeds and changes nothing, and a title an allowed collection holds stays allowed. 404 not_found when the profile does not belong to the account." + adminAllowanceOwnerRule
	registerAdminAllowanceWrite(reg, disallow, "path.item_id", adminAllowedTitleTarget, func(ctx context.Context, svc TitleAllowanceService, actor handlers.AllowanceActor, profileID string, in *AdminAllowedTitleInput) error {
		return svc.SetTitleAllowance(ctx, actor, profileID, string(in.ItemID), false)
	})

	copyOp := adminAccountOperation(http.MethodPost, adminAllowedTitlesPath+"/copy-collection", "allowAdminUserProfileCollectionTitles", false)
	copyOp.Summary = "Allow one profile every title a personal collection holds now."
	copyOp.Description = "As allowCollectionTitles does for the household, with the same limits, except that the collection may be any personal collection on the account: its titles are those its owner can see (for a smart collection, what its query matches for its owner), and only those in libraries the profile can reach are allowed. Titles added later are not allowed. Not retryable: after an uncertain response read listAdminUserProfileAllowedTitles before copying again. 404 not_found when the profile or the collection does not belong to the account." + adminAllowanceOwnerRule
	Register(reg, copyOp, func(ctx context.Context, in *AdminAllowCollectionTitlesInput) (*AllowCollectionTitlesOutput, error) {
		actor, t, p := reg.adminAllowanceActor(ctx, in.ID, in.ProfileID, true, imagesize.Request{})
		if p != nil {
			return nil, p
		}
		added, err := reg.deps.TitleAllowances.AllowCollectionTitles(ctx, actor, t.ProfileID, string(in.Body.CollectionID))
		if err != nil {
			return nil, allowanceProblemFor(err, "path.profile_id", "body.collection_id", "")
		}
		return &AllowCollectionTitlesOutput{Body: AllowCollectionTitlesResult{Added: added}}, nil
	})

	listCollections := adminAccountOperation(http.MethodGet, adminAllowedCollectionsPath, "listAdminUserProfileAllowedCollections", false)
	listCollections.Summary = "List the personal collections allowed for one profile."
	listCollections.Description = "Newest first, as listAllowedCollections answers them for the household. 404 not_found when the profile does not belong to the account."
	Register(reg, listCollections, func(ctx context.Context, in *AdminProfileInput) (*AllowedCollectionCollectionOutput, error) {
		actor, t, p := reg.adminAllowanceActor(ctx, in.ID, in.ProfileID, false, imagesize.Request{})
		if p != nil {
			return nil, p
		}
		rows, err := reg.deps.TitleAllowances.ListAllowedCollections(ctx, actor, t.ProfileID)
		if err != nil {
			return nil, serviceProblem(err)
		}
		return allowedCollectionsOutput(rows)
	})

	allowCollection := adminAccountOperation(http.MethodPut, adminAllowedCollectionsPath+"/{collection_id}", "allowAdminUserProfileCollection", false)
	allowCollection.Summary = "Allow one profile every title in a personal collection, including titles added later."
	allowCollection.Description = "As allowCollection does for the household: only a manual collection the account's primary profile created can be allowed (422 collection_not_live); copy other collections' titles with allowAdminUserProfileCollectionTitles. The same limits on allowed titles apply. 404 not_found when the profile or the collection does not belong to the account." + adminAllowanceOwnerRule
	registerAdminAllowanceWrite(reg, allowCollection, "", adminAllowedCollectionTarget, func(ctx context.Context, svc TitleAllowanceService, actor handlers.AllowanceActor, profileID string, in *AdminAllowedCollectionInput) error {
		return svc.SetCollectionAllowance(ctx, actor, profileID, string(in.CollectionID), true)
	})

	disallowCollection := adminAccountOperation(http.MethodDelete, adminAllowedCollectionsPath+"/{collection_id}", "disallowAdminUserProfileCollection", false)
	disallowCollection.Summary = "Stop allowing one profile a personal collection."
	disallowCollection.Description = "As disallowCollection does for the household: an absent allowance succeeds and changes nothing. 404 not_found when the profile does not belong to the account." + adminAllowanceOwnerRule
	registerAdminAllowanceWrite(reg, disallowCollection, "", adminAllowedCollectionTarget, func(ctx context.Context, svc TitleAllowanceService, actor handlers.AllowanceActor, profileID string, in *AdminAllowedCollectionInput) error {
		return svc.SetCollectionAllowance(ctx, actor, profileID, string(in.CollectionID), false)
	})

	listServerCollections := adminAccountOperation(http.MethodGet, adminAllowedServerCollectionsPath, "listAdminUserProfileAllowedServerCollections", false)
	listServerCollections.Summary = "List the server collections allowed for one profile."
	listServerCollections.Description = "Newest first, as listAllowedServerCollections answers them for the household. 404 not_found when the profile does not belong to the account."
	Register(reg, listServerCollections, func(ctx context.Context, in *AdminProfileInput) (*AllowedCollectionCollectionOutput, error) {
		actor, t, p := reg.adminAllowanceActor(ctx, in.ID, in.ProfileID, false, imagesize.Request{})
		if p != nil {
			return nil, p
		}
		rows, err := reg.deps.TitleAllowances.ListAllowedServerCollections(ctx, actor, t.ProfileID)
		if err != nil {
			return nil, serviceProblem(err)
		}
		return allowedCollectionsOutput(rows)
	})

	allowServerCollection := adminAccountOperation(http.MethodPut, adminAllowedServerCollectionsPath+"/{collection_id}", "allowAdminUserProfileServerCollection", false)
	allowServerCollection.Summary = "Allow one profile every movie and series in a visible server collection within its permitted libraries, including later updates."
	allowServerCollection.Description = "As allowServerCollection does for the household: the collection must be visible and accessible to the account (the administrator's own library access does not count), library restrictions still apply ahead of allowances, and the profile must have a limit (422 no_maturity_limits). Manual, synced, and smart server collections are all allowed live. The same limits on allowed titles apply. 404 not_found when the profile does not belong to the account or the collection is missing, hidden, or outside the account's libraries." + adminAllowanceOwnerRule
	registerAdminAllowanceWrite(reg, allowServerCollection, "", adminAllowedServerCollectionTarget, func(ctx context.Context, svc TitleAllowanceService, actor handlers.AllowanceActor, profileID string, in *AdminAllowedServerCollectionInput) error {
		return svc.SetServerCollectionAllowance(ctx, actor, profileID, string(in.CollectionID), true)
	})

	disallowServerCollection := adminAccountOperation(http.MethodDelete, adminAllowedServerCollectionsPath+"/{collection_id}", "disallowAdminUserProfileServerCollection", false)
	disallowServerCollection.Summary = "Stop allowing one profile a server collection."
	disallowServerCollection.Description = "As disallowServerCollection does for the household: an absent allowance succeeds and changes nothing. 404 not_found when the profile does not belong to the account." + adminAllowanceOwnerRule
	registerAdminAllowanceWrite(reg, disallowServerCollection, "", adminAllowedServerCollectionTarget, func(ctx context.Context, svc TitleAllowanceService, actor handlers.AllowanceActor, profileID string, in *AdminAllowedServerCollectionInput) error {
		return svc.SetServerCollectionAllowance(ctx, actor, profileID, string(in.CollectionID), false)
	})

	states := adminAccountOperation(http.MethodGet, "/{id}/catalog/items/{item_id}/title-allowances", "listAdminUserTitleAllowanceProfiles", false)
	states.Summary = "For a movie or series, every profile on an account and its standing."
	states.Description = "As listTitleAllowanceProfiles answers it for the household manager, but for every profile on the account, the primary profile included: within its limits, allowed, allowed by a collection, above its limits and allowable, or without access to the title's library. A title outside the account's libraries is 404 not_found; the administrator's own library access does not count. 404 not_found when the account does not exist."
	Register(reg, states, func(ctx context.Context, in *AdminTitleAllowanceStatesInput) (*TitleAllowanceProfileCollectionOutput, error) {
		if reg.deps.TitleAllowances == nil {
			return nil, unavailable("title allowances")
		}
		view, p := reg.adminTargetAccount(ctx, in.ID, false)
		if p != nil {
			return nil, p
		}
		actor := handlers.AllowanceActor{UserID: view.User.ID, AccountAdmin: true}
		rows, err := reg.deps.TitleAllowances.TitleAllowanceStates(ctx, actor, string(in.ItemID))
		if err != nil {
			return nil, allowanceProblemFor(err, "", "", "path.item_id")
		}
		return titleAllowanceProfilesOutput(rows), nil
	})
}

func adminAllowedTitleTarget(in *AdminAllowedTitleInput) (ID, string) { return in.ID, in.ProfileID }

func adminAllowedCollectionTarget(in *AdminAllowedCollectionInput) (ID, string) {
	return in.ID, in.ProfileID
}

func adminAllowedServerCollectionTarget(in *AdminAllowedServerCollectionInput) (ID, string) {
	return in.ID, in.ProfileID
}

// registerAdminAllowanceWrite registers a bodiless 204 allowance write on the
// profile target names. Repeating it changes no row, so it is naturally
// idempotent.
func registerAdminAllowanceWrite[I any](reg *Registry, op Operation, itemLocation string, target func(*I) (ID, string), write func(ctx context.Context, svc TitleAllowanceService, actor handlers.AllowanceActor, profileID string, in *I) error) {
	op.DefaultStatus = http.StatusNoContent
	op.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, op, func(ctx context.Context, in *I) (*struct{}, error) {
		id, profileID := target(in)
		actor, t, p := reg.adminAllowanceActor(ctx, id, profileID, true, imagesize.Request{})
		if p != nil {
			return nil, p
		}
		if err := write(ctx, reg.deps.TitleAllowances, actor, t.ProfileID, in); err != nil {
			return nil, allowanceProblemFor(err, "path.profile_id", "path.collection_id", itemLocation)
		}
		return nil, nil
	})
}

// adminAllowanceActor resolves the addressed account and profile (the Owner
// rules on a write) and the administrator's allowance actor for them: the
// account named explicitly, no acting profile, and the profile's own content
// access, ignoring the libraries it hides, rendering the cards.
func (reg *Registry) adminAllowanceActor(ctx context.Context, rawID ID, profileID string, write bool, art imagesize.Request) (handlers.AllowanceActor, adminTarget, *Problem) {
	if reg.deps.TitleAllowances == nil {
		return handlers.AllowanceActor{}, adminTarget{}, unavailable("title allowances")
	}
	t, p := reg.adminProfileTarget(ctx, rawID, profileID, adminTargetOptions{Write: write, ContentAccessOnly: true})
	if p != nil {
		return handlers.AllowanceActor{}, adminTarget{}, p
	}
	return handlers.AllowanceActor{
		UserID:       t.UserID,
		AccountAdmin: true,
		Viewer: handlers.PersonalListViewer{
			UserID: t.UserID, ProfileID: t.ProfileID, Access: t.Filter(),
			ImageSize: art.Size, ImageWidths: art.Widths,
		},
	}, t, nil
}

// listAdminAllowedTitles pages the profile's own allowances as
// listAllowedTitles does. The cursor is bound to the account, the profile
// and the profile's access policy, which filters the cards.
func (reg *Registry) listAdminAllowedTitles(ctx context.Context, cursors *Cursors, in *AdminAllowedTitlesInput) (*AllowedTitleCollectionOutput, error) {
	actor, t, p := reg.adminAllowanceActor(ctx, in.ID, in.ProfileID, false, in.Artwork())
	if p != nil {
		return nil, p
	}
	scope := CursorScope{
		OperationID: opListAdminUserProfileAllowedTitles,
		Security:    strconv.Itoa(t.UserID) + "/" + t.ProfileID + "/" + scopeDigest(t.Scope),
		Sort:        "-created_at,-item_id",
		Tiebreaker:  tiebreakerItemID,
	}
	after, p := decodeListKey(cursors, scope, in.Cursor)
	if p != nil {
		return nil, p
	}
	entries, cards, err := reg.deps.TitleAllowances.ListAllowedTitles(ctx, actor, t.ProfileID, after, in.Limit+1)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items, next, p := personalListPage(cursors, scope, in.Limit, entries, cards, reg.ratingSelection(ctx), func(e userstore.TitleAllowance) userstore.ListKey {
		return userstore.ListKey{AddedAt: e.CreatedAt, MediaItemID: e.ContentID}
	})
	if p != nil {
		return nil, p
	}
	return &AllowedTitleCollectionOutput{Body: AllowedTitleCollection{Collection: Paginated(items, next)}}, nil
}
