package catalog

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
)

const LibraryCollectionVisibilityVisible = "visible"

// AccessFilter captures effective viewer access constraints for catalog reads.
type AccessFilter struct {
	AllowedLibraryIDs     []int
	AllowedContentIDs     []string
	DisabledLibraryIDs    []int // libraries whose membership globally hides an item
	PresentationLibraryID *int
	// ScopeFilesToLibrary limits file versions to PresentationLibraryID when
	// both are set, and the editions on the cards of books to the libraries of
	// the list. Callers opt in per read from the server setting
	// catalog.scope_versions_to_library; playback and watch-together reads never
	// set it, so an item always plays from its full accessible version list.
	ScopeFilesToLibrary bool
	// SeriesLibraryCoversEpisodes presents an episode under PresentationLibraryID
	// when the library holds its series, even if it holds none of the episode's
	// files, the way the series' season and episode lists already validate. The
	// native v2 catalog and watch reads and on-view translation request set it;
	// v1 and jellycompat leave it off and keep the episode's own libraries.
	SeriesLibraryCoversEpisodes bool
	PresentationLanguage        string
	// ProfilePreferredLanguage is the viewer profile's preferred metadata
	// language. Presentation language resolves: explicit PresentationLanguage
	// → ProfilePreferredLanguage → the library's metadata_language.
	ProfilePreferredLanguage string
	// MetadataLanguageOverrides maps an item's original language to a target
	// language before ProfilePreferredLanguage is used as the fallback.
	MetadataLanguageOverrides map[string]string
	// PresentationOriginalLanguage supplies a parent series' original language
	// while localizing season and episode rows, which do not duplicate it.
	PresentationOriginalLanguage string
	// MaturityLimits are the viewer's content-rating ceiling, unrated-title
	// policy, and advisory-age limit, copied from access.Scope as one value.
	// Code that narrows a filter to its maturity restrictions copies this
	// whole field (AccessFilter{MaturityLimits: f.MaturityLimits}) so no limit
	// can be dropped along the way. ApplyItemAccess turns it into SQL.
	access.MaturityLimits
	MaxPlaybackQuality string
	SelectedFileID     int
	UserID             int
	ProfileID          string
	// DeviceID identifies the requesting client for device-scoped setting
	// resolution. It does not participate in catalog access control.
	DeviceID string
	// ImageSize is the artwork size the client asked for on this request, and
	// like DeviceID it does not participate in access control. It rides here
	// because detail building fans out through a dozen helpers that already
	// carry the filter, and every artwork URL in one response has to agree on a
	// size. Unset means the caller expressed no preference, and the per-context
	// defaults apply. See internal/imagesize.
	ImageSize imagesize.Size
	// ImageWidths are the client's per-slot target widths, which override
	// ImageSize for their slot. Read artwork sizes through ImageSizeFor. Like
	// ImageSize it only shapes artwork URLs, so it stays out of every key
	// derived from the filter's encoding.
	ImageWidths imagesize.Widths `json:"-"`
	// OmitWatchArtwork skips presentation-only artwork in watch detail for
	// legacy responses and internal source selection. It does not change access.
	OmitWatchArtwork bool
	// OmitWatchPreparation keeps a movie's or episode's watch detail from
	// preparing the files it lists: no probe repair, no copy-safety scan, no
	// chapter thumbnails queued. A read that is not a play takes it, such as the
	// Watch Companion's title page, which reads which version Play starts on
	// every view. It does not change access or what the detail holds.
	OmitWatchPreparation bool `json:"-"`
	// NamePrefix, when non-empty, restricts results to items whose
	// LOWER(COALESCE(NULLIF(BTRIM(sort_title),''), title)) starts with the
	// given (case-insensitive) prefix. Pushed into the SQL WHERE clause so
	// the predicate can use idx_media_items_sort_key.
	NamePrefix string
	// ExcludedMediaTypes lists media_items.type values the viewer's surface
	// never exposes (e.g. the Jellyfin compat layer excludes "audiobook" and
	// "podcast" — they're served by the ABS-compat API instead). Applied by
	// every query builder that consumes an AccessFilter.
	ExcludedMediaTypes []string
	// BookFormat, audiobook or ebook, is the format that a list is about. The card of a
	// book there opens and describes an edition in it. Like ImageSize it hides nothing;
	// InBookFormat does.
	BookFormat string `json:"-"`
	// Viewer is the viewer's own access, in a filter that was narrowed to the libraries
	// or the format a list or a search asks for. What a book is called depends on the viewer, and not
	// on the library it is found in (see book_filters.go).
	Viewer *AccessFilter `json:",omitempty"`
}

