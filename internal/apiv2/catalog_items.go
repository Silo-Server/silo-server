package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/themesongs"
)

// Section catalog-items: the profile-scoped catalog browse, facet documents,
// and item reads. Cards are CatalogItem (catalog_types.go); the detail
// document composes the card with the members only a detail page shows.

// --- inputs ---

// CatalogBrowseInput is the listCatalogItems query: the source to page and
// the overlay filters v1 accepts on it.
type CatalogBrowseInput struct {
	Source        string   `query:"source" enum:"query,section,library_collection,user_collection,favorites,watchlist,history,person" doc:"What to page; default query (the whole catalog)" example:"query"`
	Scope         string   `query:"scope" enum:"home,library" doc:"For source=section: which page the section is on; default library"`
	SectionID     string   `query:"section_id" doc:"For source=section"`
	LibraryID     ID       `query:"library_id" doc:"Restrict to one library; required for library sections" example:"1"`
	CollectionID  string   `query:"collection_id" doc:"For source=library_collection or user_collection"`
	PersonID      ID       `query:"person_id" doc:"For source=person"`
	Q             string   `query:"q" doc:"Search text" example:"heat"`
	NamePrefix    string   `query:"name_prefix" doc:"Matches the start of the sort title, or the title if no sort title is set. # selects initials outside A to Z after the letter index folds accents (Élite files under E). Recently added TV matches either the series sort key or the episode title. With q, the search finds the same titles as without name_prefix and keeps only prefix matches before query_limit and group=work apply. Results can include titles a capped unprefixed search omits or a different edition of a work."`
	Match         string   `query:"match" enum:"all,any" doc:"How the filters combine; default all"`
	Type          string   `query:"type" doc:"Media scope: movie, series, episode, audiobook, ebook, manga, or video (movies and series). video_with_episodes, for source=query only, searches movies, series, and episodes when q is set and lists movies and series without q; check getCatalogSearchCapabilities.video_with_episodes_scope first" example:"movie"`
	Genre         string   `query:"genre" example:"Crime"`
	Status        string   `query:"status" doc:"Metadata match state" example:"matched"`
	YearMin       int      `query:"year_min" minimum:"0" example:"1990"`
	YearMax       int      `query:"year_max" minimum:"0" example:"1999"`
	ContentRating []string `query:"content_rating,explode" doc:"Repeat the key for several ratings" example:"R"`
	Sort          string   `query:"sort" doc:"sort=field or -field; one term. Fields: title, year, release_date, added_at, rating, runtime, random, … (see the filters document); absent applies the source's saved or default order" example:"-release_date"`
	Group         string   `query:"group" enum:"work" doc:"group=work collapses editions of one book into one card"`
	SkipTotal     bool     `query:"skip_total" doc:"true skips the exact count; the total is then an estimate"`
	ArtworkQuery
	LimitParam
	Cursor      string `query:"cursor" doc:"Opaque cursor from page.next_cursor"`
	Groups      string `query:"groups" maxLength:"32768" doc:"JSON array of structured rule groups; use POST catalog/query for larger queries"`
	QueryLimit  int    `query:"query_limit" minimum:"0" doc:"Maximum items in the query result; zero means uncapped"`
	Seek        int    `query:"seek" minimum:"0" maximum:"10000000" doc:"Explicit zero-based window jump; the server locates a boundary without returning intermediate cards"`
	operationID string
}

// CatalogFiltersInput is the getCatalogFilters query: the scope whose
// facets to list, in the listCatalogItems grammar.
type CatalogFiltersInput struct {
	Source        string `query:"source" enum:"query,section,library_collection,user_collection,favorites,watchlist,history,person" doc:"What scope to list facets for; default query"`
	Scope         string `query:"scope" enum:"home,library"`
	SectionID     string `query:"section_id"`
	LibraryID     ID     `query:"library_id" example:"1"`
	LibraryIDs    []ID   `query:"library_ids,explode" maxItems:"200" doc:"Restrict to several libraries, one library_ids parameter per id; combines with library_id. Libraries the viewer cannot see are dropped, and a scope left with none is empty. Not accepted with source=section" example:"[\"1\",\"2\"]"`
	CollectionID  string `query:"collection_id"`
	PersonID      ID     `query:"person_id"`
	Type          string `query:"type" doc:"Media scope, as on listCatalogItems; video_with_episodes lists the facets of video" example:"movie"`
	SkipTechnical bool   `query:"skip_technical" doc:"true omits the file-derived facets (resolutions, audio and subtitle languages)"`
}

// CatalogFacetSearchInput is the searchCatalogFacet query.
type CatalogFacetSearchInput struct {
	CatalogFiltersInput
	Facet string `query:"facet" required:"true" enum:"genre,studio,network,country,original_language,content_rating,author,narrator,series" doc:"The facet to search" example:"author"`
	Q     string `query:"q" doc:"Case-insensitive search text; see matches and values for how each answers it" example:"ste"`
	Limit int    `query:"limit" minimum:"1" maximum:"100" default:"20" doc:"Most values to return in matches and in values; default 20, maximum 100"`
}

// AudiobookGroupsInput is the listAudiobookGroups query.
type AudiobookGroupsInput struct {
	LibraryID ID     `query:"library_id" required:"true" doc:"The audiobook library" example:"3"`
	GroupBy   string `query:"group_by" required:"true" enum:"author,narrator,series" example:"author"`
	Sort      string `query:"sort" enum:"name,count,duration" doc:"Default name"`
	Q         string `query:"q" doc:"Case-insensitive prefix on the group name"`
	SkipTotal bool   `query:"skip_total" doc:"true skips the exact count; the total is then an estimate"`
	ArtworkQuery
	LimitParam
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor"`
}

// CatalogQueryInput is the queryCatalogItems request: the JSON form of a
// filtered, sorted page.
type CatalogQueryInput struct {
	ArtworkQuery
	Body CatalogQuery
}

// CatalogQuery is the queryCatalogItems body.
type CatalogQuery struct {
	Match        string              `json:"match,omitempty" enum:"all,any" doc:"How the groups combine; default all"`
	Groups       []CatalogQueryGroup `json:"groups,omitempty" doc:"Rule groups; empty matches everything"`
	Sort         string              `json:"sort,omitempty" doc:"Sort field; default added date, newest first" example:"title"`
	Order        string              `json:"order,omitempty" enum:"asc,desc"`
	LibraryID    ID                  `json:"library_id,omitempty" doc:"Restrict to one library" example:"1"`
	Limit        int                 `json:"limit,omitempty" minimum:"1" maximum:"100" doc:"Page size; default 50, maximum 100" example:"50"`
	Source       string              `json:"source,omitempty" enum:"query,section,library_collection,user_collection,favorites,watchlist,history,person"`
	Scope        string              `json:"scope,omitempty" enum:"home,library"`
	SectionID    string              `json:"section_id,omitempty"`
	CollectionID string              `json:"collection_id,omitempty"`
	PersonID     ID                  `json:"person_id,omitempty"`
	Q            string              `json:"q,omitempty"`
	NamePrefix   string              `json:"name_prefix,omitempty" doc:"Matches the start of the sort title, or the title if no sort title is set. # selects initials outside A to Z after the letter index folds accents (Élite files under E). Recently added TV matches either the series sort key or the episode title. With q, the search finds the same titles as without name_prefix and keeps only prefix matches before query_limit and group=work apply. Results can include titles a capped unprefixed search omits or a different edition of a work."`
	Type         string              `json:"type,omitempty" doc:"Media scope, as the listCatalogItems type parameter"`
	Group        string              `json:"group,omitempty" enum:"work"`
	SkipTotal    bool                `json:"skip_total,omitzero"`
	QueryLimit   int                 `json:"query_limit,omitzero" minimum:"0"`
	Cursor       string              `json:"cursor,omitempty"`
	Seek         int                 `json:"seek,omitempty" minimum:"0" maximum:"10000000"`
}

// CatalogQueryGroup is one rule group of a query.
type CatalogQueryGroup struct {
	Match string             `json:"match" enum:"all,any"`
	Rules []CatalogQueryRule `json:"rules" doc:"Empty, never null"`
}

// CatalogQueryRule is one rule of a query group.
type CatalogQueryRule struct {
	Field string `json:"field" example:"genre"`
	Op    string `json:"op" example:"contains"`
	Value any    `json:"value" doc:"Scalar or array, as the operator requires"`
}

// CatalogItemInput names one item.
type CatalogItemInput struct {
	ID string `path:"id" doc:"Content id" example:"movie:heat-1995"`
	ArtworkQuery
	LibraryID ID `query:"library_id" doc:"The library the item is being viewed in; picks its presentation when the item is in several"`
	FileID    ID `query:"file_id" doc:"The version the viewer selected; affects the effective playback answer"`
}

// CatalogItemDeviceInput names one item whose answer carries the effective
// playback choice (effective_audio_*, effective_subtitle_*), which the
// caller's device-scoped preferences decide.
type CatalogItemDeviceInput struct {
	DeviceID string `header:"X-Silo-Device-Id" maxLength:"128" doc:"The stable device identifier used to resolve device-scoped playback preferences; absent resolves the profile's preferences" example:"tv-1"`
	CatalogItemInput
}

// CatalogSeriesInput names one series.
type CatalogSeriesInput struct {
	ID string `path:"id" doc:"Series content id" example:"series:severance"`
	ArtworkQuery
	LibraryID ID `query:"library_id" doc:"The library the series is being viewed in"`
}

// CatalogSeasonsInput selects artwork for a season list.
type CatalogSeasonsInput struct {
	CatalogSeriesInput
	IncludeArtwork bool `query:"include_artwork" default:"true" doc:"Include poster URLs and thumbhashes; false skips poster preparation"`
}

// CatalogSeasonInput names one season of a series by number.
type CatalogSeasonInput struct {
	CatalogSeriesInput
	Number int `path:"num" minimum:"0" doc:"Season number; 0 is specials" example:"1"`
}

// --- outputs ---

// CatalogBrowseCollection is one page of the catalog browse.
type CatalogBrowseCollection struct {
	WindowCursor string `json:"window_cursor" doc:"Opaque seed for subsequent explicit window jumps; carries query scope and the initial insertion fence"`
	Collection[CatalogItem]
	Total             int                       `json:"total" doc:"Items in the whole result; an estimate unless total_exact" example:"1240"`
	TotalExact        bool                      `json:"total_exact" example:"true"`
	SearchDiagnostics *CatalogSearchDiagnostics `json:"search_diagnostics,omitempty" doc:"Present when a relevance-sorted search ran through a search provider"`
	EffectiveSort     *CatalogEffectiveSort     `json:"effective_sort,omitempty" doc:"The saved or default order a collection or personal list resolved to"`
}

// CatalogSearchDiagnostics reports how a search was answered.
type CatalogSearchDiagnostics struct {
	ResultWindowLimit   int      `json:"result_window_limit,omitzero" doc:"Candidate limit of the retained ranking window; not an exact global match count"`
	SessionExpiresAt    *Instant `json:"session_expires_at,omitempty" doc:"Fixed expiry of the retained search ranking"`
	Provider            string   `json:"provider" example:"postgres"`
	Mode                string   `json:"mode" doc:"keyword, semantic, or hybrid after any fallback" example:"keyword"`
	SemanticUsed        bool     `json:"semantic_used" example:"false"`
	FallbackReason      string   `json:"fallback_reason,omitempty"`
	IndexPendingUpdates int      `json:"index_pending_updates,omitempty"`
}

