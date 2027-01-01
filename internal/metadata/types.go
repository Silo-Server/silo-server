package metadata

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// RefreshMode determines how the pipeline processes an item.
type RefreshMode int

const (
	ModeInitialMatch     RefreshMode = iota // New file discovered by scanner
	ModeScheduledRefresh                    // Background periodic refresh
	ModeManualRefresh                       // User-triggered refresh
	ModeIdentify                            // User manually identified item
)

// MergeMode determines how provider results merge into existing items.
type MergeMode int

const (
	MergeFillEmpty       MergeMode = iota // Only fill zero/empty fields
	MergeReplaceUnlocked                  // Replace all unlocked fields
)

// MetadataField identifies a lockable metadata field.
type MetadataField int

const (
	FieldName MetadataField = iota
	FieldOverview
	FieldGenres
	FieldStudios
	FieldCast
	FieldCrew
	FieldRating
	FieldRuntime
	FieldTags
	FieldContentRating
	FieldImages
	FieldAirSchedule
	FieldVideos
	// FieldReleaseDates locks Year, ReleaseDate, the home release dates, and
	// First/LastAirDate so a refresh (or an NFO at priority 1) cannot
	// overwrite manual corrections.
	FieldReleaseDates
	// FieldPoster, FieldBackdrop, FieldLogo and FieldStill each lock one
	// image on the row that holds the lock: a movie or series (poster,
	// backdrop, logo), a season (poster, backdrop) or an episode (still).
	// An admin image pick sets the one it fills. FieldImages still locks
	// every image of a movie or series, and of a series' seasons and
	// episodes. Their values (14-17) are part of the API contract.
	FieldPoster
	FieldBackdrop
	FieldLogo
	FieldStill
	// FieldSeries locks an audiobook's series and its position in it, which
	// a scan otherwise reads from the tags. Its value (18) is part of the API
	// contract.
	FieldSeries
	// FieldLanguage locks an item's original_language so a scan does not
	// overwrite a manual edit (including clearing it). Its value (19) is part
	// of the API contract.
	FieldLanguage

	// metadataFieldCount follows the last field, so a new one goes above it.
	metadataFieldCount
)

// Valid reports whether f names a field.
func (f MetadataField) Valid() bool { return f >= 0 && f < metadataFieldCount }

// ProcessRequest is the unified input to MetadataService.Process().
type ProcessRequest struct {
	ContentID   string            // Existing item (refresh/identify) or empty (new match)
	Hints       *MatchHints       // From scanner (initial match only)
	ProviderIDs map[string]string // From user selection (identify only)
	FolderID    string            // Which library folder
	Language    string            // ISO 639-1 metadata language (resolved from folder)
	Mode        RefreshMode
	// AdoptLanguage makes Language the item's new canonical metadata
	// language: the base row is rewritten in Language and
	// default_metadata_language is restamped, instead of routing a
	// non-canonical language to the localization tables. Set by
	// folder-scoped manual refreshes when the library's configured
	// language differs from the item's stamp, so changing a library's
	// metadata language actually re-fetches titles/overviews.
	AdoptLanguage            bool
	recordedStaleProviderIDs providerIDValueSet
	// callerProviderIDs is ProviderIDs as the caller sent it, before
	// prepareProcessRequest merges in the item's durable IDs.
	callerProviderIDs map[string]string
	// durableProviderIDs is the item's stored provider-ID rows as loaded,
	// before any request IDs are merged with them.
	durableProviderIDs map[string]string
	// identityCorrection is set when an Identify, or an NFO on a manual
	// refresh, corrects the item's stored match (identityChoiceCorrects).
	identityCorrection bool
	// declaredIDs holds the TMDB, TVDB and IMDb IDs the item's local files
	// name and a refresh accepted (applyLocalIdentityHints).
	declaredIDs map[string]string
	// resetToProvider marks an admin's Reset to Provider: the item's locks are
	// cleared and every unlocked field takes the providers' value, empty
	// included. See resetToProvider in mergeAndPersist.
	resetToProvider bool
	// rebuildMatch marks the refresh that ends a Complete Refresh
	// (RebuildItemForLibrary): like a reset, every unlocked field takes the
	// providers' value, empty included, but the item keeps its locks.
	rebuildMatch bool
	// rebuildFallback is the retry after a provider did not answer a Complete
	// Refresh. It keeps stored values but still follows a possible rebind.
	rebuildFallback bool
	// enrichmentOnly marks a bulk enrichment write: one enrichment provider's
	// fields merged into an item that is already matched. See
	// persistEnrichment for how it differs from a scheduled refresh.
	enrichmentOnly bool
	// localReapply marks a write of an item's changed local sidecar metadata
	// (local_reapply.go): the local provider's fields replace unlocked stored
	// ones, and like an enrichment write it leaves identity, refresh
	// bookkeeping, videos, seasons and episodes alone.
	localReapply bool
	// fallback is the fallback-language text processInternal fetched for the
	// gaps its providers left; mergeAndPersist applies it to a base-row write.
	fallback *fallbackText
	// sidecarMatch holds the local sidecar files an initial match is reading,
	// stamped before and after its reads; nil records nothing. See
	// local_sidecar_match.go.
	sidecarMatch *matchSidecars
	// movieFileID is the primary file a movie worker matched. A later scan
	// can convert it to an extra while the providers are answering.
	movieFileID int
}

