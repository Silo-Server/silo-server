package handlers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"log/slog"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/overlays"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// EpisodeFileProvider retrieves media files linked to an episode.
type EpisodeFileProvider interface {
	GetByContentID(ctx context.Context, contentID string) ([]*models.MediaFile, error)
	GetByEpisodeID(ctx context.Context, episodeID string) ([]*models.MediaFile, error)
	ListByContentIDs(ctx context.Context, contentIDs []string) (map[string][]*models.MediaFile, error)
}

type batchEpisodeFileProvider interface {
	ListByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error)
}

type overlayFileProvider interface {
	ListOverlayFilesByContentIDs(ctx context.Context, contentIDs []string) (map[string][]*models.MediaFile, error)
	ListOverlayFilesByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error)
}

// episodeListFileProvider loads only the file fields a season's episode list
// renders: access, version rows, the unreadable flag, and overlay badges.
type episodeListFileProvider interface {
	ListEpisodeListFilesByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error)
}

type MetadataRefreshRequester interface {
	RequestStaleMetadataRefresh(ctx context.Context, targetType, contentID string) error
}

// TrailerRefreshRequester starts a viewer-triggered trailer fetch for one item
// and reports whether it was queued, in cooldown, or disabled by every
// containing library. Implemented by *metadata.MetadataService.
type TrailerRefreshRequester interface {
	RequestTrailersRefresh(ctx context.Context, contentID string) (metadata.TrailerRefreshOutcome, error)
}

// trailerItemAccess resolves and authorizes the item behind the trailer
// refresh route. The concrete *catalog.ItemRepository satisfies it; the
// interface keeps the handler testable without a database.
type trailerItemAccess interface {
	GetByID(ctx context.Context, contentID string) (*models.MediaItem, error)
	EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
}

// trailerSeasonLookup and trailerEpisodeLookup resolve the content IDs that are
// not media_items rows. Season and episode detail pages carry their own IDs, so
// without these a client that asks for their trailers would get a 404 that
// looks like a missing item instead of the contracted "wrong type" answer.
type trailerSeasonLookup interface {
	GetByID(ctx context.Context, contentID string) (*models.Season, error)
}

type trailerEpisodeLookup interface {
	GetByID(ctx context.Context, contentID string) (*models.Episode, error)
}

type LocalWatchEventDispatcher interface {
	HandleLocalWatchEvent(ctx context.Context, event watchsync.LocalWatchEvent) error
}

type EbookReaderProgressLister interface {
	ListByContentIDs(ctx context.Context, userID int, profileID string, contentIDs []string) (map[string]EbookReaderProgress, error)
}

// ItemsHandler handles browse, search, item detail, and series endpoints.
type ItemsHandler struct {
	browseRepo               *catalog.BrowseRepository
	itemRepo                 *catalog.ItemRepository
	episodeRepo              *catalog.EpisodeRepository
	seasonRepo               *catalog.SeasonRepository
	ratingsRepo              ratingsRepository
	catalogResolver          *catalog.CatalogResolver
	playableTargets          *catalog.PlayableTargetResolver
	fileRepo                 EpisodeFileProvider
	detailSvc                *catalog.DetailService
	storeProvider            userstore.UserStoreProvider
	watchState               *watchstate.Service
	signalsNotifier          SignalsChangedNotifier
	metadataRefreshRequester MetadataRefreshRequester
	trailerRefreshRequester  TrailerRefreshRequester
	trailerItemAccess        trailerItemAccess
	trailerSeasonLookup      trailerSeasonLookup
	trailerEpisodeLookup     trailerEpisodeLookup
	trailerRefreshLimiter    ratelimit.RateLimiter
	localWatchDispatcher     LocalWatchEventDispatcher
	ebookProgressStore       EbookReaderProgressLister
	ebookReadStateStore      EbookReadStateStore
	EventsHub                *evt.Hub
	UserRepo                 *auth.UserRepository
	AccessGroups             access.GroupPolicyProvider // optional; resolves inherited library access when no scope is in context
	MarkerPopulation         MarkerPopulationService
	MarkerFileResolver       FilePathResolver
	MarkerImageURLs          interface {
		ResolveURLs(context.Context, []string) map[string]catalog.ResolvedImageURL
	}
}

// NewItemsHandler creates a new ItemsHandler.
func NewItemsHandler(
	browseRepo *catalog.BrowseRepository,
	itemRepo *catalog.ItemRepository,
	episodeRepo *catalog.EpisodeRepository,
	seasonRepo *catalog.SeasonRepository,
	ratingsRepo ratingsRepository,
	fileRepo EpisodeFileProvider,
	storeProvider userstore.UserStoreProvider,
	detailSvc *catalog.DetailService,
	providerIDRepo *catalog.ProviderIDRepository,
) *ItemsHandler {
	return &ItemsHandler{
		browseRepo:  browseRepo,
		itemRepo:    itemRepo,
		episodeRepo: episodeRepo,
		seasonRepo:  seasonRepo,
		ratingsRepo: ratingsRepo,
		catalogResolver: catalog.NewCatalogResolver(browseRepo, itemRepo).
			WithEpisodeRepository(episodeRepo).
			WithUserStoreProvider(storeProvider),
		playableTargets: catalog.NewPlayableTargetResolverForItems(itemRepo),
		fileRepo:        fileRepo,
		storeProvider:   storeProvider,
		watchState: watchstate.NewService(storeProvider).WithStableIdentityResolver(
			watchstate.NewStableIdentityResolver(itemRepo, episodeRepo, providerIDRepo),
		),
		detailSvc: detailSvc,
	}
}

// SetCompletionObserver wires an optional observer notified when a watch
// completes (used to auto-remove fully-watched items from the watchlist).
func (h *ItemsHandler) SetCompletionObserver(obs watchstate.CompletionObserver) {
	if h == nil || h.watchState == nil || obs == nil {
		return
	}
	h.watchState.WithCompletionObserver(obs)
}

// SetSignalsChangedNotifier configures where changes to a profile's
// recommendation signals are reported. Without it they are not reported.
func (h *ItemsHandler) SetSignalsChangedNotifier(notifier SignalsChangedNotifier) {
	h.signalsNotifier = notifier
}

func (h *ItemsHandler) SetMetadataRefreshRequester(requester MetadataRefreshRequester) {
	h.metadataRefreshRequester = requester
}

// SetTrailerRefreshLimiter wires the process's configured rate limiter into the
// trailer fetch action, so the per-user budget is shared across instances when
// the deployment runs the Redis backend. A private in-memory limiter would give
// each instance its own allowance for the same user, and the per-item database
// cooldown cannot make up the difference — it bounds one item, while this
// budget bounds how many distinct items a user can start refreshes for.
//
// Call before SetTrailerRefreshRequester, which falls back to a private
// in-memory limiter when none is set (single-instance deployments, and any
// deployment with rate limiting turned off entirely).
func (h *ItemsHandler) SetTrailerRefreshLimiter(limiter ratelimit.RateLimiter) {
	if h == nil || limiter == nil {
		return
	}
	h.trailerRefreshLimiter = limiter
}

// SetTrailerRefreshRequester wires the viewer-facing trailer fetch action.
// Leaving it unset disables the route's behavior (503), so the router only
// registers it when the metadata service is available.
func (h *ItemsHandler) SetTrailerRefreshRequester(requester TrailerRefreshRequester) {
	if h == nil {
		return
	}
	h.trailerRefreshRequester = requester
	if h.trailerRefreshLimiter == nil {
		h.trailerRefreshLimiter = ratelimit.NewMemoryLimiter()
	}
	if h.trailerItemAccess == nil && h.itemRepo != nil {
		h.trailerItemAccess = h.itemRepo
	}
	// Seasons and episodes are not media_items rows, so the route needs these
	// to tell "this ID is an episode" from "no such content".
	if h.trailerSeasonLookup == nil && h.seasonRepo != nil {
		h.trailerSeasonLookup = h.seasonRepo
	}
	if h.trailerEpisodeLookup == nil && h.episodeRepo != nil {
		h.trailerEpisodeLookup = h.episodeRepo
	}
}

func (h *ItemsHandler) SetCatalogSearchProvider(provider catalog.CatalogSearchProvider) {
	if h == nil || h.catalogResolver == nil || provider == nil {
		return
	}
	h.catalogResolver.WithSearchProvider(provider)
}

// SetPersonalCollectionAccess limits the catalog's reads of another
// profile's shared personal collection to its owner's access.
func (h *ItemsHandler) SetPersonalCollectionAccess(owners catalog.PersonalCollectionAccess) {
	if h == nil || h.catalogResolver == nil || owners == nil {
		return
	}
	h.catalogResolver.WithPersonalCollectionAccess(owners)
}

func (h *ItemsHandler) SetLocalWatchEventDispatcher(dispatcher LocalWatchEventDispatcher) {
	h.localWatchDispatcher = dispatcher
}

func (h *ItemsHandler) SetEbookReaderProgressStore(store EbookReaderProgressReadWriter) {
	h.ebookProgressStore = store
	h.ebookReadStateStore = store
}

func (h *ItemsHandler) maybeRequestStaleDetailMetadataRefresh(ctx context.Context, detail *catalog.ItemDetail) {
	if h == nil || detail == nil || h.metadataRefreshRequester == nil {
		return
	}
	switch detail.Type {
	case "episode":
		if h.episodeRepo == nil {
			return
		}
		episode, err := h.episodeRepo.GetByID(ctx, detail.ContentID)
		if err == nil {
			h.maybeRequestStaleEpisodeMetadataRefresh(ctx, episode)
		}
	case "season":
		if h.episodeRepo == nil {
			return
		}
		episodes, err := h.episodeRepo.ListBySeasonID(ctx, detail.ContentID)
		if err == nil {
			h.maybeRequestStaleSeasonMetadataRefresh(ctx, detail.ContentID, episodes)
		}
	case "series":
		if detail.EpisodeMetadataIncomplete {
			h.requestStaleMetadataRefresh(ctx, "item", detail.ContentID)
		}
	}
}

func (h *ItemsHandler) maybeRequestStaleEpisodeMetadataRefresh(ctx context.Context, episode *models.Episode) {
	if h == nil || h.metadataRefreshRequester == nil || episode == nil {
		return
	}
	if metadata.EpisodeHasActionableMetadataDebt(episode, time.Now()) {
		h.requestStaleMetadataRefresh(ctx, "episode", episode.ContentID)
	}
}

func (h *ItemsHandler) maybeRequestStaleSeasonMetadataRefresh(ctx context.Context, seasonID string, episodes []*models.Episode) {
	if h == nil || h.metadataRefreshRequester == nil || strings.TrimSpace(seasonID) == "" {
		return
	}
	now := time.Now()
	for _, episode := range episodes {
		if metadata.EpisodeHasActionableMetadataDebt(episode, now) {
			h.requestStaleMetadataRefresh(ctx, "season", seasonID)
			return
		}
	}
}

func (h *ItemsHandler) requestStaleMetadataRefresh(ctx context.Context, targetType, contentID string) {
	if h == nil || h.metadataRefreshRequester == nil || strings.TrimSpace(contentID) == "" {
		return
	}
	if err := h.metadataRefreshRequester.RequestStaleMetadataRefresh(ctx, targetType, contentID); err != nil {
		slog.WarnContext(ctx, "catalog: failed to request stale metadata refresh", "component", "api",
			"target_type", targetType,
			"content_id", contentID,
			"error", err)
	}
}

// --- Response types ---