// CatalogEffectiveSort is a resolved sort.
type CatalogEffectiveSort struct {
	Field string `json:"field" example:"title"`
	Order string `json:"order" example:"asc"`
}

// CatalogBrowseOutput is the listCatalogItems and queryCatalogItems response.
type CatalogBrowseOutput struct {
	Body CatalogBrowseCollection
}

// catalogBrowsePosition retains source continuation, resolved sort and an
// insertion fence. Offset is the visible window position for explicit jumps.
type catalogBrowsePosition struct {
	After    *catalogpkg.QueryCursor `json:"a,omitempty"`
	Sort     *catalogpkg.QuerySort   `json:"sort,omitempty"`
	Offset   int                     `json:"o"`
	Snapshot string                  `json:"s,omitempty"`
}

// CatalogFilters is the facet document of a scope.
type CatalogFilters struct {
	Genres            []string                 `json:"genres" doc:"Empty, never null"`
	Studios           []string                 `json:"studios"`
	Networks          []string                 `json:"networks"`
	Countries         []string                 `json:"countries" doc:"Distinct countries in scope, normally ISO 3166-1 alpha-2 codes; NFO files and manual edits can store country names"`
	OriginalLanguages []string                 `json:"original_languages" doc:"Distinct original languages in scope, normally ISO 639-1 codes (ISO 639-3 when none exists); provider codes such as TMDB's xx pass through"`
	ContentRatings    []string                 `json:"content_ratings"`
	Authors           []string                 `json:"authors" doc:"First 1000 alphabetically; searchCatalogFacet pages the rest"`
	Narrators         []string                 `json:"narrators"`
	Series            []string                 `json:"series"`
	Technical         *CatalogTechnicalFilters `json:"technical,omitempty" doc:"File-derived facets; absent when skip_technical=true"`
}

// CatalogTechnicalFilters are the facets derived from the files themselves.
type CatalogTechnicalFilters struct {
	Resolutions       []string `json:"resolutions" doc:"Empty, never null"`
	AudioLanguages    []string `json:"audio_languages" doc:"Distinct audio track languages in scope as lowercase BCP 47 tags (en, pt-br); older scans may carry an ISO 639-2 code or the raw tag"`
	SubtitleLanguages []string `json:"subtitle_languages" doc:"Distinct subtitle languages in scope as BCP 47 tags; a stored value that is not a recognizable language passes through"`
}

// CatalogFiltersOutput is the getCatalogFilters response.
type CatalogFiltersOutput struct {
	Body CatalogFilters
}

// CatalogFacetMatches is a facet typeahead answer. matches is the prefix
// answer every client has read; values is the ranked answer with counts.
type CatalogFacetMatches struct {
	Matches       []string            `json:"matches" doc:"Values that start with q, case-insensitively, A-Z; empty for an empty q. Empty, never null"`
	HasMore       bool                `json:"has_more" doc:"Whether more values than limit start with q"`
	Values        []CatalogFacetValue `json:"values" doc:"The ranked answer, each value with its title count. For genre, studio, network, country, original_language and content_rating a value matches when it or any word in it starts with q; whole-value matches rank first, then more titles, then A-Z, and an empty q returns the most common values. For author, narrator and series these are the names in matches. Empty, never null"`
	ValuesHasMore bool                `json:"values_has_more" doc:"Whether more values matched than limit for values"`
}

// CatalogFacetValue is one facet value with the number of titles in the
// scope that carry it.
type CatalogFacetValue struct {
	Value string `json:"value" example:"Warner Bros. Pictures"`
	Count int    `json:"count" doc:"Titles in the scope with this value; values can lag catalog changes by up to two minutes" example:"42"`
}

// CatalogFacetMatchesOutput is the searchCatalogFacet response.
type CatalogFacetMatchesOutput struct {
	Body CatalogFacetMatches
}

// AudiobookGroup is one author, narrator, or series with aggregate stats.
type AudiobookGroup struct {
	Name                 string   `json:"name" example:"Frank Herbert"`
	ItemCount            int      `json:"item_count" example:"6"`
	TotalDurationSeconds int64    `json:"total_duration_seconds" example:"302400"`
	InProgressCount      int      `json:"in_progress_count" doc:"The viewer's books in progress"`
	FinishedCount        int      `json:"finished_count"`
	PosterURLs           []string `json:"poster_urls" format:"uri-reference" doc:"Up to four presigned covers for a stack; empty, never null"`
}

// AudiobookGroupCollection is one page of groups.
type AudiobookGroupCollection struct {
	Collection[AudiobookGroup]
	Total      int  `json:"total" example:"40"`
	TotalExact bool `json:"total_exact" example:"true"`
}

// AudiobookGroupCollectionOutput is the listAudiobookGroups response.
type AudiobookGroupCollectionOutput struct {
	Body AudiobookGroupCollection
}

// WatchRollup is the viewer's progress over an item or a group of episodes.
type WatchRollup struct {
	PositionSeconds float64 `json:"position_seconds,omitempty" doc:"Resume position of the leaf or of the next episode"`
	DurationSeconds float64 `json:"duration_seconds,omitempty"`
	IsInProgress    bool    `json:"is_in_progress,omitempty"`
	WatchedCount    int     `json:"watched_count"`
	UnplayedCount   int     `json:"unplayed_count"`
	InProgressCount int     `json:"in_progress_count"`
	Played          bool    `json:"played"`
	LastFileID      ID      `json:"last_file_id,omitempty" doc:"The version last played"`
	LastResolution  *string `json:"last_resolution,omitempty"`
	LastHDR         *bool   `json:"last_hdr,omitempty"`
	LastCodecVideo  *string `json:"last_codec_video,omitempty"`
	LastEditionKey  *string `json:"last_edition_key,omitempty"`
}

// ItemExtraInfo is a local extra: a trailer, featurette or other video file
// that belongs to a movie or series. Its content_id is a watch target.
type ItemExtraInfo struct {
	ContentID       string `json:"content_id"`
	Kind            string `json:"kind"`
	Title           string `json:"title,omitempty"`
	DurationSeconds int    `json:"duration_seconds,omitempty"`
	FileID          int    `json:"file_id,omitempty"`
	StillURL        string `json:"still_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived. 16:9 image of the extra; absent when it has none"`
	StillThumbhash  string `json:"still_thumbhash,omitempty"`
}

func itemExtrasOf(extras []catalogpkg.ItemExtraInfo) []ItemExtraInfo {
	if extras == nil {
		return nil
	}
	out := make([]ItemExtraInfo, 0, len(extras))
	for _, e := range extras {
		out = append(out, ItemExtraInfo{
			ContentID: e.ContentID, Kind: e.Kind, Title: e.Title, DurationSeconds: e.DurationSeconds, FileID: e.FileID,
			StillURL: e.StillURL, StillThumbhash: e.StillThumbhash,
		})
	}
	return out
}

// FileVersion is one playable file of an item.
type FileVersion struct {
	FileID                   ID                                `json:"file_id" example:"120"`
	FileName                 string                            `json:"file_name,omitempty" doc:"Absent for viewers without file-path visibility, except on audiobooks and ebooks"`
	FilePath                 string                            `json:"file_path,omitempty" doc:"Absent for viewers without file-path visibility"`
	Resolution               string                            `json:"resolution" example:"2160p"`
	CodecVideo               string                            `json:"codec_video" example:"hevc"`
	CodecAudio               string                            `json:"codec_audio" example:"truehd"`
	HDR                      bool                              `json:"hdr"`
	Container                string                            `json:"container" example:"mkv"`
	FileSize                 int64                             `json:"file_size" doc:"Bytes"`
	Duration                 int                               `json:"duration" doc:"Seconds"`
	Bitrate                  int                               `json:"bitrate" doc:"Kilobits per second"`
	AddedAt                  Instant                           `json:"added_at"`
	EditionRaw               string                            `json:"edition_raw,omitempty"`
	EditionKey               string                            `json:"edition_key,omitempty"`
	PresentationKind         string                            `json:"presentation_kind,omitempty"`
	PresentationGroupKey     string                            `json:"presentation_group_key,omitempty"`
	PresentationPartIndex    int                               `json:"presentation_part_index,omitempty"`
	PresentationPartTotal    int                               `json:"presentation_part_total,omitempty"`
	MultiEpisodeStart        int                               `json:"multi_episode_start,omitempty"`
	MultiEpisodeEnd          int                               `json:"multi_episode_end,omitempty"`
	EffectiveAudioTrackIndex *int                              `json:"effective_audio_track_index,omitempty"`
	EffectiveAudioLanguage   string                            `json:"effective_audio_language,omitempty" doc:"Language of the audio track playback will pick (BCP 47, from the file), or the item's original language (normally ISO 639-1) for an untagged track when the preference is unset or original; absent when unknown"`
	VideoTracks              []models.VideoTrack               `json:"video_tracks,omitempty"`
	AudioTracks              []models.AudioTrack               `json:"audio_tracks,omitempty"`
	SubtitleTracks           []catalogpkg.VersionSubtitleTrack `json:"subtitle_tracks,omitempty"`
	Chapters                 []catalogpkg.VersionChapter       `json:"chapters,omitempty"`
	Intro                    *catalogpkg.Marker                `json:"intro,omitempty"`
	Credits                  *catalogpkg.Marker                `json:"credits,omitempty"`
	Recap                    *catalogpkg.Marker                `json:"recap,omitempty"`
	Preview                  *catalogpkg.Marker                `json:"preview,omitempty"`
}

// FileVersionCollection is an item's versions.
type FileVersionCollection struct {
	Collection[FileVersion]
}

// FileVersionCollectionOutput is the listCatalogItemVersions response.
type FileVersionCollectionOutput struct {
	Body FileVersionCollection
}

// PlaybackVariant groups the versions that play as one presentation.
type PlaybackVariant struct {
	VariantID            string                `json:"variant_id"`
	EditionRaw           string                `json:"edition_raw,omitempty"`
	EditionKey           string                `json:"edition_key,omitempty"`
	PresentationKind     string                `json:"presentation_kind,omitempty"`
	PresentationGroupKey string                `json:"presentation_group_key,omitempty"`
	PartCount            int                   `json:"part_count"`
	TotalDuration        int                   `json:"total_duration,omitempty" doc:"Seconds"`
	DefaultFileID        ID                    `json:"default_file_id,omitempty" doc:"Recommended file_id for this variant (its first part's default_file_id)"`
	Parts                []PlaybackVariantPart `json:"parts" doc:"Ordered by part_index; empty, never null"`
}

// PlaybackVariantPart is one part of a multi-part presentation.
type PlaybackVariantPart struct {
	PartIndex     int           `json:"part_index"`
	DefaultFileID ID            `json:"default_file_id,omitempty" doc:"Recommended file_id for this part (the explicitly scoped file_id when present, else versions[0])"`
	TotalDuration int           `json:"total_duration,omitempty"`
	Versions      []FileVersion `json:"versions" doc:"Video versions ordered in server preference order (highest resolution, then HDR, then file size); audiobook and ebook versions keep part and file order; empty, never null"`
}

