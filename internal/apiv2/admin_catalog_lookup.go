package apiv2

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

type adminCatalogLookupService interface {
	LookupAdminCatalogItems(context.Context, []catalogpkg.AdminCatalogLookupRef, catalogpkg.AdminCatalogItemFilter) (catalogpkg.AdminCatalogLookupResult, error)
}

// AdminCatalogLookupBody is the lookupAdminCatalogItems request body.
type AdminCatalogLookupBody struct {
	Items            []AdminOverlayItemRef `json:"items" required:"true" minItems:"1" maxItems:"200" doc:"Up to 200 internal or external catalog references (content_id, imdb_id, tvdb_id, or tmdb_id + type) to resolve in request order"`
	LibraryID        ID                    `json:"library_id,omitempty" doc:"Restrict matches to items present in this library" example:"1"`
	IncludePeople    bool                  `json:"include_people,omitempty" doc:"Include cast and crew on movies and series"`
	IncludeFilePaths bool                  `json:"include_file_paths,omitempty" doc:"Include each version's file_path; requires a login session, an unscoped key, or admin:catalog:paths"`
}

// AdminCatalogLookupInput is the lookupAdminCatalogItems request.
type AdminCatalogLookupInput struct {
	Body AdminCatalogLookupBody
}

// AdminCatalogLookupResult is the lookupAdminCatalogItems response envelope.
type AdminCatalogLookupResult struct {
	Items     []AdminCatalogItem          `json:"items" doc:"Resolved items in request order; empty, never null"`
	Unmatched []AdminOverlayUnmatchedItem `json:"unmatched" doc:"Unresolved or ambiguous entries correlated to their request index; empty, never null"`
}

// AdminCatalogLookupOutput is the lookupAdminCatalogItems response.
type AdminCatalogLookupOutput struct {
	Body AdminCatalogLookupResult
}

func registerAdminCatalogLookup(reg *Registry) {
	op := Operation{
		Operation: humaOp(
			http.MethodPost,
			Prefix+"/admin/catalog/items/lookup",
			"lookupAdminCatalogItems",
			"admin-catalog",
			"Resolve up to 200 catalog items by content_id, imdb_id, tvdb_id, or typed tmdb_id in request order.",
		),
		Class:         ClassActingAdmin,
		ServiceBacked: true,
		RetrySafety:   RetrySafetyNaturalIdempotent,
	}
	op.DefaultStatus = http.StatusOK
	Register(reg, op, reg.lookupAdminCatalogItems)
}

func validateAdminLookupRefs(raw []AdminOverlayItemRef) ([]catalogpkg.AdminCatalogLookupRef, *Problem) {
	if len(raw) == 0 || len(raw) > catalogpkg.AdminCatalogLookupMaxItems {
		return nil, NewProblem(TypeValidationFailed, "Expected between 1 and 200 lookup references.").
			WithErrors(ProblemError{Location: locationBody + ".items", Code: codeInvalid, Detail: "Expected between 1 and 200 references."})
	}
	refs := make([]catalogpkg.AdminCatalogLookupRef, len(raw))
	for i, r := range raw {
		loc := "body.items[" + strconv.Itoa(i) + "]"
		count := 0
		for _, v := range []string{r.ContentID, r.ImdbID, r.TvdbID, r.TmdbID} {
			if strings.TrimSpace(v) != "" {
				count++
			}
		}
		if count != 1 {
			return nil, validationProblem(loc, codeInvalid, "specify exactly one of content_id, imdb_id, tvdb_id, or tmdb_id")
		}
		if strings.TrimSpace(r.TmdbID) != "" {
			mt := strings.ToLower(strings.TrimSpace(r.MediaType))
			if mt != catalogpkg.AdminCatalogTypeMovie && mt != catalogpkg.AdminCatalogTypeSeries {
				return nil, validationProblem(loc+".type", codeInvalid, "type must be movie or series when matching by tmdb_id")
			}
		} else if strings.TrimSpace(r.MediaType) != "" {
			return nil, validationProblem(loc+".type", codeInvalid, "type is only allowed with tmdb_id")
		}
		refs[i] = catalogpkg.AdminCatalogLookupRef{
			ContentID: r.ContentID,
			ImdbID:    r.ImdbID,
			TvdbID:    r.TvdbID,
			TmdbID:    r.TmdbID,
			MediaType: r.MediaType,
		}
	}
	return refs, nil
}

