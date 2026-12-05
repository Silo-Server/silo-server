package apiv2

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
)

// The administrator's view of the catalog and the libraries as one profile
// of another account sees them: the queries, documents and cards the catalog
// operations answer for the acting profile, resolved under the addressed
// profile's own access (its libraries, maturity limits and metadata
// language) and carrying that profile's watch state, marks and rating. The
// administrator's own access and state never enter the answer. Every
// operation here is a read.

const (
	opListAdminUserProfileCatalogItems  = "listAdminUserProfileCatalogItems"
	opQueryAdminUserProfileCatalogItems = "queryAdminUserProfileCatalogItems"
	adminProfileCatalogPath             = adminProfilePath + "/catalog"
)

// AdminProfileCatalogBrowseInput is the listAdminUserProfileCatalogItems
// request: the listCatalogItems query for one profile of an account.
type AdminProfileCatalogBrowseInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	CatalogBrowseInput
}

// AdminProfileCatalogQueryInput is the queryAdminUserProfileCatalogItems
// request: the queryCatalogItems body for one profile of an account.
type AdminProfileCatalogQueryInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	ArtworkQuery
	Body CatalogQuery
}

// AdminProfileCatalogFiltersInput is the getAdminUserProfileCatalogFilters
// request: the getCatalogFilters query for one profile of an account.
type AdminProfileCatalogFiltersInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	CatalogFiltersInput
}