// CatalogItemDetail is the detail page of an item: the card plus everything
// the page shows.
type CatalogItemDetail struct {
	Themes *ThemeSongSet `json:"themes,omitempty"`
	CatalogItem
	EpisodeOrder                      *SeriesEpisodeOrder                  `json:"episode_order,omitempty" doc:"The episode order an admin chose for this series; absent while it follows its library"`
	PlaySeasonNumber                  *int                                 `json:"play_season_number,omitempty" doc:"The season of play_content_id when it is an episode, so a client can open that season without fetching the episode; absent otherwise"`
	SortTitle                         string                               `json:"sort_title,omitempty"`
	OriginalTitle                     string                               `json:"original_title,omitempty"`
	Tagline                           string                               `json:"tagline,omitempty"`
	BannerURL                         string                               `json:"banner_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived. A wide banner strip. Movies and series only; see getImageCapabilities extended_item_artwork"`
	BannerThumbhash                   string                               `json:"banner_thumbhash,omitempty"`
	ThumbURL                          string                               `json:"thumb_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived. A 16:9 landscape thumb, which usually carries the title. Movies and series only"`
	ThumbThumbhash                    string                               `json:"thumb_thumbhash,omitempty"`
	ClearArtURL                       string                               `json:"clearart_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived. Transparent cut-out art. Movies and series only"`
	DiscURL                           string                               `json:"disc_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived. Transparent disc art. Movies only"`
	BackdropURLs                      []string                             `json:"backdrop_urls,omitempty" format:"uri-reference" doc:"Presigned, short-lived. Every backdrop in display order, backdrop_url first. Movies and series only; absent when there is none"`
	Cast                              []catalogpkg.CastCredit              `json:"cast" doc:"Empty, never null"`
	Crew                              []catalogpkg.CrewCredit              `json:"crew" doc:"Empty, never null"`
	Countries                         []string                             `json:"countries,omitempty" doc:"Production countries, normally ISO 3166-1 alpha-2 codes (US); NFO files and manual edits can store country names"`
	CustomTags                        []string                             `json:"custom_tags,omitzero" doc:"A movie's or series' custom tags, the labels set through updateAdminItemMetadata, normalized as stored. Present, empty when the item has none, for a viewer who curates the item's metadata; omitted for everyone else and on other item types. An editor offers the tags for editing only when this is present"`
	LockedFields                      []int                                `json:"locked_fields,omitempty" doc:"Metadata fields an editor pinned"`
	FirstAirDate                      *string                              `json:"first_air_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD"`
	AirTime                           *string                              `json:"air_time,omitempty"`
	AirTimezone                       *string                              `json:"air_timezone,omitempty"`
	SeasonCount                       *int                                 `json:"season_count,omitempty"`
	EpisodeCount                      *int                                 `json:"episode_count,omitempty"`
	AirDate                           *string                              `json:"air_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD"`
	IsSpecials                        bool                                 `json:"is_specials,omitempty"`
	UserData                          *WatchRollup                         `json:"user_data,omitempty"`
	UserRating                        *int                                 `json:"user_rating,omitempty" minimum:"1" maximum:"10" doc:"The profile's rating, 1 to 10, which clients show as five stars with half stars; absent when unrated"`
	Versions                          []FileVersion                        `json:"versions" doc:"Video versions ordered in server preference order (highest resolution, then HDR, then file size, with first presentation parts before later parts); audiobook and ebook versions keep part and file order; empty, never null"`
	PlaybackVariants                  []PlaybackVariant                    `json:"playback_variants,omitempty" doc:"Logical watch choices in server recommendation order: explicitly scoped file first, then the viewer's remembered edition, then standard before theatrical before other cuts, then first-part quality. playback_variants[0] is the recommended edition; when a part carries an explicitly scoped default_file_id clients keep that file, otherwise they pick the first server-ordered version in the part that fits their local quality cap"`
	Videos                            []catalogpkg.ItemVideoInfo           `json:"videos,omitempty" doc:"Trailers and clips"`
	RatingSources                     []CatalogRatingSource                `json:"rating_sources,omitempty" doc:"Per-source ratings on a 0-100 scale for movies and series; absent when there are none. Only the sources clients show, in the same order as ratings, except for a viewer who curates the item's metadata, who gets every stored source. Title pages render ratings, not this list."`
	Ratings                           []CatalogRating                      `json:"ratings" doc:"The external ratings a title page shows, in display order: IMDb and TMDB, plus the sources an administrator turned on. Render every entry as its name and display text. Empty, never null"`
	Extras                            []ItemExtraInfo                      `json:"extras,omitempty"`
	FolderPaths                       []string                             `json:"folder_paths,omitempty" doc:"Absent for viewers without file-path visibility"`
	Subtitles                         []catalogpkg.SubtitleInfo            `json:"subtitles" doc:"Empty, never null"`
	Intro                             *catalogpkg.Marker                   `json:"intro,omitempty"`
	Credits                           *catalogpkg.Marker                   `json:"credits,omitempty"`
	Recap                             *catalogpkg.Marker                   `json:"recap,omitempty"`
	Preview                           *catalogpkg.Marker                   `json:"preview,omitempty"`
	EffectiveSubtitleLanguage         *string                              `json:"effective_subtitle_language,omitempty" pattern:"^(?:[a-z]{2,3}(?:-[0-9A-Za-z]{1,8})*|x(?:-[0-9A-Za-z]{1,8})+)?$" doc:"The subtitle language the viewer's preferences resolve to for this item: BCP 47 tag; empty when the preference is None"`
	EffectiveSubtitleFallbackLanguage *string                              `json:"effective_subtitle_fallback_language,omitempty" pattern:"^(?:[a-z]{2,3}(?:-[0-9A-Za-z]{1,8})*|x(?:-[0-9A-Za-z]{1,8})+)?$" doc:"The fallback subtitle language the viewer's preferences resolve to for this item, used when effective_subtitle_language has no playable track, or only forced ones: BCP 47 tag; absent when no fallback is stored, empty when the stored choice is None"`
	EffectiveSubtitleMode             *string                              `json:"effective_subtitle_mode,omitempty" doc:"The subtitle mode the viewer's preferences resolve to for this item"`
	EffectiveShowForcedSubtitles      *bool                                `json:"effective_show_forced_subtitles,omitempty" doc:"Whether forced subtitles show for this item under the viewer's preferences"`
	EffectiveSubtitleTrackSignature   *WatchSubtitleSignature              `json:"effective_subtitle_track_signature,omitempty"`
	EffectiveVersionResolution        *string                              `json:"effective_version_resolution,omitempty"`
	EffectiveVersionHDR               *bool                                `json:"effective_version_hdr,omitempty"`
	EffectiveVersionCodecVideo        *string                              `json:"effective_version_codec_video,omitempty"`
	EffectiveVersionEditionKey        *string                              `json:"effective_version_edition_key,omitempty"`
	Audiobook                         *catalogpkg.AudiobookDetailExtension `json:"audiobook,omitempty"`
	Ebook                             *catalogpkg.EbookDetailExtension     `json:"ebook,omitempty"`
	Manga                             *catalogpkg.MangaDetailExtension     `json:"manga,omitempty"`
}

// CatalogRatingSource is one source's rating of an item.
type CatalogRatingSource struct {
	Source string  `json:"source" doc:"Rating source: imdb, tmdb, or a name a metadata plugin declared, such as rt_critic. Clients should ignore names they do not recognize."`
	Score  float64 `json:"score" minimum:"0" maximum:"100" doc:"Score on a 0-100 scale"`
	Votes  *int64  `json:"votes,omitempty" minimum:"0" doc:"Number of votes behind the score, when the source reports it"`
}

// CatalogRating is one external rating as a title page shows it.
type CatalogRating struct {
	Source  string  `json:"source" doc:"Rating source: imdb, tmdb, or a name a metadata plugin declared, such as rt_critic. Clients may use it to pick a source's mark and should fall back to name for one they do not recognize." example:"imdb"`
	Name    string  `json:"name" doc:"The source's name as a plain-text mark, shown next to the score" example:"IMDb"`
	Score   float64 `json:"score" minimum:"0" maximum:"100" doc:"Score on a 0-100 scale"`
	Display string  `json:"display" doc:"The score on the source's own scale, formatted for display" example:"8.5"`
}

// catalogRatingsOf builds the title page's ratings from the stored columns
// and per-source rows, keeping only the sources sel shows.
func catalogRatingsOf(d *catalogpkg.ItemDetail, sel ratingsources.Selection) []CatalogRating {
	item := ratingsources.Item{IMDB: d.RatingIMDB, TMDB: d.RatingTMDB, RTCritic: d.RatingRTCritic, RTAudience: d.RatingRTAudience}
	if len(d.RatingSources) > 0 {
		item.Sources = make(map[string]float64, len(d.RatingSources))
		for _, source := range d.RatingSources {
			item.Sources[source.Source] = source.Score
		}
	}
	return builtRatingsOf(item, sel)
}

// builtRatingsOf renders item's ratings, keeping only the sources sel shows.
func builtRatingsOf(item ratingsources.Item, sel ratingsources.Selection) []CatalogRating {
	built := ratingsources.Build(item, sel)
	out := make([]CatalogRating, 0, len(built))
	for _, r := range built {
		out = append(out, CatalogRating{Source: r.Source, Name: r.Name, Score: r.Score, Display: r.Display})
	}
	return out
}

// shownRatingSources keeps the per-source rows of the sources sel shows, in
// the order of ratings. A stored row of any other source, such as one a plugin
// reported before it stopped declaring the source, is left out.
func shownRatingSources(sources []catalogpkg.ItemRatingSourceInfo, sel ratingsources.Selection) []catalogpkg.ItemRatingSourceInfo {
	byName := make(map[string]catalogpkg.ItemRatingSourceInfo, len(sources))
	names := make([]string, 0, len(sources))
	for _, source := range sources {
		byName[source.Source] = source
		names = append(names, source.Source)
	}
	var out []catalogpkg.ItemRatingSourceInfo
	for _, name := range sel.Sources(names) {
		out = append(out, byName[name])
	}
	return out
}

func catalogRatingSourcesOf(sources []catalogpkg.ItemRatingSourceInfo) []CatalogRatingSource {
	if len(sources) == 0 {
		return nil
	}
	out := make([]CatalogRatingSource, 0, len(sources))
	for _, source := range sources {
		out = append(out, CatalogRatingSource{Source: source.Source, Score: source.Score, Votes: source.Votes})
	}
	return out
}

// CatalogItemDetailOutput is the getCatalogItem response.
type CatalogItemDetailOutput struct {
	Body CatalogItemDetail
}

// MangaChapterFile is one chapter file of a manga series.
type MangaChapterFile struct {
	ContentID    string   `json:"content_id"`
	Title        string   `json:"title"`
	ChapterIndex *float64 `json:"chapter_index,omitempty"`
	Volume       string   `json:"volume,omitempty"`
	FilePath     string   `json:"file_path,omitempty" doc:"Absent for viewers without file-path visibility"`
	FileName     string   `json:"file_name"`
	FileSize     int64    `json:"file_size"`
	Container    string   `json:"container,omitempty"`
}

