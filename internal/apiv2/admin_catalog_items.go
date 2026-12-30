package apiv2

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
)

// AdminCatalogItemsService is the slice of *catalog.ItemRepository
// listAdminCatalogItems uses.
type AdminCatalogItemsService interface {
	ListAdminCatalogItems(context.Context, catalogpkg.AdminCatalogItemFilter, string, int) (catalogpkg.AdminCatalogItemPage, error)
}

// adminCatalogItemsMaxContentIDs bounds the content_ids filter: one full page.
const adminCatalogItemsMaxContentIDs = 200

// AdminCatalogItemsInput is the listAdminCatalogItems query.
type AdminCatalogItemsInput struct {
	LimitParam
	Cursor           string   `query:"cursor" maxLength:"8192" doc:"Opaque cursor from page.next_cursor; valid only with the filters that produced it"`
	LibraryID        ID       `query:"library_id" doc:"Only items present in this library; added_at and added_after then use the item's first-seen time in this library" example:"1"`
	Type             string   `query:"type" enum:"movie,series,episode" doc:"Only items of this type"`
	AddedAfter       string   `query:"added_after" format:"date-time" doc:"Only items whose added_at is at or after this instant"`
	ContentIDs       []string `query:"content_ids,explode" maxItems:"200" doc:"Only these items, one content_ids parameter per id; ids that are not present movies, series or episodes are left out" example:"[\"movie-tmdb-949\"]"`
	IncludePeople    bool     `query:"include_people" doc:"Also return cast and crew on movies and series. Send it only when getAdminCatalogCapabilities reports item_metadata"`
	IncludeFilePaths bool     `query:"include_file_paths" doc:"Also return each version's file_path. Send it only when getAdminCatalogCapabilities reports item_file_paths; a key whose scopes lack admin:catalog:paths receives 403"`
}

// AdminCatalogItem is one movie, series or episode present in an enabled
// library, with the files that make it playable.
type AdminCatalogItem struct {
	ContentID        string                    `json:"content_id" example:"movie-tmdb-949"`
	Type             string                    `json:"type" enum:"movie,series,episode"`
	Title            string                    `json:"title" doc:"Episode title for an episode; empty when the episode has none"`
	Year             int                       `json:"year,omitempty" doc:"Release year; an episode's air-date year. Absent when unknown"`
	Status           string                    `json:"status,omitempty" doc:"Metadata match state of a movie or series; absent for an episode" example:"matched"`
	ImdbID           string                    `json:"imdb_id,omitempty"`
	TmdbID           string                    `json:"tmdb_id,omitempty"`
	TvdbID           string                    `json:"tvdb_id,omitempty"`
	SeriesID         string                    `json:"series_id,omitempty" doc:"An episode's series content_id; absent otherwise"`
	SeriesTitle      string                    `json:"series_title,omitempty" doc:"An episode's series title; absent otherwise"`
	SeasonNumber     *int                      `json:"season_number,omitempty" doc:"An episode's season; absent otherwise"`
	EpisodeNumber    *int                      `json:"episode_number,omitempty" doc:"An episode's number in its season; absent otherwise"`
	LibraryIDs       []ID                      `json:"library_ids" doc:"Every enabled library the item is present in, whatever library_id filters"`
	AddedAt          Instant                   `json:"added_at" doc:"When Silo first saw the item: the earliest first-seen time across its libraries, or its first-seen time in library_id when that filter is set. Not a change cursor; metadata and file changes do not move it"`
	Versions         []AdminCatalogItemVersion `json:"versions" doc:"Each present file in an enabled library, ordered by file_id. Empty for a series, never null"`
	Genres           []string                  `json:"genres,omitempty" doc:"Stored genres of a movie or series, not localized; absent when there are none and for an episode"`
	ContentRating    string                    `json:"content_rating,omitempty" doc:"Stored content rating of a movie or series; absent when unknown and for an episode" example:"PG-13"`
	Studios          []string                  `json:"studios,omitempty" doc:"Production studios of a movie or series; absent when there are none and for an episode"`
	Networks         []string                  `json:"networks,omitempty" doc:"Networks a series aired on; absent when there are none and for a movie or episode"`
	RatingIMDB       *float64                  `json:"rating_imdb,omitempty" doc:"Stored IMDb rating of a movie or series on IMDb's 0-10 scale"`
	RatingTMDB       *float64                  `json:"rating_tmdb,omitempty" doc:"Stored TMDB rating of a movie or series on TMDB's 0-10 scale"`
	RatingRTCritic   *int                      `json:"rating_rt_critic,omitempty" doc:"Stored Rotten Tomatoes critic score of a movie or series, a percentage, whether or not title pages show it"`
	RatingRTAudience *int                      `json:"rating_rt_audience,omitempty" doc:"Stored Rotten Tomatoes audience score of a movie or series, a percentage, whether or not title pages show it"`
	ReleaseDate      *string                   `json:"release_date,omitempty" format:"date" doc:"Release date of a movie or series (a series may store its first air date here), YYYY-MM-DD; absent when unknown and for an episode"`
	FirstAirDate     *string                   `json:"first_air_date,omitempty" format:"date" doc:"First air date of a series, YYYY-MM-DD; absent when unknown and for a movie or episode"`
	LastAirDate      *string                   `json:"last_air_date,omitempty" format:"date" doc:"Last air date of a series as its metadata provider reports it, YYYY-MM-DD; absent when unknown and for a movie or episode"`
	AirDate          *string                   `json:"air_date,omitempty" format:"date" doc:"Air date of an episode, YYYY-MM-DD; absent when unknown and for a movie or series"`
	Cast             []catalogpkg.CastCredit   `json:"cast,omitempty" doc:"Actors and guest stars of a movie or series in credit order, only with include_people; absent when there are none. No photos"`
	Crew             []catalogpkg.CrewCredit   `json:"crew,omitempty" doc:"Other credits of a movie or series, only with include_people; absent when there are none. No photos"`
	PosterURL        string                    `json:"poster_url,omitempty" format:"uri-reference" doc:"Card-size poster of a movie or series, or of an episode's series, as a path on this server: a signed getArtwork path when the art is cached, on any storage backend, or a signed getItemPoster link while it is not cached yet. Never a metadata provider's or off-server object store's URL. Absent when there is no poster, and on a server that cannot issue poster links (the capabilities then report item_posters false). The URL expires; read it again from a later page or session row"`
}