// itemListResponse is the shape of a single item in browse/search list responses.
type itemListResponse struct {
	ContentID     string   `json:"content_id"`
	PlayContentID string   `json:"play_content_id,omitempty"`
	Type          string   `json:"type"`
	Title         string   `json:"title"`
	SeriesID      string   `json:"series_id,omitempty"`
	SeriesTitle   string   `json:"series_title,omitempty"`
	SeasonNumber  *int     `json:"season_number,omitempty"`
	EpisodeNumber *int     `json:"episode_number,omitempty"`
	Year          int      `json:"year,omitempty"`
	Runtime       int      `json:"runtime,omitempty"`
	Genres        []string `json:"genres"`
	Studios       []string `json:"studios,omitempty"`
	Networks      []string `json:"networks,omitempty"`
	ContentRating string   `json:"content_rating,omitempty"`
	// AdvisoryAge, AdvisorySource, the external IDs, and LogoURL carry the
	// item's advisory, identity, and logo to the v2 card renderer. json:"-"
	// because /api/v1 is frozen: the fields exist on the Go struct only, and
	// apiv2 emits them under its own names.
	AdvisoryAge    *int   `json:"-"`
	AdvisorySource string `json:"-"`
	ImdbID         string `json:"-"`
	TmdbID         string `json:"-"`
	TvdbID         string `json:"-"`
	Status         string `json:"status"`
	ShowStatus     string `json:"show_status,omitempty"`
	// EpisodeLabels is a date-labeled series' choice (see
	// models.EpisodeLabelsAirDate), on the series card and its episode cards;
	// AirDate is an episode card's air date. json:"-" because /api/v1 is
	// frozen; apiv2 emits both.
	EpisodeLabels          string   `json:"-"`
	AirDate                string   `json:"-"`
	RatingIMDB             *float64 `json:"rating_imdb,omitempty"`
	RatingTMDB             *float64 `json:"rating_tmdb,omitempty"`
	RatingRTCritic         *int     `json:"rating_rt_critic,omitempty"`
	RatingRTAudience       *int     `json:"rating_rt_audience,omitempty"`
	OriginalLanguage       string   `json:"original_language,omitempty"`
	Overview               string   `json:"overview,omitempty"`
	posterPath             string
	backdropPath           string
	PosterIsEpisodeStill   *bool                  `json:"-"`
	BackdropIsEpisodeStill *bool                  `json:"-"`
	PosterURL              string                 `json:"poster_url,omitempty"`
	PosterThumbhash        string                 `json:"poster_thumbhash,omitempty"`
	BackdropURL            string                 `json:"backdrop_url,omitempty"`
	BackdropThumbhash      string                 `json:"backdrop_thumbhash,omitempty"`
	LogoURL                string                 `json:"-"`
	ReleaseDate            *string                `json:"release_date,omitempty"`
	LastAirDate            *string                `json:"last_air_date,omitempty"`
	AddedAt                *time.Time             `json:"added_at,omitempty"`
	MangaChapterCount      *int                   `json:"manga_chapter_count,omitempty"`
	MangaVolumeCount       *int                   `json:"manga_volume_count,omitempty"`
	OverlaySummary         *models.OverlaySummary `json:"overlay_summary,omitempty"`
	// Availability is the series poster fraction (complete released seasons
	// over released seasons). json:"-" because /api/v1 is frozen.
	Availability      *catalog.Availability       `json:"-"`
	SortMetrics       *sortMetricsResponse        `json:"sort_metrics,omitempty"`
	ProgressUpdatedAt *string                     `json:"-"`
	ItemSource        string                      `json:"-"`
	UserState         *itemUserStateResponse      `json:"user_state,omitempty"`
	WorkID            string                      `json:"work_id,omitempty"`
	WorkTitle         string                      `json:"work_title,omitempty"`
	WorkFormats       []catalog.WorkFormatSummary `json:"work_formats,omitempty"`

	// ParentArtwork reaches the v2 card only; v1 is frozen.
	ParentArtwork EpisodeParentArtworkView `json:"-"`
	// Authors, PositionSeconds and DurationSeconds reach the v2 card only;
	// catalog browse fills them (listBookAuthors, listInProgressPositions).
	Authors         []string `json:"-"`
	PositionSeconds *float64 `json:"-"`
	DurationSeconds *float64 `json:"-"`
}

type sortMetricsResponse struct {
	ReleaseDate    *string  `json:"release_date,omitempty"`
	RuntimeMinutes *int     `json:"runtime_minutes,omitempty"`
	Resolution     string   `json:"resolution,omitempty"`
	BitrateKbps    *int     `json:"bitrate_kbps,omitempty"`
	ProgressRatio  *float64 `json:"progress_ratio,omitempty"`
	ViewedAt       string   `json:"viewed_at,omitempty"`
	PlayCount      *int     `json:"play_count,omitempty"`
	Author         string   `json:"author,omitempty"`
	Narrator       string   `json:"narrator,omitempty"`
	SeriesName     string   `json:"series_name,omitempty"`
}

type itemListImageURLs struct {
	posterURL   string
	backdropURL string
	logoURL     string
	parents     episodeParentImageURLs
}

// browseResponse is the paginated response for the /items endpoint.
type browseResponse struct {
	Total      int                `json:"total"`
	TotalExact bool               `json:"total_exact"`
	HasMore    bool               `json:"has_more"`
	Items      []itemListResponse `json:"items"`
}

// seasonResponse is the shape of a season in API responses.
type seasonResponse struct {
	ContentID     string `json:"content_id"`
	PlayContentID string `json:"play_content_id,omitempty"`
	SeasonNumber  int    `json:"season_number"`
	IsSpecials    bool   `json:"is_specials,omitempty"`
	Title         string `json:"title"`
	Overview      string `json:"overview,omitempty"`
	AirDate       string `json:"air_date,omitempty"`
	EpisodeCount  int    `json:"episode_count"`
	// Availability is episodes in the library over known episodes. json:"-"
	// because /api/v1 is frozen.
	Availability    *catalog.Availability   `json:"-"`
	PosterURL       string                  `json:"poster_url,omitempty"`
	PosterThumbhash string                  `json:"poster_thumbhash,omitempty"`
	UserData        *catalog.SeasonUserData `json:"user_data,omitempty"`
	// MachineTranslatedFields reaches the v2 season row only; v1 is frozen.
	MachineTranslatedFields []string `json:"-"`
}

// episodeFileResponse represents a file version available for an episode.
type episodeFileResponse struct {
	FileID        int    `json:"file_id"`
	Resolution    string `json:"resolution,omitempty"`
	CodecVideo    string `json:"codec_video,omitempty"`
	HDR           bool   `json:"hdr"`
	AudioChannels int    `json:"audio_channels,omitempty"`
	Container     string `json:"container,omitempty"`
	FileSize      int64  `json:"file_size"`
	// Unreadable feeds the v2 episode file; /api/v1 is frozen, so it stays off
	// that wire.
	Unreadable bool `json:"-"`
}

// spannedEpisodeResponse is an episode listed as a part of the multi-episode
// row that plays it instead of under a row of its own.
type spannedEpisodeResponse struct {
	ContentID               string
	EpisodeNumber           int
	Title                   string
	Overview                string
	MachineTranslatedFields []string
}

// episodeResponse is the shape of an episode in API responses.
type episodeResponse struct {
	StillIsEpisodeStill *bool                   `json:"-"`
	ContentID           string                  `json:"content_id"`
	SeasonNumber        int                     `json:"season_number"`
	EpisodeNumber       int                     `json:"episode_number"`
	Title               string                  `json:"title"`
	Overview            string                  `json:"overview,omitempty"`
	AirDate             string                  `json:"air_date,omitempty"`
	Runtime             int                     `json:"runtime"`
	ImdbID              string                  `json:"imdb_id,omitempty"`
	TmdbID              string                  `json:"tmdb_id,omitempty"`
	TvdbID              string                  `json:"tvdb_id,omitempty"`
	StillURL            string                  `json:"still_url,omitempty"`
	StillThumbhash      string                  `json:"still_thumbhash,omitempty"`
	UserData            *catalog.SeasonUserData `json:"user_data,omitempty"`
	Files               []episodeFileResponse   `json:"files,omitempty"`
	OverlaySummary      *models.OverlaySummary  `json:"overlay_summary,omitempty"`
	// RatingIMDB and RatingTMDB feed the v2 episode's ratings; /api/v1 is
	// frozen, so they stay off its wire.
	RatingIMDB *float64 `json:"-"`
	RatingTMDB *float64 `json:"-"`
	// MachineTranslatedFields reaches the v2 episode row only; v1 is frozen.
	MachineTranslatedFields []string `json:"-"`
	// PendingTranslationLanguage reaches the v2 episode row only; v1 is frozen.
	PendingTranslationLanguage string `json:"-"`
	// EpisodeNumberEnd and SpannedEpisodes describe a multi-episode row: the
	// last episode number its video plays and the later episodes folded into
	// it. They reach the v2 episode row only; v1 is frozen.
	EpisodeNumberEnd int                      `json:"-"`
	SpannedEpisodes  []spannedEpisodeResponse `json:"-"`
}

type episodeImageFallback struct {
	Path      string
	Thumbhash string
}

type watchedStateResponse struct {
	ContentID     string `json:"content_id"`
	Type          string `json:"type"`
	AffectedCount int    `json:"affected_count"`
	Played        bool   `json:"played"`
}

// --- Handler methods ---

// trailerRefreshRate bounds how often one user may trigger trailer fetches
// across all items. The per-item cooldown enforced by the metadata service is
// the real budget; this only keeps a misbehaving client from hammering the
// endpoint (same shape as personRefreshRate).
var trailerRefreshRate = ratelimit.Rate{
	RequestsPerSecond: 10,
	RequestsPerMinute: 10,
	Burst:             10,
}

// trailerRefreshLimiterKey namespaces this action's per-user counter. The
// limiter behind it is normally the process-wide one shared with the rate-limit
// middleware, whose keys are namespaced the same way ("ip:", "key:").
func trailerRefreshLimiterKey(userID int) string {
	return "trailers:" + strconv.Itoa(userID)
}

// trailerRefreshTarget is what a content ID on the trailer refresh route turned
// out to be: whether trailers apply to it at all, and which item ID authorizes
// it (a season or episode is authorized through its series).
type trailerRefreshTarget struct {
	supportsTrailers bool
	accessContentID  string
}

// resolveTrailerRefreshTarget identifies the content behind an ID the same way
// the on-view translation route does. Seasons and episodes live in their own
// tables, so a media_items miss is not proof the content is absent — falling
// through to those lookups is what lets a real episode ID answer 400
// unsupported-type instead of a misleading 404.
func (h *ItemsHandler) resolveTrailerRefreshTarget(ctx context.Context, contentID string) (trailerRefreshTarget, error) {
	item, err := h.trailerItemAccess.GetByID(ctx, contentID)
	switch {
	case err == nil && item != nil:
		return trailerRefreshTarget{
			supportsTrailers: item.Type == "movie" || item.Type == "series",
			accessContentID:  contentID,
		}, nil
	case err == nil, errors.Is(err, catalog.ErrItemNotFound):
		// Fall through to the season and episode lookups.
	default:
		return trailerRefreshTarget{}, err
	}

	if h.trailerSeasonLookup != nil {
		season, err := h.trailerSeasonLookup.GetByID(ctx, contentID)
		switch {
		case err == nil && season != nil:
			return trailerRefreshTarget{accessContentID: season.SeriesID}, nil
		case err == nil, errors.Is(err, catalog.ErrSeasonNotFound):
		default:
			return trailerRefreshTarget{}, err
		}
	}

	if h.trailerEpisodeLookup != nil {
		episode, err := h.trailerEpisodeLookup.GetByID(ctx, contentID)
		switch {
		case err == nil && episode != nil:
			return trailerRefreshTarget{accessContentID: episode.SeriesID}, nil
		case err == nil, errors.Is(err, catalog.ErrEpisodeNotFound):
		default:
			return trailerRefreshTarget{}, err
		}
	}

	return trailerRefreshTarget{}, catalog.ErrItemNotFound
}

func (h *ItemsHandler) dispatchLocalWatchEvent(
	ctx context.Context,
	kind watchsync.LocalWatchEventKind,
	userID int,
	profileID string,
	result watchstate.ManualMarkResult,
) {
	if h == nil || h.localWatchDispatcher == nil {
		return
	}
	plays := watchsync.LocalPlaysFromHistory(result.Entries)
	if len(plays) == 0 {
		return
	}
	if err := h.localWatchDispatcher.HandleLocalWatchEvent(ctx, watchsync.LocalWatchEvent{
		Kind:      kind,
		UserID:    userID,
		ProfileID: profileID,
		Plays:     plays,
	}); err != nil {
		slog.WarnContext(ctx, "failed to queue local watch provider event", "component", "api", "kind", kind, "user_id", userID, "profile_id", profileID, "error", err)
	}
}

func (h *ItemsHandler) listPlayableTargets(ctx context.Context, v ItemViewer, items []*models.MediaItem, libraryIDs []int, filter catalog.AccessFilter) map[string]string {
	inputs := make([]catalog.PlayableTargetInput, 0, len(items))
	for _, item := range items {
		if item == nil || item.ContentID == "" {
			continue
		}
		inputs = append(inputs, playableTargetInputForItem(item))
	}
	return h.resolvePlayableTargetInputs(ctx, v, inputs, libraryIDs, filter)
}

// playableTargetInputForItem builds the resolver input for one displayed card.
// Keep the anchor hint in sync with playableTargetKeyForItem so each row
// receives the playback target resolved for its own hint.
func playableTargetInputForItem(item *models.MediaItem) catalog.PlayableTargetInput {
	return catalog.PlayableTargetInput{
		ContentID: item.ContentID,
		Type:      item.Type,
		// The item's own hint is profile-independent and cached across
		// profiles, so it is routed through the resolver for validation
		// instead of being emitted directly.
		PreferredContentID: item.PlayContentID,
	}
}

func playableTargetKeyForItem(item *models.MediaItem) string {
	return playableTargetInputForItem(item).Key()
}

func (h *ItemsHandler) resolvePlayableTargetInputs(ctx context.Context, v ItemViewer, inputs []catalog.PlayableTargetInput, libraryIDs []int, filter catalog.AccessFilter) map[string]string {
	return catalog.PlayableTargetIDs(h.resolvePlayableTargets(ctx, v, inputs, libraryIDs, filter))
}

// resolvePlayableTargets is resolvePlayableTargetInputs with each target's
// season attached.
func (h *ItemsHandler) resolvePlayableTargets(ctx context.Context, v ItemViewer, inputs []catalog.PlayableTargetInput, libraryIDs []int, filter catalog.AccessFilter) map[string]catalog.PlayableTarget {
	if h == nil || h.playableTargets == nil || len(inputs) == 0 {
		return map[string]catalog.PlayableTarget{}
	}
	store, _, _ := h.viewerUserStore(ctx, v)
	return h.optionalPlayableTargets(ctx, catalog.PlayableTargetQuery{
		UserID: v.accountID(ctx), ProfileID: v.ProfileID, LibraryIDs: libraryIDs,
		Access: filter, Items: inputs, ProgressStore: store,
	})
}