// MangaFiles is the file listing of a manga series.
type MangaFiles struct {
	Collection[MangaChapterFile]
	FolderPaths []string `json:"folder_paths,omitempty" doc:"Absent for viewers without file-path visibility"`
}

// MangaFilesOutput is the listCatalogItemMangaFiles response.
type MangaFilesOutput struct {
	Body MangaFiles
}

// EpisodeFile is one file of an episode row.
type EpisodeFile struct {
	FileID        ID     `json:"file_id"`
	Resolution    string `json:"resolution,omitempty"`
	CodecVideo    string `json:"codec_video,omitempty"`
	HDR           bool   `json:"hdr"`
	AudioChannels int    `json:"audio_channels,omitempty"`
	Container     string `json:"container,omitempty"`
	FileSize      int64  `json:"file_size"`
	Unreadable    bool   `json:"unreadable,omitempty" doc:"Present and true when the server could not read the file (empty, corrupt, or truncated). Playback of it falls back to another version of the episode the viewer may play; if no such version is available, playback returns the terminal reason source_unreadable until the file is replaced and a scan reads it successfully."`
}

// Episode is one episode row of a season listing.
type Episode struct {
	ContentID                  string              `json:"content_id" example:"episode:severance-s01e01"`
	SeasonNumber               int                 `json:"season_number"`
	EpisodeNumber              int                 `json:"episode_number"`
	Title                      string              `json:"title"`
	Overview                   string              `json:"overview,omitempty"`
	AirDate                    *string             `json:"air_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD"`
	Runtime                    int                 `json:"runtime" doc:"Minutes"`
	ImdbID                     string              `json:"imdb_id,omitempty"`
	TmdbID                     string              `json:"tmdb_id,omitempty"`
	TvdbID                     string              `json:"tvdb_id,omitempty"`
	Ratings                    []CatalogRating     `json:"ratings,omitempty" doc:"The episode's IMDb and TMDB ratings, in the shape a title page's ratings use. Absent when the episode has no rating."`
	StillIsEpisodeStill        *bool               `json:"still_is_episode_still,omitempty" doc:"Whether still_url is an episode still. False when series artwork is used as a fallback; absent when provenance is unavailable."`
	StillURL                   string              `json:"still_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived"`
	StillThumbhash             string              `json:"still_thumbhash,omitempty"`
	UserData                   *WatchRollup        `json:"user_data,omitempty"`
	Files                      []EpisodeFile       `json:"files,omitempty"`
	OverlaySummary             *CatalogItemOverlay `json:"overlay_summary,omitempty"`
	MachineTranslatedFields    []string            `json:"machine_translated_fields,omitempty" enum:"overview" doc:"Localized fields whose text was machine-translated by AI; absent when none were"`
	PendingTranslationLanguage string              `json:"pending_translation_language,omitempty" doc:"The language (BCP 47 tag, such as en or pt-BR) this profile reads here (its metadata language, or the library's when it sets none) when the episode's description is not available in it yet; translating the episode's season fills it"`
	EpisodeNumberEnd           int                 `json:"episode_number_end,omitempty" doc:"The last episode number this row plays when its video holds several episodes (a multi-episode file such as S01E02-E03). Absent for a single episode."`
	SpannedEpisodes            []SpannedEpisode    `json:"spanned_episodes,omitempty" doc:"The later episodes this row's video also plays, in episode order. They are listed here instead of as rows of their own, and marking this row watched or unwatched marks them too. Absent for a single episode."`
}

// SpannedEpisode is an episode a multi-episode row plays after its first one.
type SpannedEpisode struct {
	ContentID               string   `json:"content_id" example:"episode:severance-s01e03"`
	EpisodeNumber           int      `json:"episode_number"`
	Title                   string   `json:"title"`
	Overview                string   `json:"overview,omitempty"`
	MachineTranslatedFields []string `json:"machine_translated_fields,omitempty" enum:"overview" doc:"Localized fields of this episode whose text was machine-translated by AI; absent when none were"`
}

// EpisodeCollection is the episodes of one season.
type EpisodeCollection struct {
	Collection[Episode]
}

// EpisodeCollectionOutput is the listCatalogItemEpisodes response.
type EpisodeCollectionOutput struct {
	Body EpisodeCollection
}

// Season is one season row.
type Season struct {
	ContentID               string               `json:"content_id" example:"series:severance-S01"`
	PlayContentID           string               `json:"play_content_id,omitempty" doc:"The episode to play next"`
	SeasonNumber            int                  `json:"season_number"`
	IsSpecials              bool                 `json:"is_specials,omitempty"`
	Title                   string               `json:"title" example:"Season 1"`
	Overview                string               `json:"overview,omitempty"`
	AirDate                 *string              `json:"air_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD"`
	EpisodeCount            int                  `json:"episode_count"`
	PosterURL               string               `json:"poster_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived"`
	PosterThumbhash         string               `json:"poster_thumbhash,omitempty"`
	UserData                *WatchRollup         `json:"user_data,omitempty"`
	Availability            *CatalogAvailability `json:"availability,omitempty" doc:"Episodes in the library out of the episodes this season lists. Sent only while the acting profile's poster badges are on and include the availability badge. Absent for specials and when episode metadata is incomplete."`
	MachineTranslatedFields []string             `json:"machine_translated_fields,omitempty" enum:"overview" doc:"Localized fields whose text was machine-translated by AI; absent when none were"`
}

// SeasonCollection is the seasons of a series.
type SeasonCollection struct {
	Collection[Season]
}

// SeasonCollectionOutput is the listSeriesSeasons response.
type SeasonCollectionOutput struct {
	Body SeasonCollection
}

// SeasonOutput is the getSeriesSeason response.
type SeasonOutput struct {
	Body Season
}

// --- registration ---

const (
	opListCatalogItems    = "listCatalogItems"
	opQueryCatalogItems   = "queryCatalogItems"
	locationQueryGroups   = "query.groups"
	opListAudiobookGroups = "listAudiobookGroups"
)

func registerCatalogItems(reg *Registry) {
	registerCatalogSearchCapabilities(reg)
	registerCatalogLetters(reg)
	registerCatalogBoxSets(reg)
	registerCatalogItemCollections(reg)
	registerThemeSongs(reg)
	cursors := NewCursors(reg.deps.CursorSecret)
	// Browsing, audiobook groups and the query form answer 501
	// capability_unsupported when the selected user store or the search
	// index cannot serve the query (catalogProblem).
	browse := viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog", opListCatalogItems, "catalog",
		"Page the catalog, a section, a collection, a personal list, or a person's credits, filtered and sorted."))
	browse.Errors = append(browse.Errors, http.StatusNotImplemented)
	Register(reg, withOrigins(browse, grantedCatalogRead),
		func(ctx context.Context, in *CatalogBrowseInput) (*CatalogBrowseOutput, error) {
			return reg.listCatalogItems(ctx, cursors, in)
		})
	groups := viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/audiobook-groups", opListAudiobookGroups, "catalog",
		"Page the authors, narrators, or series of an audiobook library with aggregate stats and cover stacks."))
	groups.Errors = append(groups.Errors, http.StatusNotImplemented)
	Register(reg, withOrigins(groups, grantedCatalogRead),
		func(ctx context.Context, in *AudiobookGroupsInput) (*AudiobookGroupCollectionOutput, error) {
			return reg.listAudiobookGroups(ctx, cursors, in)
		})
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/filters", "getCatalogFilters", "catalog",
		"The facet values available in a scope, for filter menus.")), grantedCatalogRead), reg.getCatalogFilters)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/filters/search", "searchCatalogFacet", "catalog",
		"Typeahead over one facet of a scope, with title counts.")), grantedCatalogRead), reg.searchCatalogFacet)
	query := humaOp(http.MethodPost, Prefix+"/catalog/query", opQueryCatalogItems, "catalog",
		"Page the catalog by a JSON rule-group query; the body form of the browse.")
	query.DefaultStatus = http.StatusOK
	queryOperation := viewerOperation(query)
	queryOperation.RetrySafety = RetrySafetyNaturalIdempotent
	queryOperation.Errors = append(queryOperation.Errors, http.StatusNotImplemented)
	Register(reg, withOrigins(queryOperation, grantedCatalogRead), func(ctx context.Context, in *CatalogQueryInput) (*CatalogBrowseOutput, error) {
		return reg.queryCatalogItems(ctx, cursors, in)
	})
	registerCatalogItemsBatch(reg)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}", "getCatalogItem", "catalog",
		"The detail page of one item, with the viewer's state.")), grantedCatalogRead), reg.getCatalogItem)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}/episodes", "listCatalogItemEpisodes", "catalog",
		"The episodes of a season item.")), grantedCatalogRead), reg.listCatalogItemEpisodes)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}/unavailable-episodes", "listCatalogItemUnavailableEpisodes", "catalog",
		"The episodes of a season item that no library has a file for, aired or not, in episode order: episodes still to air and aired ones still missing. Only episodes with an air_date are listed; a client compares it with its own local date to tell the two apart. still_is_episode_still tells an episode's own still from series artwork.")), grantedCatalogRead), reg.listCatalogItemUnavailableEpisodes)
	registerCatalogItemRequestState(reg)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}/manga-files", "listCatalogItemMangaFiles", "catalog",
		"The chapter files of a manga series, as file descriptors.")), grantedCatalogRead), reg.listCatalogItemMangaFiles)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/items/{id}/versions", "listCatalogItemVersions", "catalog",
		"The playable file versions of an item.")), grantedCatalogRead), reg.listCatalogItemVersions)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/series/{id}/seasons", "listSeriesSeasons", "catalog",
		"The seasons of a series with the viewer's rollups.")), grantedCatalogRead), reg.listSeriesSeasons)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/series/{id}/seasons/{num}", "getSeriesSeason", "catalog",
		"One season of a series by number.")), grantedCatalogRead), reg.getSeriesSeason)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/series/{id}/seasons/{num}/episodes", "listSeasonEpisodes", "catalog",
		"The episodes of one season of a series by number.")), grantedCatalogRead), reg.listSeasonEpisodes)
	registerCatalogActions(reg)
	registerPersonMissingTitles(reg)
	registerRatingsCapability(reg)
	registerUnavailableEpisodesCapability(reg)
}

// --- helpers ---

func (reg *Registry) catalogBrowse() (CatalogBrowseService, *Problem) {
	if reg.deps.CatalogBrowse == nil || reg.deps.CatalogAccess == nil {
		return nil, unavailable("catalog")
	}
	return reg.deps.CatalogBrowse, nil
}

func (reg *Registry) catalogItems() (CatalogItemService, *Problem) {
	if reg.deps.CatalogItems == nil || reg.deps.CatalogAccess == nil {
		return nil, unavailable("catalog")
	}
	return reg.deps.CatalogItems, nil
}

// itemViewer resolves the caller into the seams' viewer: identity from the
// context, access policy from the access seam, artwork size and
// presentation hints from the query. The filter carries no device id; reads
// that resolve device-scoped preferences use itemViewerOnDevice.
func (reg *Registry) itemViewer(ctx context.Context, art imagesize.Request, libraryID, fileID ID) (handlers.ItemViewer, *Problem) {
	return reg.itemViewerOnDevice(ctx, "", art, libraryID, fileID)
}