// writesFieldsOnly reports whether the request merges provider fields into an
// existing item without the rest of a refresh.
func (r ProcessRequest) writesFieldsOnly() bool {
	return r.enrichmentOnly || r.localReapply
}

// A Complete Refresh can already have rebound the folder to another title.
// Neither its rebuild nor its retry may ignore a conflict on that title.
func (r ProcessRequest) canOmitSharedIDs() bool {
	return (r.Mode == ModeScheduledRefresh || r.Mode == ModeManualRefresh) &&
		!r.writesFieldsOnly() && !r.identityCorrection && !r.clearsUnsentValues() && !r.rebuildFallback
}

// clearsUnsentValues reports whether the write empties the unlocked stored
// values its providers don't send: a Reset to Provider, or the refresh that
// ends a Complete Refresh. Such a write stops when a provider doesn't answer
// (resetProviderFailure), since it can't tell a value the provider lacks from
// one it failed to send.
func (r ProcessRequest) clearsUnsentValues() bool {
	return r.resetToProvider || r.rebuildMatch
}

// ProcessResult is the output of MetadataService.Process().
type ProcessResult struct {
	ContentID string
	IsNew     bool // True if this was an initial match (new item created)
	Updated   bool // True if any fields were changed
	Decision  *MatchDecision
	// Pinned reports that automatic matching skipped an item an admin left
	// unmatched on purpose, by ignoring it or by splitting it off unmatched.
	// It is a completed outcome, not a failure.
	Pinned bool
}

// MatchDecision is a bounded, persistence-safe explanation of an automatic
// matcher outcome. It intentionally excludes artwork and provider payloads.
type MatchDecision struct {
	Outcome        MatchOutcome `json:"outcome"`
	CandidateCount int          `json:"candidate_count"`
	Threshold      float64      `json:"threshold"`
	// Rejection names the rule that turned down a candidate_rejected outcome's
	// candidates, and RequiredScore the score it required when that rule is a
	// score bar. Threshold stays the general acceptance floor, which a rule
	// other than the floor can reject a candidate above.
	Rejection     MatchRejection           `json:"rejection,omitempty"`
	RequiredScore float64                  `json:"required_score,omitempty"`
	TopCandidates []MatchDecisionCandidate `json:"top_candidates,omitempty"`
	// localSidecarUnreadable marks a transient outcome caused by a local
	// sidecar (NFO) the server could not read rather than by a provider, so
	// the queue's message points at the share instead of a provider outage.
	localSidecarUnreadable bool
	// storedIDs are the provider IDs the item had when the match began, and
	// sidecars the files the match was about to read (failedMatchDigest).
	storedIDs map[string]string
	sidecars  *matchSidecars
}