func (h *ItemsHandler) optionalPlayableTargets(ctx context.Context, query catalog.PlayableTargetQuery) map[string]catalog.PlayableTarget {
	targets, err := h.playableTargets.ResolveTargets(ctx, query)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "resolving playable poster targets", "component", "api", "error", err)
		return map[string]catalog.PlayableTarget{}
	}
	return targets
}

func (h *ItemsHandler) enrichSeasonPlayTargets(ctx context.Context, v ItemViewer, seriesID string, seasons []seasonResponse) {
	inputs := make([]catalog.PlayableTargetInput, 0, len(seasons))
	for i := range seasons {
		inputs = append(inputs, seasonPlayableTargetInput(seriesID, &seasons[i]))
	}
	targets := h.resolvePlayableTargetInputs(ctx, v, inputs, nil, v.Access)
	for i := range inputs {
		seasons[i].PlayContentID = targets[inputs[i].Key()]
	}
}

// resolveSeasonPlayTarget is the single-season counterpart of
// enrichSeasonPlayTargets, for the endpoints that return one season.
func (h *ItemsHandler) resolveSeasonPlayTarget(ctx context.Context, v ItemViewer, seriesID string, season *seasonResponse) {
	if season == nil {
		return
	}
	inputs := []catalog.PlayableTargetInput{seasonPlayableTargetInput(seriesID, season)}
	targets := h.resolvePlayableTargetInputs(ctx, v, inputs, nil, v.Access)
	season.PlayContentID = targets[inputs[0].Key()]
}

func seasonPlayableTargetInput(seriesID string, season *seasonResponse) catalog.PlayableTargetInput {
	seasonNumber := season.SeasonNumber
	return catalog.PlayableTargetInput{
		ContentID:    season.ContentID,
		Type:         "season",
		SeriesID:     seriesID,
		SeasonNumber: &seasonNumber,
	}
}

func itemListResponseShell(item *models.MediaItem, overlaySummary *models.OverlaySummary, userState *itemUserStateResponse) itemListResponse {
	resp := itemListResponse{
		posterPath:        item.PosterPath,
		backdropPath:      item.BackdropPath,
		ContentID:         item.ContentID,
		PlayContentID:     item.PlayContentID,
		Type:              item.Type,
		Title:             item.Title,
		Year:              item.Year,
		Runtime:           item.Runtime,
		Genres:            item.Genres,
		Studios:           item.Studios,
		Networks:          item.Networks,
		ContentRating:     item.ContentRating,
		AdvisoryAge:       item.AdvisoryAge,
		AdvisorySource:    item.AdvisorySource,
		Status:            item.Status,
		ShowStatus:        item.ShowStatus,
		RatingIMDB:        item.RatingIMDB,
		RatingTMDB:        item.RatingTMDB,
		RatingRTCritic:    item.RatingRTCritic,
		RatingRTAudience:  item.RatingRTAudience,
		ImdbID:            item.ImdbID,
		TmdbID:            item.TmdbID,
		TvdbID:            item.TvdbID,
		OriginalLanguage:  item.OriginalLanguage,
		Overview:          item.Overview,
		PosterThumbhash:   item.PosterThumbhash,
		BackdropThumbhash: item.BackdropThumbhash,
		OverlaySummary:    overlaySummary,
		UserState:         userState,
	}

	resp.AddedAt = item.AddedAt
	resp.MangaChapterCount = item.MangaChapterCount
	resp.MangaVolumeCount = item.MangaVolumeCount
	resp.ReleaseDate = item.ReleaseDate
	resp.LastAirDate = item.LastAirDate
	resp.EpisodeLabels = item.EpisodeLabels
	if resp.Genres == nil {
		resp.Genres = []string{}
	}

	return resp
}

func (h *ItemsHandler) localizeItemListModels(ctx context.Context, items []*models.MediaItem, filter catalog.AccessFilter) []*models.MediaItem {
	if h == nil || h.detailSvc == nil || len(items) == 0 {
		return items
	}
	localized, err := h.detailSvc.LocalizeItemModels(ctx, items, filter)
	if err != nil || len(localized) != len(items) {
		return items
	}
	return localized
}

// episodeMetadata supplies episode cards' parent artwork, which signs at the
// card's poster and backdrop sizes in the same batch.
func (h *ItemsHandler) itemListCardImageURLs(ctx context.Context, items []*models.MediaItem, episodeMetadata map[string]episodeBrowseMetadata, art imagesize.Request) map[string]itemListImageURLs {
	urls := make(map[string]itemListImageURLs, len(items))
	if h == nil || h.detailSvc == nil || len(items) == 0 {
		return urls
	}

	type pendingImages struct {
		contentID          string
		posterPath         string
		backdropPath       string
		seriesPosterPath   string
		seriesBackdropPath string
		seasonPosterPath   string
	}

	pending := make([]pendingImages, 0, len(items))
	logoPaths := make(map[string]string, len(items))
	posterSize, backdropSize := art.For(imagesize.SlotPoster), art.For(imagesize.SlotBackdrop)
	posterHint, backdropHint := requestVariantHint("card", posterSize), requestVariantHint("card", backdropSize)
	var batch catalog.ArtworkBatch

	for _, item := range items {
		if item == nil || item.ContentID == "" {
			continue
		}
		images := pendingImages{
			contentID:    item.ContentID,
			posterPath:   sizedCardPath(item.PosterPath, artworkkey.ImagePoster, posterSize),
			backdropPath: sizedCardBackdropPath(item.BackdropPath, backdropSize),
		}
		if p := episodeMetadata[item.ContentID].ParentArtwork; p != nil && item.Type == "episode" {
			images.seriesPosterPath = sizedCardPath(p.SeriesPosterPath, artworkkey.ImagePoster, posterSize)
			images.seriesBackdropPath = sizedCardBackdropPath(p.SeriesBackdropPath, backdropSize)
			images.seasonPosterPath = sizedCardPath(p.SeasonPosterPath, artworkkey.ImagePoster, posterSize)
		}
		pending = append(pending, images)
		batch.Add(images.posterPath, posterHint)
		batch.Add(images.backdropPath, backdropHint)
		batch.Add(images.seriesPosterPath, posterHint)
		batch.Add(images.seriesBackdropPath, backdropHint)
		batch.Add(images.seasonPosterPath, posterHint)
		logoPaths[item.ContentID] = item.LogoPath
	}

	resolved := batch.Resolve(ctx, h.detailSvc, requestVariantHint("card", art.Size))
	logoURLs := signListingLogos(ctx, h.detailSvc, logoPaths, art.For(imagesize.SlotLogo))
	for _, images := range pending {
		urls[images.contentID] = itemListImageURLs{
			posterURL:   resolved.Get(images.posterPath, posterHint).URL,
			backdropURL: resolved.Get(images.backdropPath, backdropHint).URL,
			logoURL:     logoURLs[images.contentID],
			parents: episodeParentImageURLs{
				seriesPosterURL:   resolved.Get(images.seriesPosterPath, posterHint).URL,
				seriesBackdropURL: resolved.Get(images.seriesBackdropPath, backdropHint).URL,
				seasonPosterURL:   resolved.Get(images.seasonPosterPath, posterHint).URL,
			},
		}
	}
	return urls
}

// localizedLogoPaths maps each item's content ID to the logo path the
// viewer's presentation language picks, the one item detail shows. A logo is a
// wordmark with text in it, so the stored default can be the wrong language.
// When localization fails the stored paths stand.
func localizedLogoPaths(ctx context.Context, svc *catalog.DetailService, items []*models.MediaItem, filter catalog.AccessFilter) map[string]string {
	if svc != nil {
		if localized, err := svc.LocalizeItemModels(ctx, items, filter); err == nil && len(localized) == len(items) {
			items = localized
		}
	}
	paths := make(map[string]string, len(items))
	for _, item := range items {
		if item != nil && item.LogoPath != "" {
			paths[item.ContentID] = item.LogoPath
		}
	}
	return paths
}

// signListingLogos resolves listing-card logos in one batch. logoPaths maps a
// card's content ID to the logo path it shows, which the caller localizes for
// the viewer; the result is keyed the same way and omits cards with no logo.
//
// Logos resolve at item detail's size and plugin hint rather than the card
// hint the card's poster uses: a logo is the wordmark the title's page draws,
// and a card that shows a different file makes it change on open.
func signListingLogos(ctx context.Context, svc *catalog.DetailService, logoPaths map[string]string, size imagesize.Size) map[string]string {
	urls := make(map[string]string, len(logoPaths))
	if svc == nil || len(logoPaths) == 0 {
		return urls
	}
	sized := make(map[string]string, len(logoPaths))
	seen := make(map[string]struct{}, len(logoPaths))
	for contentID, path := range logoPaths {
		if path == "" || path == "-" {
			continue
		}
		path = sizedLogoPath(path, size)
		sized[contentID] = path
		seen[path] = struct{}{}
	}
	resolved := svc.PresignURLsWithExpiry(ctx, slices.Sorted(maps.Keys(seen)), requestVariantHint("featured", size))
	for contentID, path := range sized {
		if url := resolved[path].URL; url != "" {
			urls[contentID] = url
		}
	}
	return urls
}

type episodeBrowseMetadata struct {
	StillPath     string
	SeriesID      string
	SeriesTitle   string
	SeasonNumber  *int
	EpisodeNumber *int
	ParentArtwork *models.EpisodeParentArtwork
	EpisodeLabels string
	AirDate       string
}

func (h *ItemsHandler) listEpisodeBrowseMetadata(
	ctx context.Context,
	items []*models.MediaItem,
) map[string]episodeBrowseMetadata {
	if h == nil {
		return map[string]episodeBrowseMetadata{}
	}
	return listEpisodeCardMetadata(ctx, h.episodeRepo, items)
}

// listEpisodeCardMetadata loads what the episode cards among items need
// beyond their catalog row, in one query, keyed by episode content ID. Other
// types are not looked up; a nil repo or a failed read answers an empty map.
func listEpisodeCardMetadata(
	ctx context.Context,
	episodeRepo *catalog.EpisodeRepository,
	items []*models.MediaItem,
) map[string]episodeBrowseMetadata {
	if episodeRepo == nil {
		return map[string]episodeBrowseMetadata{}
	}

	episodeIDs := make([]string, 0)
	for _, item := range items {
		if item == nil || item.Type != "episode" || strings.TrimSpace(item.ContentID) == "" {
			continue
		}
		episodeIDs = append(episodeIDs, item.ContentID)
	}
	if len(episodeIDs) == 0 {
		return map[string]episodeBrowseMetadata{}
	}

	contexts, err := episodeRepo.ListCardContexts(ctx, episodeIDs)
	if err != nil || len(contexts) == 0 {
		return map[string]episodeBrowseMetadata{}
	}

	result := make(map[string]episodeBrowseMetadata, len(contexts))
	for contentID, c := range contexts {
		parent := c.ParentArtwork
		result[contentID] = episodeBrowseMetadata{
			StillPath:     c.StillPath,
			SeriesID:      c.SeriesID,
			SeriesTitle:   c.SeriesTitle,
			SeasonNumber:  &c.SeasonNumber,
			EpisodeNumber: &c.EpisodeNumber,
			ParentArtwork: &parent,
			EpisodeLabels: c.EpisodeLabels,
			AirDate:       c.AirDate,
		}
	}
	return result
}

func (h *ItemsHandler) listItemUserStates(ctx context.Context, v ItemViewer, items []*models.MediaItem) map[string]*itemUserStateResponse {
	store, profileID, ok := h.viewerUserStore(ctx, v)
	if !ok {
		return map[string]*itemUserStateResponse{}
	}
	states, err := resolveItemUserStatesWithOptions(ctx, store, profileID, h.episodeRepo, items, itemUserStateOptions{
		UserID:             v.accountID(ctx),
		EbookProgressStore: h.ebookProgressStore,
	})
	if err != nil {
		return map[string]*itemUserStateResponse{}
	}
	return states
}

// maxCardAuthors caps the author names one browse card carries.
const maxCardAuthors = 3

// listBookAuthors returns the author names of the audiobooks and ebooks in
// items, at most maxCardAuthors each, with one query for the page. Other
// types are not looked up, so a page without books costs nothing.
func (h *ItemsHandler) listBookAuthors(ctx context.Context, items []*models.MediaItem) map[string][]string {
	if h == nil || h.browseRepo == nil || h.browseRepo.Pool() == nil {
		return nil
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil && (item.Type == itemTypeAudiobook || item.Type == itemTypeEbook) {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	authors, err := catalog.ListBookAuthors(ctx, h.browseRepo.Pool(), ids, maxCardAuthors)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "listing browse card authors", "component", "api", "error", err)
		return nil
	}
	return authors
}

// listInProgressPositions returns the profile's visible progress on the items
// it has started and not finished, with one progress read for the page.
// Series, seasons, and ebooks have no playback position of their own and are
// not looked up. The caller still drops items user_state reports played.
func (h *ItemsHandler) listInProgressPositions(ctx context.Context, v ItemViewer, items []*models.MediaItem) map[string]userstore.WatchProgress {
	store, profileID, ok := h.viewerUserStore(ctx, v)
	if !ok {
		return nil
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item == nil || item.ContentID == "" {
			continue
		}
		switch item.Type {
		case "series", "season", itemTypeEbook:
			continue
		}
		ids = append(ids, item.ContentID)
	}
	if len(ids) == 0 {
		return nil
	}
	progress, err := store.ListProgressByMediaItems(ctx, profileID, ids)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "listing browse card positions", "component", "api", "error", err)
		return nil
	}
	for id, p := range progress {
		if p.Completed || p.PositionSeconds <= 0 || p.DurationSeconds <= 0 {
			delete(progress, id)
		}
	}
	return progress
}