// WithoutPresentationLibrary is f read as if no library were named: no
// presentation library and nothing scoped to one. Access is unchanged.
func (f AccessFilter) WithoutPresentationLibrary() AccessFilter {
	f.PresentationLibraryID = nil
	f.ScopeFilesToLibrary = false
	f.SeriesLibraryCoversEpisodes = false
	return f
}

// viewer is the viewer's own access, also in a filter that a list narrowed.
func (f AccessFilter) viewer() AccessFilter {
	if f.Viewer != nil {
		return f.Viewer.viewer()
	}
	return f
}

// versionLibraries returns the libraries that hold the editions and files a book is
// read with, on a card in a list from libraryIDs or on its page: none, for all of
// them, unless versions are kept to the library a title is opened from.
func (f AccessFilter) versionLibraries(libraryIDs []int) []int {
	switch {
	case !f.ScopeFilesToLibrary:
		return nil
	case len(libraryIDs) == 0 && f.PresentationLibraryID != nil:
		return []int{*f.PresentationLibraryID}
	default:
		return libraryIDs
	}
}

// seesEveryLibrary reports whether the filter names no library restriction.
func (f AccessFilter) seesEveryLibrary() bool {
	return f.AllowedLibraryIDs == nil && len(f.DisabledLibraryIDs) == 0
}

// LibraryScope resolves the libraries a read may touch: the requested
// libraries (none requested means every library), limited to
// AllowedLibraryIDs, minus DisabledLibraryIDs. A nil AllowedLibraryIDs is
// unrestricted; an empty non-nil one grants no library.
//
// none reports that no library survived, and the caller must then match
// nothing: an empty scope must never be read as "no library filter". When
// none is false, a non-nil ids is the complete scope, already free of disabled
// libraries, in request order (or allowlist order when nothing was
// requested). A nil ids with none false means the read is not narrowed to
// particular libraries; the caller still has to exclude DisabledLibraryIDs
// itself, because "every library but these" has no ID list here.
//
// The rule compares IDs only. A requested library that does not exist stays
// in the scope and simply matches no rows.
func (f AccessFilter) LibraryScope(requested []int) (ids []int, none bool) {
	if len(requested) == 0 {
		if f.AllowedLibraryIDs == nil {
			return nil, false
		}
		requested = f.AllowedLibraryIDs
	} else if f.AllowedLibraryIDs != nil {
		requested = intersectInts(requested, f.AllowedLibraryIDs)
	}
	ids = make([]int, 0, len(requested))
	for _, id := range requested {
		if !intInSlice(id, f.DisabledLibraryIDs) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, true
	}
	return ids, false
}

// CanAccessLibraryCollection reports whether a visible server collection is
// reachable through at least one library in the viewer's effective scope.
// Collections without explicit library scope retain their legacy unrestricted
// visibility, but restricted viewers cannot address them by ID.
func CanAccessLibraryCollection(collection *models.LibraryCollection, filter AccessFilter) bool {
	if collection == nil || collection.Visibility != LibraryCollectionVisibilityVisible {
		return false
	}
	if len(collection.LibraryIDs) == 0 {
		return filter.AllowedLibraryIDs == nil && len(filter.DisabledLibraryIDs) == 0
	}
	_, none := filter.LibraryScope(collection.LibraryIDs)
	return !none
}

// applyEpisodeRelationAccessFilter applies the maturity limits and excluded
// types to rows of episodeCatalogBaseRelation, whose content_id is the
// episode's and whose ratings are its series': an episode passes through its
// series' allowance (episode_series_id).
func applyEpisodeRelationAccessFilter(alias string, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	binds := accessBinds{filter: filter, args: args, argIdx: argIdx}
	*conditions = append(*conditions, binds.limitConditions(alias, alias+".episode_series_id", everyRow)...)
}