type MatchDecisionCandidate struct {
	Title        string            `json:"title"`
	MatchedTitle string            `json:"matched_title,omitempty"`
	Year         int               `json:"year,omitempty"`
	ProviderIDs  map[string]string `json:"provider_ids,omitempty"`
	Sources      []string          `json:"sources,omitempty"`
	Score        float64           `json:"score"`
	Reasons      []string          `json:"reasons,omitempty"`
}

type MatchFailure struct {
	Kind     MatchOutcome
	Message  string
	Decision *MatchDecision
	// inputDigest is the matchInputDigest of the failed match.
	inputDigest string
}

// MatchOutcome is the stable matcher/queue failure taxonomy exposed in
// bounded diagnostics. Keep additions backward-compatible with persisted
// failure_kind values and the admin API.
type MatchOutcome string

const (
	MatchOutcomeMatched               MatchOutcome = "matched"
	MatchOutcomeNoCandidates          MatchOutcome = "no_candidates"
	MatchOutcomeCandidateRejected     MatchOutcome = "candidate_rejected"
	MatchOutcomeTrustedIDConflict     MatchOutcome = "trusted_id_conflict"
	MatchOutcomeTrustedIDTypeMismatch MatchOutcome = "trusted_id_type_mismatch"
	MatchOutcomeMetadataEmpty         MatchOutcome = "metadata_empty"
	MatchOutcomeProviderTransient     MatchOutcome = "provider_transient"
	MatchOutcomeProviderPermanent     MatchOutcome = "provider_permanent"
)

// MatchRejection is the automatic-selection rule behind a candidate_rejected
// outcome. It is exposed in the match queue's failure detail, so keep
// additions backward-compatible.
type MatchRejection string

const (
	// The best candidate scored below the acceptance floor.
	MatchRejectionBelowFloor MatchRejection = "below_floor"
	// The best candidate's year is more than two years from the parsed year.
	MatchRejectionYearMismatch MatchRejection = "year_mismatch"
	// A movie candidate's runtime contradicts the file's duration.
	MatchRejectionRuntimeMismatch MatchRejection = "runtime_mismatch"
	// A single candidate that nothing corroborates scored below the
	// lone-candidate bar.
	MatchRejectionLoneCandidate MatchRejection = "lone_candidate"
	// The top candidates scored within the tie window and no tie-breaker
	// chose between them.
	MatchRejectionAmbiguous MatchRejection = "ambiguous"
	// No candidate carried the item's trusted provider ID, whether it came from
	// the name, an NFO, or a group override.
	MatchRejectionTrustedIDMissing MatchRejection = "trusted_id_missing"
)

// MatchHints carries scanner-extracted data into the pipeline.
// Adapted from matcher.MatchHints with FilePath added for local providers.
type MatchHints struct {
	ContentID                 string
	FileHash                  string
	TmdbID                    string
	TvdbID                    string
	ImdbID                    string
	Title                     string
	Year                      int
	Type                      string // "movie" or "series"
	HintSource                string // "xattr", "nfo", "folder", "filename"
	DurationSeconds           int64  // Probed duration of the representative media file in seconds, or 0 when unknown.
	FilePath                  string // Absolute path to media file (legacy local-provider field)
	RepresentativeFilePath    string
	ObservedRootPath          string
	AllGroupFilePaths         []string
	PrimarySidecarSearchPaths []string
	LibraryRoots              []string // Internal naming context; configured containers do not identify series or seasons.
	// AlternateIdentities are independently parsed title/year hypotheses from
	// the filename and surrounding directories. They are tried only after the
	// primary scanner identity fails, keeping provider traffic bounded while
	// allowing a good filename to recover from a stale or release-like folder.
	AlternateIdentities []MatchIdentityHint
}

type MatchIdentityHint struct {
	Title  string
	Year   int
	Source string
}

// SearchQuery is passed to SearchProvider.Search().
type SearchQuery struct {
	Title                     string
	Author                    string // optional creator hint (e.g. ebook author) folded into the search query
	Year                      int
	ContentType               string            // media_items.type value
	ProviderIDs               map[string]string // Accumulated IDs from prior providers
	Language                  string            // ISO 639-1 code from library preference
	FilePath                  string
	RepresentativeFilePath    string
	ObservedRootPath          string
	AllGroupFilePaths         []string
	PrimarySidecarSearchPaths []string
}