// episodeResponseShell maps an already-localized episode onto the response
// shape, returning the card-variant still path for the caller to presign.
func episodeResponseShell(ep *models.Episode, fallback episodeImageFallback, size imagesize.Size) (episodeResponse, string) {
	stillPath := ep.StillPath
	stillThumbhash := ep.StillThumbhash
	if strings.TrimSpace(stillPath) == "" && strings.TrimSpace(fallback.Path) != "" {
		stillPath = fallback.Path
		stillThumbhash = fallback.Thumbhash
	}
	resp := episodeResponse{
		StillIsEpisodeStill: new(strings.TrimSpace(ep.StillPath) != ""),
		ContentID:           ep.ContentID,
		SeasonNumber:        ep.SeasonNumber,
		EpisodeNumber:       ep.EpisodeNumber,
		Title:               ep.Title,
		Overview:            ep.Overview,
		Runtime:             ep.Runtime,
		ImdbID:              ep.ImdbID,
		TmdbID:              ep.TmdbID,
		TvdbID:              ep.TvdbID,
		RatingIMDB:          ep.RatingIMDB,
		RatingTMDB:          ep.RatingTMDB,
		StillThumbhash:      stillThumbhash,

		MachineTranslatedFields:    ep.MachineTranslatedFields,
		PendingTranslationLanguage: ep.PendingTranslationLanguage,
	}

	if ep.AirDate != nil {
		resp.AirDate = ep.AirDate.Format("2006-01-02")
	}

	return resp, sizedCardPath(stillPath, artworkkey.ImageStill, size)
}

// buildEpisodeResponses converts episodes to API responses using batched
// lookups — localization, media files, watch progress, and image presigning
// each resolve in one round-trip for the whole list instead of per episode.
// Localization rewrites only text fields, so the lookups keyed by episode and
// series ID run alongside it.
func (h *ItemsHandler) buildEpisodeResponses(ctx context.Context, v ItemViewer, episodes []*models.Episode) []episodeResponse {
	filter := v.Access
	size := filter.ImageSizeFor(imagesize.SlotStill)

	episodeIDs := make([]string, 0, len(episodes))
	for _, ep := range episodes {
		if ep != nil && ep.ContentID != "" {
			episodeIDs = append(episodeIDs, ep.ContentID)
		}
	}

	var (
		localized      []*models.Episode
		localizedOK    bool
		fallbacks      map[string]episodeImageFallback
		filesByEpisode map[string][]*models.MediaFile
		userData       map[string]*catalog.SeasonUserData
		wg             sync.WaitGroup
	)
	if h.detailSvc != nil {
		wg.Go(func() {
			var err error
			localized, err = h.detailSvc.LocalizeEpisodeModels(ctx, episodes, filter)
			localizedOK = err == nil && len(localized) == len(episodes)
		})
	}
	wg.Go(func() { fallbacks = h.episodeImageFallbacks(ctx, episodes) })
	wg.Go(func() { filesByEpisode = h.listEpisodeListFiles(ctx, episodeIDs) })
	wg.Go(func() { userData = h.listLeafUserData(ctx, v, episodeIDs) })
	wg.Wait()
	if localizedOK {
		episodes = localized
	}

	resp := make([]episodeResponse, 0, len(episodes))
	stillPaths := make([]string, 0, len(episodes))
	for _, ep := range episodes {
		if ep == nil {
			continue
		}
		shell, stillPath := episodeResponseShell(ep, fallbacks[ep.SeriesID], size)
		resp = append(resp, shell)
		stillPaths = append(stillPaths, stillPath)
	}

	stillURLs := map[string]catalog.ResolvedImageURL{}
	if h.detailSvc != nil {
		stillURLs = h.detailSvc.PresignURLsWithExpiry(ctx, stillPaths, requestVariantHint("card", size))
	}
	hasCeiling := access.NormalizePlaybackQuality(filter.MaxPlaybackQuality) != ""
	parts, folded := catalog.FoldSpannedEpisodes(episodes, filesByEpisode, filter)
	kept := resp[:0]
	for i := range resp {
		if folded[resp[i].ContentID] {
			continue
		}
		served := filesByEpisode[resp[i].ContentID]
		if hasCeiling && len(served) > 0 && !anyFileAllowed(served, filter) {
			// Every version exceeds the viewer's quality ceiling, so there is
			// nothing to play: leave the episode out until one fits.
			continue
		}
		ep := resp[i]
		ep.StillURL = stillURLs[stillPaths[i]].URL
		files := catalog.FilterMediaFilesByAccess(served, filter)
		ep.Files = episodeFileResponses(files, filter)
		ep.UserData = userData[ep.ContentID]
		ep.OverlaySummary = overlays.BuildSummary(files)
		for _, part := range parts[ep.ContentID] {
			ep.SpannedEpisodes = append(ep.SpannedEpisodes, spannedEpisodeResponse{
				ContentID: part.ContentID, EpisodeNumber: part.EpisodeNumber, Title: part.Title, Overview: part.Overview,
				MachineTranslatedFields: part.MachineTranslatedFields,
			})
		}
		if n := len(ep.SpannedEpisodes); n > 0 {
			ep.EpisodeNumberEnd = ep.SpannedEpisodes[n-1].EpisodeNumber
		}
		kept = append(kept, ep)
	}
	return kept
}

// anyFileAllowed reports whether the viewer may play one of files. It reads
// every served file, not the versions shown for the library being browsed,
// because playback reaches every version.
func anyFileAllowed(files []*models.MediaFile, filter catalog.AccessFilter) bool {
	for _, f := range files {
		if catalog.FileAllowedByAccess(f, filter) {
			return true
		}
	}
	return false
}

// listEpisodeFiles batch-fetches media files keyed by episode ID, falling back
// to per-episode lookups when the repository lacks batch support.
func (h *ItemsHandler) listEpisodeFiles(ctx context.Context, episodeIDs []string) map[string][]*models.MediaFile {
	if h.fileRepo == nil || len(episodeIDs) == 0 {
		return nil
	}
	if _, ok := h.fileRepo.(batchEpisodeFileProvider); ok {
		files, err := h.listEpisodeFilesStrict(ctx, episodeIDs)
		if err != nil {
			return nil
		}
		return files
	}
	files := make(map[string][]*models.MediaFile, len(episodeIDs))
	for _, id := range episodeIDs {
		if list, err := h.fileRepo.GetByEpisodeID(ctx, id); err == nil {
			files[id] = list
		}
	}
	return files
}

// listEpisodeFilesStrict is listEpisodeFiles for callers that must not act on
// a partial answer: any failed lookup is returned.
func (h *ItemsHandler) listEpisodeFilesStrict(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error) {
	if h.fileRepo == nil || len(episodeIDs) == 0 {
		return nil, nil
	}
	if batchProvider, ok := h.fileRepo.(batchEpisodeFileProvider); ok {
		return batchProvider.ListByEpisodeIDs(ctx, episodeIDs)
	}
	files := make(map[string][]*models.MediaFile, len(episodeIDs))
	for _, id := range episodeIDs {
		list, err := h.fileRepo.GetByEpisodeID(ctx, id)
		if err != nil {
			return nil, err
		}
		files[id] = list
	}
	return files, nil
}

// listEpisodeListFiles fetches the file fields the episode list renders,
// falling back to full rows when the repository lacks that projection.
func (h *ItemsHandler) listEpisodeListFiles(ctx context.Context, episodeIDs []string) map[string][]*models.MediaFile {
	provider, ok := h.fileRepo.(episodeListFileProvider)
	if !ok || len(episodeIDs) == 0 {
		return h.listEpisodeFiles(ctx, episodeIDs)
	}
	files, err := provider.ListEpisodeListFilesByEpisodeIDs(ctx, episodeIDs)
	if err != nil {
		return nil
	}
	return files
}

func episodeFileResponses(files []*models.MediaFile, filter catalog.AccessFilter) []episodeFileResponse {
	var resp []episodeFileResponse
	for _, f := range files {
		if !catalog.FileAllowedByAccess(f, filter) {
			continue
		}
		resp = append(resp, episodeFileResponse{
			FileID:        f.ID,
			Resolution:    f.Resolution,
			CodecVideo:    f.CodecVideo,
			HDR:           f.HDR,
			AudioChannels: f.AudioChannels,
			Container:     f.Container,
			FileSize:      f.FileSize,
			Unreadable:    f.ProbeRejected(),
		})
	}
	return resp
}

// episodeImageFallbacks loads the series artwork that stands in for a missing
// episode still. episodeResponseShell reads it only for episodes without a
// still of their own, so only their series are loaded.
func (h *ItemsHandler) episodeImageFallbacks(ctx context.Context, episodes []*models.Episode) map[string]episodeImageFallback {
	if h.itemRepo == nil || len(episodes) == 0 {
		return map[string]episodeImageFallback{}
	}
	seriesIDs := make([]string, 0, 1)
	seen := make(map[string]struct{})
	for _, ep := range episodes {
		if ep == nil || strings.TrimSpace(ep.SeriesID) == "" || strings.TrimSpace(ep.StillPath) != "" {
			continue
		}
		if _, ok := seen[ep.SeriesID]; ok {
			continue
		}
		seen[ep.SeriesID] = struct{}{}
		seriesIDs = append(seriesIDs, ep.SeriesID)
	}
	if len(seriesIDs) == 0 {
		return map[string]episodeImageFallback{}
	}

	seriesItems, err := h.itemRepo.GetByIDs(ctx, seriesIDs)
	if err != nil {
		return map[string]episodeImageFallback{}
	}
	fallbacks := make(map[string]episodeImageFallback, len(seriesItems))
	for _, series := range seriesItems {
		if series == nil {
			continue
		}
		path := strings.TrimSpace(series.BackdropPath)
		thumbhash := series.BackdropThumbhash
		if path == "" {
			path = strings.TrimSpace(series.PosterPath)
			thumbhash = series.PosterThumbhash
		}
		if path == "" {
			continue
		}
		fallbacks[series.ContentID] = episodeImageFallback{Path: path, Thumbhash: thumbhash}
	}
	return fallbacks
}

func (h *ItemsHandler) listOverlaySummaries(ctx context.Context, items []*models.MediaItem, filter catalog.AccessFilter) map[string]*models.OverlaySummary {
	summaries := make(map[string]*models.OverlaySummary, len(items))
	if len(items) == 0 {
		return summaries
	}
	if h.itemRepo != nil {
		ids := make([]string, 0, len(items))
		for _, item := range items {
			if item != nil && item.ContentID != "" {
				ids = append(ids, item.ContentID)
			}
		}
		summaries, err := h.itemRepo.ListOverlaySummaries(ctx, ids, filter)
		if err == nil {
			return summaries
		}
		slog.WarnContext(ctx, "listing poster overlay summaries", "component", "api", "error", err)
	}

	groupedFiles := h.listBrowseItemOverlayFiles(ctx, items, filter)
	for contentID, files := range groupedFiles {
		if summary := overlays.BuildSummary(files); summary != nil {
			summaries[contentID] = summary
		}
	}
	return summaries
}

func (h *ItemsHandler) listSortMetrics(
	ctx context.Context,
	items []*models.MediaItem,
	sortField string,
	filter catalog.AccessFilter,
	overlaySummaries map[string]*models.OverlaySummary,
	store userstore.UserStore,
	userID int,
	profileID string,
) map[string]*sortMetricsResponse {
	metrics := make(map[string]*sortMetricsResponse, len(items))
	switch sortField {
	case "release_date":
		for _, item := range items {
			if item == nil {
				continue
			}
			releaseDate := firstNonBlankPtr(item.ReleaseDate, item.FirstAirDate)
			if releaseDate != nil {
				metrics[item.ContentID] = &sortMetricsResponse{ReleaseDate: releaseDate}
			}
		}
	case "runtime":
		for _, item := range items {
			if item == nil || item.Runtime <= 0 {
				continue
			}
			runtimeMinutes := item.Runtime
			metrics[item.ContentID] = &sortMetricsResponse{RuntimeMinutes: &runtimeMinutes}
		}
	case "resolution":
		for _, item := range items {
			if item == nil {
				continue
			}
			if summary := overlaySummaries[item.ContentID]; summary != nil && strings.TrimSpace(summary.Resolution) != "" {
				metrics[item.ContentID] = &sortMetricsResponse{Resolution: summary.Resolution}
			}
		}
	case "bitrate":
		groupedFiles := h.listBrowseItemFiles(ctx, items, filter)
		for contentID, files := range groupedFiles {
			if bitrate := maxFileBitrate(files); bitrate > 0 {
				value := bitrate
				metrics[contentID] = &sortMetricsResponse{BitrateKbps: &value}
			}
		}
	case "progress", "date_viewed", "plays":
		h.listUserSortMetrics(ctx, items, sortField, store, userID, profileID, metrics)
	case "author", "narrator", "series":
		h.listAudiobookSortMetrics(ctx, items, sortField, metrics)
	}
	return metrics
}