// AdminCatalogItemVersion is one present file. Video facts come from the
// file's primary video track; audio facts from the audio track playback picks
// when the viewer has no language preference.
type AdminCatalogItemVersion struct {
	FileID        ID     `json:"file_id" example:"120"`
	LibraryID     ID     `json:"library_id" example:"1"`
	Resolution    string `json:"resolution,omitempty" example:"2160p"`
	CodecVideo    string `json:"codec_video,omitempty" example:"hevc"`
	DynamicRange  string `json:"dynamic_range,omitempty" enum:"sdr,hdr10,hdr10_plus,hlg,dolby_vision,hdr_unknown" doc:"Absent when the file was not probed"`
	CodecAudio    string `json:"codec_audio,omitempty" example:"truehd"`
	AudioChannels int    `json:"audio_channels,omitempty" example:"8"`
	Atmos         bool   `json:"atmos" doc:"The selected audio track carries Dolby Atmos"`
	Container     string `json:"container,omitempty" example:"mkv"`
	BitrateKbps   int    `json:"bitrate_kbps,omitempty" doc:"Overall file bitrate in kilobits per second"`
	FileSize      int64  `json:"file_size" doc:"Bytes"`
	Edition       string `json:"edition,omitempty" doc:"Edition label, such as Director's Cut" example:"Extended"`
	FilePath      string `json:"file_path,omitempty" doc:"The file's path as the scanning server stores it, only with include_file_paths. Map it to another host's mounts through the library's paths. Bytes of a name that are not UTF-8 are stored as private-use code points" example:"/media/movies/Heat (1995)/Heat.mkv"`
}

// AdminCatalogItemCollection is the named envelope the contract carries.
type AdminCatalogItemCollection struct {
	Collection[AdminCatalogItem]
}
type AdminCatalogItemCollectionOutput struct {
	Body AdminCatalogItemCollection
}