// contentRatingCeilingSQL renders a maturity ceiling as a SQL condition over
// alias, comparing the stored minimum age against the value bound at
// placeholder argIdx.
//
// The comparison is against the stored minimum age, never the display string:
// content_rating is free text written verbatim by whichever provider won the
// merge ("15", "FSK 16", "DE:16", "tv-ma"), and only the age makes those
// comparable with a "PG-13" ceiling. media_items.content_rating_age and
// episode_catalog_entries.content_rating_age hold the age that
// access.Normalize resolved when the rating was written.
//
// A title whose rating carries no age is governed by the server setting
// access.unrated_content, which reaches the filter as AllowUnratedContent.
func contentRatingCeilingSQL(alias string, allowUnrated bool, argIdx int) string {
	column := alias + ".content_rating_age"
	if allowUnrated {
		return fmt.Sprintf("(%s IS NULL OR %s <= $%d)", column, column, argIdx)
	}
	return fmt.Sprintf("(%s IS NOT NULL AND %s <= $%d)", column, column, argIdx)
}

// advisoryAgeLimitSQL renders an advisory-age limit as a SQL condition over
// alias. By default a title with no advisory age passes: advisory coverage is
// partial (the provider that supplies it is rate limited), so a missing
// advisory means "not looked up yet", and the content-rating ceiling alone
// decides such a title. A profile that requires an advisory age fails closed
// instead and sees only titles rated at or under the limit, the same shape
// contentRatingCeilingSQL gives an unrated title under a ceiling.
// media_items.advisory_age and its episode_catalog_entries copy hold the age.
func advisoryAgeLimitSQL(alias string, hideUnadvised bool, argIdx int) string {
	column := alias + ".advisory_age"
	if hideUnadvised {
		return fmt.Sprintf("(%s IS NOT NULL AND %s <= $%d)", column, column, argIdx)
	}
	return fmt.Sprintf("(%s IS NULL OR %s <= $%d)", column, column, argIdx)
}

// ApplyEpisodeMaturityLimits appends the filter's maturity limits for episode rows
// that carry their own copy of the series' rating and a series_id
// (episode_catalog_entries): the content-rating ceiling, the advisory-age limit
// and the excluded tags, ANDed, each limit bound as an argument. A filter with no
// limits appends nothing. An episode passes the rating limits through its series'
// allowance: "(limits) OR alias.series_id = ANY(allowed)". It leaves the library
// limits and excluded types to the caller.
func ApplyEpisodeMaturityLimits(alias string, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	filter.ExcludedMediaTypes = nil
	binds := accessBinds{filter: filter, args: args, argIdx: argIdx}
	*conditions = append(*conditions, binds.limitConditions(alias, alias+".series_id", everyRow)...)
}

// excludedTagsSQL hides the title whose media_items row is titleKey (the
// item itself, or an episode's series) when it carries one of the tags bound
// at argIdx. Stored and excluded tags are both normalized
// (access.NormalizeTags), so they compare exactly. Tags are looked up on the
// title's own row rather than on alias, so episode read models that copy the
// series' ratings need no copy of its tags, and a tag edit applies at once.
//
// The subquery does not depend on the outer row: Postgres builds the set of
// excluded titles once per query, from the partial index on tagged titles,
// and each row costs one hash lookup.
func excludedTagsSQL(titleKey string, argIdx int) string {
	return fmt.Sprintf(`%s NOT IN (
			SELECT tagged.content_id FROM media_items tagged
			WHERE tagged.custom_tags <> '{}' AND tagged.custom_tags && $%d::text[]
		)`, titleKey, argIdx)
}

// matchNothingSQL is the predicate an unusable maturity ceiling renders.
const matchNothingSQL = "1 = 0"

// InSomeLibraryWhere requires the media item whose content ID is
// contentIDExpr to belong to at least one library. Listings that name no
// library apply it even for an unrestricted administrator. The viewer's own
// video history can also show removed titles (ItemRead.History).
func InSomeLibraryWhere(contentIDExpr string) string {
	return "EXISTS (SELECT 1 FROM media_item_libraries in_library WHERE in_library.content_id = " + contentIDExpr + ")"
}