func (reg *Registry) lookupAdminCatalogItems(ctx context.Context, in *AdminCatalogLookupInput) (*AdminCatalogLookupOutput, error) {
	svc, ok := reg.deps.AdminCatalogItems.(adminCatalogLookupService)
	if !ok {
		return nil, unavailable("catalog listing")
	}
	if in.Body.IncludeFilePaths && !adminCatalogFilePathsAllowed(ctx) {
		return nil, NewProblem(TypePermissionDenied, "This API key needs the admin:catalog:paths scope to read file paths.")
	}
	refs, p := validateAdminLookupRefs(in.Body.Items)
	if p != nil {
		return nil, p
	}
	filter := catalogpkg.AdminCatalogItemFilter{
		People:    in.Body.IncludePeople,
		FilePaths: in.Body.IncludeFilePaths,
	}
	if in.Body.LibraryID != "" {
		n, err := intOfID(in.Body.LibraryID)
		if err != nil || n <= 0 || n > math.MaxInt32 {
			return nil, validationProblem("body.library_id", codeInvalid, "Invalid library_id.")
		}
		filter.LibraryID = n
	}
	res, err := svc.LookupAdminCatalogItems(ctx, refs, filter)
	if err != nil {
		return nil, NewProblem(TypeInternalError, "Unable to look up catalog items.")
	}
	items := make([]AdminCatalogItem, 0, len(res.Items))
	for _, row := range res.Items {
		items = append(items, reg.adminCatalogItemOf(ctx, row))
	}
	unmatched := make([]AdminOverlayUnmatchedItem, 0, len(res.Unmatched))
	for _, u := range res.Unmatched {
		unmatched = append(unmatched, AdminOverlayUnmatchedItem{Index: u.Index, Reason: u.Reason, Ref: u.Ref})
	}
	return &AdminCatalogLookupOutput{Body: AdminCatalogLookupResult{Items: items, Unmatched: unmatched}}, nil
}

func (reg *Registry) adminCatalogItemOf(ctx context.Context, row catalogpkg.AdminCatalogItem) AdminCatalogItem {
	item := AdminCatalogItem{
		ContentID: row.ContentID, Type: row.Type, Title: row.Title, Year: row.Year, Status: row.Status,
		ImdbID: row.ImdbID, TmdbID: row.TmdbID, TvdbID: row.TvdbID,
		SeriesID: row.SeriesID, SeriesTitle: row.SeriesTitle, SeasonNumber: row.SeasonNumber, EpisodeNumber: row.EpisodeNumber,
		LibraryIDs: make([]ID, 0, len(row.LibraryIDs)), AddedAt: NewInstant(row.AddedAt),
		Versions: make([]AdminCatalogItemVersion, 0, len(row.Versions)),
		Genres:   row.Genres, ContentRating: row.ContentRating, Studios: row.Studios, Networks: row.Networks,
		RatingIMDB: row.RatingIMDB, RatingTMDB: row.RatingTMDB, RatingRTCritic: row.RatingRTCritic, RatingRTAudience: row.RatingRTAudience,
		ReleaseDate: calendarDatePtr(row.ReleaseDate), FirstAirDate: calendarDatePtr(row.FirstAirDate),
		LastAirDate: calendarDatePtr(row.LastAirDate), AirDate: calendarDatePtr(row.AirDate),
		Cast: row.Cast, Crew: row.Crew,
		PosterURL: reg.deps.ItemPosters.URL(ctx, row.PosterOwnerID, row.PosterPath),
	}
	for _, id := range row.LibraryIDs {
		item.LibraryIDs = append(item.LibraryIDs, IDFromInt(int64(id)))
	}
	for _, v := range row.Versions {
		item.Versions = append(item.Versions, AdminCatalogItemVersion{
			FileID: IDFromInt(int64(v.FileID)), LibraryID: IDFromInt(int64(v.LibraryID)),
			Resolution: v.Resolution, CodecVideo: v.CodecVideo, DynamicRange: v.DynamicRange,
			CodecAudio: v.CodecAudio, AudioChannels: v.AudioChannels, Atmos: v.Atmos, Container: v.Container,
			BitrateKbps: v.BitrateKbps, FileSize: v.FileSize, Edition: v.Edition, FilePath: v.FilePath,
		})
	}
	return item
}
