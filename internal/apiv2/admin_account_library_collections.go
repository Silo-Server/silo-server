package apiv2

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// The administrator's page of one library's server collections as one
// profile of another account may see them, to pick a collection to pin on
// the profile's home. listAdminUserProfileServerCollections answers at most
// twenty per library; this pages them all.

const opListAdminUserProfileLibraryCollections = "listAdminUserProfileLibraryCollections"

// AdminProfileLibraryCollectionsInput is the
// listAdminUserProfileLibraryCollections request.
type AdminProfileLibraryCollectionsInput struct {
	AdminProfileInput
	LibraryID     ID   `path:"library_id" doc:"A library the profile may access" example:"3"`
	IncludeHidden bool `query:"include_hidden" doc:"Also list the collections an administrator hid from the collection lists (visibility hidden). Default false lists only visible ones; each row's visibility tells them apart" example:"false"`
	LimitParam
	Cursor string `query:"cursor" doc:"next_cursor from the previous page"`
}

// AdminProfileLibraryCollectionListOutput is the
// listAdminUserProfileLibraryCollections response: getLibraryCollections'
// curated collection rows, paged.
type AdminProfileLibraryCollectionListOutput struct {
	Body Collection[CuratedCollection]
}

// AdminLibraryCollectionPager is the slice of *handlers.LibraryCollectionHandler
// the library collection page uses, reached through
// Dependencies.LibraryCollections.
type AdminLibraryCollectionPager interface {
	PageLibraryServerCollections(ctx context.Context, q handlers.LibraryServerCollectionsQuery) (handlers.LibraryServerCollectionsPage, error)
}

func registerAdminProfileLibraryCollections(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	op := adminAccountOperation(http.MethodGet, adminProfilePath+"/libraries/{library_id}/collections", opListAdminUserProfileLibraryCollections, false)
	op.Summary = "Page the server collections of one library as one profile of an account sees them."
	op.Description = "Every server collection of the library the profile may see, with getLibraryCollections' collection rows, featured first, then in the library's order, then by title. Resolved under the profile's content access: its libraries (including any it only hides from its own browsing, as listAdminUserProfileServerCollections resolves them and as a pinned collection row is checked) and its maturity limits. A collection whose titles the profile can see none of is left out, and item_count and collages are the profile's, as on its own Collections tab. include_hidden=true also lists collections hidden from the collection lists, marked by visibility. 404 not_found when the account does not exist, the profile does not belong to it, or the library is missing, disabled or outside the profile's access. Cursors are bound to the account, the profile and its access policy: one from another profile, or minted before the profile's access changed, is 400 invalid_cursor. A read: open to every acting administrator, no Owner rule applies."
	Register(reg, op, func(ctx context.Context, in *AdminProfileLibraryCollectionsInput) (*AdminProfileLibraryCollectionListOutput, error) {
		svc, ok := reg.deps.LibraryCollections.(AdminLibraryCollectionPager)
		if !ok {
			return nil, unavailable("library collection")
		}
		if p := cursors.Unconfigured(); p != nil {
			return nil, p
		}
		t, p := reg.adminProfileTarget(ctx, in.ID, in.ProfileID, adminTargetOptions{ContentAccessOnly: true})
		if p != nil {
			return nil, p
		}
		libraryID, p := libraryID(in.LibraryID)
		if p != nil {
			return nil, p
		}
		scope := CursorScope{
			OperationID: opListAdminUserProfileLibraryCollections,
			Security:    "admin-library-collections:" + strconv.Itoa(t.UserID) + "/" + t.ProfileID + "/" + scopeDigest(t.Scope),
			Filter:      "library_id=" + strconv.Itoa(libraryID) + "&include_hidden=" + strconv.FormatBool(in.IncludeHidden),
			Sort:        "featured,sort_order,title",
			Tiebreaker:  "id",
		}
		q := handlers.LibraryServerCollectionsQuery{LibraryID: libraryID, Access: t.Filter(), IncludeHidden: in.IncludeHidden, Limit: in.Limit}
		if in.Cursor != "" {
			q.After = new(handlers.LibraryServerCollectionKey)
			if p := cursors.Decode(scope, in.Cursor, q.After); p != nil {
				return nil, p
			}
		}
		// Marked as /api/v2, as getLibraryCollections is.
		page, err := svc.PageLibraryServerCollections(handlers.WithNativeAPIV2(ctx), q)
		if err != nil {
			return nil, serviceProblem(err)
		}
		next := ""
		if page.Next != nil {
			if next, err = cursors.Encode(scope, *page.Next); err != nil {
				return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
			}
		}
		items := make([]CuratedCollection, 0, len(page.Collections))
		for _, c := range page.Collections {
			items = append(items, curatedCollectionOf(c))
		}
		return &AdminProfileLibraryCollectionListOutput{Body: Paginated(items, next)}, nil
	})
}