// InBooksLibraryWhere requires the audiobook or ebook whose content ID is
// contentIDExpr to be in a library that shows books. A manga chapter is an ebook
// row too, which the scanner can publish before the link that marks it as one.
func InBooksLibraryWhere(contentIDExpr string) string {
	return `EXISTS (SELECT 1 FROM media_item_libraries mil JOIN media_folders f ON f.id = mil.media_folder_id
				WHERE mil.content_id = ` + contentIDExpr + ` AND lower(btrim(f.type)) <> 'manga')`
}

// ApplyLibraryAccessFilter appends the library limits of the item keyColumn, for
// a query that cannot use ApplyItemAccess. It sees no item type, so it fails
// closed for a book: one edition in a disabled library hides the whole book.
func ApplyLibraryAccessFilter(keyColumn string, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	binds := accessBinds{filter: filter, args: args, argIdx: argIdx}
	*conditions = append(*conditions, binds.libraryConditions("", keyColumn, ItemRead{}, everyRow)...)
	if filter.seesEveryLibrary() {
		*conditions = append(*conditions, bookShownByFormatSQL(keyColumn))
	}
}

// ApplyEpisodeLibraryAccessFilter restricts an episode's own libraries. The
// caller also checks its parent series and, when listing without an allowlist,
// requires an episode_libraries row even for an unrestricted viewer.
func ApplyEpisodeLibraryAccessFilter(
	episodeIDExpr string,
	filter AccessFilter,
	conditions *[]string,
	args *[]any,
	argIdx *int,
) {
	if filter.AllowedLibraryIDs != nil {
		*conditions = append(*conditions, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM episode_libraries allowed_el WHERE allowed_el.episode_id = %s AND allowed_el.media_folder_id = ANY($%d))",
			episodeIDExpr, *argIdx))
		*args = append(*args, filter.AllowedLibraryIDs)
		*argIdx++
	}
	if len(filter.DisabledLibraryIDs) > 0 {
		*conditions = append(*conditions, fmt.Sprintf(
			"NOT EXISTS (SELECT 1 FROM episode_libraries disabled_el WHERE disabled_el.episode_id = %s AND disabled_el.media_folder_id = ANY($%d))",
			episodeIDExpr, *argIdx))
		*args = append(*args, filter.DisabledLibraryIDs)
		*argIdx++
	}
}

// episodeParentSeriesIDExpr resolves an episode row to its parent series for
// listing queries that do not already project series_id. The subquery is a PK
// lookup on episodes.content_id.
func episodeParentSeriesIDExpr(episodeIDExpr string) string {
	return fmt.Sprintf("(SELECT e_parent.series_id FROM episodes e_parent WHERE e_parent.content_id = %s)", episodeIDExpr)
}

// appendEpisodeParentLibraryAccess applies the series-level dual-membership
// predicates that detail and playback already enforce via
// EnsureAccessible(series_id). Episode file membership (episode_libraries) can
// diverge from series membership for multi-folder shows; listing without this
// check surfaces episodes of a globally hidden series as unopenable tiles.
// Callers that already join episodes or a read model should pass the projected
// series ID directly to avoid a redundant correlated lookup.
func appendEpisodeParentLibraryAccess(seriesIDExpr string, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	binds := accessBinds{filter: filter, args: args, argIdx: argIdx}
	*conditions = append(*conditions, binds.libraryConditions("", seriesIDExpr, ItemRead{}, everyRow)...)
}

func appendEpisodeParentLibraryAccessByEpisodeID(episodeIDExpr string, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	appendEpisodeParentLibraryAccess(episodeParentSeriesIDExpr(episodeIDExpr), filter, conditions, args, argIdx)
}