// itemViewerOnDevice is itemViewer for the caller's declared
// X-Silo-Device-Id, so device-scoped playback preferences resolve as they
// do on v1 and in getWatchState. The id is clamped like v1's header read.
func (reg *Registry) itemViewerOnDevice(ctx context.Context, deviceID string, art imagesize.Request, libraryID, fileID ID) (handlers.ItemViewer, *Problem) {
	_, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return handlers.ItemViewer{}, p
	}
	opts, p := reg.itemAccessOptions(ctx, libraryID, fileID)
	if p != nil {
		return handlers.ItemViewer{}, p
	}
	opts.DeviceID = handlers.NewDeviceMetadata(deviceID, "", "").DeviceID
	filter, err := reg.deps.CatalogAccess.ContextAccessFilter(ctx, opts)
	if err != nil {
		return handlers.ItemViewer{}, NewProblem(TypeInternalError, "An unexpected error occurred.")
	}
	filter.ImageSize = art.Size
	filter.ImageWidths = art.Widths
	return handlers.ItemViewer{Access: filter, ProfileID: profileID, IncludeCardAvailability: cardAvailabilityWanted(ctx)}, nil
}

// itemAccessOptions parses the presentation hints of an item read: the
// library it is viewed in and the version the viewer selected.
func (reg *Registry) itemAccessOptions(ctx context.Context, libraryID, fileID ID) (handlers.AccessFilterOptions, *Problem) {
	var opts handlers.AccessFilterOptions
	if libraryID != "" {
		n, p := libraryID.positive("query.library_id")
		if p != nil {
			return handlers.AccessFilterOptions{}, p
		}
		opts.PresentationLibraryID = &n
		opts.ScopeFilesToLibrary = reg.versionsScopedToLibrary(ctx)
		opts.SeriesLibraryCoversEpisodes = true
	}
	if fileID != "" {
		n, p := fileID.positive("query.file_id")
		if p != nil {
			return handlers.AccessFilterOptions{}, p
		}
		opts.SelectedFileID = n
	}
	return opts, nil
}

// readWithLibraryFallback runs read with the request's library_id and, when
// that read finds nothing, once more as if no library_id were sent. library_id
// picks how a title is presented, not whether the viewer may open it: a server
// collection holds titles from several libraries, and a client browsing it
// sends the library it opened it from. The second read keeps every access rule
// of the first, so a title the viewer may not open stays not found.
func readWithLibraryFallback[T any](filter catalogpkg.AccessFilter, read func(catalogpkg.AccessFilter) (T, error)) (T, error) {
	out, err := read(filter)
	if err == nil || filter.PresentationLibraryID == nil || serviceProblem(err).Status != http.StatusNotFound {
		return out, err
	}
	return read(filter.WithoutPresentationLibrary())
}

// readViewerWithLibraryFallback is readWithLibraryFallback for a read that
// takes the viewer.
func readViewerWithLibraryFallback[T any](viewer handlers.ItemViewer, read func(handlers.ItemViewer) (T, error)) (T, error) {
	return readWithLibraryFallback(viewer.Access, func(filter catalogpkg.AccessFilter) (T, error) {
		viewer.Access = filter
		return read(viewer)
	})
}

// versionsScopedToLibrary reads catalog.scope_versions_to_library. A read
// failure keeps the default (off) rather than failing the catalog read: the
// setting only narrows a document, it never protects one.
func (reg *Registry) versionsScopedToLibrary(ctx context.Context) bool {
	if reg.deps.CatalogSettings == nil {
		return false
	}
	value, err := reg.deps.CatalogSettings.Get(ctx, config.CatalogScopeVersionsToLibrarySettingKey)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(value), "true")
}

// ratingSelection is the set of external rating sources the administrator
// shows (IMDb and TMDB always).
func (reg *Registry) ratingSelection(ctx context.Context) ratingsources.Selection {
	return reg.deps.RatingSources.Selection(ctx)
}

// positive parses a canonical decimal ID that must name a positive integer.
func (id ID) positive(location string) (int, *Problem) {
	n, err := intOfID(id)
	if err != nil || n <= 0 || strconv.Itoa(n) != string(id) {
		return 0, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: location, Code: codeInvalid, Detail: "expected a positive integer identifier"})
	}
	return n, nil
}

// catalogProblem maps a seam failure: a bad_request from the resolver is a
// 422 at location, a search deadline is a dependency problem with a retry
// hint, the rest follow the status.
func catalogProblem(err error, location string) *Problem {
	if errors.Is(err, catalogpkg.ErrCatalogStorageUnsupported) {
		return NewProblem(TypeCapabilityUnsupported, "The selected user storage does not support this catalog query.")
	}
	if errors.Is(err, catalogpkg.ErrCatalogCursorChanged) {
		return NewProblem(TypeInvalidCursor, "The catalog source changed. Restart from the first page.")
	}
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusNotImplemented:
			return NewProblem(TypeCapabilityUnsupported, apiErr.Message)
		case http.StatusServiceUnavailable:
			if apiErr.Code == "catalog_storage_unsupported" {
				return NewProblem(TypeCapabilityUnsupported, "The selected user storage does not support this catalog query.")
			}
		case http.StatusBadRequest:
			if apiErr.Code == "catalog_cursor_changed" {
				return NewProblem(TypeInvalidCursor, "The catalog source changed. Restart from the first page.")
			}
			return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: location, Code: codeInvalid, Detail: apiErr.Message})
		case http.StatusGatewayTimeout:
			return NewProblem(TypeDependencyUnavailable, apiErr.Message).WithRetryAfter(5)
		}
	}
	if errors.Is(err, context.Canceled) {
		return NewProblem(TypeInternalError, "The request was canceled.")
	}
	return serviceProblem(err)
}

// catalogValues renders the browse input in the catalog parser's grammar
// so v2 and v1 build the same CatalogRequest from the same choices.
func (in *CatalogBrowseInput) catalogValues() (url.Values, *Problem) {
	v := url.Values{}
	if in.LibraryID != "" {
		if _, p := in.LibraryID.positive("query.library_id"); p != nil {
			return nil, p
		}
	}
	set := func(k, s string) {
		if s != "" {
			v.Set(k, s)
		}
	}
	set("source", in.Source)
	set("scope", in.Scope)
	set("section_id", in.SectionID)
	set("library_id", string(in.LibraryID))
	set("collection_id", in.CollectionID)
	set("person_id", string(in.PersonID))
	set("q", in.Q)
	set("name_prefix", in.NamePrefix)
	set("match", in.Match)
	if in.QueryLimit > 0 {
		v.Set("query_limit", strconv.Itoa(in.QueryLimit))
	}
	set("type", in.Type)
	set("genre", in.Genre)
	set("status", in.Status)
	if in.YearMin > 0 {
		v.Set("year_min", strconv.Itoa(in.YearMin))
	}
	if in.YearMax > 0 {
		v.Set("year_max", strconv.Itoa(in.YearMax))
	}
	if len(in.ContentRating) > 0 {
		v.Set("content_rating", strings.Join(in.ContentRating, ","))
	}
	if in.Sort != "" {
		fields := catalogSortFields()
		if (in.Source == "" || in.Source == string(catalogpkg.CatalogSourceQuery)) && strings.TrimSpace(in.Q) != "" {
			fields = append(fields, "relevance")
		}
		terms, p := ParseSort(in.Sort, fields)
		if p != nil {
			return nil, p
		}
		if len(terms) != 1 {
			return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationQuerySort, Code: codeInvalidSortField, Detail: "the catalog sorts by one field at a time"})
		}
		v.Set("sort", terms[0].Field)
		if terms[0].Desc {
			v.Set("order", "desc")
		} else {
			v.Set("order", "asc")
		}
	}
	if in.SkipTotal {
		v.Set("include_total", "false")
	}
	return v, nil
}

// dropHiddenRatingSort removes an explicit sort by a rating clients are not
// shown, so the browse orders as if no sort was asked for (the saved or
// default order, reported as effective_sort) instead of ranking titles by a
// score their cards leave out.
func dropHiddenRatingSort(values url.Values, sel ratingsources.Selection) {
	if catalogpkg.HiddenRatingSort(sel, values.Get("sort")) {
		values.Del("sort")
		values.Del("order")
	}
}

// catalogSortFields is the sort allowlist: every field the query executor
// sorts by, personalized ones included, since the browse always has a
// profile.
func catalogSortFields() []string {
	set := catalogpkg.QuerySortFieldSet(true)
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	return out
}

func (in *CatalogFiltersInput) catalogValues() url.Values {
	v := url.Values{}
	set := func(k, s string) {
		if s != "" {
			v.Set(k, s)
		}
	}
	set("source", in.Source)
	set("scope", in.Scope)
	set("section_id", in.SectionID)
	set("library_id", string(in.LibraryID))
	set("collection_id", in.CollectionID)
	set("person_id", string(in.PersonID))
	set("type", in.Type)
	return v
}

// catalogRequest parses the scope and adds library_ids to the libraries it
// names, sorted and without repeats, so one set of libraries shares one
// cached facet value list in whatever order a client sends it. The resolver
// intersects them with the viewer's libraries, so they can narrow a scope
// but never widen it.
func (in *CatalogFiltersInput) catalogRequest() (catalogpkg.CatalogRequest, *Problem) {
	req, p := parseCatalogRequest(in.catalogValues())
	if p != nil || len(in.LibraryIDs) == 0 {
		return req, p
	}
	if req.Source == catalogpkg.CatalogSourceSection {
		return catalogpkg.CatalogRequest{}, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: "query.library_ids", Code: codeInvalid, Detail: "library_ids does not apply to source=section"})
	}
	for _, id := range in.LibraryIDs {
		n, p := id.positive("query.library_ids")
		if p != nil {
			return catalogpkg.CatalogRequest{}, p
		}
		req.Query.LibraryIDs = append(req.Query.LibraryIDs, n)
	}
	slices.Sort(req.Query.LibraryIDs)
	req.Query.LibraryIDs = slices.Compact(req.Query.LibraryIDs)
	return req, nil
}

// parseCatalogRequest runs the shared parser and reports its refusal as a
// 422 on the query parameter the message names; the source when it names
// none, since the source decides what the rest must carry.
func parseCatalogRequest(values url.Values) (catalogpkg.CatalogRequest, *Problem) {
	req, err := catalogpkg.ParseCatalogRequest(values)
	if err != nil {
		location := "query.source"
		for _, name := range []string{"section_id", "collection_id", "person_id", "library_id", "scope", "groups"} {
			if strings.Contains(err.Error(), name) {
				location = "query." + name
				break
			}
		}
		if errors.Is(err, catalogpkg.ErrSearchMediaScopeSource) {
			location = "query.type"
		}
		return catalogpkg.CatalogRequest{}, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: location, Code: codeInvalid, Detail: err.Error()})
	}
	return req, nil
}

// --- handlers ---

func (reg *Registry) listCatalogItems(ctx context.Context, cursors *Cursors, in *CatalogBrowseInput) (*CatalogBrowseOutput, error) {
	svc, p := reg.catalogBrowse()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), "", "")
	if p != nil {
		return nil, p
	}
	security := strconv.Itoa(claimsFrom(ctx).UserID) + "/" + viewer.ProfileID + "/" + viewerScopeDigest(ctx)
	return reg.browseCatalog(ctx, cursors, svc, viewer, security, in)
}