// AdminCatalogCapabilities describes the administrator catalog reads this
// server offers.
type AdminCatalogCapabilities struct {
	Capability
	ItemListing           bool `json:"item_listing" doc:"listAdminCatalogItems is served"`
	ItemListingContentIDs int  `json:"item_listing_max_content_ids" doc:"Most content_ids one listAdminCatalogItems request accepts"`
	ItemChangeEvents      bool `json:"item_change_events" doc:"catalog.item.changed on the v2 events socket also carries change added, removed and files_changed to administrators"`
	ItemMatchHints        bool `json:"item_match_hints" doc:"getAdminItemMatchHints is served: the title, year and provider IDs the scanner parsed from an item's folder and file names"`
	ItemMetadata          bool `json:"item_metadata" doc:"listAdminCatalogItems returns genres, content_rating, studios, networks, ratings and dates on movies and series and air_date on episodes, and accepts include_people"`
	ItemMetadataReset     bool `json:"item_metadata_reset" doc:"refreshAdminItemMetadata accepts mode reset, which resets an item, season or episode to its providers"`
	ItemFilePaths         bool `json:"item_file_paths" doc:"listAdminCatalogItems accepts include_file_paths from this caller: a login session, an unscoped key, or a key holding admin:catalog:paths"`
	ItemPosters           bool `json:"item_posters" doc:"listAdminCatalogItems returns poster_url, and admin poster URLs (here and on session rows) are always paths on this server"`
	MetadataListing       bool `json:"metadata_listing" doc:"listAdminMetadataItems is served: movies and series with lock counts and missing-artwork flags, filterable by locked and missing_artwork"`
	ImageSlotLocks        bool `json:"image_slot_locks" doc:"locked_fields accepts one lock per image (14 poster, 15 backdrop, 16 logo, 17 episode still), and choosing or uploading an image locks only that image on its own item, season or episode"`
	LockChanges           bool `json:"lock_changes" required:"false" doc:"updateAdminItemMetadata accepts lock_fields and unlock_fields, which add and remove single locks without replacing the others; servers that predate it omit this"`
	EpisodeStills         bool `json:"episode_stills" doc:"listAdminItemImages lists an episode's still choices and current still_url, and uploadAdminItemImage accepts type still for an episode"`
	CustomTags            bool `json:"custom_tags" doc:"updateAdminItemMetadata accepts custom_tags on a movie or series, item detail returns them to a metadata curator, and listCatalogCustomTags is served"`
	ItemLookup            bool `json:"item_lookup" required:"false" doc:"lookupAdminCatalogItems (POST /api/v2/admin/catalog/items/lookup) resolves internal and external provider references in request order; servers that predate it omit this"`
	ItemLookupMaxItems    int  `json:"item_lookup_max_items" required:"false" doc:"Most references one lookupAdminCatalogItems request accepts; servers that predate it omit this"`
	BatchCustomTags       bool `json:"batch_custom_tags,omitempty" required:"false" doc:"patchAdminItemsCustomTags (PATCH /api/v2/admin/items/custom-tags) is served to atomically add and/or remove custom tags across up to 100 movies or series"`
}
type AdminCatalogCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminCatalogCapabilities
}

const opListAdminCatalogItems = "listAdminCatalogItems"