// ApplySectionAccessFilter appends the filter's maturity limits and excluded media
// types for the media_items row alias, for a query with library conditions of its
// own. Prefer ApplyItemAccess, which applies all of them.
//
// It hides every book from a viewer with such limits, or with a type of books or
// editions excluded. A book passes when one edition passes every limit, the
// library limits too, which it cannot know, and the book's own empty rating would
// show it to everyone.
func ApplySectionAccessFilter(alias string, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	binds := accessBinds{filter: filter, args: args, argIdx: argIdx}
	*conditions = append(*conditions, binds.limitConditions(alias, alias+".content_id", everyRow)...)
	if rowsJudgedAmong(nil, filter) != everyRow && binds.limitsEditions() {
		*conditions = append(*conditions, alias+".type <> '"+bookItemType+"'")
	}
}

// FileAllowedByAccess reports whether a media file fits within the viewer's
// effective access policy.
func FileAllowedByAccess(file *models.MediaFile, filter AccessFilter) bool {
	if file == nil || file.HiddenByFormat {
		return false
	}
	if filter.AllowedLibraryIDs != nil && !intInSlice(file.MediaFolderID, filter.AllowedLibraryIDs) {
		return false
	}
	if len(filter.DisabledLibraryIDs) > 0 && intInSlice(file.MediaFolderID, filter.DisabledLibraryIDs) {
		return false
	}
	return access.QualityAllowed(file.Resolution, filter.MaxPlaybackQuality)
}

func intInSlice(value int, values []int) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// FilterMediaFilesByAccess drops file versions the viewer cannot access —
// the FileAllowedByAccess predicate — and, when the read opted in through
// ScopeFilesToLibrary, versions stored outside the presentation library. The
// library scope is Go-only: MediaFileAccessSQL does not mirror it because no
// SQL caller sets a presentation library.
func FilterMediaFilesByAccess(files []*models.MediaFile, filter AccessFilter) []*models.MediaFile {
	scopeLibrary := filter.ScopeFilesToLibrary && filter.PresentationLibraryID != nil
	unrestricted := filter.AllowedLibraryIDs == nil &&
		!scopeLibrary &&
		len(filter.DisabledLibraryIDs) == 0 &&
		strings.TrimSpace(filter.MaxPlaybackQuality) == "" &&
		!slices.ContainsFunc(files, func(file *models.MediaFile) bool { return file != nil && file.HiddenByFormat })
	if len(files) == 0 || unrestricted {
		return files
	}

	filtered := make([]*models.MediaFile, 0, len(files))
	for _, file := range files {
		if FileAllowedByAccess(file, filter) &&
			(!scopeLibrary || file.MediaFolderID == *filter.PresentationLibraryID) {
			filtered = append(filtered, file)
		}
	}
	return filtered
}

// SQLTrimSpaceChars is a PostgreSQL E-string holding exactly the runes Go's
// strings.TrimSpace strips: ASCII whitespace plus every rune with the Unicode
// White_Space property. Pass it as BTRIM's second argument wherever SQL has to
// trim a value the way Go would, so a resolution such as "\u00a02160p" ranks
// the same on both sides instead of falling through to the ELSE branch.
//
// Use octal \013 for vertical tab; PostgreSQL treats \v as a literal v. The
// \uXXXX escapes need a UTF-8 database, which Silo requires anyway.
const SQLTrimSpaceChars = `E' \t\n\013\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004` +
	`\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'`

// MediaFileQualityCeilingSQL renders the playback-quality ceiling as a SQL
// condition over the given media_files alias, or "" when the filter sets no
// ceiling. It mirrors access.QualityAllowed, trimming whitespace the way Go
// does (see SQLTrimSpaceChars).
func MediaFileQualityCeilingSQL(alias string, maxPlaybackQuality string) string {
	quality := access.NormalizePlaybackQuality(maxPlaybackQuality)
	if quality == "" {
		return ""
	}
	maxRank := 3
	if quality == access.PlaybackQuality4K {
		maxRank = 4
	}
	return fmt.Sprintf(`CASE UPPER(BTRIM(COALESCE(%s.resolution, ''), %s))
		WHEN '480P' THEN 1 WHEN '720P' THEN 2 WHEN '1080P' THEN 3
		WHEN '2160P' THEN 4 WHEN '4320P' THEN 5 ELSE 0 END <= %d`, alias, SQLTrimSpaceChars, maxRank)
}