// browseCatalog pages the catalog as viewer sees it. security is the
// viewer's cursor binding (CursorScope.Security), so a page cursor never
// continues under another viewer or another access policy.
func (reg *Registry) browseCatalog(ctx context.Context, cursors *Cursors, svc CatalogBrowseService, viewer handlers.ItemViewer, security string, in *CatalogBrowseInput) (*CatalogBrowseOutput, error) {
	// Every page carries a window cursor, so without a signing secret no
	// page can be answered: refuse before resolving anything.
	if p := cursors.Unconfigured(); p != nil {
		return nil, p
	}
	values, p := in.catalogValues()
	if p != nil {
		return nil, p
	}
	sel := reg.ratingSelection(ctx)
	dropHiddenRatingSort(values, sel)
	req, p := parseCatalogRequest(values)
	if p != nil {
		return nil, p
	}
	if in.Groups != "" {
		var groups []CatalogQueryGroup
		decoder := json.NewDecoder(strings.NewReader(in.Groups))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&groups); err != nil || !json.Valid([]byte(in.Groups)) {
			return nil, NewProblem(TypeValidationFailed, "Invalid structured filters.").WithErrors(ProblemError{Location: locationQueryGroups, Code: codeInvalid, Detail: "expected a JSON array of rule groups"})
		}
		req.Query.Groups = append(req.Query.Groups, catalogQueryGroups(groups)...)
		canonical, _ := json.Marshal(groups)
		values.Set("groups", string(canonical))
		if err := req.ValidateQueryDefinition(); err != nil {
			return nil, NewProblem(TypeValidationFailed, "Invalid structured filters.").WithErrors(ProblemError{Location: locationQueryGroups, Code: codeInvalid, Detail: err.Error()})
		}
	}
	operationID := in.operationID
	if operationID == "" {
		operationID = opListCatalogItems
	}
	values.Del("include_total")
	values.Set("limit", strconv.Itoa(in.Limit))
	scope := CursorScope{
		OperationID: operationID,
		Security:    security,
		Filter:      values.Encode() + "&group=" + in.Group + "&image_size=" + in.ImageSize + in.widthsCursorFilter(),
		Sort:        req.Query.Sort.Field + "," + req.Query.Sort.Order,
		Tiebreaker:  tiebreakerOffset,
	}
	var pos catalogBrowsePosition
	if in.Cursor != "" {
		if p := cursors.Decode(scope, in.Cursor, &pos); p != nil {
			return nil, p
		}
		if pos.Snapshot != "" {
			if t, err := time.Parse(time.RFC3339Nano, pos.Snapshot); err == nil {
				req.SnapshotAt = &t
			}
		}
	}
	req.Offset = pos.Offset
	if in.Seek > 0 {
		req.Seek = new(in.Seek)
		req.Offset = in.Seek
	}
	req.CursorPaging = true
	req.After = pos.After
	req.ResolvedSort = pos.Sort
	req.Limit = in.Limit
	view, err := svc.Browse(ctx, viewer, req, in.Group == "work")
	if err != nil {
		return nil, catalogProblem(err, "query.source")
	}
	if view.ResolvedSort != nil {
		req.ResolvedSort = view.ResolvedSort
	} else if view.EffectiveSort != nil {
		req.ResolvedSort = &catalogpkg.QuerySort{Field: view.EffectiveSort.Field, Order: view.EffectiveSort.Order}
	}
	next := ""
	if view.HasMore {
		next, err = cursors.Encode(scope, catalogBrowsePosition{Offset: req.Offset + len(view.Items), Snapshot: view.Snapshot, After: view.Next, Sort: req.ResolvedSort})
		if err != nil {
			return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
		}
	}
	items := make([]CatalogItem, 0, len(view.Items))
	for _, item := range view.Items {
		items = append(items, catalogItemOfListing(item, sel))
	}
	reg.attachCustomOverlays(ctx, viewer.Access, catalogItemPtrs(items)...)
	window, err := cursors.Encode(scope, catalogBrowsePosition{Snapshot: view.Snapshot, Sort: req.ResolvedSort, After: view.CursorScope})
	if err != nil {
		return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
	}
	out := CatalogBrowseCollection{WindowCursor: window, Collection: Paginated(items, next), Total: view.Total, TotalExact: view.TotalExact}
	if d := view.SearchDiagnostics; d != nil {
		out.SearchDiagnostics = &CatalogSearchDiagnostics{Provider: d.Provider, Mode: d.Mode, SemanticUsed: d.SemanticUsed, FallbackReason: d.FallbackReason, IndexPendingUpdates: d.IndexPendingUpdates}
		out.SearchDiagnostics.ResultWindowLimit = d.ResultWindowLimit
		if d.SessionExpiresAt != nil {
			out.SearchDiagnostics.SessionExpiresAt = new(NewInstant(*d.SessionExpiresAt))
		}
	}
	if s := view.EffectiveSort; s != nil {
		out.EffectiveSort = &CatalogEffectiveSort{Field: s.Field, Order: s.Order}
	}
	return &CatalogBrowseOutput{Body: out}, nil
}

func (reg *Registry) listAudiobookGroups(ctx context.Context, cursors *Cursors, in *AudiobookGroupsInput) (*AudiobookGroupCollectionOutput, error) {
	svc, p := reg.catalogBrowse()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), "", "")
	if p != nil {
		return nil, p
	}
	libraryID, p := in.LibraryID.positive("query.library_id")
	if p != nil {
		return nil, p
	}
	groupBy, _ := catalogpkg.ParseAudiobookGroupBy(in.GroupBy)
	claims := claimsFrom(ctx)
	scope := CursorScope{
		OperationID: opListAudiobookGroups,
		Security:    strconv.Itoa(claims.UserID) + "/" + viewer.ProfileID + "/" + viewerScopeDigest(ctx),
		Filter:      "library_id=" + strconv.Itoa(libraryID) + "&group_by=" + in.GroupBy + "&q=" + in.Q + "&image_size=" + in.ImageSize + in.widthsCursorFilter() + "&limit=" + strconv.Itoa(in.Limit),
		Sort:        in.Sort,
		Tiebreaker:  "group_key",
	}
	var after *catalogpkg.AudiobookGroupCursor
	if in.Cursor != "" {
		after = new(catalogpkg.AudiobookGroupCursor)
		if p := cursors.Decode(scope, in.Cursor, after); p != nil {
			return nil, p
		}
	}
	query := catalogpkg.AudiobookGroupsQuery{
		LibraryID: libraryID, GroupBy: groupBy, SearchPrefix: strings.TrimSpace(in.Q),
		IncludeTotal: !in.SkipTotal,
		Sort:         in.Sort, Limit: in.Limit, CursorPaging: true, After: after,
	}
	view, err := svc.AudiobookGroups(ctx, viewer, query)
	if err != nil {
		return nil, catalogProblem(err, "query.library_id")
	}
	next := ""
	if view.HasMore {
		if view.Next == nil {
			return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
		}
		next, err = cursors.Encode(scope, view.Next)
		if err != nil {
			return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
		}
	}
	groups := make([]AudiobookGroup, 0, len(view.Groups))
	for _, g := range view.Groups {
		groups = append(groups, AudiobookGroup{Name: g.Name, ItemCount: g.ItemCount, TotalDurationSeconds: g.TotalDurationSeconds,
			InProgressCount: g.InProgressCount, FinishedCount: g.FinishedCount, PosterURLs: NonNil(g.PosterURLs)})
	}
	return &AudiobookGroupCollectionOutput{Body: AudiobookGroupCollection{Collection: Paginated(groups, next), Total: view.Total, TotalExact: view.TotalExact}}, nil
}

func (reg *Registry) getCatalogFilters(ctx context.Context, in *CatalogFiltersInput) (*CatalogFiltersOutput, error) {
	svc, p := reg.catalogBrowse()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	return catalogFilters(ctx, svc, viewer, in)
}

// catalogFilters answers the facet document of a scope as viewer sees it.
func catalogFilters(ctx context.Context, svc CatalogBrowseService, viewer handlers.ItemViewer, in *CatalogFiltersInput) (*CatalogFiltersOutput, error) {
	req, p := in.catalogRequest()
	if p != nil {
		return nil, p
	}
	view, err := svc.Filters(ctx, viewer, req, !in.SkipTechnical)
	if err != nil {
		return nil, catalogProblem(err, "query.source")
	}
	out := CatalogFilters{
		Genres: NonNil(view.Genres), Studios: NonNil(view.Studios), Networks: NonNil(view.Networks), Countries: NonNil(view.Countries),
		OriginalLanguages: NonNil(view.OriginalLanguages), ContentRatings: NonNil(view.ContentRatings),
		Authors: NonNil(view.Authors), Narrators: NonNil(view.Narrators), Series: NonNil(view.Series),
	}
	if view.Resolutions != nil {
		out.Technical = &CatalogTechnicalFilters{Resolutions: NonNil(*view.Resolutions), AudioLanguages: NonNil(*view.AudioLanguages), SubtitleLanguages: NonNil(*view.SubtitleLanguages)}
	}
	return &CatalogFiltersOutput{Body: out}, nil
}

func (reg *Registry) searchCatalogFacet(ctx context.Context, in *CatalogFacetSearchInput) (*CatalogFacetMatchesOutput, error) {
	svc, p := reg.catalogBrowse()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	req, p := in.catalogRequest()
	if p != nil {
		return nil, p
	}
	view, err := svc.SearchFacet(ctx, viewer, req, in.Facet, in.Q, in.Limit)
	if err != nil {
		return nil, catalogProblem(err, "query.facet")
	}
	values := make([]CatalogFacetValue, len(view.Values))
	for i, v := range view.Values {
		values[i] = CatalogFacetValue{Value: v.Value, Count: v.Count}
	}
	return &CatalogFacetMatchesOutput{Body: CatalogFacetMatches{
		Matches: NonNil(view.Matches), HasMore: view.HasMore,
		Values: values, ValuesHasMore: view.ValuesHasMore,
	}}, nil
}

func (reg *Registry) queryCatalogItems(ctx context.Context, cursors *Cursors, in *CatalogQueryInput) (*CatalogBrowseOutput, error) {
	browse, p := in.browseInput(opQueryCatalogItems)
	if p != nil {
		return nil, p
	}
	return withQueryBodyLocations(reg.listCatalogItems(ctx, cursors, browse))
}

// browseInput is the listCatalogItems form of a query body; operationID
// keys its cursors.
func (in *CatalogQueryInput) browseInput(operationID string) (*CatalogBrowseInput, *Problem) {
	body := in.Body
	limit := body.Limit
	if limit == 0 {
		limit = 50
	}
	sort := body.Sort
	if body.Order == "desc" && sort != "" {
		sort = "-" + sort
	}
	groups, err := json.Marshal(body.Groups)
	if err != nil {
		return nil, NewProblem(TypeValidationFailed, "Invalid structured filters.")
	}
	return &CatalogBrowseInput{
		Source: body.Source, Scope: body.Scope, SectionID: body.SectionID,
		LibraryID: body.LibraryID, CollectionID: body.CollectionID, PersonID: body.PersonID,
		Q: body.Q, NamePrefix: body.NamePrefix, Match: body.Match, Type: body.Type,
		Sort: sort, Group: body.Group, SkipTotal: body.SkipTotal, ArtworkQuery: in.ArtworkQuery,
		LimitParam: LimitParam{Limit: limit}, Cursor: body.Cursor, Groups: string(groups),
		QueryLimit: body.QueryLimit, Seek: body.Seek, operationID: operationID,
	}, nil
}