func (h *ItemsHandler) listAudiobookSortMetrics(
	ctx context.Context,
	items []*models.MediaItem,
	sortField string,
	metrics map[string]*sortMetricsResponse,
) {
	if h == nil || h.browseRepo == nil || h.browseRepo.Pool() == nil || len(items) == 0 {
		return
	}
	contentIDs := uniqueItemContentIDs(items)
	if len(contentIDs) == 0 {
		return
	}

	var query string
	switch sortField {
	case "author":
		query = audiobookPersonSortMetricQuery(int(models.PersonKindAuthor))
	case "narrator":
		query = audiobookPersonSortMetricQuery(int(models.PersonKindNarrator))
	case "series":
		query = `
			SELECT target.content_id, BTRIM(s.series_name) AS value
			FROM unnest($1::text[]) WITH ORDINALITY AS target(content_id, ord)
			JOIN audiobook_series s ON s.content_id = target.content_id
			WHERE BTRIM(s.series_name) <> ''`
	default:
		return
	}

	rows, err := h.browseRepo.Pool().Query(ctx, query, contentIDs)
	if err != nil {
		return
	}
	defer rows.Close()

	for rows.Next() {
		var contentID, value string
		if err := rows.Scan(&contentID, &value); err != nil {
			return
		}
		value = strings.TrimSpace(value)
		if contentID == "" || value == "" {
			continue
		}
		resp := metrics[contentID]
		if resp == nil {
			resp = &sortMetricsResponse{}
			metrics[contentID] = resp
		}
		switch sortField {
		case "author":
			resp.Author = value
		case "narrator":
			resp.Narrator = value
		case "series":
			resp.SeriesName = value
		}
	}
	if err := rows.Err(); err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "listing audiobook sort metrics", "component", "api", "sort", sortField, "error", err)
	}
}

func audiobookPersonSortMetricQuery(kind int) string {
	return fmt.Sprintf(`
		SELECT target.content_id, person.name AS value
		FROM unnest($1::text[]) WITH ORDINALITY AS target(content_id, ord)
		JOIN LATERAL (
			SELECT BTRIM(p.name) AS name
			FROM item_people ip
			JOIN people p ON p.id = ip.person_id
			WHERE ip.content_id = target.content_id
			  AND ip.kind = %d
			  AND p.name IS NOT NULL
			  AND BTRIM(p.name) <> ''
			ORDER BY p.name ASC
			LIMIT 1
		) person ON TRUE`, kind)
}

func (h *ItemsHandler) listUserSortMetrics(
	ctx context.Context,
	items []*models.MediaItem,
	sortField string,
	store userstore.UserStore,
	userID int,
	profileID string,
	metrics map[string]*sortMetricsResponse,
) {
	if store == nil || profileID == "" || len(items) == 0 {
		return
	}
	contentIDs := uniqueItemContentIDs(items)
	if len(contentIDs) == 0 {
		return
	}

	progressMap, err := store.ListProgressByMediaItems(ctx, profileID, contentIDs)
	if err != nil {
		return
	}
	ebookProgressMap, err := h.listEbookReaderProgressByContentIDs(ctx, userID, profileID, contentIDs)
	if err != nil {
		return
	}

	switch sortField {
	case "progress":
		episodeProgress := listEpisodeProgress(ctx, items, store, profileID)
		for _, item := range items {
			if item == nil || item.ContentID == "" {
				continue
			}
			if ratio, ok := episodeProgress[item.ContentID]; ok {
				metrics[item.ContentID] = &sortMetricsResponse{ProgressRatio: &ratio}
				continue
			}
			progress, ok := progressMap[item.ContentID]
			if ok && !progress.Completed && progress.PositionSeconds > 0 && progress.DurationSeconds > 0 {
				ratio := progress.PositionSeconds / progress.DurationSeconds
				metrics[item.ContentID] = &sortMetricsResponse{ProgressRatio: &ratio}
				continue
			}
			ebookProgress, ok := ebookProgressMap[item.ContentID]
			if !ok || ebookProgress.Progress <= 0 || ebookProgress.Progress >= models.EbookFinishedProgressThreshold {
				continue
			}
			ratio := ebookProgress.Progress
			metrics[item.ContentID] = &sortMetricsResponse{ProgressRatio: &ratio}
		}
	case "date_viewed":
		h.listViewedAtSortMetrics(ctx, items, contentIDs, store, profileID, progressMap, ebookProgressMap, metrics)
	case "plays":
		history, err := listCompletedHistoryForItems(ctx, store, profileID, contentIDs)
		if err != nil {
			return
		}
		historyCounts := make(map[string]int, len(contentIDs))
		for _, entry := range history {
			if entry.MediaItemID == "" {
				continue
			}
			historyCounts[entry.MediaItemID]++
		}
		episodePlays := listEpisodePlayCounts(ctx, items, store, profileID)
		for _, item := range items {
			if item == nil || item.ContentID == "" {
				continue
			}
			playCount := max(historyCounts[item.ContentID], episodePlays[item.ContentID])
			if progress, ok := progressMap[item.ContentID]; ok && progress.Completed && playCount < 1 {
				playCount = 1
			}
			if progress, ok := ebookProgressMap[item.ContentID]; ok && progress.Progress >= models.EbookFinishedProgressThreshold && playCount < 1 {
				playCount = 1
			}
			if playCount <= 0 {
				continue
			}
			metrics[item.ContentID] = &sortMetricsResponse{PlayCount: &playCount}
		}
	}
}

// mergeEpisodeRollups reads a series rollup and its season counterpart into
// one map, since plays are recorded against episodes. A read that fails leaves
// its own items out but not the other's. Only a stored collection lists
// seasons, so other pages skip the season query.
func mergeEpisodeRollups[T any](
	ctx context.Context,
	what, profileID string,
	items []*models.MediaItem,
	series, seasons func(ctx context.Context, profileID string, ids []string) (map[string]T, error),
) map[string]T {
	seriesIDs, seasonIDs := itemIDsOfType(items, itemTypeSeries), itemIDsOfType(items, itemTypeSeason)
	merged := make(map[string]T, len(seriesIDs)+len(seasonIDs))
	for _, read := range []struct {
		kind string
		ids  []string
		load func(ctx context.Context, profileID string, ids []string) (map[string]T, error)
	}{{itemTypeSeries, seriesIDs, series}, {itemTypeSeason, seasonIDs, seasons}} {
		if len(read.ids) == 0 {
			continue
		}
		values, err := read.load(ctx, profileID, read.ids)
		if err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "reading episode rollup failed", "component", "api", "rollup", what, "kind", read.kind, "error", err)
			continue
		}
		maps.Copy(merged, values)
	}
	return merged
}

// listEpisodeViewedAt dates series and seasons by their latest finished
// episode.
func listEpisodeViewedAt(ctx context.Context, items []*models.MediaItem, store userstore.UserStore, profileID string) map[string]string {
	rollup, ok := store.(userstore.SeriesEpisodeRollupStore)
	if !ok {
		return nil
	}
	return mergeEpisodeRollups(ctx, "viewed_at", profileID, items, rollup.SeriesLatestViewedAt, rollup.SeasonLatestViewedAt)
}

// listEpisodeProgress returns the watched share of each series and season in
// items that the profile is part way through, from the same episode counts as
// the card's watched_count and unplayed_count. Without the store's rollup, or
// when it fails, they get no share but other titles still do.
func listEpisodeProgress(ctx context.Context, items []*models.MediaItem, store userstore.UserStore, profileID string) map[string]float64 {
	rollup, ok := store.(userstore.SeriesEpisodeRollupStore)
	if !ok {
		return nil
	}
	shares := make(map[string]float64)
	for id, counts := range mergeEpisodeRollups(ctx, "watch_counts", profileID, items, rollup.SeriesEpisodeWatchCounts, rollup.SeasonEpisodeWatchCounts) {
		if share, started := counts.ProgressRatio(); started {
			shares[id] = share
		}
	}
	return shares
}

// listEpisodePlayCounts returns the finished plays of each series and season in
// items, added up over its episodes as the plays sort does. Without the store's
// rollup, or when it fails, they go uncounted but other titles still are.
func listEpisodePlayCounts(ctx context.Context, items []*models.MediaItem, store userstore.UserStore, profileID string) map[string]int {
	rollup, ok := store.(userstore.SeriesEpisodeRollupStore)
	if !ok {
		return nil
	}
	return mergeEpisodeRollups(ctx, "plays", profileID, items, rollup.SeriesPlayCounts, rollup.SeasonPlayCounts)
}

// listViewedAtSortMetrics sets each item's latest finished play for a date
// viewed sort. Plays are recorded against episodes, so a series or season takes the
// latest of its episodes' plays, as the sort does (#4638).
func (h *ItemsHandler) listViewedAtSortMetrics(
	ctx context.Context,
	items []*models.MediaItem,
	contentIDs []string,
	store userstore.UserStore,
	profileID string,
	progressMap map[string]userstore.WatchProgress,
	ebookProgressMap map[string]EbookReaderProgress,
	metrics map[string]*sortMetricsResponse,
) {
	episodeViewedAt := listEpisodeViewedAt(ctx, items, store, profileID)
	// One grouped read gives each item's latest visible play.
	history, err := store.ListCompletedHistoryItems(ctx, userstore.CompletedHistoryItemQuery{
		ProfileID:    profileID,
		MediaItemIDs: contentIDs,
	})
	if err != nil {
		return
	}
	historyViewedAt := make(map[string]string, len(history))
	for _, entry := range history {
		historyViewedAt[entry.MediaItemID] = entry.WatchedAt
	}
	for _, item := range items {
		if item == nil || item.ContentID == "" {
			continue
		}
		latest := historyViewedAt[item.ContentID]
		if progress, ok := progressMap[item.ContentID]; ok && progress.Completed && progress.UpdatedAt > latest {
			latest = progress.UpdatedAt
		}
		if episodeLatest := episodeViewedAt[item.ContentID]; episodeLatest > latest {
			latest = episodeLatest
		}
		if progress, ok := ebookProgressMap[item.ContentID]; ok && progress.Progress >= models.EbookFinishedProgressThreshold {
			if ebookViewedAt := progress.UpdatedAt.UTC().Format(time.RFC3339); ebookViewedAt > latest {
				latest = ebookViewedAt
			}
		}
		if latest == "" {
			continue
		}
		metrics[item.ContentID] = &sortMetricsResponse{ViewedAt: latest}
	}
}

func (h *ItemsHandler) listEbookReaderProgressByContentIDs(
	ctx context.Context,
	userID int,
	profileID string,
	contentIDs []string,
) (map[string]EbookReaderProgress, error) {
	if h == nil || h.ebookProgressStore == nil || userID <= 0 || profileID == "" || len(contentIDs) == 0 {
		return nil, nil
	}
	return h.ebookProgressStore.ListByContentIDs(ctx, userID, profileID, contentIDs)
}

func uniqueItemContentIDs(items []*models.MediaItem) []string {
	contentIDs := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item == nil || item.ContentID == "" {
			continue
		}
		if _, ok := seen[item.ContentID]; ok {
			continue
		}
		seen[item.ContentID] = struct{}{}
		contentIDs = append(contentIDs, item.ContentID)
	}
	return contentIDs
}

func listCompletedHistoryForItems(
	ctx context.Context,
	store userstore.UserStore,
	profileID string,
	contentIDs []string,
) ([]userstore.WatchHistoryEntry, error) {
	const pageSize = 500
	var all []userstore.WatchHistoryEntry
	for offset := 0; ; offset += pageSize {
		page, err := store.ListCompletedHistory(ctx, userstore.CompletedHistoryQuery{
			ProfileID:    profileID,
			MediaItemIDs: contentIDs,
			Limit:        pageSize,
			Offset:       offset,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			return all, nil
		}
	}
}

func (h *ItemsHandler) listBrowseItemFiles(ctx context.Context, items []*models.MediaItem, filter catalog.AccessFilter) map[string][]*models.MediaFile {
	grouped := make(map[string][]*models.MediaFile, len(items))
	if h.fileRepo == nil || len(items) == 0 {
		return grouped
	}

	contentIDs := make([]string, 0, len(items))
	episodeIDs := make([]string, 0)
	collectBrowseFileIDs(items, &contentIDs, &episodeIDs)

	if len(contentIDs) > 0 {
		contentFiles, err := h.fileRepo.ListByContentIDs(ctx, contentIDs)
		if err == nil {
			for contentID, files := range contentFiles {
				grouped[contentID] = catalog.FilterMediaFilesByAccess(files, filter)
			}
		}
	}

	if len(episodeIDs) > 0 {
		if batchProvider, ok := h.fileRepo.(batchEpisodeFileProvider); ok {
			episodeFiles, err := batchProvider.ListByEpisodeIDs(ctx, episodeIDs)
			if err == nil {
				for episodeID, files := range episodeFiles {
					grouped[episodeID] = catalog.FilterMediaFilesByAccess(files, filter)
				}
			}
		}
	}

	return grouped
}

func (h *ItemsHandler) listBrowseItemOverlayFiles(ctx context.Context, items []*models.MediaItem, filter catalog.AccessFilter) map[string][]*models.MediaFile {
	if h.fileRepo == nil || len(items) == 0 {
		return map[string][]*models.MediaFile{}
	}

	overlayProvider, ok := h.fileRepo.(overlayFileProvider)
	if !ok {
		return h.listBrowseItemFiles(ctx, items, filter)
	}

	contentIDs := make([]string, 0, len(items))
	episodeIDs := make([]string, 0)
	collectBrowseFileIDs(items, &contentIDs, &episodeIDs)

	grouped := make(map[string][]*models.MediaFile, len(items))
	if len(contentIDs) > 0 {
		contentFiles, err := overlayProvider.ListOverlayFilesByContentIDs(ctx, contentIDs)
		if err != nil {
			return h.listBrowseItemFiles(ctx, items, filter)
		}
		for contentID, files := range contentFiles {
			grouped[contentID] = catalog.FilterMediaFilesByAccess(files, filter)
		}
	}
	if len(episodeIDs) > 0 {
		episodeFiles, err := overlayProvider.ListOverlayFilesByEpisodeIDs(ctx, episodeIDs)
		if err != nil {
			return h.listBrowseItemFiles(ctx, items, filter)
		}
		for episodeID, files := range episodeFiles {
			grouped[episodeID] = catalog.FilterMediaFilesByAccess(files, filter)
		}
	}
	return grouped
}

func collectBrowseFileIDs(items []*models.MediaItem, contentIDs *[]string, episodeIDs *[]string) {
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item == nil || item.ContentID == "" {
			continue
		}
		if _, ok := seen[item.ContentID]; ok {
			continue
		}
		seen[item.ContentID] = struct{}{}
		if item.Type == "episode" {
			*episodeIDs = append(*episodeIDs, item.ContentID)
		} else {
			*contentIDs = append(*contentIDs, item.ContentID)
		}
	}
}