// SearchResult is returned from SearchProvider.Search().
type SearchResult struct {
	Name             string
	OriginalTitle    string
	TitleAliases     []TitleAlias
	TitleLanguage    string
	TitleIsFallback  bool
	OriginalLanguage string
	Year             int
	ProviderIDs      map[string]string
	ImageURL         string
	Overview         string
	Provider         string // Slug of the provider that returned this
}

// TitleAlias is a provider-confirmed title for the same work.
type TitleAlias struct {
	Title    string `json:"title"`
	Language string `json:"language,omitempty" doc:"Language of the alias as the provider reports it, usually ISO 639-1"`
	Kind     string `json:"kind"`
	Provider string `json:"provider,omitempty"`
}

const (
	titleAliasKindOriginal  = "original"
	titleAliasKindLocalized = "localized"
	matchContentTypeMovie   = "movie"
	matchContentTypeSeries  = "series"
)

// MetadataRequest is passed to MetadataProvider.GetMetadata().
type MetadataRequest struct {
	ProviderIDs               map[string]string
	ContentType               string
	Language                  string
	FilePath                  string // Populated for local providers, empty for remote
	RepresentativeFilePath    string
	ObservedRootPath          string
	AllGroupFilePaths         []string
	PrimarySidecarSearchPaths []string
	GroupTitle                string
	GroupYear                 int
}

// PersonDetailRequest is passed to person detail lookups.
type PersonDetailRequest struct {
	ProviderIDs map[string]string
	Language    string
}

// PersonDetailResult carries person-level metadata from a provider.
type PersonDetailResult struct {
	Name            string
	SortName        string
	Bio             string
	BirthDate       string
	DeathDate       string
	Birthplace      string
	Homepage        string
	PhotoPath       string
	PhotoSourcePath string
	PhotoThumbhash  string
	ProviderIDs     map[string]string
}