func registerAdminCatalogItems(reg *Registry) {
	Register(reg, Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/catalog/capabilities", "getAdminCatalogCapabilities", "admin-catalog", "Discover the administrator catalog reads this server offers."), Class: ClassActingAdmin}, func(ctx context.Context, _ *CapabilityInput) (*AdminCatalogCapabilitiesOutput, error) {
		served := reg.deps.AdminCatalogItems != nil
		_, hasLookup := reg.deps.AdminCatalogItems.(adminCatalogLookupService)
		return &AdminCatalogCapabilitiesOutput{Body: AdminCatalogCapabilities{
			Capability:            Capability{State: configuredCapabilityState(served)},
			ItemListing:           served,
			ItemListingContentIDs: adminCatalogItemsMaxContentIDs,
			ItemChangeEvents:      served,
			ItemMatchHints:        reg.deps.AdminCatalogMatch != nil,
			ItemMetadata:          served,
			ItemMetadataReset:     reg.deps.AdminItemMetadata != nil,
			CustomTags:            reg.deps.AdminItemMetadata != nil && reg.deps.CatalogCustomTags != nil,
			BatchCustomTags:       reg.deps.AdminItemMetadata != nil && reg.deps.CatalogCustomTags != nil,
			ItemFilePaths:         served && adminCatalogFilePathsAllowed(ctx),
			ItemPosters:           served && reg.deps.ItemPosters != nil,
			MetadataListing:       reg.deps.AdminMetadataItems != nil,
			ImageSlotLocks:        reg.deps.AdminItemMetadata != nil,
			LockChanges:           reg.deps.AdminItemMetadata != nil,
			EpisodeStills:         reg.deps.AdminCatalogImages != nil,
			ItemLookup:            hasLookup,
			ItemLookupMaxItems:    catalogpkg.AdminCatalogLookupMaxItems,
		}}, nil
	})
	registerAdminCatalogLookup(reg)

	cursors := NewCursors(reg.deps.CursorSecret)
	op := Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/catalog/items", opListAdminCatalogItems, "admin-catalog", "List the movies, series and episodes present in enabled libraries, with their files, in content_id order. Each page is one consistent read; later pages read the live catalog."), Class: ClassActingAdmin, ServiceBacked: true}
	Register(reg, op, func(ctx context.Context, in *AdminCatalogItemsInput) (*AdminCatalogItemCollectionOutput, error) {
		if reg.deps.AdminCatalogItems == nil {
			return nil, unavailable("catalog listing")
		}
		if in.IncludeFilePaths && !adminCatalogFilePathsAllowed(ctx) {
			return nil, NewProblem(TypePermissionDenied, "This API key needs the admin:catalog:paths scope to read file paths.")
		}
		filter := catalogpkg.AdminCatalogItemFilter{Type: in.Type, People: in.IncludePeople, FilePaths: in.IncludeFilePaths}
		if in.LibraryID != "" {
			n, err := intOfID(in.LibraryID)
			if err != nil || n <= 0 || n > math.MaxInt32 {
				return nil, NewProblem(TypeValidationFailed, "Invalid library_id.")
			}
			filter.LibraryID = n
		}
		if value := strings.TrimSpace(in.AddedAfter); value != "" {
			at, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				return nil, NewProblem(TypeValidationFailed, "Invalid added_after.")
			}
			filter.AddedAfter = new(at.UTC())
		}
		// content_ids is a set: sorted and deduplicated, so its cursor survives reordering.
		for _, id := range in.ContentIDs {
			if id = strings.TrimSpace(id); id != "" {
				filter.ContentIDs = append(filter.ContentIDs, id)
			}
		}
		if len(in.ContentIDs) > 0 && len(filter.ContentIDs) == 0 {
			return nil, NewProblem(TypeValidationFailed, "Invalid content_ids.")
		}
		slices.Sort(filter.ContentIDs)
		filter.ContentIDs = slices.Compact(filter.ContentIDs)
		filterJSON, _ := json.Marshal(struct {
			Filter catalogpkg.AdminCatalogItemFilter
			Limit  int
		}{filter, in.Limit})
		scope := adminPolicyListScope(ctx, opListAdminCatalogItems, string(filterJSON), "content_id", "content_id")
		after := ""
		if in.Cursor != "" {
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
			if after == "" {
				return nil, NewProblem(TypeInvalidCursor, "Invalid catalog item cursor.")
			}
		}
		page, err := reg.deps.AdminCatalogItems.ListAdminCatalogItems(ctx, filter, after, in.Limit)
		if err != nil {
			return nil, NewProblem(TypeInternalError, "Unable to list catalog items.")
		}
		items := make([]AdminCatalogItem, 0, len(page.Items))
		for _, row := range page.Items {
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
			items = append(items, item)
		}
		next := ""
		if page.HasMore {
			if len(page.Items) == 0 {
				return nil, NewProblem(TypeInternalError, "Unable to page catalog items.")
			}
			next, err = cursors.Encode(scope, page.Items[len(page.Items)-1].ContentID)
			if err != nil {
				return nil, NewProblem(TypeInternalError, "Unable to encode catalog item cursor.")
			}
		}
		return &AdminCatalogItemCollectionOutput{Body: AdminCatalogItemCollection{Collection: Paginated(items, next)}}, nil
	})
}

// adminCatalogFilePathsAllowed reports whether the caller may read file paths
// from listAdminCatalogItems. The route already requires an acting
// administrator; a scoped key also needs admin:catalog:paths, because the
// admin:monitor:read scope that admits the route never returns paths.
func adminCatalogFilePathsAllowed(ctx context.Context) bool {
	claims := claimsFrom(ctx)
	return claims != nil && (len(claims.APIKeyScopes) == 0 || slices.Contains(claims.APIKeyScopes, auth.ScopeAdminCatalogPaths))
}