// EpisodePlayableUnderCeilingSQL renders, for the episode whose content ID is
// episodeExpr, the condition that a present file linked to it or spanning it
// passes FileAllowedByAccess, or "" when the filter sets no playback-quality
// ceiling. An episode that fails it has no version the viewer may play, so
// episode lists leave it out rather than offer a title that cannot start.
// bind records a value and returns its placeholder position, as for
// mediaFileAccessConditions.
func EpisodePlayableUnderCeilingSQL(episodeExpr string, filter AccessFilter, bind func(any) int) string {
	if MediaFileQualityCeilingSQL("mf", filter.MaxPlaybackQuality) == "" {
		return ""
	}
	return episodePlayableSQL(episodeExpr, filter, bind)
}

// episodePlayableSQL requires a present linked or spanning file the viewer
// may play, even when there is no quality ceiling.
func episodePlayableSQL(episodeExpr string, filter AccessFilter, bind func(any) int) string {
	fileAccess := strings.Join(mediaFileAccessConditions("mf", filter, bind), " AND ")
	if fileAccess == "" {
		fileAccess = cursorTruePredicate
	}
	return `(EXISTS (
		SELECT 1 FROM media_files mf
		WHERE mf.episode_id = ` + episodeExpr + `
		  AND mf.missing_since IS NULL
		  AND ` + fileAccess + `
	) OR ` + SpanningEpisodeFileExistsSQL(episodeExpr, fileAccess) + `)`
}

// MediaFileAccessSQL renders FileAllowedByAccess as SQL conditions over the
// given media_files alias, appending any bind values to args and numbering
// placeholders from the resulting argument positions. Callers must append the
// returned args in order.
//
// This is the SQL mirror of FileAllowedByAccess and must stay in step with it:
// it exists so queries that would otherwise ship every candidate file to Go can
// filter and reduce inside PostgreSQL instead.
func MediaFileAccessSQL(alias string, filter AccessFilter, args []any) ([]string, []any) {
	conditions := mediaFileAccessConditions(alias, filter, func(value any) int {
		args = append(args, value)
		return len(args)
	})
	return conditions, args
}

// mediaFileAccessConditions is MediaFileAccessSQL for callers that number
// placeholders themselves: bind records a value and returns its position.
func mediaFileAccessConditions(alias string, filter AccessFilter, bind func(any) int) []string {
	// This is NOT FileHiddenByFormatSQL. The planner takes a plain NOT here to
	// drop half the files and then sorts files an index already holds in order;
	// it takes IS NOT NULL to keep nearly all of them, as this does.
	return shownFileAccessConditions(alias, "NULLIF("+FileHiddenByFormatSQL(alias)+", true) IS NOT NULL", filter, bind)
}

// shownFileAccessConditions is mediaFileAccessConditions for a query with a cheaper
// condition, shown, for a file whose library shows the format of its book.
func shownFileAccessConditions(alias, shown string, filter AccessFilter, bind func(any) int) []string {
	conditions := []string{shown}
	if filter.AllowedLibraryIDs != nil {
		conditions = append(conditions, fmt.Sprintf("%s.media_folder_id = ANY($%d)", alias, bind(filter.AllowedLibraryIDs)))
	}
	if len(filter.DisabledLibraryIDs) > 0 {
		conditions = append(conditions, fmt.Sprintf("NOT (%s.media_folder_id = ANY($%d))", alias, bind(filter.DisabledLibraryIDs)))
	}
	if ceiling := MediaFileQualityCeilingSQL(alias, filter.MaxPlaybackQuality); ceiling != "" {
		conditions = append(conditions, ceiling)
	}
	return conditions
}

// ImageSizeFor is the size to resolve one artwork slot at: the slot's target
// width when the client gave one, else ImageSize.
func (f AccessFilter) ImageSizeFor(slot imagesize.Slot) imagesize.Size {
	return f.Artwork().For(slot)
}

// Artwork is the client's artwork preference for this request.
func (f AccessFilter) Artwork() imagesize.Request {
	return imagesize.Request{Size: f.ImageSize, Widths: f.ImageWidths}
}