// MetadataResult carries structured metadata from a single provider.
type MetadataResult struct {
	HasMetadata bool
	ProviderIDs map[string]string
	// WorkClaims are the work ids of an audiobook or ebook, kept out of
	// ProviderIDs (bookid.SplitWorkIDs): one entry per GetMetadata answer
	// merged in, which catalog.ApplyWorkClaimsTx writes with the item.
	// Results are merged only after admission; a caller that merges an
	// unadmitted result carries its claims too.
	WorkClaims           []bookid.WorkClaims
	Title                string
	OriginalTitle        string
	SortTitle            string
	Overview             string
	Tagline              string
	Year                 int
	Runtime              int
	Genres               []string
	Studios              []string
	Networks             []string
	Countries            []string
	Keywords             []string
	OriginalLanguage     string
	TitleAliases         []TitleAlias
	TitleAliasesComplete bool
	// LocalizedTitles is the title in each language the providers have one for,
	// whatever language was asked for, in provider order.
	LocalizedTitles []TitleAlias
	// LocalizedDescriptions is the overview and tagline in each language the
	// providers have either for, in provider order.
	LocalizedDescriptions []LocalizedDescription
	TitleLanguage         string
	TitleIsFallback       bool
	// OverviewLanguage is the language of Overview and Tagline when a provider
	// reported them in a language other than the requested one; empty means
	// the requested language or unknown.
	OverviewLanguage string
	// taglineLanguage is OverviewLanguage of the provider Tagline came from,
	// which need not be the one Overview came from.
	taglineLanguage string
	// titleAliasProviders records whether each contributing provider declared
	// its aliases to be an authoritative snapshot. False means merge-only,
	// which is the safe default for legacy plugins and partial responses.
	titleAliasProviders map[string]bool
	// quarantinedProviderIDKeys prevents unresolved conflicting IDs from being
	// reintroduced by later provider details or durable merge.
	quarantinedProviderIDKeys map[string]struct{}
	// replacedProviderIDKeys forces an owning-provider consensus replacement to
	// overwrite the corresponding stored provider-ID column during merge.
	replacedProviderIDKeys map[string]struct{}
	// rejectedIdentityProviderIDs holds the stored identity values an Identify
	// or corrected NFO rejected. They are suppressed by value, so a re-anchor
	// that merges into another item keeps that item's own IDs.
	rejectedIdentityProviderIDs providerIDValueSet
	// recordedStaleProviderIDs contains provider values known dead before this
	// refresh and suppresses them when durable state is merged.
	recordedStaleProviderIDs providerIDValueSet
	// sameRunStaleProviderIDs contains identity values that 404ed during this
	// refresh and prevents them from being persisted by the same operation.
	sameRunStaleProviderIDs providerIDValueSet
	// localLists records, on a pipeline run's accumulator, which lists the
	// local provider supplied; remote results may not extend them.
	localLists    localListFields
	ContentRating string
	// AdvisoryAge is a recommended minimum viewer age from an advisory service,
	// 0 when none was reported. It never feeds a content-rating ceiling.
	AdvisoryAge int
	// AdvisorySource attributes AdvisoryAge; empty when AdvisoryAge is 0.
	AdvisorySource string
	Ratings        Ratings
	// RatingSources holds per-source ratings on a 0-100 scale, keyed by the
	// canonical source name (models.RatingSourceIMDB, ...). They merge one
	// source at a time under FieldRating, like Ratings.
	RatingSources map[string]RatingSource
	People        []models.ItemPerson
	// Images (S3 paths or URLs).
	PosterPath        string
	PosterThumbhash   string
	BackdropPath      string
	BackdropThumbhash string
	LogoPath          string
	// DigitalReleaseDate and PhysicalReleaseDate are a movie's earliest
	// digital and physical (disc) releases in any country, YYYY-MM-DD. The
	// calendar lists the movie on the earlier of the two.
	DigitalReleaseDate  string
	PhysicalReleaseDate string
	// Series-specific
	ReleaseDate  string
	SeasonCount  int
	FirstAirDate string
	LastAirDate  string
	AirTime      string
	AirTimezone  string
	// ShowStatus is the publication/airing status ("Ongoing", "Completed",
	// "Continuing", "Ended") when the provider reports one.
	ShowStatus string
	// EpisodeLabels is how clients label a series' episodes: "" for season
	// and episode numbers, models.EpisodeLabelsAirDate for the air date.
	EpisodeLabels string
	// Videos are remote promotional/supplemental videos (trailers, teasers,
	// ...) hosted on external sites. Accumulated across providers with
	// (Provider, ProviderKey) dedup, gated by FieldVideos and the library's
	// trailer_kinds allow-list at persist time.
	Videos []RemoteVideo
}

// RemoteVideo describes a provider-reported external video (YouTube trailer
// etc.). It mirrors the SDK's VideoRecord and persists as an item_videos row.
type RemoteVideo struct {
	Provider    string // provider slug that returned this video
	ProviderKey string // provider-native video id (dedup key)
	Kind        models.ExtraKind
	Site        string // hosting site, e.g. "youtube"
	SiteKey     string // site-native video key (YouTube video id)
	Name        string
	Language    string // ISO 639-1, empty when unknown
	IsOfficial  bool
	SizeHint    int    // vertical resolution hint (e.g. 1080), 0 when unknown
	PublishedAt string // RFC 3339, empty when unknown
}

// Ratings holds ratings from multiple sources.
type Ratings struct {
	IMDB       float64
	TMDB       float64
	RTCritic   float64
	RTAudience float64
}

// RatingSource is one source's rating of an item on a common 0-100 scale. It
// persists as a media_item_rating_sources row.
type RatingSource struct {
	Score float64
	// Votes is the number of votes behind Score, 0 when unknown.
	Votes int64
	// Provider is the slug of the metadata provider that reported the rating.
	Provider string
}

// ImageRequest is passed to ImageProvider.GetImages().
type ImageRequest struct {
	ProviderIDs map[string]string
	ContentType string
	Language    string
	// SeasonNumber is present only for an exact season artwork gallery. A
	// pointer distinguishes Specials (0) from an item-level request.
	SeasonNumber *int
	// Local sidecar context (additive; empty for purely remote providers).
	// RepresentativeFilePath is the group's representative media file,
	// AllGroupFilePaths are every file in the content group, and
	// PrimarySidecarSearchPaths are directories already validated as safe for
	// directory-level sidecars (single-content observed roots).
	RepresentativeFilePath    string
	AllGroupFilePaths         []string
	PrimarySidecarSearchPaths []string
}