func firstNonBlankPtr(values ...*string) *string {
	for _, value := range values {
		if value == nil || strings.TrimSpace(*value) == "" {
			continue
		}
		copyValue := *value
		return &copyValue
	}
	return nil
}

func maxFileBitrate(files []*models.MediaFile) int {
	maxBitrate := 0
	for _, file := range files {
		if file != nil && file.Bitrate > maxBitrate {
			maxBitrate = file.Bitrate
		}
	}
	return maxBitrate
}

func (h *ItemsHandler) toSeasonResponseFromEpisodes(
	ctx context.Context, v ItemViewer,
	seriesID string,
	s *models.Season,
	episodes []*models.Episode,
	userData *catalog.SeasonUserData,
	size imagesize.Size,
) seasonResponse {
	if h.detailSvc != nil {
		if localized, err := h.detailSvc.LocalizeSeasonModel(ctx, s, v.Access); err == nil && localized != nil {
			s = localized
		}
	}
	return h.localizedSeasonResponse(ctx, v, s, len(episodes), userData, size)
}

// localizedSeasonResponse maps a season that has already been localized.
// List endpoints use this after LocalizeSeasonModels so they do not repeat the
// localization query for every row.
func (h *ItemsHandler) localizedSeasonResponse(
	ctx context.Context, v ItemViewer,
	s *models.Season,
	episodeCount int,
	userData *catalog.SeasonUserData,
	size imagesize.Size,
) seasonResponse {
	resp := seasonResponse{
		ContentID:       s.ContentID,
		SeasonNumber:    s.SeasonNumber,
		IsSpecials:      s.SeasonNumber == 0,
		Title:           s.Title,
		Overview:        s.Overview,
		EpisodeCount:    episodeCount,
		PosterThumbhash: s.PosterThumbhash,

		MachineTranslatedFields: s.MachineTranslatedFields,
	}
	if s.AirDate != nil {
		resp.AirDate = s.AirDate.Format("2006-01-02")
	}
	resp.PosterURL = h.presignURLCtx(ctx, sizedPosterPath(s.PosterPath, size), requestVariantHint("featured", size))
	resp.UserData = userData

	return resp
}

func (h *ItemsHandler) getLeafUserData(ctx context.Context, v ItemViewer, contentID string, itemType ...string) *catalog.SeasonUserData {
	kind := ""
	if len(itemType) > 0 {
		kind = itemType[0]
	}
	return h.leafUserData(ctx, v.accountID(ctx), v.ProfileID, contentID, kind)
}

// leafUserData is getLeafUserData without the request: the viewer's progress
// on one leaf item, nil when there is none or the store cannot be reached.
func (h *ItemsHandler) leafUserData(ctx context.Context, userID int, profileID, contentID, itemType string) *catalog.SeasonUserData {
	if itemType == itemTypeEbook {
		return h.ebookLeafUserData(ctx, userID, profileID, contentID)
	}

	store, ok := h.userStoreFor(ctx, userID, profileID)
	if !ok {
		return nil
	}

	progress, err := userstore.GetProgressWithCompletedHistory(ctx, store, profileID, contentID)
	if err != nil {
		return nil
	}
	userData := leafUserDataFromProgress(progress)
	if itemType == itemTypeMovie {
		// A failed read keeps the progress row's hints, which is what the
		// detail page showed before the version choice was stored apart.
		if choice, err := store.GetSeriesPlaybackPreference(ctx, profileID, contentID); err == nil {
			userData = applyVersionChoice(userData, choice)
		}
	}
	return userData
}

// applyVersionChoice reports the version a movie was last started on, from the
// row playback start keeps under the movie's content ID. That row exists even
// when the play was too short to leave progress, so a picked version is not
// forgotten. It wins over the progress row's hints whenever it names a file:
// marking watched or clearing the resume point moves the progress timestamp
// without a new version being played. A Jellyfin-protocol play records no
// choice, so its file shows only for a movie never started natively.
// A restored choice without a local file ID can supply the edition hint.
func applyVersionChoice(userData *catalog.SeasonUserData, choice *userstore.SeriesPlaybackPreference) *catalog.SeasonUserData {
	if choice == nil {
		return userData
	}
	if choice.FileID <= 0 && (choice.EditionKey == "" || userData != nil && userData.LastFileID != nil && *userData.LastFileID > 0) {
		return userData
	}
	if userData == nil {
		userData = &catalog.SeasonUserData{}
	}
	if choice.FileID > 0 {
		userData.LastFileID = new(choice.FileID)
	}
	userData.LastResolution = stringPtrOrNil(choice.Resolution)
	hdr := choice.HDR
	userData.LastHDR = &hdr
	userData.LastCodecVideo = stringPtrOrNil(choice.CodecVideo)
	userData.LastEditionKey = stringPtrOrNil(choice.EditionKey)
	return userData
}

func stringPtrOrNil(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// listLeafUserData batch-fetches watch progress for the given content IDs in a
// single query; the result only holds entries for items with progress rows.
func (h *ItemsHandler) listLeafUserData(ctx context.Context, v ItemViewer, contentIDs []string) map[string]*catalog.SeasonUserData {
	store, profileID, ok := h.viewerUserStore(ctx, v)
	if !ok || len(contentIDs) == 0 {
		return nil
	}

	progressMap, err := userstore.ListProgressWithCompletedHistory(ctx, store, profileID, contentIDs)
	if err != nil {
		return nil
	}

	result := make(map[string]*catalog.SeasonUserData, len(progressMap))
	for contentID, progress := range progressMap {
		progressCopy := progress
		result[contentID] = leafUserDataFromProgress(&progressCopy)
	}
	return result
}

func leafUserDataFromProgress(progress *userstore.WatchProgress) *catalog.SeasonUserData {
	if progress == nil {
		return nil
	}
	return &catalog.SeasonUserData{
		PositionSeconds: progress.PositionSeconds,
		DurationSeconds: progress.DurationSeconds,
		IsInProgress:    progress.PositionSeconds > 0,
		Played:          progress.Completed,
		LastFileID:      progress.LastFileID,
		LastResolution:  progress.LastResolution,
		LastHDR:         progress.LastHDR,
		LastCodecVideo:  progress.LastCodecVideo,
		LastEditionKey:  progress.LastEditionKey,
	}
}

func (h *ItemsHandler) ebookLeafUserData(ctx context.Context, userID int, profileID, contentID string) *catalog.SeasonUserData {
	if h == nil || h.ebookProgressStore == nil {
		return nil
	}
	if userID <= 0 || profileID == "" || contentID == "" {
		return nil
	}

	progress, err := h.ebookProgressStore.ListByContentIDs(ctx, userID, profileID, []string{contentID})
	if err != nil {
		return nil
	}
	row, ok := progress[contentID]
	if !ok || row.Progress <= 0 {
		return nil
	}

	// Ebooks have no playback duration, so PositionSeconds/DurationSeconds
	// encode the 0..1 reading ratio (position=ratio, duration=1). Clients can
	// derive percent-complete from the pair as usual, but rendering them as
	// absolute times is meaningless for ebooks. Changing the wire shape needs
	// coordinated Android/Apple client updates.
	return &catalog.SeasonUserData{
		PositionSeconds: row.Progress,
		DurationSeconds: 1,
		IsInProgress:    row.Progress < models.EbookFinishedProgressThreshold,
		Played:          row.Progress >= models.EbookFinishedProgressThreshold,
	}
}

func applyEffectiveEditionPreference(userData *catalog.SeasonUserData, target **string) {
	if userData == nil || userData.LastEditionKey == nil || *userData.LastEditionKey == "" {
		return
	}
	if target != nil && *target == nil {
		*target = userData.LastEditionKey
	}
}

func projectEditionPreference(aliases catalog.EditionAliases, userData *catalog.SeasonUserData, effective **string) {
	if userData != nil && userData.LastEditionKey != nil {
		key := *userData.LastEditionKey
		if grouped := aliases.Key(key); grouped != key {
			userData.LastEditionKey = new(grouped)
		}
	}
	if *effective != nil {
		key := **effective
		if grouped := aliases.Key(key); grouped != key {
			*effective = new(grouped)
		}
	}
}

func (h *ItemsHandler) getAggregateUserData(ctx context.Context, v ItemViewer, episodes []*models.Episode) *catalog.SeasonUserData {
	if len(episodes) == 0 {
		return nil
	}

	store, profileID, ok := h.viewerUserStore(ctx, v)
	if !ok {
		return nil
	}

	progressMap, err := h.listProgressForEpisodeIDs(ctx, store, profileID, episodeContentIDs(episodes))
	if err != nil {
		return nil
	}
	return catalog.EpisodeRollupUserData(episodes, progressMap)
}

// episodeRollupStore returns the viewer's store when it aggregates episode
// watch state in SQL (the Postgres backend). Other stores fold per-episode
// progress instead.
func (h *ItemsHandler) episodeRollupStore(ctx context.Context, v ItemViewer) (userstore.SeriesEpisodeRollupStore, bool) {
	store, _, ok := h.viewerUserStore(ctx, v)
	if !ok {
		return nil, false
	}
	rollup, ok := store.(userstore.SeriesEpisodeRollupStore)
	return rollup, ok
}

// parentRollupUserData is getAggregateUserData for a series or season row,
// computed by the SQL rollup without loading its episodes. ok is false when
// the store cannot aggregate or the query fails; the caller then folds the
// episodes itself.
func (h *ItemsHandler) parentRollupUserData(ctx context.Context, v ItemViewer, itemType, contentID string) (*catalog.SeasonUserData, bool) {
	rollup, ok := h.episodeRollupStore(ctx, v)
	if !ok {
		return nil, false
	}
	load := rollup.SeriesEpisodeWatchCounts
	if itemType == "season" {
		load = rollup.SeasonEpisodeWatchCounts
	}
	counts, err := load(ctx, v.ProfileID, []string{contentID})
	if err != nil {
		// A canceled request fails the fold just as fast; only a real
		// query failure is worth a warning.
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "episode watch rollup failed, folding episodes instead", "component", "api", "type", itemType, "error", err)
		}
		return nil, false
	}
	parent, ok := counts[contentID]
	if !ok {
		// Like getAggregateUserData, a parent without available episodes
		// has no user data.
		return nil, true
	}
	return catalog.SeasonUserDataFromCounts(parent), true
}

// seriesSeasonRollups returns each season number's available episode count
// and, when the viewer's store is reachable, its aggregate user data. A store
// with the SQL rollup answers both in one query; otherwise the series'
// episodes are loaded and their progress folded.
func (h *ItemsHandler) seriesSeasonRollups(ctx context.Context, v ItemViewer, seriesID string) (map[int]int, map[int]*catalog.SeasonUserData, error) {
	if rollup, ok := h.episodeRollupStore(ctx, v); ok {
		counts, err := rollup.SeriesSeasonWatchCounts(ctx, v.ProfileID, seriesID)
		if err == nil {
			episodeCounts := make(map[int]int, len(counts))
			userData := make(map[int]*catalog.SeasonUserData, len(counts))
			for seasonNumber, season := range counts {
				episodeCounts[seasonNumber] = season.TotalEpisodes
				userData[seasonNumber] = catalog.SeasonUserDataFromCounts(season)
			}
			return episodeCounts, userData, nil
		}
		if ctx.Err() != nil {
			return nil, nil, err
		}
		slog.WarnContext(ctx, "season watch rollup failed, folding episodes instead", "component", "api", "error", err)
	}
	episodesBySeason, err := h.episodeRepo.ListBySeriesGroupedBySeason(ctx, seriesID)
	if err != nil {
		return nil, nil, err
	}
	progressMap, hasProgressMap := h.progressMapForEpisodes(ctx, v, flattenEpisodeGroups(episodesBySeason))
	episodeCounts := make(map[int]int, len(episodesBySeason))
	userData := make(map[int]*catalog.SeasonUserData, len(episodesBySeason))
	for seasonNumber, episodes := range episodesBySeason {
		episodeCounts[seasonNumber] = len(episodes)
		if hasProgressMap {
			userData[seasonNumber] = catalog.EpisodeRollupUserData(episodes, progressMap)
		}
	}
	return episodeCounts, userData, nil
}