// withQueryBodyLocations reports a browse problem on the body members a
// query sent rather than on the query parameters the browse reads.
func withQueryBodyLocations(output *CatalogBrowseOutput, err error) (*CatalogBrowseOutput, error) {
	if p, ok := errors.AsType[*Problem](err); ok {
		for i := range p.Errors {
			if strings.HasPrefix(p.Errors[i].Location, "query.") && !isArtworkQueryLocation(p.Errors[i].Location) {
				p.Errors[i].Location = "body." + strings.TrimPrefix(p.Errors[i].Location, "query.")
			}
		}
	}
	return output, err
}

func (reg *Registry) getCatalogItem(ctx context.Context, in *CatalogItemDeviceInput) (*CatalogItemDetailOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewerOnDevice(ctx, in.DeviceID, in.Artwork(), in.LibraryID, in.FileID)
	if p != nil {
		return nil, p
	}
	return reg.catalogItemDetail(ctx, svc, viewer, in.ID)
}

// catalogItemDetail answers the detail page of item id as viewer sees it.
func (reg *Registry) catalogItemDetail(ctx context.Context, svc CatalogItemService, viewer handlers.ItemViewer, id string) (*CatalogItemDetailOutput, error) {
	detail, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) (*catalogpkg.ItemDetail, error) {
		viewer = v
		return svc.ItemDetail(ctx, v, id)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	out := catalogItemDetailOf(detail, reg.ratingSelection(ctx))
	reg.attachCustomOverlays(ctx, viewer.Access, &out.CatalogItem)
	if reg.deps.ThemeSongs != nil && (detail.Type == themeOwnerMovie || detail.Type == themeOwnerSeries || detail.Type == themeOwnerSeason || detail.Type == themeOwnerEpisode) {
		// The detail authorized the item under the same filter and carries
		// its owner fields, so the theme lookup repeats neither.
		themes, err := reg.deps.ThemeSongs.Discover(ctx, themeItemOf(detail), true, viewer.Access)
		if err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "catalog theme lookup failed", "component", "apiv2", "item_id", id, "error", err)
			return &CatalogItemDetailOutput{Body: out}, nil
		}
		out.Themes = &ThemeSongSet{OwnerID: themes.OwnerID, Items: []ThemeSong{}}
		for _, song := range themes.Items {
			out.Themes.Items = append(out.Themes.Items, ThemeSong(song))
		}
	}
	return &CatalogItemDetailOutput{Body: out}, nil
}

// themeItemOf is the theme owner a movie, series, season, or episode detail
// describes. A movie or series is its own series.
func themeItemOf(d *catalogpkg.ItemDetail) themesongs.Item {
	item := themesongs.Item{ID: d.ContentID, Type: d.Type, SeriesID: d.SeriesID, SeasonID: d.SeasonID}
	if d.Type == themeOwnerMovie || d.Type == themeOwnerSeries {
		item.SeriesID = d.ContentID
	}
	if d.SeasonNumber != nil {
		item.SeasonNumber = *d.SeasonNumber
	}
	return item
}

func (reg *Registry) listCatalogItemVersions(ctx context.Context, in *CatalogItemDeviceInput) (*FileVersionCollectionOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewerOnDevice(ctx, in.DeviceID, in.Artwork(), in.LibraryID, in.FileID)
	if p != nil {
		return nil, p
	}
	versions, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) ([]catalogpkg.FileVersion, error) {
		return svc.ItemVersions(ctx, v, in.ID)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &FileVersionCollectionOutput{Body: FileVersionCollection{Collection: NewCollection(fileVersionsOf(versions))}}, nil
}

func (reg *Registry) listCatalogItemMangaFiles(ctx context.Context, in *CatalogItemInput) (*MangaFilesOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), in.LibraryID, in.FileID)
	if p != nil {
		return nil, p
	}
	files, err := svc.MangaFiles(ctx, viewer, in.ID)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items := make([]MangaChapterFile, 0, len(files.Files))
	for _, f := range files.Files {
		items = append(items, MangaChapterFile{ContentID: f.ContentID, Title: f.Title, ChapterIndex: f.ChapterIndex, Volume: f.Volume,
			FilePath: f.FilePath, FileName: f.FileName, FileSize: f.FileSize, Container: f.Container})
	}
	return &MangaFilesOutput{Body: MangaFiles{Collection: NewCollection(items), FolderPaths: files.FolderPaths}}, nil
}

func (reg *Registry) listCatalogItemEpisodes(ctx context.Context, in *CatalogItemInput) (*EpisodeCollectionOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), in.LibraryID, in.FileID)
	if p != nil {
		return nil, p
	}
	episodes, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) ([]handlers.EpisodeView, error) {
		return svc.ItemEpisodes(ctx, v, in.ID)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &EpisodeCollectionOutput{Body: EpisodeCollection{Collection: NewCollection(episodesOf(episodes))}}, nil
}

func (reg *Registry) listCatalogItemUnavailableEpisodes(ctx context.Context, in *CatalogItemInput) (*EpisodeCollectionOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	if !reg.unavailableEpisodesShown(ctx) {
		return &EpisodeCollectionOutput{Body: EpisodeCollection{Collection: NewCollection([]Episode{})}}, nil
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), in.LibraryID, in.FileID)
	if p != nil {
		return nil, p
	}
	episodes, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) ([]handlers.EpisodeView, error) {
		return svc.ItemUnavailableEpisodes(ctx, v, in.ID)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &EpisodeCollectionOutput{Body: EpisodeCollection{Collection: NewCollection(episodesOf(episodes))}}, nil
}

func (reg *Registry) listSeriesSeasons(ctx context.Context, in *CatalogSeasonsInput) (*SeasonCollectionOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), in.LibraryID, "")
	if p != nil {
		return nil, p
	}
	seasons, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) ([]handlers.SeasonView, error) {
		return svc.SeriesSeasons(ctx, v, in.ID, in.IncludeArtwork)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	items := make([]Season, 0, len(seasons))
	for _, s := range seasons {
		items = append(items, seasonOf(s))
	}
	return &SeasonCollectionOutput{Body: SeasonCollection{Collection: NewCollection(items)}}, nil
}

func (reg *Registry) getSeriesSeason(ctx context.Context, in *CatalogSeasonInput) (*SeasonOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), in.LibraryID, "")
	if p != nil {
		return nil, p
	}
	season, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) (handlers.SeasonView, error) {
		return svc.SeriesSeason(ctx, v, in.ID, in.Number)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &SeasonOutput{Body: seasonOf(season)}, nil
}