// RemoteImage describes an available image from a provider.
type RemoteImage struct {
	ProviderID   string // Slug of the provider that returned this image
	URL          string
	Type         ImageType
	Language     string
	Width        int
	Height       int
	Rating       float64 // Vote average for ordering
	IncludesText *bool   // nil when the provider does not report text presence
	SeasonNumber *int    // present only when the provider confirms exact season scope
}

// ImageType classifies image purpose.
type ImageType int

const (
	ImagePoster ImageType = iota
	ImageBackdrop
	ImageLogo
	ImageStill // Episode stills
	ImageProfile
	ImageBanner   // Wide banner strip (Kodi banner.jpg)
	ImageThumb    // Landscape thumb (Kodi landscape.jpg)
	ImageClearArt // Transparent cut-out art (clearart.png)
	ImageDisc     // Disc art (disc.png, cdart.png, discart.png)
)

// CacheImageRequest describes an image to be cached. For season posters
// and episode stills, ContentID is the parent series's ID and the
// SeasonNumber / EpisodeNumber fields scope the S3 key so siblings do not
// collide. Both pointers are nil for item-level images.
type CacheImageRequest struct {
	SourceURL     string
	ProviderID    string
	ContentType   string // "movies" or "series"
	ContentID     string
	ImageType     ImageType
	SeasonNumber  *int
	EpisodeNumber *int
	Language      string
	// KeyDiscriminator, when set, is inserted into the S3 key between the
	// content ID and the image type (e.g. the 8-hex content hash of a local
	// sidecar file) so re-cached art rotates to a fresh key.
	KeyDiscriminator string
	// Background encodes the image on the calling goroutine's thread alone.
	// For a caller that lowered the priority of that thread.
	Background bool
}

// CacheImageResult is returned by ImageCacher on success.
type CacheImageResult struct {
	BasePath     string // image-type prefix retained for legacy callers
	OriginalPath string // exact immutable original-variant object key
	Revision     string // content revision shared by all generated variants
	Thumbhash    string // base64-encoded
	Ext          string // encoded file extension including dot

	UploadedVariants int
	ExistingVariants int
}

// ImageCacher caches a remote image to object storage.
type ImageCacher interface {
	CacheImage(ctx context.Context, req CacheImageRequest) (*CacheImageResult, error)
}

// ImageByteCacher caches an image already read into memory (e.g. a local
// sidecar file) to object storage. Implemented by imagecache.Cacher alongside
// ImageCacher; the processor type-asserts it for file:// sources.
type ImageByteCacher interface {
	CacheImageBytes(ctx context.Context, data []byte, req CacheImageRequest) (*CacheImageResult, error)
}

type ImageCacheJobEnqueuer interface {
	Enqueue(ctx context.Context, in EnqueueImageCacheJobInput) error
	EnqueueBatch(ctx context.Context, inputs []EnqueueImageCacheJobInput) (int, error)
}

// SeasonsRequest is passed to EpisodeProvider.GetSeasons().
type SeasonsRequest struct {
	ProviderIDs map[string]string
	ContentType string
	Language    string
	// Ordering names one of the provider's episode orders (ListEpisodeOrders);
	// empty is its default order.
	Ordering string
	// Local sidecar context (additive, internal — mirrors MetadataRequest).
	// SeriesRootPaths are directories already validated as safe for
	// directory-level sidecars (the series root); SeasonDirectoryPaths maps
	// each directory-derived season number to its candidate directories.
	// ShowFilePaths lists every cataloged media file of the show; a local
	// provider reads a season folder only while one of them is still in it.
	// All are empty for purely remote providers, which key off ProviderIDs.
	SeriesRootPaths      []string
	SeasonDirectoryPaths map[int][]string
	ShowFilePaths        []string
}