func (h *ItemsHandler) progressMapForEpisodes(ctx context.Context, v ItemViewer, episodes []*models.Episode) (map[string]userstore.WatchProgress, bool) {
	store, profileID, ok := h.viewerUserStore(ctx, v)
	if !ok {
		return nil, false
	}
	episodeIDs := episodeContentIDs(episodes)
	progressMap, err := h.listProgressForEpisodeIDs(ctx, store, profileID, episodeIDs)
	if err != nil {
		return nil, false
	}
	return progressMap, true
}

func (h *ItemsHandler) listProgressForEpisodeIDs(ctx context.Context, store userstore.UserStore, profileID string, episodeIDs []string) (map[string]userstore.WatchProgress, error) {
	const chunkSize = 500
	progressMap := make(map[string]userstore.WatchProgress, len(episodeIDs))
	for start := 0; start < len(episodeIDs); start += chunkSize {
		end := start + chunkSize
		if end > len(episodeIDs) {
			end = len(episodeIDs)
		}
		chunk, err := userstore.ListProgressWithCompletedHistory(ctx, store, profileID, episodeIDs[start:end])
		if err != nil {
			return nil, err
		}
		for id, progress := range chunk {
			progressMap[id] = progress
		}
	}
	return progressMap, nil
}

func episodeContentIDs(episodes []*models.Episode) []string {
	ids := make([]string, 0, len(episodes))
	seen := make(map[string]struct{}, len(episodes))
	for _, ep := range episodes {
		if ep == nil || ep.ContentID == "" {
			continue
		}
		if _, ok := seen[ep.ContentID]; ok {
			continue
		}
		seen[ep.ContentID] = struct{}{}
		ids = append(ids, ep.ContentID)
	}
	return ids
}

func flattenEpisodeGroups(groups map[int][]*models.Episode) []*models.Episode {
	var total int
	for _, episodes := range groups {
		total += len(episodes)
	}
	flattened := make([]*models.Episode, 0, total)
	for _, episodes := range groups {
		flattened = append(flattened, episodes...)
	}
	return flattened
}

// viewerUserStore resolves the viewer's profile against the account the read
// answers for (ItemViewer.accountID).
func (h *ItemsHandler) viewerUserStore(ctx context.Context, v ItemViewer) (userstore.UserStore, string, bool) {
	store, ok := h.userStoreFor(ctx, v.accountID(ctx), v.ProfileID)
	return store, v.ProfileID, ok
}

// userStoreFor opens the account's store for a profile; false when either
// identity is missing or the store cannot be opened.
func (h *ItemsHandler) userStoreFor(ctx context.Context, userID int, profileID string) (userstore.UserStore, bool) {
	if h.storeProvider == nil || userID == 0 || profileID == "" {
		return nil, false
	}
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil || store == nil {
		return nil, false
	}
	return store, true
}

// cardThumbnailPath converts an S3 image path from original to w300 for use in
// browse/card views (posters, backdrops, and stills at card size).
// Full URLs (TMDB/TVDB) and plugin-prefixed paths are returned as-is —
// variant selection is handled at resolution time for plugin paths.
func cardThumbnailPath(path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	// Plugin-prefixed paths pass through — variant handled at resolution time.
	if strings.Contains(path, "://") {
		return path
	}
	return strings.Replace(path, "/original.", "/w300.", 1)
}

// featuredPosterPath converts an S3 poster path from original to w500 for
// featured/hero contexts (displayed at ~220px CSS / 440px retina).
// Full URLs (TMDB/TVDB) and plugin-prefixed paths are returned as-is.
func featuredPosterPath(path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	if strings.Contains(path, "://") {
		return path
	}
	return strings.Replace(path, "/original.", "/w500.", 1)
}

// featuredBackdropPath converts an S3 backdrop path from original to w1920 for
// featured/hero contexts (displayed at full viewport width). Episode stills
// used as backdrops lack a w1920 variant and clamp to their largest cached
// size. Full URLs (TMDB/TVDB) and plugin-prefixed paths are returned as-is.
func featuredBackdropPath(path string) string {
	return catalog.BackdropVariantPath(path, "w1920")
}

func (h *ItemsHandler) presignURLCtx(ctx context.Context, path string, variant string) string {
	if h.detailSvc != nil {
		return h.detailSvc.PresignURL(ctx, path, variant)
	}
	return ""
}

type filterItemsRequest struct {
	sections.FilterConfig
	LibraryID int `json:"library_id"`
	Limit     int `json:"limit"`
	Offset    int `json:"offset"`
}

// AccessFilterOptions is what a caller adds to the viewer identity on the
// context when it resolves an access filter through ContextAccessFilter.
type AccessFilterOptions struct {
	// DeviceID is the caller's declared device, "" when it declared none.
	DeviceID string
	// SelectedFileID pins the file a detail read prefers; 0 for none.
	SelectedFileID int
	// PresentationLibraryID scopes the read to one library; nil for none.
	PresentationLibraryID *int
	// ScopeFilesToLibrary also limits file versions to PresentationLibraryID;
	// see catalog.AccessFilter.ScopeFilesToLibrary.
	ScopeFilesToLibrary bool
	// SeriesLibraryCoversEpisodes opens an episode under a library that holds
	// its series; see catalog.AccessFilter.SeriesLibraryCoversEpisodes.
	SeriesLibraryCoversEpisodes bool
	// ImageSize is the artwork variant to presign; Unset picks defaults.
	ImageSize imagesize.Size
	// ImageWidths are per-slot target widths overriding ImageSize.
	ImageWidths imagesize.Widths
}

// ContextAccessFilter is the viewer's access filter from the identity on the
// context plus the caller's options. With a resolved viewer scope the filter
// carries the scope's policy and language preferences; without one it falls
// back to the account's effective policy, and an account that cannot be
// resolved is an error rather than an unrestricted filter. The v1 request
// path and the v2 operations both go through it.
func (h *ItemsHandler) ContextAccessFilter(ctx context.Context, opts AccessFilterOptions) (catalog.AccessFilter, error) {
	if scope, ok := access.GetScope(ctx); ok {
		return catalog.AccessFilter{
			AllowedLibraryIDs:           scope.AllowedLibraryIDs,
			DisabledLibraryIDs:          scope.DisabledLibraryIDs,
			MaturityLimits:              scope.MaturityLimits,
			MaxPlaybackQuality:          scope.MaxPlaybackQuality,
			PresentationLibraryID:       opts.PresentationLibraryID,
			ScopeFilesToLibrary:         opts.ScopeFilesToLibrary,
			SeriesLibraryCoversEpisodes: opts.SeriesLibraryCoversEpisodes,
			ProfilePreferredLanguage:    scope.PreferredMetadataLanguage,
			MetadataLanguageOverrides:   scope.MetadataLanguageOverrides,
			SelectedFileID:              opts.SelectedFileID,
			ImageSize:                   opts.ImageSize,
			ImageWidths:                 opts.ImageWidths,
			UserID:                      apimw.GetUserID(ctx),
			ProfileID:                   apimw.GetProfileID(ctx),
			DeviceID:                    opts.DeviceID,
		}, nil
	}

	var libraryIDs []int
	var maxPlaybackQuality string
	if h.UserRepo != nil {
		userID := apimw.GetUserID(ctx)
		if userID != 0 {
			user, userErr := h.UserRepo.GetByID(ctx, userID)
			if userErr != nil {
				slog.ErrorContext(ctx, "looking up user for library access", "component", "api", "error", userErr)
				return catalog.AccessFilter{}, userErr
			}
			effective, policyErr := access.EffectivePolicyForUser(ctx, user, h.AccessGroups)
			if policyErr != nil {
				slog.ErrorContext(ctx, "resolving user policy for library access", "component", "api", "error", policyErr)
				return catalog.AccessFilter{}, policyErr
			}
			if effective.LibraryIDs != nil {
				libraryIDs = effective.LibraryIDs
			}
			maxPlaybackQuality = access.NormalizePlaybackQuality(effective.MaxPlaybackQuality)
		}
	}

	return catalog.AccessFilter{
		AllowedLibraryIDs:           libraryIDs,
		MaxPlaybackQuality:          maxPlaybackQuality,
		PresentationLibraryID:       opts.PresentationLibraryID,
		ScopeFilesToLibrary:         opts.ScopeFilesToLibrary,
		SeriesLibraryCoversEpisodes: opts.SeriesLibraryCoversEpisodes,
		SelectedFileID:              opts.SelectedFileID,
		ImageSize:                   opts.ImageSize,
		ImageWidths:                 opts.ImageWidths,
		UserID:                      apimw.GetUserID(ctx),
		ProfileID:                   apimw.GetProfileID(ctx),
		DeviceID:                    opts.DeviceID,
	}, nil
}

// ItemViewer is what the item read seams need to know about their caller
// beyond the identity on the context: the resolved access filter (device,
// image size, presentation hints included) and the declared profile.
type ItemViewer struct {
	Access    catalog.AccessFilter
	ProfileID string
	// UserID is the account whose view the read answers when it is not the
	// caller's own: an administrator reading one profile of another account
	// sets it, with Access built from that profile's scope. Watch state,
	// marks, ratings and file-path visibility then come from that account,
	// never from the identity on the context. Zero answers for the caller.
	UserID int
	// IncludeCardAvailability runs the season/series presence lookup for
	// poster badges. Only /api/v2 sets it, and only for a profile that draws
	// the availability badge (access.Scope.CardAvailability): Availability is
	// json:"-" on the frozen v1 card and season shapes, and nobody else shows
	// the counts, so neither pays for the aggregation.
	IncludeCardAvailability bool
	// SkipWatchlistPromotion keeps the read from moving the profile's
	// watchlist title entries onto its library watchlist, which item detail
	// and a watchlist-source browse otherwise do first. An administrator
	// reading another account's profile sets it, since a read must not
	// change the profile's watchlist; in_watchlist and the watchlist source
	// then report the stored library watchlist only. Browse carries it onto
	// the catalog request (catalog.CatalogRequest.SkipWatchlistPromotion).
	SkipWatchlistPromotion bool
}

// accountID is the account whose per-viewer state the read reports: UserID
// when set, otherwise the authenticated account.
func (v ItemViewer) accountID(ctx context.Context) int {
	if v.UserID != 0 {
		return v.UserID
	}
	return apimw.GetUserID(ctx)
}

// canViewFilePaths is CanViewFilePaths for the account the read answers
// for: another account (ItemViewer.UserID) sees paths only when its own
// permissions include metadata curation, as for any caller that is not the
// acting admin.
func (h *ItemsHandler) canViewFilePaths(ctx context.Context, v ItemViewer) bool {
	if v.UserID == 0 {
		return h.CanViewFilePaths(ctx)
	}
	return h.accountCuratesMetadata(ctx, v.UserID)
}

func (h *ItemsHandler) ensurePresentationLibraryAccess(ctx context.Context, contentID string, filter catalog.AccessFilter) error {
	if filter.PresentationLibraryID == nil {
		return nil
	}
	membership, err := h.itemRepo.GetItemsInLibrary(ctx, []string{contentID}, *filter.PresentationLibraryID)
	if err != nil {
		return err
	}
	if !membership[contentID] {
		return catalog.ErrItemNotFound
	}
	return nil
}

type watchedLeafTarget struct {
	ContentID       string
	DurationSeconds float64
}

// watchedTarget is a watched-state target that exists and that the viewer
// may see, before a season or series is expanded into its episodes.
type watchedTarget struct {
	Type    string
	Item    *models.MediaItem
	Season  *models.Season
	Episode *models.Episode
}

// seriesID is the series of a season or episode target, named on its
// user-state events so a client that hasn't cached the item can refresh the
// series (#796); other targets have none.
func (t watchedTarget) seriesID() string {
	switch {
	case t.Season != nil:
		return t.Season.SeriesID
	case t.Episode != nil:
		return t.Episode.SeriesID
	}
	return ""
}

// lookupWatchedTarget finds a movie, audiobook, ebook, series, season or
// episode and checks the viewer's access without loading a season's or
// series' episodes. Any other item type is not found.
func (h *ItemsHandler) lookupWatchedTarget(ctx context.Context, contentID string, filter catalog.AccessFilter) (watchedTarget, error) {
	item, err := h.itemRepo.GetByID(ctx, contentID)
	switch {
	case err == nil:
		if err := h.itemRepo.EnsureAccessible(ctx, contentID, filter); err != nil {
			return watchedTarget{}, err
		}
		switch item.Type {
		case itemTypeMovie, itemTypeAudiobook, itemTypeEbook, "series":
			return watchedTarget{Type: item.Type, Item: item}, nil
		default:
			return watchedTarget{}, catalog.ErrItemNotFound
		}
	case !errors.Is(err, catalog.ErrItemNotFound):
		return watchedTarget{}, err
	}

	if h.seasonRepo != nil {
		season, err := h.seasonRepo.GetByID(ctx, contentID)
		switch {
		case err == nil:
			if err := h.itemRepo.EnsureAccessible(ctx, season.SeriesID, filter); err != nil {
				return watchedTarget{}, err
			}
			return watchedTarget{Type: "season", Season: season}, nil
		case !errors.Is(err, catalog.ErrSeasonNotFound):
			return watchedTarget{}, err
		}
	}

	if h.episodeRepo == nil {
		return watchedTarget{}, catalog.ErrItemNotFound
	}

	episode, err := h.episodeRepo.GetByID(ctx, contentID)
	if err != nil {
		return watchedTarget{}, err
	}
	if err := h.itemRepo.EnsureAccessible(ctx, episode.SeriesID, filter); err != nil {
		return watchedTarget{}, err
	}
	return watchedTarget{Type: itemTypeEpisode, Episode: episode}, nil
}

