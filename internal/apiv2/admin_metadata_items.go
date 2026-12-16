package apiv2

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/policy"
)

// AdminMetadataItemsService is the slice of *catalog.ItemRepository
// listAdminMetadataItems uses.
type AdminMetadataItemsService interface {
	ListAdminMetadataItems(context.Context, catalogpkg.AdminMetadataItemFilter, *catalogpkg.AdminMetadataItemCursor, int) (catalogpkg.AdminMetadataItemPage, error)
}

// Metadata Manager filters.
const (
	adminMetadataFilterLocked         = "locked"
	adminMetadataFilterMissingArtwork = "missing_artwork"
)

// AdminMetadataItemsInput is the listAdminMetadataItems query.
type AdminMetadataItemsInput struct {
	LimitParam
	Cursor    string   `query:"cursor" maxLength:"8192" doc:"Opaque cursor from page.next_cursor; valid only with the query that produced it"`
	LibraryID ID       `query:"library_id" doc:"Only items present in this library; omitted lists every enabled library" example:"1"`
	Q         string   `query:"q" maxLength:"200" doc:"Case-insensitive substring of the title, sort title or original title; surrounding spaces are ignored"`
	Type      string   `query:"type" enum:"movie,series" doc:"Only items of this type"`
	Filter    []string `query:"filter,explode" enum:"locked,missing_artwork" maxItems:"2" doc:"Repeat for several; an item must match each. locked: the item, or one of a series' seasons or episodes, has a locked field. missing_artwork: the item has no poster or backdrop, or a series has a season without a poster or an episode without a still among the episodes this server has a file for"`
}

// AdminMetadataItem is one movie or series row of the Metadata Manager.
type AdminMetadataItem struct {
	ContentID      string `json:"content_id" example:"movie-tmdb-949"`
	Type           string `json:"type" enum:"movie,series"`
	Title          string `json:"title"`
	Year           int    `json:"year,omitempty" doc:"Release year; absent when unknown"`
	Status         string `json:"status" doc:"Metadata match state" example:"matched"`
	LibraryIDs     []ID   `json:"library_ids" doc:"Every enabled library the item is present in, whatever library_id filters"`
	PosterURL      string `json:"poster_url,omitempty" format:"uri-reference" doc:"Card-size poster as a signed path on this server, the same URL listAdminCatalogItems returns. Absent when there is no poster or the server cannot issue poster links. The URL expires"`
	LockCount      int    `json:"lock_count" doc:"Locked fields on the item plus, for a series, on its seasons and episodes"`
	MissingArtwork bool   `json:"missing_artwork" doc:"The item has no poster or backdrop, or a series has a season without a poster or an episode without a still among the episodes this server has a file for"`
}

// AdminMetadataItemCollection is the named envelope the contract carries.
type AdminMetadataItemCollection struct {
	Collection[AdminMetadataItem]
}
type AdminMetadataItemCollectionOutput struct {
	Body AdminMetadataItemCollection
}

const opListAdminMetadataItems = "listAdminMetadataItems"

func registerAdminMetadataItems(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	// The listing has no item for the item curation gate to check, so it runs
	// the library gate: an acting admin lists every library, a curator only
	// titles inside the libraries assigned to them.
	op := Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/metadata/items", opListAdminMetadataItems, "admin-catalog", "List the movies and series present in enabled libraries for metadata curation, in title order, with their lock and missing-artwork facts."), Class: ClassPermissionGated, Permission: policy.PermissionMetadataCuration, LibraryScoped: true, ServiceBacked: true, Origins: grantedRefusedCatalogEdit}
	Register(reg, op, func(ctx context.Context, in *AdminMetadataItemsInput) (*AdminMetadataItemCollectionOutput, error) {
		if reg.deps.AdminMetadataItems == nil {
			return nil, unavailable("metadata item listing")
		}
		filter := catalogpkg.AdminMetadataItemFilter{
			Type:           in.Type,
			Search:         strings.TrimSpace(in.Q),
			Locked:         slices.Contains(in.Filter, adminMetadataFilterLocked),
			MissingArtwork: slices.Contains(in.Filter, adminMetadataFilterMissingArtwork),
		}
		if in.LibraryID != "" {
			n, err := intOfID(in.LibraryID)
			if err != nil || n <= 0 || n > math.MaxInt32 {
				return nil, validationProblem("query.library_id", codeInvalid, "Expected a library ID.")
			}
			filter.LibraryID = n
		}
		if curation, ok := access.MetadataCurationScopeFrom(ctx); ok {
			filter.CurationScope = &curation
		}
		filterJSON, _ := json.Marshal(struct {
			Filter catalogpkg.AdminMetadataItemFilter
			Limit  int
		}{filter, in.Limit})
		scope := adminPolicyListScope(ctx, opListAdminMetadataItems, string(filterJSON), "sort_title", "content_id")
		var after *catalogpkg.AdminMetadataItemCursor
		if in.Cursor != "" {
			after = new(catalogpkg.AdminMetadataItemCursor)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
			if after.ContentID == "" {
				return nil, NewProblem(TypeInvalidCursor, "Invalid metadata item cursor.")
			}
		}
		page, err := reg.deps.AdminMetadataItems.ListAdminMetadataItems(ctx, filter, after, in.Limit)
		if err != nil {
			return nil, NewProblem(TypeInternalError, "Unable to list metadata items.")
		}
		items := make([]AdminMetadataItem, 0, len(page.Items))
		for _, row := range page.Items {
			item := AdminMetadataItem{
				ContentID: row.ContentID, Type: row.Type, Title: row.Title, Year: row.Year, Status: row.Status,
				LibraryIDs: make([]ID, 0, len(row.LibraryIDs)),
				PosterURL:  reg.deps.ItemPosters.URL(ctx, row.ContentID, row.PosterPath),
				LockCount:  row.LockCount, MissingArtwork: row.MissingArtwork,
			}
			for _, id := range row.LibraryIDs {
				item.LibraryIDs = append(item.LibraryIDs, IDFromInt(int64(id)))
			}
			items = append(items, item)
		}
		next := ""
		if page.HasMore {
			if len(page.Items) == 0 {
				return nil, NewProblem(TypeInternalError, "Unable to page metadata items.")
			}
			last := page.Items[len(page.Items)-1]
			next, err = cursors.Encode(scope, catalogpkg.AdminMetadataItemCursor{SortKey: last.SortKey, ContentID: last.ContentID})
			if err != nil {
				return nil, serviceProblem(err)
			}
		}
		return &AdminMetadataItemCollectionOutput{Body: AdminMetadataItemCollection{Collection: Paginated(items, next)}}, nil
	})
}