// AdminProfileCatalogItemInput is the getAdminUserProfileCatalogItem
// request: the getCatalogItem read for one profile of an account.
type AdminProfileCatalogItemInput struct {
	ID        ID     `path:"id" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	ItemID    string `path:"item_id" doc:"Content id" example:"movie:heat-1995"`
	ArtworkQuery
	LibraryID ID `query:"library_id" doc:"The library the item is being viewed in; picks its presentation when the item is in several"`
	FileID    ID `query:"file_id" doc:"The version the profile selected; affects the effective playback answer"`
}

// AdminProfileLibrariesInput is the listAdminUserProfileLibraries request.
type AdminProfileLibrariesInput struct {
	ID            ID     `path:"id" doc:"The account" example:"7"`
	ProfileID     string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	IncludeHidden bool   `query:"include_hidden" doc:"Also list the libraries the profile hid from its own browsing (ui.disabled_library_ids), marked hidden_by_profile. Default false lists only the libraries the profile browses" example:"false"`
}

// AdminProfileLibrary is one library a profile sees: the listUserLibraries
// row, and whether the profile hid it from its own browsing.
type AdminProfileLibrary struct {
	UserLibrary
	HiddenByProfile bool `json:"hidden_by_profile" doc:"The profile hid this library from its own browsing (ui.disabled_library_ids); it still has access to it. Only true with include_hidden=true" example:"false"`
}

// AdminProfileLibraryListOutput is the listAdminUserProfileLibraries response.
type AdminProfileLibraryListOutput struct {
	Body Collection[AdminProfileLibrary]
}

// AdminProfileLibraryService is the slice of *handlers.LibraryHandler the
// profile library list uses; reached through Dependencies.UserLibraries.
type AdminProfileLibraryService interface {
	ListProfileLibraries(ctx context.Context, scope access.Scope, includeHidden bool) ([]handlers.UserLibraryView, error)
}

// adminProfileCatalogAccess is how the catalog reads resolve the addressed
// profile: what it may access, including the libraries it only hides from
// its own browsing. A hidden library is a browsing preference, not an access
// limit, and the administrator reads the catalog to decide what to give the
// profile (allowances, collections).
var adminProfileCatalogAccess = adminTargetOptions{ContentAccessOnly: true}

const adminProfileCatalogReadNote = " Answers as the profile would get it, under its own access: its libraries (including any it only hides from its own browsing), maturity limits, playback ceiling and metadata language, with its own watch state, favorites, watchlist and rating. The administrator's access and state never apply. Reading changes nothing for the profile: unlike the profile's own reads, it does not first move watchlisted titles the library has since gained onto the profile's watchlist, so in_watchlist reports the watchlist as stored. 404 not_found when the account does not exist or the profile does not belong to it. A read: open to every acting administrator, no Owner rule applies."

// adminProfileCatalogSourceNote adds what the reads that take source say
// about it.
const adminProfileCatalogSourceNote = " source=watchlist lists the watchlist as stored. source=section is refused with 422: a section row is built from the acting profile's own page."

func registerAdminProfileCatalog(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)

	list := adminAccountOperation(http.MethodGet, adminProfileCatalogPath, opListAdminUserProfileCatalogItems, false)
	list.Summary = "Page the catalog as one profile of an account sees it."
	list.Description = "Takes every listCatalogItems query parameter (q, type, library_id, sort, cursor, groups, ...) and answers the listCatalogItems page." + adminProfileCatalogReadNote + adminProfileCatalogSourceNote +
		" Cursors are bound to the account, the profile and its access policy: a cursor from another profile, from the acting administrator's own catalog, or minted before the profile's access changed is 400 invalid_cursor."
	list.Errors = append(list.Errors, http.StatusNotImplemented)
	Register(reg, list, func(ctx context.Context, in *AdminProfileCatalogBrowseInput) (*CatalogBrowseOutput, error) {
		svc, p := reg.catalogBrowse()
		if p != nil {
			return nil, p
		}
		if p := adminCatalogPageProblem(cursors, in.Source); p != nil {
			return nil, p
		}
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminProfileCatalogAccess)
		if p != nil {
			return nil, p
		}
		browse := in.CatalogBrowseInput
		browse.operationID = opListAdminUserProfileCatalogItems
		return reg.adminBrowseCatalog(ctx, cursors, svc, t, &browse)
	})

	query := adminAccountOperation(http.MethodPost, adminProfileCatalogPath+"/query", opQueryAdminUserProfileCatalogItems, false)
	query.Summary = "Page the catalog by a JSON rule-group query as one profile of an account sees it."
	query.Description = "Takes the queryCatalogItems body and answers its page." + adminProfileCatalogReadNote + adminProfileCatalogSourceNote +
		" Cursors are bound as on listAdminUserProfileCatalogItems. Changes nothing, so a retry is safe."
	query.DefaultStatus = http.StatusOK
	// A read sent as POST for its body, as queryCatalogItems is: nothing to
	// refuse in demo mode, and a repeat answers the same page.
	query.DemoRestricted = false
	query.RetrySafety = RetrySafetyNaturalIdempotent
	query.Errors = append(query.Errors, http.StatusNotImplemented)
	Register(reg, query, func(ctx context.Context, in *AdminProfileCatalogQueryInput) (*CatalogBrowseOutput, error) {
		svc, p := reg.catalogBrowse()
		if p != nil {
			return nil, p
		}
		browse, p := (&CatalogQueryInput{ArtworkQuery: in.ArtworkQuery, Body: in.Body}).browseInput(opQueryAdminUserProfileCatalogItems)
		if p != nil {
			return nil, p
		}
		if p := adminCatalogPageProblem(cursors, browse.Source); p != nil {
			return withQueryBodyLocations(nil, p)
		}
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminProfileCatalogAccess)
		if p != nil {
			return nil, p
		}
		return withQueryBodyLocations(reg.adminBrowseCatalog(ctx, cursors, svc, t, browse))
	})

	filters := adminAccountOperation(http.MethodGet, adminProfileCatalogPath+"/filters", "getAdminUserProfileCatalogFilters", false)
	filters.Summary = "The facet values one profile of an account has in a scope."
	filters.Description = "Takes the getCatalogFilters query and answers its facet document, counting only titles the profile may see." + adminProfileCatalogReadNote + adminProfileCatalogSourceNote
	Register(reg, filters, func(ctx context.Context, in *AdminProfileCatalogFiltersInput) (*CatalogFiltersOutput, error) {
		svc, p := reg.catalogBrowse()
		if p != nil {
			return nil, p
		}
		if p := adminCatalogSourceProblem(in.Source); p != nil {
			return nil, p
		}
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminProfileCatalogAccess)
		if p != nil {
			return nil, p
		}
		viewer, p := reg.adminCatalogViewer(ctx, t, imagesize.Request{}, "", "")
		if p != nil {
			return nil, p
		}
		return catalogFilters(ctx, svc, viewer, &in.CatalogFiltersInput)
	})

	item := adminAccountOperation(http.MethodGet, adminProfileCatalogPath+"/items/{item_id}", "getAdminUserProfileCatalogItem", false)
	item.Summary = "The detail page of one item as one profile of an account sees it."
	item.Description = "Answers the getCatalogItem document for the profile; 404 not_found also when the item does not exist or the profile may not see it. The effective playback members resolve the profile's own preferences, not a device's. File paths and names, and the ratings a curator sees, follow the account's own metadata curation permission; an administrator account's role does not count, so paths an administrator's own profile sees by role are left out." + adminProfileCatalogReadNote
	Register(reg, item, func(ctx context.Context, in *AdminProfileCatalogItemInput) (*CatalogItemDetailOutput, error) {
		svc, p := reg.catalogItems()
		if p != nil {
			return nil, p
		}
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminProfileCatalogAccess)
		if p != nil {
			return nil, p
		}
		viewer, p := reg.adminCatalogViewer(ctx, t, in.Artwork(), in.LibraryID, in.FileID)
		if p != nil {
			return nil, p
		}
		return reg.catalogItemDetail(ctx, svc, viewer, in.ItemID)
	})

	registerAdminProfileLibraries(reg)
}

func registerAdminProfileLibraries(reg *Registry) {
	libraries := adminAccountOperation(http.MethodGet, adminProfilePath+"/libraries", "listAdminUserProfileLibraries", false)
	libraries.Summary = "List the libraries one profile of an account sees."
	libraries.Description = "The listUserLibraries rows of the libraries the profile browses, resolved by the server from the account's access group and overrides, the profile's own library limit, and the libraries the profile hid (ui.disabled_library_ids), so a client never combines those itself. Unlike listUserLibraries, hidden libraries are left out for an unrestricted profile too. include_hidden=true lists them as well, marked hidden_by_profile. 404 not_found when the account does not exist or the profile does not belong to it. 503 dependency_unavailable when the profile's settings cannot be read, since its hidden libraries come from them. A read: open to every acting administrator, no Owner rule applies."
	Register(reg, libraries, func(ctx context.Context, in *AdminProfileLibrariesInput) (*AdminProfileLibraryListOutput, error) {
		svc, ok := reg.deps.UserLibraries.(AdminProfileLibraryService)
		if !ok {
			return nil, unavailable("user libraries")
		}
		// Resolved with the hidden libraries applied: a restricted scope then
		// names them in HiddenLibraryIDs and an unrestricted one in
		// DisabledLibraryIDs, which ContentAccessOnly would leave empty.
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminTargetOptions{})
		if p != nil {
			return nil, p
		}
		if t.Scope.PreferencesDegraded {
			// The hidden libraries come from the profile's settings; a
			// failed read would list them all as browsed and none as hidden.
			return nil, NewProblem(TypeDependencyUnavailable, "The profile's settings could not be read.").WithRetryAfter(1)
		}
		views, err := svc.ListProfileLibraries(ctx, t.Scope, in.IncludeHidden)
		if err != nil {
			return nil, serviceProblem(err)
		}
		items := make([]AdminProfileLibrary, 0, len(views))
		for _, view := range views {
			items = append(items, AdminProfileLibrary{UserLibrary: userLibraryOf(view), HiddenByProfile: view.HiddenByProfile})
		}
		return &AdminProfileLibraryListOutput{Body: NewCollection(items)}, nil
	})

	registerAdminProfileLibraryCollections(reg)
}

// adminBrowseCatalog pages the catalog as the target profile sees it, with
// cursors bound to that profile (adminCatalogCursorSecurity). The caller has
// checked adminCatalogPageProblem.
func (reg *Registry) adminBrowseCatalog(ctx context.Context, cursors *Cursors, svc CatalogBrowseService, t adminTarget, in *CatalogBrowseInput) (*CatalogBrowseOutput, error) {
	viewer, p := reg.adminCatalogViewer(ctx, t, in.Artwork(), "", "")
	if p != nil {
		return nil, p
	}
	return reg.browseCatalog(ctx, cursors, svc, viewer, adminCatalogCursorSecurity(t), in)
}

// adminCatalogViewer is itemViewer for the target profile: its own filter
// and account, so the handlers read its state rather than the caller's.
func (reg *Registry) adminCatalogViewer(ctx context.Context, t adminTarget, art imagesize.Request, libraryID, fileID ID) (handlers.ItemViewer, *Problem) {
	opts, p := reg.itemAccessOptions(ctx, libraryID, fileID)
	if p != nil {
		return handlers.ItemViewer{}, p
	}
	filter := t.Filter()
	filter.PresentationLibraryID = opts.PresentationLibraryID
	filter.ScopeFilesToLibrary = opts.ScopeFilesToLibrary
	filter.SeriesLibraryCoversEpisodes = opts.SeriesLibraryCoversEpisodes
	filter.SelectedFileID = opts.SelectedFileID
	filter.ImageSize = art.Size
	filter.ImageWidths = art.Widths
	// A read never promotes the profile's watchlist title entries: that is a
	// write the profile's own reads make, and under the administrator's
	// content-only access it could move titles from libraries the profile
	// hid.
	return handlers.ItemViewer{
		Access:                  filter,
		ProfileID:               t.ProfileID,
		UserID:                  t.UserID,
		IncludeCardAvailability: t.Scope.CardAvailability,
		SkipWatchlistPromotion:  true,
	}, nil
}

// adminCatalogCursorSecurity binds an admin catalog cursor to the target
// account, profile and the profile's access policy, labeled apart from the
// binding the same account and profile get on their own catalog.
func adminCatalogCursorSecurity(t adminTarget) string {
	return "admin:" + strconv.Itoa(t.UserID) + "/" + t.ProfileID + "/" + scopeDigest(t.Scope)
}

// adminCatalogPageProblem refuses a catalog page before the target is
// resolved: 503 without a pagination signing secret (every page carries a
// window cursor), then source=section.
func adminCatalogPageProblem(cursors *Cursors, source string) *Problem {
	if p := cursors.Unconfigured(); p != nil {
		return p
	}
	return adminCatalogSourceProblem(source)
}

// adminCatalogSourceProblem refuses source=section: the catalog builds a
// section's rows from the acting profile's own page layout and state, which
// a read for another profile cannot stand in for. queryAdminUserProfileCatalogItems
// reports it on body.source (withQueryBodyLocations).
func adminCatalogSourceProblem(source string) *Problem {
	if source != string(catalogpkg.CatalogSourceSection) {
		return nil
	}
	return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
		WithErrors(ProblemError{Location: "query.source", Code: codeInvalid, Detail: "source=section is not available when reading the catalog as another profile"})
}