// EpisodesRequest is passed to EpisodeProvider.GetEpisodes().
type EpisodesRequest struct {
	ProviderIDs  map[string]string
	SeasonNumber int
	Language     string
	// Ordering as on SeasonsRequest; SeasonNumber is a season of that order.
	Ordering string
	// Local sidecar context (additive, internal). SeriesRootPaths as on
	// SeasonsRequest; EpisodeFilePaths maps each filename-derived episode
	// number within SeasonNumber to that episode's media file paths.
	// ShowFilePaths lists every cataloged media file of the show; a local
	// provider checks them, with EpisodeFilePaths' files, to tell a deleted
	// file from a missing share (seasons can share one folder), and reads
	// sidecars only for EpisodeFilePaths.
	SeriesRootPaths  []string
	EpisodeFilePaths map[int][]string
	ShowFilePaths    []string
}

// SeasonResult carries season data from a provider.
type SeasonResult struct {
	ContentID    string
	SeasonNumber int
	Title        string
	Overview     string
	// TitleLanguage and OverviewLanguage follow MetadataResult.OverviewLanguage.
	TitleLanguage    string
	OverviewLanguage string
	AirDate          string
	PosterPath       string
	PosterSourcePath string
	PosterThumbhash  string
	// BackdropPath is the season's landscape art, a provider path. Seasons
	// take no local backdrop.
	BackdropPath string
	Episodes     []EpisodeResult

	// remotePosterPath keeps the best remote poster when a local sidecar
	// poster won the merge (preferLocalSeasonPoster). Local art belongs to the
	// base season row, so a write that only touches the localization row uses
	// this provider poster instead.
	remotePosterPath      string
	remotePosterThumbhash string
	// customPoster is an admin's uploaded poster for an arranged season
	// (applyCustomLayout); it replaces the provider's poster on the row.
	customPoster *CustomSeasonPoster
	// artworkOnly marks a result that carries the poster the libraries offer and
	// nothing else (a reconcile's, or a child the files no longer answer for):
	// persisting writes the poster of the stored season it names, when two
	// libraries share the season, and no other column but updated_at.
	artworkOnly bool
	// originalLanguage is set when the only text is in the show's original
	// language, which takes no other language's place (markOriginalText).
	originalLanguage string
}

// EpisodeResult carries episode data from a provider.
type EpisodeResult struct {
	ContentID     string
	ProviderIDs   map[string]string
	SeasonNumber  int
	EpisodeNumber int
	Title         string
	Overview      string
	// TitleLanguage and OverviewLanguage follow MetadataResult.OverviewLanguage.
	TitleLanguage    string
	OverviewLanguage string
	AirDate          string
	Runtime          int
	Ratings          Ratings
	StillPath        string
	StillSourcePath  string
	StillThumbhash   string
	// DefaultSeasonNumber and DefaultEpisodeNumber place the episode in the
	// provider's default order when it was fetched in another order; nil
	// when the provider did not say.
	DefaultSeasonNumber  *int
	DefaultEpisodeNumber *int
	// FileSeasonNumber and FileEpisodeNumber are the numbers a file name
	// gives this episode, in the order the series' files are named in;
	// FileNumbered is false when that order does not have the episode.
	// Set by assignFileNumbers before persisting.
	FileSeasonNumber  int
	FileEpisodeNumber int
	FileNumbered      bool
	// ProviderSeasonNumber and ProviderEpisodeNumber place the episode in
	// its structure provider's default order, for services that address
	// episodes by number. Set by assignProviderNumbers before a layout.
	ProviderSeasonNumber  int
	ProviderEpisodeNumber int

	// Providers with the same slug share a result list. Keep each answer's
	// installation until the numbering provider's date has been selected.
	installationID int
	// refreshAirDate is the date from the numbering provider or local NFO.
	// AirDate may also come from a provider that numbers the show differently.
	refreshAirDate string
	// stillFallback is the remote still a local one displaced while results
	// merged; the episode shows it until the local copy is cached.
	stillFallback string
	// titleLocal marks a title from the library's own files, which stands
	// even when it looks like a numbered stand-in.
	titleLocal bool
	// artworkOnly is SeasonResult.artworkOnly for an episode's still.
	artworkOnly bool
	// originalLanguage is SeasonResult.originalLanguage.
	originalLanguage string
}