func (reg *Registry) listSeasonEpisodes(ctx context.Context, in *CatalogSeasonInput) (*EpisodeCollectionOutput, error) {
	svc, p := reg.catalogItems()
	if p != nil {
		return nil, p
	}
	viewer, p := reg.itemViewer(ctx, in.Artwork(), in.LibraryID, "")
	if p != nil {
		return nil, p
	}
	episodes, err := readViewerWithLibraryFallback(viewer, func(v handlers.ItemViewer) ([]handlers.EpisodeView, error) {
		return svc.SeasonEpisodes(ctx, v, in.ID, in.Number)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &EpisodeCollectionOutput{Body: EpisodeCollection{Collection: NewCollection(episodesOf(episodes))}}, nil
}

// --- renderers ---

func watchRollupOf(d *catalogpkg.SeasonUserData) *WatchRollup {
	if d == nil {
		return nil
	}
	out := &WatchRollup{PositionSeconds: d.PositionSeconds, DurationSeconds: d.DurationSeconds, IsInProgress: d.IsInProgress,
		WatchedCount: d.WatchedCount, UnplayedCount: d.UnplayedCount, InProgressCount: d.InProgressCount, Played: d.Played,
		LastResolution: d.LastResolution, LastHDR: d.LastHDR, LastCodecVideo: d.LastCodecVideo, LastEditionKey: d.LastEditionKey}
	if d.LastFileID != nil {
		out.LastFileID = IDFromInt(int64(*d.LastFileID))
	}
	return out
}

func idOfPositive(n int) ID {
	if n > 0 {
		return IDFromInt(int64(n))
	}
	return ""
}

func fileVersionOf(v catalogpkg.FileVersion) FileVersion {
	return FileVersion{
		FileID: IDFromInt(int64(v.FileID)), FileName: v.FileName, FilePath: v.FilePath, Resolution: v.Resolution, CodecVideo: v.CodecVideo,
		CodecAudio: v.CodecAudio, HDR: v.HDR, Container: v.Container, FileSize: v.FileSize, Duration: v.Duration, Bitrate: v.Bitrate,
		AddedAt: NewInstant(v.AddedAt), EditionRaw: v.EditionRaw, EditionKey: v.EditionKey, PresentationKind: v.PresentationKind,
		PresentationGroupKey: v.PresentationGroupKey, PresentationPartIndex: v.PresentationPartIndex, PresentationPartTotal: v.PresentationPartTotal,
		MultiEpisodeStart: v.MultiEpisodeStart, MultiEpisodeEnd: v.MultiEpisodeEnd, EffectiveAudioTrackIndex: v.EffectiveAudioTrackIndex,
		EffectiveAudioLanguage: v.EffectiveAudioLanguage, VideoTracks: videoTracksOf(v.VideoTracks), AudioTracks: v.AudioTracks, SubtitleTracks: v.SubtitleTracks,
		Chapters: v.Chapters, Intro: v.Intro, Credits: v.Credits, Recap: v.Recap, Preview: v.Preview,
	}
}

// videoTracksOf leaves out the stored picture buffer, which only the playback
// planner reads. The input is a shared catalog value, so it copies.
func videoTracksOf(tracks []models.VideoTrack) []models.VideoTrack {
	out := slices.Clone(tracks)
	for i := range out {
		out[i].MaxDecPicBuffering = nil
	}
	return out
}

func fileVersionsOf(vs []catalogpkg.FileVersion) []FileVersion {
	out := make([]FileVersion, 0, len(vs))
	for _, v := range vs {
		out = append(out, fileVersionOf(v))
	}
	return out
}

func playbackVariantsOf(vs []catalogpkg.PlaybackVariant) []PlaybackVariant {
	if vs == nil {
		return nil
	}
	out := make([]PlaybackVariant, 0, len(vs))
	for _, v := range vs {
		parts := make([]PlaybackVariantPart, 0, len(v.Parts))
		for _, part := range v.Parts {
			parts = append(parts, PlaybackVariantPart{PartIndex: part.PartIndex, DefaultFileID: idOfPositive(part.DefaultFileID), TotalDuration: part.TotalDuration, Versions: fileVersionsOf(part.Versions)})
		}
		out = append(out, PlaybackVariant{VariantID: v.VariantID, EditionRaw: v.EditionRaw, EditionKey: v.EditionKey, PresentationKind: v.PresentationKind,
			PresentationGroupKey: v.PresentationGroupKey, PartCount: v.PartCount, TotalDuration: v.TotalDuration, DefaultFileID: idOfPositive(v.DefaultFileID), Parts: parts})
	}
	return out
}

// catalogItemCardOf renders the card members of a detail, with every stored
// rating. The detail service does not load the original language or the
// match status, so those card members are empty here as they are in v1.
func catalogItemCardOf(d *catalogpkg.ItemDetail) CatalogItem {
	card := CatalogItem{
		ContentID: d.ContentID, PlayContentID: d.PlayContentID, Type: d.Type, Title: d.Title,
		SeriesID: d.SeriesID, SeriesTitle: d.SeriesTitle, SeasonNumber: d.SeasonNumber, EpisodeNumber: d.EpisodeNumber,
		Year: d.Year, Runtime: d.Runtime, Genres: NonNil(d.Genres), Studios: d.Studios, Networks: d.Networks,
		ContentRating: d.ContentRating, AdvisoryAge: d.AdvisoryAge, AdvisorySource: d.AdvisorySource,
		ShowStatus: d.ShowStatus, EpisodeLabels: d.EpisodeLabels, AirDate: detailCardAirDate(d),
		RatingIMDB: d.RatingIMDB, RatingTMDB: d.RatingTMDB, RatingRTCritic: d.RatingRTCritic, RatingRTAudience: d.RatingRTAudience,
		Overview: d.Overview, ReleaseDate: calendarDatePtr(d.ReleaseDate), LastAirDate: calendarDatePtr(d.LastAirDate),
		PosterURL: d.PosterURL, PosterThumbhash: d.PosterThumbhash, BackdropURL: d.BackdropURL, BackdropThumbhash: d.BackdropThumbhash, LogoURL: d.LogoURL,
		SeriesPosterURL: d.SeriesPosterURL, SeriesPosterThumbhash: d.SeriesPosterThumbhash,
		SeriesBackdropURL: d.SeriesBackdropURL, SeriesBackdropThumbhash: d.SeriesBackdropThumbhash,
		SeasonPosterURL: d.SeasonPosterURL, SeasonPosterThumbhash: d.SeasonPosterThumbhash,
		ImdbID: d.ImdbID, TmdbID: d.TmdbID, TvdbID: d.TvdbID,
		OverlaySummary: catalogOverlayOf(d.OverlaySummary), WorkID: d.WorkID, WorkTitle: d.WorkTitle,
		PendingTranslationLanguage: d.PendingTranslationLanguage, MachineTranslatedFields: d.MachineTranslatedFields,
	}
	if d.Type == themeOwnerEpisode {
		// An episode detail's poster is its still; the still's ThumbHash is
		// served even when its URL doesn't resolve.
		card.PosterIsEpisodeStill = new(d.PosterURL != "" || d.PosterThumbhash != "")
		card.BackdropIsEpisodeStill = new(false)
	}
	if s := d.UserState; s != nil {
		card.UserState = &CatalogItemUserState{Played: s.Played, IsFavorite: s.IsFavorite, InWatchlist: s.InWatchlist, NotInterested: s.NotInterested}
	}
	for _, f := range d.WorkFormats {
		card.WorkFormats = append(card.WorkFormats, CatalogWorkFormat{Type: f.Type, ContentID: f.ContentID, LibraryID: idOfPositive(f.LibraryID)})
	}
	return card
}

// catalogItemDetailOf renders the detail document; the card members come
// from the same detail, so a detail never disagrees with its own card. A
// viewer who curates the item's metadata gets every stored rating, for the
// metadata editor; everyone else gets only the ratings sel shows, as on
// cards.
func catalogItemDetailOf(d *catalogpkg.ItemDetail, sel ratingsources.Selection) CatalogItemDetail {
	card := catalogItemCardOf(d)
	ratingSources := d.RatingSources
	if !d.ViewerCurates {
		card = withShownRatings(card, sel)
		ratingSources = shownRatingSources(ratingSources, sel)
	}
	out := CatalogItemDetail{
		CatalogItem: card, PlaySeasonNumber: d.PlaySeasonNumber,
		SortTitle: d.SortTitle, OriginalTitle: d.OriginalTitle, Tagline: d.Tagline,
		Cast: NonNil(d.Cast), Crew: NonNil(d.Crew), Countries: d.Countries, CustomTags: d.CustomTags, LockedFields: d.LockedFields,
		BannerURL: d.BannerURL, BannerThumbhash: d.BannerThumbhash, ThumbURL: d.ThumbURL, ThumbThumbhash: d.ThumbThumbhash,
		ClearArtURL: d.ClearArtURL, DiscURL: d.DiscURL, BackdropURLs: d.BackdropURLs,
		FirstAirDate: calendarDatePtr(d.FirstAirDate), AirTime: d.AirTime, AirTimezone: d.AirTimezone, SeasonCount: d.SeasonCount, EpisodeCount: d.EpisodeCount,
		AirDate: d.AirDate, IsSpecials: d.IsSpecials, UserData: watchRollupOf(d.SeasonUserData), UserRating: d.UserRating,
		Versions: fileVersionsOf(d.Versions), PlaybackVariants: playbackVariantsOf(d.PlaybackVariants), Videos: d.Videos, RatingSources: catalogRatingSourcesOf(ratingSources), Ratings: catalogRatingsOf(d, sel), Extras: itemExtrasOf(d.Extras),
		FolderPaths: d.FolderPaths, Subtitles: NonNil(d.Subtitles), Intro: d.Intro, Credits: d.Credits, Recap: d.Recap, Preview: d.Preview,
		EffectiveVersionResolution: d.EffectiveVersionResolution,
		EffectiveVersionHDR:        d.EffectiveVersionHDR, EffectiveVersionCodecVideo: d.EffectiveVersionCodecVideo, EffectiveVersionEditionKey: d.EffectiveVersionEditionKey,
		Audiobook: d.Audiobook, Ebook: d.Ebook, Manga: d.Manga,
	}
	if d.EffectiveSubtitleTrackSignature != nil {
		out.EffectiveSubtitleTrackSignature = watchSignatureOf(*d.EffectiveSubtitleTrackSignature)
	}
	if d.HasEffectiveSubtitleLang {
		out.EffectiveSubtitleLanguage = &d.EffectiveSubtitleLanguage
	}
	if d.HasEffectiveSubtitleFallbackLang {
		out.EffectiveSubtitleFallbackLanguage = &d.EffectiveSubtitleFallbackLanguage
	}
	if d.HasEffectiveSubtitleMode {
		out.EffectiveSubtitleMode = &d.EffectiveSubtitleMode
	}
	if d.HasEffectiveShowForcedSubtitles {
		out.EffectiveShowForcedSubtitles = &d.EffectiveShowForcedSubtitles
	}
	if o := d.EpisodeOrder; o != nil {
		out.EpisodeOrder = &SeriesEpisodeOrder{
			Provider: o.Provider, OrderID: o.OrderID, OrderName: o.OrderName, Layout: o.Layout,
			FileOrder: o.FileOrder, CustomArrangement: o.CustomArrangement,
		}
	}
	return out
}

// datePtr renders a stored YYYY-MM-DD string as an optional member.
func datePtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// episodesOf renders episode rows. An episode's ratings come from its IMDb and
// TMDB columns only, which every selection shows, so it needs no rating policy.
func episodesOf(views []handlers.EpisodeView) []Episode {
	out := make([]Episode, 0, len(views))
	for _, e := range views {
		ep := Episode{ContentID: e.ContentID, SeasonNumber: e.SeasonNumber, EpisodeNumber: e.EpisodeNumber, Title: e.Title, Overview: e.Overview,
			AirDate: datePtr(e.AirDate), Runtime: e.Runtime, ImdbID: e.ImdbID, TmdbID: e.TmdbID, TvdbID: e.TvdbID, StillIsEpisodeStill: e.StillIsEpisodeStill, StillURL: e.StillURL, StillThumbhash: e.StillThumbhash,
			Ratings:  builtRatingsOf(ratingsources.Item{IMDB: e.RatingIMDB, TMDB: e.RatingTMDB}, ratingsources.Selection{}),
			UserData: watchRollupOf(e.UserData), OverlaySummary: catalogOverlayOf(e.OverlaySummary), MachineTranslatedFields: e.MachineTranslatedFields, PendingTranslationLanguage: e.PendingTranslationLanguage}
		ep.EpisodeNumberEnd = e.EpisodeNumberEnd
		for _, part := range e.SpannedEpisodes {
			ep.SpannedEpisodes = append(ep.SpannedEpisodes, SpannedEpisode{ContentID: part.ContentID, EpisodeNumber: part.EpisodeNumber, Title: part.Title, Overview: part.Overview,
				MachineTranslatedFields: part.MachineTranslatedFields})
		}
		for _, f := range e.Files {
			ep.Files = append(ep.Files, EpisodeFile{FileID: IDFromInt(int64(f.FileID)), Resolution: f.Resolution, CodecVideo: f.CodecVideo, HDR: f.HDR,
				AudioChannels: f.AudioChannels, Container: f.Container, FileSize: f.FileSize, Unreadable: f.Unreadable})
		}
		out = append(out, ep)
	}
	return out
}

func seasonOf(s handlers.SeasonView) Season {
	return Season{ContentID: s.ContentID, PlayContentID: s.PlayContentID, SeasonNumber: s.SeasonNumber, IsSpecials: s.IsSpecials, Title: s.Title,
		Overview: s.Overview, AirDate: datePtr(s.AirDate), EpisodeCount: s.EpisodeCount, PosterURL: s.PosterURL, PosterThumbhash: s.PosterThumbhash,
		UserData: watchRollupOf(s.UserData), Availability: catalogAvailabilityOf(s.Availability), MachineTranslatedFields: s.MachineTranslatedFields}
}

// detailCardAirDate is an episode's air date on a card built from its detail,
// sent only for a date-labeled series, as on section cards.
func detailCardAirDate(d *catalogpkg.ItemDetail) *string {
	if d.EpisodeLabels == "" || d.Type != "episode" || d.AirDate == nil {
		return nil
	}
	return datePtr(calendarDate(*d.AirDate))
}

// SeriesEpisodeOrder names the episode order a series shows, so a client can
// label it ("TVDB DVD Order · Absolute").
type SeriesEpisodeOrder struct {
	Provider          string `json:"provider" doc:"tvdb or tmdb; empty follows the library's provider" example:"tvdb"`
	OrderID           string `json:"order_id" doc:"The provider's order; empty is its default" example:"dvd"`
	OrderName         string `json:"order_name" doc:"The order's name as the provider gave it; empty for the default order" example:"DVD Order"`
	Layout            string `json:"layout" doc:"seasons, absolute or custom; treat an unknown value as seasons" example:"seasons"`
	FileOrder         string `json:"file_order" doc:"tvdb or tmdb when the files are named in that provider's default order rather than the series provider's; order when they are named in the chosen order_id itself; empty otherwise. Treat an unknown value as empty" example:""`
	CustomArrangement bool   `json:"custom_arrangement" doc:"Arranged seasons place an episode elsewhere than the provider's default order does; false for seasons that were only renamed or described" example:"false"`
}