// resolveWatchedTargets checks access to contentID and resolves the leaf
// targets a watched mark writes. Unwatching a series or season returns no
// targets: the caller expands it with watchstate.ParentUnwatchTargets, which
// also reaches watched episodes that no longer have a file. It also returns
// the target's series (watchedTarget.seriesID), for the user-state event.
func (h *ItemsHandler) resolveWatchedTargets(ctx context.Context, contentID string, played bool, filter catalog.AccessFilter) (string, string, []watchedLeafTarget, error) {
	target, err := h.lookupWatchedTarget(ctx, contentID, filter)
	if err != nil {
		return "", "", nil, err
	}
	seriesID := target.seriesID()
	switch target.Type {
	case itemTypeMovie:
		return itemTypeMovie, seriesID, []watchedLeafTarget{{
			ContentID:       target.Item.ContentID,
			DurationSeconds: h.contentDurationSeconds(ctx, target.Item.ContentID, "", target.Item.Runtime),
		}}, nil
	case itemTypeAudiobook:
		var duration float64
		if played {
			duration, err = h.audiobookDurationSeconds(ctx, target.Item.ContentID, target.Item.Runtime, filter)
			if err != nil {
				return "", "", nil, err
			}
		}
		return itemTypeAudiobook, seriesID, []watchedLeafTarget{{
			ContentID:       target.Item.ContentID,
			DurationSeconds: duration,
		}}, nil
	case itemTypeEbook:
		// Ebooks have no playback duration; read state is keyed off
		// ebook_reader_progress, so the leaf target only carries the ID.
		return itemTypeEbook, seriesID, []watchedLeafTarget{{ContentID: target.Item.ContentID}}, nil
	case "series":
		if h.episodeRepo == nil {
			return "", "", nil, catalog.ErrItemNotFound
		}
		if !played {
			return "series", seriesID, nil, nil
		}
		episodes, err := h.episodeRepo.ListBySeries(ctx, target.Item.ContentID)
		if err != nil {
			return "", "", nil, err
		}
		return "series", seriesID, h.episodeTargets(ctx, episodes), nil
	case "season":
		if h.episodeRepo == nil {
			return "", "", nil, catalog.ErrItemNotFound
		}
		if !played {
			return "season", seriesID, nil, nil
		}
		episodes, err := h.episodeRepo.ListBySeasonID(ctx, target.Season.ContentID)
		if err != nil {
			return "", "", nil, err
		}
		return "season", seriesID, h.episodeTargets(ctx, episodes), nil
	default:
		var files []*models.MediaFile
		if h.fileRepo != nil {
			// These files also decide whether the episode's row plays later
			// episodes, so a failed lookup fails the update.
			var err error
			if files, err = h.fileRepo.GetByEpisodeID(ctx, target.Episode.ContentID); err != nil {
				return "", "", nil, err
			}
		}
		targets := []watchedLeafTarget{{
			ContentID:       target.Episode.ContentID,
			DurationSeconds: mediaFileDurationSeconds(files, target.Episode.ContentID, target.Episode.Runtime),
		}}
		folded, err := h.foldedEpisodeTargets(ctx, target.Episode, files, filter)
		if err != nil {
			return "", "", nil, err
		}
		return itemTypeEpisode, seriesID, append(targets, folded...), nil
	}
}

// foldedEpisodeTargets returns the watched targets of the episodes a season
// list folds into episode's row (catalog.FoldSpannedEpisodes): marking a
// multi-episode row covers every episode its video plays. files are the
// episode's own files; an episode with no multi-episode file among them folds
// nothing, so only such a row costs further lookups.
func (h *ItemsHandler) foldedEpisodeTargets(ctx context.Context, episode *models.Episode, files []*models.MediaFile, filter catalog.AccessFilter) ([]watchedLeafTarget, error) {
	hasMulti := false
	for _, f := range files {
		if f != nil && f.EpisodeID == episode.ContentID && f.MultiEpisodeEnd > f.MultiEpisodeStart {
			hasMulti = true
			break
		}
	}
	if !hasMulti || h.episodeRepo == nil {
		return nil, nil
	}
	season, err := h.episodeRepo.ListBySeason(ctx, episode.SeriesID, episode.SeasonNumber)
	if err != nil {
		return nil, err
	}
	// A multi-episode file covers at most catalog.MaxEpisodeSpan episodes past
	// its anchor, and folding advances consecutively in display order; bounding
	// by display episode number also handles renumbered orders where
	// MultiEpisodeEnd is in file numbers rather than display numbers.
	last := episode.EpisodeNumber + catalog.MaxEpisodeSpan
	var candidates []*models.Episode
	for _, ep := range season {
		if ep.ContentID == episode.ContentID || (ep.EpisodeNumber > episode.EpisodeNumber && ep.EpisodeNumber <= last) {
			candidates = append(candidates, ep)
		}
	}
	// A failed lookup fails the update: treating it as "no files" would mark
	// the row's first episode and silently skip the episodes it plays.
	served, err := h.listEpisodeFilesStrict(ctx, episodeContentIDs(candidates))
	if err != nil {
		return nil, err
	}
	parts, _ := catalog.FoldSpannedEpisodes(candidates, served, filter)
	targets := make([]watchedLeafTarget, 0, len(parts[episode.ContentID]))
	for _, part := range parts[episode.ContentID] {
		targets = append(targets, watchedLeafTarget{
			ContentID:       part.ContentID,
			DurationSeconds: mediaFileDurationSeconds(served[part.ContentID], part.ContentID, part.Runtime),
		})
	}
	return targets, nil
}

// episodeTargets resolves the watched leaf targets for a season or series.
// Durations come from one batched file lookup rather than a query per episode:
// marking a long series used to issue one GetByEpisodeID per episode before it
// wrote anything.
func (h *ItemsHandler) episodeTargets(ctx context.Context, episodes []*models.Episode) []watchedLeafTarget {
	episodeIDs := make([]string, 0, len(episodes))
	for _, episode := range episodes {
		episodeIDs = append(episodeIDs, episode.ContentID)
	}
	filesByEpisode := h.listEpisodeFiles(ctx, episodeIDs)

	targets := make([]watchedLeafTarget, 0, len(episodes))
	for _, episode := range episodes {
		targets = append(targets, watchedLeafTarget{
			ContentID:       episode.ContentID,
			DurationSeconds: mediaFileDurationSeconds(filesByEpisode[episode.ContentID], episode.ContentID, episode.Runtime),
		})
	}
	return targets
}

// mediaFileDurationSeconds picks a playable duration from an item's files,
// falling back to the catalog runtime. Mirrors contentDurationSeconds's
// preference order so the batched and single-item paths agree. For an
// episode, a multi-episode file linked to an earlier episode of its range
// lasts the whole range, so only files linked to the episode itself count.
func mediaFileDurationSeconds(files []*models.MediaFile, episodeID string, fallbackRuntimeMinutes int) float64 {
	for _, file := range files {
		if file != nil && file.Duration > 0 && (episodeID == "" || file.EpisodeID == episodeID) {
			return float64(file.Duration)
		}
	}
	if fallbackRuntimeMinutes > 0 {
		return float64(fallbackRuntimeMinutes * 60)
	}
	return 0
}

// audiobookDurationSeconds is a book's whole length: an audiobook is often
// split into several files, so its length is the sum of its present files,
// not the first file's. The scanner can attach several copies of one recording
// (another folder, format or library) to the same book; each copy is one
// recording root, and the book counts the longest accessible copy. The catalog runtime is
// only a fallback for a book whose files report no duration.
func (h *ItemsHandler) audiobookDurationSeconds(ctx context.Context, contentID string, fallbackRuntimeMinutes int, filter catalog.AccessFilter) (float64, error) {
	var files []*models.MediaFile
	if h.fileRepo != nil {
		var err error
		if files, err = h.fileRepo.GetByContentID(ctx, contentID); err != nil {
			return 0, err
		}
	}
	files = catalog.FilterMediaFilesByAccess(files, filter)
	type copyRoot struct {
		folderID int
		root     string
	}
	byCopy := map[copyRoot]int{}
	longest := 0
	for _, file := range files {
		if file == nil || file.Duration <= 0 {
			continue
		}
		key := copyRoot{file.MediaFolderID, file.CanonicalRootPath}
		byCopy[key] += file.Duration
		longest = max(longest, byCopy[key])
	}
	if longest > 0 {
		return float64(longest), nil
	}
	if fallbackRuntimeMinutes > 0 {
		return float64(fallbackRuntimeMinutes * 60), nil
	}
	return 0, nil
}

func (h *ItemsHandler) contentDurationSeconds(ctx context.Context, contentID, episodeID string, fallbackRuntimeMinutes int) float64 {
	if h.fileRepo == nil {
		if fallbackRuntimeMinutes > 0 {
			return float64(fallbackRuntimeMinutes * 60)
		}
		return 0
	}

	var (
		files []*models.MediaFile
		err   error
	)

	switch {
	case episodeID != "":
		files, err = h.fileRepo.GetByEpisodeID(ctx, episodeID)
	case contentID != "":
		files, err = h.fileRepo.GetByContentID(ctx, contentID)
	}
	if err != nil {
		files = nil
	}
	return mediaFileDurationSeconds(files, episodeID, fallbackRuntimeMinutes)
}

// isNotFound checks if an error is a "not found" sentinel.
func isNotFound(err error) bool {
	return errors.Is(err, catalog.ErrItemNotFound) ||
		errors.Is(err, catalog.ErrEpisodeNotFound) ||
		errors.Is(err, catalog.ErrSeasonNotFound)
}

// CanViewFilePaths reports whether the caller may see on-disk paths and file
// names: the acting admin always, any other caller when the account's
// effective permissions, after the access group's mask, include metadata
// curation. A session another app's key opened never does: a permission
// the account holds counts for such a session only while an operation it
// gates is open to it (apiv2's permittedPermissions), and every metadata
// curation operation is refused to it. This must agree with that rule;
// apiv2's TestFilePathsFollowTheGrantedAppPermissionRule fails if a metadata
// curation operation is opened to such a session without changing this.
func (h *ItemsHandler) CanViewFilePaths(ctx context.Context) bool {
	claims := apimw.GetClaims(ctx)
	if claims == nil || claims.IsGrantedApp() {
		return false
	}
	if claims.Role == "admin" {
		// Only the acting admin sees paths by role. Another profile on the
		// admin's account falls through: it needs metadata curation assigned
		// to the account, the bar the curation gate holds it to.
		actingAdmin, err := apimw.ActingAdmin(ctx)
		if err != nil {
			slog.WarnContext(ctx, "checking file path visibility for an admin account", "component", "api", "user_id", claims.UserID, "error", err)
			return false
		}
		if actingAdmin {
			return true
		}
	}
	return h.accountCuratesMetadata(ctx, claims.UserID)
}

// accountCuratesMetadata reports whether account userID holds metadata
// curation after its access group's mask; a failed lookup fails closed.
func (h *ItemsHandler) accountCuratesMetadata(ctx context.Context, userID int) bool {
	if h == nil || h.UserRepo == nil {
		return false
	}
	// The viewer gate read the same account and group for this request.
	if account, ok := access.GetResolvedAccount(ctx, userID); ok {
		return account.Enabled && slices.Contains(account.Permissions, string(auth.PermissionMetadataCuration)) &&
			slices.Contains(auth.PolicyPermissions(account.Policy), string(auth.PermissionMetadataCuration))
	}
	user, err := h.UserRepo.GetByID(ctx, userID)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "checking file path visibility permissions", "component", "api", "user_id", userID, "error", err)
		return false
	}
	return hasMaskedMetadataCuration(ctx, user, h.AccessGroups)
}

// hasMaskedMetadataCuration reports whether an enabled account holds
// metadata_curation after its access group's permission mask, as the metadata
// curation gate resolves it. A failed group lookup fails closed.
func hasMaskedMetadataCuration(ctx context.Context, user *models.User, groups access.GroupPolicyProvider) bool {
	// The group mask can only remove permissions, so an account without the
	// grant skips the group lookup.
	if user == nil || !user.Enabled || !slices.Contains(user.Permissions, string(auth.PermissionMetadataCuration)) {
		return false
	}
	effective, err := access.EffectivePolicyForUser(ctx, user, groups)
	if err != nil {
		slog.WarnContext(ctx, "resolving metadata curation policy", "component", "api", "user_id", user.ID, "error", err)
		return false
	}
	return slices.Contains(auth.PolicyPermissions(effective), string(auth.PermissionMetadataCuration))
}
