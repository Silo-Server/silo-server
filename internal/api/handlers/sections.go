package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/database/queryattr"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// SectionHandler handles section management and batch section endpoints.
type SectionHandler struct {
	repo          *sections.Repository
	sectionReader interface {
		GetByID(context.Context, string) (*sections.PageSection, error)
	}
	sectionLister         sectionScopeLister
	fetcher               *sections.Fetcher
	previewFetcher        sectionPreviewFetcher // set to fetcher at construction; separate for test injection
	episodeFetcher        sectionEpisodeFetcher
	playableTargets       sectionPlayableTargetResolver // set to fetcher at construction; separate for test injection
	FolderRepo            *catalog.FolderRepository
	EpisodeRepo           *catalog.EpisodeRepository
	StoreProvider         userstore.UserStoreProvider
	UserRepo              *auth.UserRepository
	AccessGroups          access.GroupPolicyProvider // optional; resolves inherited library access when no scope is in context
	DetailSvc             *catalog.DetailService
	CollectionRepo        *catalog.LibraryCollectionRepository
	SortPreferenceCleaner *userstore.CollectionSortPreferenceCleaner
	EbookProgress         EbookReaderProgressLister
	TrendingRefresher     interface {
		RefreshConfig(context.Context, json.RawMessage)
	}
	// SeasonalLists fetches the lists a saved seasonal row needs, so it fills
	// without waiting for the scheduled refresh.
	SeasonalLists interface {
		RefreshConfig(context.Context, json.RawMessage)
	}
}

// refreshSeasonalLists fetches, in the background, the lists saved seasonal
// row configs need. The refresher skips lists it already has.
func (h *SectionHandler) refreshSeasonalLists(ctx context.Context, configs ...json.RawMessage) {
	if h.SeasonalLists == nil || len(configs) == 0 {
		return
	}
	go func() {
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		for _, config := range configs {
			h.SeasonalLists.RefreshConfig(refreshCtx, config)
		}
	}()
}

// NewSectionHandler creates a new SectionHandler.
func NewSectionHandler(repo *sections.Repository, fetcher *sections.Fetcher) *SectionHandler {
	return &SectionHandler{repo: repo, sectionReader: repo, sectionLister: repo, fetcher: fetcher, previewFetcher: fetcher, episodeFetcher: fetcher, playableTargets: fetcher}
}

type sectionEpisodeFetcher interface {
	FetchEpisodesByContentIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) ([]*models.MediaItem, map[string]sections.SectionItemMeta, error)
}

type sectionPlayableTargetResolver interface {
	ResolvePlayableTargets(ctx context.Context, query catalog.PlayableTargetQuery) (map[string]string, error)
}

func (h *SectionHandler) defaultHomeSections(ctx context.Context) ([]*sections.PageSection, error) {
	if h.FolderRepo == nil {
		return sections.DefaultHomeSections(nil), nil
	}

	libraries, err := h.FolderRepo.List(ctx)
	if err != nil {
		return nil, err
	}
	return sections.DefaultHomeSections(libraries), nil
}

func (h *SectionHandler) defaultLibrarySections(ctx context.Context, libraryID int) ([]*sections.PageSection, error) {
	if h.FolderRepo == nil {
		return libraryDefaultSections(nil, libraryID), nil
	}

	folder, err := h.FolderRepo.GetByID(ctx, libraryID)
	if err != nil {
		return nil, err
	}

	return libraryDefaultSections(folder, libraryID), nil
}

func libraryDefaultSections(folder *models.MediaFolder, libraryID int) []*sections.PageSection {
	if folder == nil {
		return sections.DefaultLibrarySections(&libraryID)
	}
	return sections.DefaultLibrarySectionsForType(&libraryID, folder.Type)
}

// --- Request/Response types ---

type createSectionRequest struct {
	Scope       string          `json:"scope"`
	LibraryID   *int            `json:"library_id"`
	Position    int             `json:"position"`
	SectionType string          `json:"section_type"`
	Title       string          `json:"title"`
	Featured    bool            `json:"featured"`
	ItemLimit   int             `json:"item_limit"`
	Config      json.RawMessage `json:"config"`
	Enabled     bool            `json:"enabled"`
	// WebOnly keeps a featured row on the web app alone; it is dropped when
	// Featured is false. Only /api/v2 sets it; the frozen /api/v1 body has
	// no such member.
	WebOnly bool `json:"-"`
	// ValidateRecipe runs the section type's own config check. Only /api/v2
	// sets it; the frozen /api/v1 routes keep accepting what they always did.
	ValidateRecipe bool `json:"-"`
}

type updateSectionRequest struct {
	Position    *int            `json:"position"`
	SectionType string          `json:"section_type,omitempty"`
	Title       string          `json:"title,omitempty"`
	Featured    *bool           `json:"featured"`
	ItemLimit   *int            `json:"item_limit"`
	Config      json.RawMessage `json:"config,omitempty"`
	Enabled     *bool           `json:"enabled"`
	// WebOnly: see createSectionRequest. Nil keeps the stored value, which
	// is cleared when the saved row is not featured.
	WebOnly *bool `json:"-"`
	// ValidateRecipe: see createSectionRequest.
	ValidateRecipe bool `json:"-"`
}

type restoreDefaultsRequest struct {
	Scope         string `json:"scope"`
	LibraryID     *int   `json:"library_id"`
	ResetProfiles bool   `json:"reset_profiles"`
}

type sectionResponse struct {
	ID          string          `json:"id"`
	Scope       string          `json:"scope"`
	LibraryID   *int            `json:"library_id"`
	Position    int             `json:"position"`
	SectionType string          `json:"section_type"`
	Title       string          `json:"title"`
	Featured    bool            `json:"featured"`
	ItemLimit   int             `json:"item_limit"`
	Config      json.RawMessage `json:"config"`
	Enabled     bool            `json:"enabled"`
	CreatedAt   string          `json:"created_at"`
	UpdatedAt   string          `json:"updated_at"`
	// WebOnly is answered by /api/v2 only; the frozen /api/v1 body has no
	// such member.
	WebOnly bool `json:"-"`
	// TitleKey and TitleArgs are the stored row's; see
	// sections.PageSection. Answered by /api/v2 only.
	TitleKey  string            `json:"-"`
	TitleArgs map[string]string `json:"-"`
}

type sectionListResponse struct {
	Sections []sectionResponse `json:"sections"`
}

func toSectionResponse(s *sections.PageSection) sectionResponse {
	return sectionResponse{
		ID:          s.ID,
		Scope:       s.Scope,
		LibraryID:   s.LibraryID,
		Position:    s.Position,
		SectionType: string(s.SectionType),
		Title:       s.Title,
		Featured:    s.Featured,
		ItemLimit:   s.ItemLimit,
		Config:      s.Config,
		Enabled:     s.Enabled,
		CreatedAt:   s.CreatedAt.Format("2006-01-02T15:04:05Z"),
		UpdatedAt:   s.UpdatedAt.Format("2006-01-02T15:04:05Z"),
		WebOnly:     s.WebOnly,
		TitleKey:    s.TitleKey,
		TitleArgs:   s.TitleArgs,
	}
}

// validateSectionConfig checks config requirements for the given section type.
func validateSectionConfig(sectionType sections.SectionType, config json.RawMessage) (string, bool) {
	return validateSectionConfigFor(sectionType, config, false)
}

// validateSectionConfigFor is validateSectionConfig for an admin row, or, with
// profileRow, for a row a profile builds: its collection row and row of
// collections may name personal collections, which the recipe check admits.
func validateSectionConfigFor(sectionType sections.SectionType, config json.RawMessage, profileRow bool) (string, bool) {
	if sectionType == sections.SectionCollection && !profileRow {
		collectionConfig := sections.ParseCollectionConfig(config)
		if strings.TrimSpace(collectionConfig.LibraryCollectionID) == "" {
			return "library_collection_id is required for collection sections", false
		}
	}
	// An admin page row of collections shows server collections only, and
	// its list is checked on every write: a bad entry would block deleting
	// the collections it names.
	if sectionType == sections.SectionCollectionPosters && !profileRow {
		if msg, ok := validateRecipeConfig(sectionType, config); !ok {
			return msg, false
		}
		if err := sections.ValidateAdminCollectionPosters(sectionType, config); err != nil {
			return err.Error(), false
		}
	}

	if _, err := sections.ParseContinueType(config); err != nil {
		return err.Error(), false
	}
	if err := sections.ValidateLibraryChoice(sectionType, config); err != nil {
		return err.Error(), false
	}

	var rawLibraryConfig struct {
		FilterType       string `json:"filter_type"`
		FilterLibraryID  *int   `json:"filter_library_id"`
		FilterLibraryIDs []int  `json:"filter_library_ids"`
	}
	if len(config) > 0 {
		_ = json.Unmarshal(config, &rawLibraryConfig)
	}
	// Only the legacy filter_type key is limited here, as the parser
	// normalizes it; a structured media_scope is checked when the query
	// definition parses below.
	if rawLibraryConfig.FilterType != "" {
		if ft := sections.ParseConfigFilters(config).FilterType; ft != itemTypeMovie && ft != itemTypeSeries && ft != itemTypeAudiobook {
			return "filter_type must be 'movie', 'series', or 'audiobook'", false
		}
	}
	if rawLibraryConfig.FilterLibraryID != nil && *rawLibraryConfig.FilterLibraryID <= 0 {
		return "filter_library_id must be a positive library ID", false
	}
	for _, id := range rawLibraryConfig.FilterLibraryIDs {
		if id <= 0 {
			return "filter_library_ids must contain positive library IDs", false
		}
	}
	// A recipe-param row, such as format_showcase's {"sort":"recent"}, has no
	// query definition to parse; its recipe checks the config.
	if sections.ReadsQueryDefinition(sectionType) {
		if _, err := sections.ParseQueryDefinition(config); err != nil {
			return err.Error(), false
		}
	}
	return "", true
}

// validateRecipeConfig runs the section type's own recipe check, which bulk
// create and profile saves also run; validateSectionConfig only checks the
// keys every section type shares.
func validateRecipeConfig(sectionType sections.SectionType, config json.RawMessage) (string, bool) {
	rec, ok := recipes.Get(string(sectionType))
	if !ok {
		return "", true
	}
	if err := rec.Validate(config); err != nil {
		return err.Error(), false
	}
	return "", true
}

func validateSectionScope(scope string, libraryID *int) (string, bool) {
	switch scope {
	case "", "home":
		if libraryID != nil {
			return "library_id must not be set for home sections", false
		}
	case "library":
		if libraryID == nil {
			return "library_id is required for library sections", false
		}
	default:
		return "Invalid scope", false
	}

	return "", true
}

// --- Admin CRUD endpoints ---

func (h *SectionHandler) deleteUnreferencedSectionManagedCollection(ctx context.Context, collectionID string) {
	if collectionID == "" || h.CollectionRepo == nil {
		return
	}
	deleted, err := h.CollectionRepo.DeleteSectionManagedIfUnreferenced(ctx, collectionID)
	if err != nil {
		if !errors.Is(err, catalog.ErrLibraryCollectionNotFound) && !errors.Is(err, catalog.ErrLibraryCollectionInUse) {
			slog.WarnContext(ctx, "failed to delete unreferenced section-managed collection", "component", "api", "collection_id", collectionID, "error", err)
		}
		return
	}
	if deleted && h.SortPreferenceCleaner != nil {
		h.SortPreferenceCleaner.DeleteForCollection(ctx, userstore.CollectionKindLibrary, collectionID)
	}
}

// --- Batch section endpoints ---

type upcomingEventResponse struct {
	Type          string   `json:"type"`
	AirDate       string   `json:"air_date"`
	AirTime       *string  `json:"air_time,omitempty"`
	EpisodeTitle  *string  `json:"episode_title,omitempty"`
	SeasonNumber  *int     `json:"season_number,omitempty"`
	EpisodeNumber *int     `json:"episode_number,omitempty"`
	Badges        []string `json:"badges"`
}

type sectionItemResponse struct {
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
	// AdvisoryAge and AdvisorySource carry the item's advisory to the
	// v2 card renderer. json:"-" because /api/v1 is frozen: the fields exist on
	// the Go struct only, and apiv2 emits them under its own names.
	AdvisoryAge    *int   `json:"-"`
	AdvisorySource string `json:"-"`
	Status         string `json:"status"`
	ShowStatus     string `json:"show_status,omitempty"`
	// EpisodeLabels and AirDate tell a v2 card to label a date-labeled
	// series' episode by its air date. json:"-" because /api/v1 is frozen.
	EpisodeLabels          string                 `json:"-"`
	AirDate                string                 `json:"-"`
	RatingIMDB             *float64               `json:"rating_imdb,omitempty"`
	RatingTMDB             *float64               `json:"rating_tmdb,omitempty"`
	RatingRTCritic         *int                   `json:"rating_rt_critic,omitempty"`
	RatingRTAudience       *int                   `json:"rating_rt_audience,omitempty"`
	OriginalLanguage       string                 `json:"original_language,omitempty"`
	Overview               string                 `json:"overview,omitempty"`
	PositionSeconds        *float64               `json:"position_seconds,omitempty"`
	DurationSeconds        *float64               `json:"duration_seconds,omitempty"`
	ProgressUpdatedAt      *string                `json:"progress_updated_at,omitempty"`
	PosterIsEpisodeStill   *bool                  `json:"-"`
	BackdropIsEpisodeStill *bool                  `json:"-"`
	PosterURL              string                 `json:"poster_url,omitempty"`
	PosterThumbhash        string                 `json:"poster_thumbhash,omitempty"`
	BackdropURL            string                 `json:"backdrop_url,omitempty"`
	BackdropThumbhash      string                 `json:"backdrop_thumbhash,omitempty"`
	LogoURL                string                 `json:"logo_url,omitempty"`
	OverlaySummary         *models.OverlaySummary `json:"overlay_summary,omitempty"`
	// Availability is the series poster fraction. json:"-" because /api/v1 is frozen.
	Availability  *catalog.Availability  `json:"-"`
	Badges        []string               `json:"badges,omitempty"`
	ItemSource    string                 `json:"item_source,omitempty"`
	UserState     *itemUserStateResponse `json:"user_state,omitempty"`
	UpcomingEvent *upcomingEventResponse `json:"upcoming_event,omitempty"`
	// PendingTranslationLanguage and MachineTranslatedFields reach the v2
	// card only; v1 is frozen.
	PendingTranslationLanguage string   `json:"-"`
	MachineTranslatedFields    []string `json:"-"`

	// ParentArtwork, ReleaseDate, LastAirDate and EpisodeRatingTMDB reach
	// the v2 card only; v1 is frozen. EpisodeRatingTMDB is an episode's TMDB
	// rating, kept apart from RatingTMDB so v1's rating_tmdb stays as it was.
	ParentArtwork     EpisodeParentArtworkView `json:"-"`
	ReleaseDate       *string                  `json:"-"`
	LastAirDate       *string                  `json:"-"`
	EpisodeRatingTMDB *float64                 `json:"-"`
}

// applyEpisodeCardMeta adds what the episode query loaded for the v2 card:
// the air date as the release date and the TMDB rating.
func (r *sectionItemResponse) applyEpisodeCardMeta(meta *sections.SectionItemMeta) {
	if meta == nil {
		return
	}
	if r.ReleaseDate == nil {
		r.ReleaseDate = meta.EpisodeAirDate
	}
	if r.EpisodeLabels != "" && r.AirDate == "" && meta.EpisodeAirDate != nil {
		r.AirDate = *meta.EpisodeAirDate
	}
	r.EpisodeRatingTMDB = meta.RatingTMDB
}

type resolvedSectionResponse struct {
	ID          string                `json:"id"`
	SectionType string                `json:"section_type"`
	Title       string                `json:"title"`
	Featured    bool                  `json:"featured"`
	ItemLimit   int                   `json:"item_limit"`
	TotalCount  int                   `json:"total_count"`
	IsCustom    bool                  `json:"is_custom"`
	Customized  bool                  `json:"customized"`
	Items       []sectionItemResponse `json:"items"`
	// Collections are a row of collections' cards. Only the v2 API carries
	// them.
	Collections []sections.CollectionCard `json:"-"`
	// TitleKey and TitleArgs are the section's; see
	// sections.ResolvedSection. Only the v2 API carries them.
	TitleKey  string            `json:"-"`
	TitleArgs map[string]string `json:"-"`
	// HasMore reports that a capped Home row read (SectionViewer.ItemLimitCap)
	// answered fewer cards than the row holds. Only the v2 API carries it.
	HasMore bool `json:"-"`
	// LibraryID is the one library the row's config filters to; see
	// sections.ResolvedSection.SingleLibraryID. Only the v2 API carries it.
	LibraryID *int `json:"-"`
}

type homeSectionsResponse struct {
	Sections []resolvedSectionResponse `json:"sections"`
}

type resolvedSectionLayoutResponse struct {
	ID          string `json:"id"`
	SectionType string `json:"section_type"`
	Title       string `json:"title"`
	Featured    bool   `json:"featured"`
	ItemLimit   int    `json:"item_limit"`
	IsCustom    bool   `json:"is_custom"`
	Customized  bool   `json:"customized"`
	// TitleKey and TitleArgs are the section's; see
	// sections.ResolvedSection. Only the v2 API carries them.
	TitleKey  string            `json:"-"`
	TitleArgs map[string]string `json:"-"`
}

type homeLayoutResponse struct {
	Sections []resolvedSectionLayoutResponse `json:"sections"`
}

// loadProfileSectionOverrides fails closed so a settings outage cannot restore
// a hidden row or replace the profile's chosen collection with the server row.
func (h *SectionHandler) loadProfileSectionOverrides(ctx context.Context, userID int, profileID, scope, libraryID string) ([]sections.ProfileSectionOverride, error) {
	if h.StoreProvider == nil || profileID == "" {
		return nil, nil
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		slog.ErrorContext(ctx, "accessing user store for profile sections", "component", "api", "scope", scope, "error", err)
		return nil, err
	}
	overrides, err := store.ListSectionOverrides(ctx, profileID, scope, libraryID)
	if err != nil {
		slog.ErrorContext(ctx, "loading profile section overrides", "component", "api", "scope", scope, "error", err)
		return nil, err
	}
	return toSectionOverrides(overrides), nil
}

// loadResolvedHomeSections resolves the acting profile's Home rows as every
// Home read shows them: with the injected Next Up row, each row's library
// scope, and without rows the viewer cannot see or that have no library left.
// It also answers the viewer's libraries and access, before any row's scope.
// Without web it leaves out a web-only hero, which then has no say in where
// Next Up goes. A non-nil nextUpTime receives how long adding Next Up took.
func (h *SectionHandler) loadResolvedHomeSections(ctx context.Context, web bool, nextUpTime *time.Duration) ([]sections.ResolvedSection, []int, catalog.AccessFilter, string, error) {
	profileID := apimw.GetProfileID(ctx)
	userID := apimw.GetUserID(ctx)

	adminSections, err := h.repo.ListByScope(ctx, "home", nil)
	if err != nil {
		return nil, nil, catalog.AccessFilter{}, profileID, err
	}

	// Fall back to default sections when none are admin-configured.
	if len(adminSections) == 0 {
		adminSections, err = h.defaultHomeSections(ctx)
		if err != nil {
			return nil, nil, catalog.AccessFilter{}, profileID, err
		}
	}

	overrides, err := h.loadProfileSectionOverrides(ctx, userID, profileID, adminSectionScopeHome, "")
	if err != nil {
		return nil, nil, catalog.AccessFilter{}, profileID, err
	}

	var libraryIDs []int
	accessFilter := catalog.AccessFilter{}
	if scope, ok := access.GetScope(ctx); ok {
		libraryIDs = scope.AllowedLibraryIDs
		accessFilter.AllowedLibraryIDs = scope.AllowedLibraryIDs
		accessFilter.DisabledLibraryIDs = scope.DisabledLibraryIDs
		accessFilter.MaturityLimits = scope.MaturityLimits
		// Next Up and recently added TV leave out episodes with no version
		// within the playback-quality ceiling.
		accessFilter.MaxPlaybackQuality = scope.MaxPlaybackQuality
	} else if h.UserRepo != nil {
		// Fail closed: an unresolved policy must not serve unrestricted
		// sections, so a lookup failure becomes an error for the caller
		// rather than a silently permissive filter.
		user, userErr := h.UserRepo.GetByID(ctx, userID)
		if userErr != nil {
			slog.ErrorContext(ctx, "looking up user for section access", "component", "api", "error", userErr)
			return nil, nil, catalog.AccessFilter{}, profileID, userErr
		}
		if user != nil {
			effective, policyErr := access.EffectivePolicyForUser(ctx, user, h.AccessGroups)
			if policyErr != nil {
				slog.ErrorContext(ctx, "resolving user policy for section access", "component", "api", "error", policyErr)
				return nil, nil, catalog.AccessFilter{}, profileID, policyErr
			}
			if effective.LibraryIDs != nil {
				libraryIDs = effective.LibraryIDs
				accessFilter.AllowedLibraryIDs = effective.LibraryIDs
			}
		}
	}

	adminSections = withoutUnreachableChoices(adminSections, overrides, accessFilter)
	resolved := filterResolvedSectionsByAccess(sections.Resolve(adminSections, overrides), accessFilter)
	// Next Up's choice and the rows' scopes share one read.
	allLibraries := sync.OnceValues(func() (map[int]catalog.FolderKind, error) { return h.listLibraryKinds(ctx) })
	homeExcluded := h.homeExcludedLibraries(ctx, userID, profileID)
	scopeRows := func(rows []sections.ResolvedSection) ([]sections.ResolvedSection, error) {
		rows, err := sections.ScopeHomeRows(rows, homeExcluded, accessFilter, allLibraries)
		if err != nil {
			slog.ErrorContext(ctx, "resolving home row libraries", "component", "api", "error", err)
		}
		return rows, err
	}
	if resolved, err = scopeRows(resolved); err != nil {
		return nil, nil, catalog.AccessFilter{}, profileID, err
	}
	// A row with no library left gives up the hero, so only now is it known
	// which row the client doesn't get.
	resolved = sections.ForClient(resolved, web)
	nextUpStart := time.Now()
	resolved = h.maybeInjectNextUp(ctx, resolved, userID, func() json.RawMessage {
		return sections.ContinueWatchingChoiceConfig(adminSections, overrides, homeExcluded, accessFilter, allLibraries)
	})
	if i := slices.IndexFunc(resolved, func(s sections.ResolvedSection) bool { return s.ID == nextUpSectionID }); i >= 0 {
		nextUp, err := scopeRows(resolved[i : i+1])
		if err != nil {
			return nil, nil, catalog.AccessFilter{}, profileID, err
		}
		resolved = slices.Concat(resolved[:i], nextUp, resolved[i+1:])
	}
	if nextUpTime != nil {
		*nextUpTime = time.Since(nextUpStart)
	}

	return resolved, libraryIDs, accessFilter, profileID, nil
}

// scopeHomeRows is sections.ScopeHomeRows over the server's libraries.
func (h *SectionHandler) scopeHomeRows(ctx context.Context, rows []sections.ResolvedSection, homeExcluded []int, viewer catalog.AccessFilter) ([]sections.ResolvedSection, error) {
	return sections.ScopeHomeRows(rows, homeExcluded, viewer, func() (map[int]catalog.FolderKind, error) { return h.listLibraryKinds(ctx) })
}

func (h *SectionHandler) listLibraryKinds(ctx context.Context) (map[int]catalog.FolderKind, error) {
	if h.FolderRepo == nil {
		return nil, errors.New("library repository not configured")
	}
	return h.FolderRepo.ListKinds(ctx)
}

// homeExcludedLibraries is sections.HomeExcludedLibraries for a profile of the
// account userID.
func (h *SectionHandler) homeExcludedLibraries(ctx context.Context, userID int, profileID string) []int {
	var store userstore.UserStore
	if h.StoreProvider != nil && userID > 0 {
		if opened, err := h.StoreProvider.ForUser(ctx, userID); err == nil {
			store = opened
		}
	}
	return sections.HomeExcludedLibraries(ctx, store, h.sectionAdminDefaults(), profileID)
}

// sectionAdminDefaults are the administrator's setting defaults the fetcher
// resolves profile settings with; nil for the contract's.
func (h *SectionHandler) sectionAdminDefaults() settingsresolve.ServerSettings {
	if h.fetcher == nil {
		return nil
	}
	return h.fetcher.AdminDefaults
}

func (h *SectionHandler) loadResolvedLibrarySections(ctx context.Context, libraryID int) ([]sections.ResolvedSection, catalog.AccessFilter, string, error) {
	profileID := apimw.GetProfileID(ctx)
	userID := apimw.GetUserID(ctx)

	adminSections, err := h.repo.ListByScope(ctx, "library", &libraryID)
	if err != nil {
		return nil, catalog.AccessFilter{}, profileID, err
	}

	// Fall back to default sections when none are admin-configured.
	if len(adminSections) == 0 {
		defaults, defaultsErr := h.defaultLibrarySections(ctx, libraryID)
		if defaultsErr != nil {
			slog.WarnContext(ctx, "loading typed library section defaults", "component", "api", "library_id", libraryID, "error", defaultsErr)
			adminSections = sections.DefaultLibrarySections(&libraryID)
		} else {
			adminSections = defaults
		}
	}

	overrides, err := h.loadProfileSectionOverrides(ctx, userID, profileID, adminSectionScopeLibrary, strconv.Itoa(libraryID))
	if err != nil {
		return nil, catalog.AccessFilter{}, profileID, err
	}

	resolved := sections.Resolve(adminSections, overrides)
	resolved = h.maybeInjectNextUp(ctx, resolved, userID, nil)

	accessFilter := catalog.AccessFilter{}
	if scope, ok := access.GetScope(ctx); ok {
		accessFilter.AllowedLibraryIDs = scope.AllowedLibraryIDs
		accessFilter.DisabledLibraryIDs = scope.DisabledLibraryIDs
		accessFilter.MaturityLimits = scope.MaturityLimits
		// Next Up and recently added TV leave out episodes with no version
		// within the playback-quality ceiling.
		accessFilter.MaxPlaybackQuality = scope.MaxPlaybackQuality
	}

	return resolved, accessFilter, profileID, nil
}

// --- Profile override endpoints ---

// SectionOverrideWrite is one override as a client sends it: the v1 PUT
// /profile/sections member shape, which v2 replaceProfileSectionOverrides
// lowers its own body onto.
type SectionOverrideWrite struct {
	ID              string          `json:"id"`
	SectionID       string          `json:"section_id"`
	Position        *int            `json:"position"`
	Hidden          bool            `json:"hidden"`
	Removed         bool            `json:"removed"`
	SectionType     string          `json:"section_type"`
	Title           string          `json:"title"`
	Featured        *bool           `json:"featured"`
	ItemLimit       *int            `json:"item_limit"`
	Config          json.RawMessage `json:"config"`
	IsUserAdded     bool            `json:"is_user_added,omitempty"`
	UserSectionType string          `json:"user_section_type,omitempty"`
	UserConfig      json.RawMessage `json:"user_config,omitempty"`
	UserTitle       string          `json:"user_title,omitempty"`
}

// SectionOverridesQuery names one profile's override set: the profile, the
// page scope (home or library) and, for a library page, the library.
type SectionOverridesQuery struct {
	UserID    int
	ProfileID string
	Scope     string
	LibraryID string
}

// holds reports whether the admin section is a row of q's page: the same
// scope and, for a library page, the same library.
func (q SectionOverridesQuery) holds(section *sections.PageSection) bool {
	if section == nil || section.Scope != q.Scope {
		return false
	}
	if q.Scope != adminSectionScopeLibrary {
		return true
	}
	return section.LibraryID != nil && strconv.Itoa(*section.LibraryID) == q.LibraryID
}

// The addressed library must be visible before reading or changing its
// profile override set, even when individual section configs name no libraries.
func (h *SectionHandler) requireOverrideLibrary(ctx context.Context, scope, libraryID string) error {
	id, err := overrideLibraryID(scope, libraryID)
	if err != nil || id == 0 {
		return err
	}
	return h.requireViewableLibrary(ctx, id)
}

// overrideLibraryID is the library a library page's override set names, or
// 0 for any other page.
func overrideLibraryID(scope, libraryID string) (int, error) {
	if scope != "library" {
		return 0, nil
	}
	id, err := strconv.Atoi(libraryID)
	if err != nil || id <= 0 {
		return 0, apiError(http.StatusBadRequest, "bad_request", "Library ID is required")
	}
	return id, nil
}

// ListProfileOverrides lists the profile's saved overrides for one page; the
// result is never nil. v1 GET /profile/sections and v2
// listProfileSectionOverrides both call it; a failure is an *APIError
// carrying the v1 status, code and message.
func (h *SectionHandler) ListProfileOverrides(ctx context.Context, q SectionOverridesQuery) ([]userstore.SectionOverride, error) {
	if err := h.requireOverrideLibrary(ctx, q.Scope, q.LibraryID); err != nil {
		return nil, err
	}
	return h.listProfileOverrides(ctx, q)
}

// listProfileOverrides is ListProfileOverrides after the library check.
func (h *SectionHandler) listProfileOverrides(ctx context.Context, q SectionOverridesQuery) ([]userstore.SectionOverride, error) {
	if h.StoreProvider == nil {
		return []userstore.SectionOverride{}, nil
	}
	store, err := h.StoreProvider.ForUser(ctx, q.UserID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	overrides, err := store.ListSectionOverrides(ctx, q.ProfileID, q.Scope, q.LibraryID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load overrides")
	}
	if overrides == nil {
		overrides = []userstore.SectionOverride{}
	}
	// A row saved before the item_limit cap may hold a larger value. Report
	// it capped, as the resolver applies it, so a client that sends back
	// what it read is not refused by saveProfileOverrides.
	for i := range overrides {
		if limit := overrides[i].ItemLimit; limit != nil && *limit > sections.MaxItemLimit {
			capped := sections.MaxItemLimit
			overrides[i].ItemLimit = &capped
		}
	}
	return overrides, nil
}

// adminOnlyRecipeError refuses a new section of an admin-only recipe
// (Editor's picks) from a profile that is not an admin. The code and message
// are the frozen v1 ones from when a server setting decided this.
func adminOnlyRecipeError() *APIError {
	return apiError(http.StatusForbidden, "custom_disabled", "this server does not allow profiles to build custom sections")
}

// refusesNewRow reports a section type no admin or profile may add a row of.
// The only next_up row is the one maybeInjectNextUp inserts when a profile's
// ui.next_up_mode is separate: an added copy showed nothing in the combined
// mode, where Continue Watching carries next episodes, and repeated that row
// in the separate mode. A profile may keep saving one it already has, which
// a bridge import can bring in after 20261018213122_retire_next_up_rows.sql.
func refusesNewRow(sectionType string) bool {
	return sectionType == string(sections.SectionNextUp)
}

func newRowRefusedError(sectionType string) *APIError {
	return apiError(http.StatusBadRequest, "bad_request", sectionType+" rows cannot be added; Next Up shows as its own row when ui.next_up_mode is separate")
}

// refuseNewProfileRow is the recipe gate on a row a profile builds that its
// page does not already hold with the same recipe: a recipe only admins may
// add (Editor's picks) on an account that is not an admin, 403
// adminOnlyRecipeError, and a type no one may add (refusesNewRow), 400
// newRowRefusedError. isAdmin is the role of the account that owns the
// profile, or of the acting profile on the profile's own routes. A row the
// page already holds may keep either; an unregistered recipe passes here and
// is refused by the recipe check.
func refuseNewProfileRow(recipeType string, isAdmin bool) error {
	if rec, ok := recipes.Get(recipeType); ok && rec.Definition().AdminOnly && !isAdmin {
		return adminOnlyRecipeError()
	}
	if refusesNewRow(recipeType) {
		return newRowRefusedError(recipeType)
	}
	return nil
}

// userAddedRecipe is the recipe a stored user-added override runs, read the
// way the resolver reads it.
func userAddedRecipe(o userstore.SectionOverride) string {
	if o.UserSectionType != "" {
		return o.UserSectionType
	}
	return o.SectionType
}

// SaveProfileOverrides replaces the profile's override set for one page:
// the recipe gate on user-added sections (registered recipe, config
// validated by the recipe, and a profile that is not the acting admin may
// keep but not add a section of an admin-only recipe), then the store write.
// It does not check the collections rows name (SaveAccountProfileOverrides
// does): the web layout import sends server collection references it has no
// list to check, and a row never shows a collection the profile cannot see.
// A nil listed replaces the whole page. A non-nil listed (the ids of the rows
// the client's editor showed) replaces only the listed and written rows and
// keeps every other saved one. v1 PUT /profile/sections and v2
// replaceProfileSectionOverrides both call it; a failure is an *APIError
// carrying the v1 status, code and message.
func (h *SectionHandler) SaveProfileOverrides(ctx context.Context, q SectionOverridesQuery, listed []string, writes []SectionOverrideWrite) error {
	if err := h.requireOverrideLibrary(ctx, q.Scope, q.LibraryID); err != nil {
		return err
	}
	actingAdmin, err := apimw.ActingAdmin(ctx)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to verify active profile")
	}
	return h.saveProfileOverrides(ctx, q, listed, writes, actingAdmin, h.profilePageAccess, nil)
}

// saveProfileOverrides is SaveProfileOverrides after the library check, with
// the role the recipe gate checks passed in (the caller's for the profile's
// own routes, the owning account's for an administrator's write), the access
// that decides which admin sections a scoped save counts, and the profile's
// access to the collections its rows name, nil to leave them unchecked.
//
//nolint:funlen,gocyclo // saveProfileOverrides' body, already over both limits, only gains the listed, pageAccess and collections parameters
func (h *SectionHandler) saveProfileOverrides(ctx context.Context, q SectionOverridesQuery, listed []string, writes []SectionOverrideWrite, isAdmin bool, pageAccess pageAccessFunc, collections *sectionCollectionAccess) error {
	// Gate: validate user-added overrides before touching the store.
	// ID -> the profile-built rows refuseNewProfileRow refuses as new rows;
	// each must already be saved on this page with the same recipe.
	type keptRow struct {
		recipeType string
		refusal    error
	}
	keptRefused := make(map[string]keptRow)

	type trendingCandidate struct {
		id     string
		config json.RawMessage
	}
	refreshCandidates := make([]trendingCandidate, 0, len(writes))
	var seasonalConfigs []json.RawMessage
	seenIDs := make(map[string]struct{}, len(writes))
	// baseSections caches the admin sections of q's page by id, nil for an
	// id that names none there.
	baseSections := make(map[string]*sections.PageSection)
	loadBaseSection := func(sectionID string) (*sections.PageSection, bool, error) {
		if sectionID == "" || h.sectionReader == nil {
			return nil, false, nil
		}
		if section, ok := baseSections[sectionID]; ok {
			return section, section != nil, nil
		}
		section, err := h.sectionReader.GetByID(ctx, sectionID)
		if err != nil && !errors.Is(err, sections.ErrSectionNotFound) {
			return nil, false, apiError(http.StatusInternalServerError, "internal_error", "Failed to load section")
		}
		// An admin section of another page is no row of this one: the
		// resolver never applies this page's override to it.
		if err != nil || !q.holds(section) {
			section = nil
		}
		baseSections[sectionID] = section
		return section, section != nil, nil
	}
	for i := range writes {
		o := &writes[i]
		if o.ID != "" {
			if _, exists := seenIDs[o.ID]; exists {
				return apiError(http.StatusBadRequest, "duplicate_override", "section override IDs must be unique")
			}
			seenIDs[o.ID] = struct{}{}
		}
		// The fetchers size their buffers from item_limit, so an unbounded
		// value lets one profile exhaust server memory on every home load.
		if o.ItemLimit != nil && *o.ItemLimit > sections.MaxItemLimit {
			return apiError(http.StatusBadRequest, "invalid_item_limit", fmt.Sprintf("item_limit must be at most %d", sections.MaxItemLimit))
		}
		// SectionID is the authoritative shape discriminator used by the resolver
		// and scheduled-demand scan. Canonicalize IsUserAdded to match it so a
		// contradictory payload cannot validate one config and execute another.
		isUserAdded := o.SectionID == ""
		o.IsUserAdded = isUserAdded
		if !isUserAdded {
			// A hidden or removed Continue Watching row's choice still
			// reaches Next Up, so every write is checked.
			choice, err := catalog.ParseLibraryChoice(o.Config)
			if err != nil {
				return apiError(http.StatusBadRequest, "invalid_config", err.Error())
			}
			if choice == nil && (o.Hidden || o.Removed) {
				continue
			}
			base, hasBase, err := loadBaseSection(o.SectionID)
			if err != nil {
				return err
			}
			if hasBase {
				if err := sections.ValidateLibraryChoice(base.SectionType, o.Config); err != nil {
					return apiError(http.StatusBadRequest, "invalid_config", err.Error())
				}
			}
			if o.Hidden || o.Removed {
				continue
			}
			if hasBase && base.Enabled && base.SectionType == sections.SectionTrendingDiscover {
				cfg := sections.EffectiveOverrideConfig(base, o.Config)
				refreshCandidates = append(refreshCandidates, trendingCandidate{id: o.ID, config: append(json.RawMessage(nil), cfg...)})
			}
			if hasBase && base.Enabled && base.SectionType == sections.SectionSeasonalThemed {
				cfg := sections.EffectiveOverrideConfig(base, o.Config)
				seasonalConfigs = append(seasonalConfigs, append(json.RawMessage(nil), cfg...))
			}
			continue
		}

		// Prefer the explicit user_section_type; fall back to legacy section_type
		// for parity with resolveUserAdded.
		recipeType := o.UserSectionType
		if recipeType == "" {
			recipeType = o.SectionType
		}
		rec, ok := recipes.Get(recipeType)
		if !ok {
			return apiError(http.StatusBadRequest, "unknown_recipe", "section_type not registered: "+recipeType)
		}
		if refusal := refuseNewProfileRow(recipeType, isAdmin); refusal != nil {
			if o.ID == "" {
				return refusal
			}
			keptRefused[o.ID] = keptRow{recipeType: recipeType, refusal: refusal}
		}
		// Validate whichever config the resolver will actually use.
		cfg := o.UserConfig
		if len(cfg) == 0 {
			cfg = o.Config
		}
		if err := rec.Validate(cfg); err != nil {
			return apiError(http.StatusBadRequest, "invalid_config", err.Error())
		}
		if err := sections.ValidateLibraryChoice(sections.SectionType(recipeType), cfg); err != nil {
			return apiError(http.StatusBadRequest, "invalid_config", err.Error())
		}
		// A row of collections has no title to show as the hero.
		if !sections.CanBeHero(sections.SectionType(recipeType)) {
			o.Featured = nil
		}
		if recipeType == string(sections.SectionTrendingDiscover) && !o.Hidden && !o.Removed {
			refreshCandidates = append(refreshCandidates, trendingCandidate{id: o.ID, config: append(json.RawMessage(nil), cfg...)})
		}
		if recipeType == string(sections.SectionSeasonalThemed) && !o.Hidden && !o.Removed {
			seasonalConfigs = append(seasonalConfigs, append(json.RawMessage(nil), cfg...))
		}
	}

	if h.StoreProvider == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "User store not available")
	}
	store, err := h.StoreProvider.ForUser(ctx, q.UserID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	existing, err := store.ListSectionOverrides(ctx, q.ProfileID, q.Scope, q.LibraryID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to load overrides")
	}
	if listed != nil {
		if err := h.refuseListedIDCollision(ctx, q, listed, existing, writes, pageAccess); err != nil {
			return err
		}
	}
	existingByID := make(map[string]userstore.SectionOverride, len(existing))
	for _, override := range existing {
		existingByID[override.ID] = override
	}
	for id, kept := range keptRefused {
		old, ok := existingByID[id]
		if !ok || old.SectionID != "" || userAddedRecipe(old) != kept.recipeType {
			return kept.refusal
		}
	}
	adminSection := func(sectionID string) (*sections.PageSection, error) {
		base, _, err := loadBaseSection(sectionID)
		return base, err
	}
	if err := collections.checkWrittenCollections(ctx, existing, writes, adminSection); err != nil {
		return err
	}
	refreshConfigsByKey := make(map[string]json.RawMessage, len(refreshCandidates))
	for _, candidate := range refreshCandidates {
		key := sections.CanonicalTrendingConfigKey(candidate.config)
		old, exists := existingByID[candidate.id]
		if exists {
			oldType := old.SectionType
			oldConfig := json.RawMessage(old.Config)
			if old.SectionID != "" {
				base, ok, err := loadBaseSection(old.SectionID)
				if err != nil {
					return err
				}
				if ok {
					oldType = string(base.SectionType)
					oldConfig = sections.EffectiveOverrideConfig(base, json.RawMessage(old.Config))
				}
			} else if old.IsUserAdded || old.SectionID == "" {
				if old.UserSectionType != "" {
					oldType = old.UserSectionType
				}
				if old.UserConfig != "" {
					oldConfig = json.RawMessage(old.UserConfig)
				}
			}
			if oldType == string(sections.SectionTrendingDiscover) && !old.Hidden && !old.Removed && sections.CanonicalTrendingConfigKey(oldConfig) == key {
				continue
			}
		}
		refreshConfigsByKey[key] = candidate.config
	}

	overrides := make([]userstore.SectionOverride, len(writes))
	for i, o := range writes {
		var configStr string
		if len(o.Config) > 0 {
			configStr = string(o.Config)
		}
		overrides[i] = userstore.SectionOverride{
			ID:              o.ID,
			ProfileID:       q.ProfileID,
			Scope:           q.Scope,
			LibraryID:       q.LibraryID,
			SectionID:       o.SectionID,
			Position:        o.Position,
			Hidden:          o.Hidden,
			Removed:         o.Removed,
			SectionType:     o.SectionType,
			Title:           o.Title,
			Featured:        o.Featured,
			ItemLimit:       o.ItemLimit,
			Config:          configStr,
			IsUserAdded:     o.IsUserAdded,
			UserSectionType: o.UserSectionType,
			UserConfig:      string(o.UserConfig),
			UserTitle:       o.UserTitle,
		}
	}

	if err := store.SaveSectionOverrides(ctx, q.ProfileID, q.Scope, q.LibraryID, listed, overrides); err != nil {
		switch {
		case errors.Is(err, userstore.ErrSectionOverrideIDInUse):
			return apiError(http.StatusBadRequest, "override_id_in_use", "a section override id belongs to a saved row this save keeps")
		case errors.Is(err, userstore.ErrSectionOverrideLimit):
			return apiError(http.StatusBadRequest, "override_limit", fmt.Sprintf("a page holds at most %d section overrides", userstore.MaxSectionOverridesPerPage))
		}
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to save overrides")
	}
	if h.TrendingRefresher != nil {
		for _, config := range refreshConfigsByKey {
			config := config
			go func() {
				refreshCtx, cancel := context.WithTimeout(queryattr.Detach(context.WithoutCancel(ctx)), 2*time.Minute)
				defer cancel()
				h.TrendingRefresher.RefreshConfig(refreshCtx, config)
			}()
		}
	}
	h.refreshSeasonalLists(ctx, seasonalConfigs...)
	return nil
}

// ResetProfileOverrides deletes the profile's override set for one page.
// v1 DELETE /profile/sections/reset and v2 resetProfileSectionOverrides both
// call it; a failure is an *APIError carrying the v1 status, code and message.
func (h *SectionHandler) ResetProfileOverrides(ctx context.Context, q SectionOverridesQuery) error {
	if err := h.requireOverrideLibrary(ctx, q.Scope, q.LibraryID); err != nil {
		return err
	}
	return h.resetProfileOverrides(ctx, q)
}

// resetProfileOverrides is ResetProfileOverrides after the library check.
func (h *SectionHandler) resetProfileOverrides(ctx context.Context, q SectionOverridesQuery) error {
	if h.StoreProvider == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "User store not available")
	}
	store, err := h.StoreProvider.ForUser(ctx, q.UserID)
	if err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := store.ResetSectionOverrides(ctx, q.ProfileID, q.Scope, q.LibraryID); err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to reset overrides")
	}
	return nil
}

// ResolveProfileSectionSettings merges the admin sections of one page with
// the profile's overrides, less the rows settingsRowsByAccess leaves out: the
// settings view a profile customizes from. v1 GET
// /profile/sections/settings and v2 getProfileSectionSettings both call it;
// a failure is an *APIError carrying the v1 status, code and message.
func (h *SectionHandler) ResolveProfileSectionSettings(ctx context.Context, userID int, profileID, scope string, libraryID *int, filter catalog.AccessFilter) ([]sections.ResolvedSection, error) {
	if scope == "library" {
		if libraryID == nil {
			return nil, apiError(http.StatusBadRequest, "bad_request", "Library ID is required")
		}
		if err := h.requireViewableLibrary(ctx, *libraryID); err != nil {
			return nil, err
		}
	}
	return h.resolveProfileSectionSettings(ctx, userID, profileID, scope, libraryID, filter)
}

// resolveProfileSectionSettings is ResolveProfileSectionSettings after the
// library check.
func (h *SectionHandler) resolveProfileSectionSettings(ctx context.Context, userID int, profileID, scope string, libraryID *int, filter catalog.AccessFilter) ([]sections.ResolvedSection, error) {
	adminSections, err := h.activeAdminSections(ctx, scope, libraryID)
	if err != nil {
		return nil, err
	}

	var overrides []sections.ProfileSectionOverride
	if h.StoreProvider != nil && profileID != "" {
		store, storeErr := h.StoreProvider.ForUser(ctx, userID)
		if storeErr == nil {
			libStr := ""
			if libraryID != nil {
				libStr = strconv.Itoa(*libraryID)
			}
			userOverrides, _ := store.ListSectionOverrides(ctx, profileID, scope, libStr)
			overrides = toSectionOverrides(userOverrides)
		}
	}

	adminSections = withoutUnreachableChoices(adminSections, overrides, filter)
	resolved := sections.ResolveForSettings(adminSections, overrides)
	return settingsRowsByAccess(resolved, adminSections, filter), nil
}

// settingsRowsByAccess is filterResolvedSectionsByAccess for the page a profile
// customizes. It also keeps a row that only the profile's own library choice
// puts out of its reach, so the profile can change that choice; such a row is
// not on the page, so it is never the hero. A row the administrator limited to
// libraries the viewer cannot open stays out, and its title with it.
func settingsRowsByAccess(resolved []sections.ResolvedSection, admin []*sections.PageSection, filter catalog.AccessFilter) []sections.ResolvedSection {
	visible := filterResolvedSectionsByAccess(slices.Clone(resolved), filter)
	if len(visible) == len(resolved) {
		return visible
	}
	reachable := make(map[string]bool, len(admin))
	for _, section := range allowedPageSections(admin, filter) {
		reachable[section.ID] = true
	}
	out := make([]sections.ResolvedSection, 0, len(resolved))
	for _, section := range resolved {
		switch {
		case len(visible) > 0 && visible[0].ID == section.ID:
			out = append(out, visible[0])
			visible = visible[1:]
		case section.IsCustom || reachable[section.ID]:
			section.Featured = false
			out = append(out, section)
		}
	}
	return out
}

// withoutUnreachableChoices is sections.WithoutUnreachableChoices for a viewer.
func withoutUnreachableChoices(admin []*sections.PageSection, overrides []sections.ProfileSectionOverride, filter catalog.AccessFilter) []*sections.PageSection {
	return sections.WithoutUnreachableChoices(admin, overrides, func(s *sections.PageSection) bool {
		return sectionAllowedByAccess(sections.ResolvedSection{Config: s.Config}, filter)
	})
}

func filterResolvedSectionsByAccess(resolved []sections.ResolvedSection, filter catalog.AccessFilter) []sections.ResolvedSection {
	if filter.AllowedLibraryIDs == nil && len(filter.DisabledLibraryIDs) == 0 {
		return resolved
	}

	out := resolved[:0]
	for _, section := range resolved {
		if sectionAllowedByAccess(section, filter) {
			out = append(out, section)
		}
	}
	// The hero may have been a row the viewer cannot see.
	sections.PickHero(out)
	return out
}

func sectionAllowedByAccess(section sections.ResolvedSection, filter catalog.AccessFilter) bool {
	configLibraryIDs := sections.ParseConfigFilters(section.Config).LibraryIDs()
	if len(configLibraryIDs) == 0 {
		return true
	}

	_, none := filter.LibraryScope(configLibraryIDs)
	return !none
}

// applyDiversityFilter removes items from sections whose recipe has
// AvoidDuplicates=true if the same content ID was already surfaced by an
// earlier section in the same render. Operates in-place — preserves order.
// Sections without an AvoidDuplicates recipe are seen-but-not-filtered:
// their items still mark content_ids as "seen" for downstream sections.
func applyDiversityFilter(withItems []sections.SectionWithItems) []sections.SectionWithItems {
	seen := map[string]struct{}{}
	for i := range withItems {
		sectionType := string(withItems[i].SectionType)
		rec, ok := recipes.Get(sectionType)
		avoid := ok && rec.Definition().AvoidDuplicates
		if avoid {
			kept := withItems[i].Items[:0]
			for _, item := range withItems[i].Items {
				if item == nil || item.ContentID == "" {
					kept = append(kept, item)
					continue
				}
				if _, dup := seen[item.ContentID]; dup {
					continue
				}
				kept = append(kept, item)
			}
			withItems[i].Items = kept
			withItems[i].TotalCount = len(kept)
		}
		for _, item := range withItems[i].Items {
			if item == nil || item.ContentID == "" {
				continue
			}
			seen[item.ContentID] = struct{}{}
		}
	}
	return withItems
}

// dropEmptySeasonalSections removes seasonal_themed sections that produced
// no items so the home page doesn't render an empty row off-season. The frozen
// v1 aggregate handlers use it; v2 drops every empty section instead.
func dropEmptySeasonalSections(withItems []sections.SectionWithItems) []sections.SectionWithItems {
	out := withItems[:0]
	for _, w := range withItems {
		if w.SectionType == sections.SectionSeasonalThemed && len(w.Items) == 0 {
			continue
		}
		out = append(out, w)
	}
	return out
}

// dropEmptySections removes every section that produced no items, so the v2
// aggregate Home and library reads never answer a row the viewer cannot fill:
// one whose titles all sit outside their access, an off-season seasonal row,
// or a row whose fetch failed. The per-section endpoints still answer an empty
// section when it is asked for by ID.
func dropEmptySections(withItems []sections.SectionWithItems) []sections.SectionWithItems {
	out := withItems[:0]
	for _, w := range withItems {
		if !w.HasCards() {
			continue
		}
		out = append(out, w)
	}
	return out
}

// --- Helper methods ---

type sectionItemImageKey struct {
	sectionID string
	contentID string
}

type sectionItemImageURLs struct {
	posterURL   string
	backdropURL string
	logoURL     string
	parents     episodeParentImageURLs
}

// episodeParentImageURLs are an episode card's signed season poster and
// backdrop and series poster and backdrop, each at the size of the card's own
// slot.
type episodeParentImageURLs struct {
	seriesPosterURL   string
	seriesBackdropURL string
	seasonPosterURL   string
	seasonBackdropURL string
}

// buildSections renders sections for a viewer described by its context,
// access filter and artwork size; it is what v1 and v2 share.
// includeAvailability is only true for native /api/v2 callers: Availability is
// json:"-" on the frozen v1 card shape.
func (h *SectionHandler) buildSections(ctx context.Context, withItems []sections.SectionWithItems, libraryID *int, viewerAccess catalog.AccessFilter, art imagesize.Request, includeAvailability bool) homeSectionsResponse {
	return h.buildSectionsWithUserStates(ctx, withItems, libraryID, viewerAccess, art, nil, includeAvailability, nil)
}

type sectionLookup int

const (
	sectionLookupOverlaySummaries sectionLookup = iota
	sectionLookupPlayTargets
	sectionLookupLocalization
	sectionLookupUserStates
	sectionLookupImageURLs
	sectionLookupEpisodeMeta
	sectionLookupMangaChapterMeta
	sectionLookupAvailability
	sectionLookupCount
)

var sectionLookupTimingKeys = [sectionLookupCount]string{
	sectionLookupOverlaySummaries: "overlay_summaries_ms",
	sectionLookupPlayTargets:      "play_targets_ms",
	sectionLookupLocalization:     "localization_ms",
	sectionLookupUserStates:       "user_states_ms",
	sectionLookupImageURLs:        "image_urls_ms",
	sectionLookupEpisodeMeta:      "episode_meta_ms",
	sectionLookupMangaChapterMeta: "manga_chapter_meta_ms",
	sectionLookupAvailability:     "availability_ms",
}

// sectionBuildTimings measures the parallel card lookups. Each duration has
// one writer and is read after the wait. Skipped lookups leave a zero duration.
type sectionBuildTimings [sectionLookupCount]time.Duration

func (t *sectionBuildTimings) appendLogAttrs(attrs []slog.Attr) []slog.Attr {
	for lookup, elapsed := range t {
		attrs = append(attrs, slog.Int64(sectionLookupTimingKeys[lookup], elapsed.Milliseconds()))
	}
	return attrs
}

// buildSectionsWithUserStates is buildSections reusing user states the caller
// already loaded for these items (the Home hide-watched filter does); nil
// loads them as buildSections does. A non-nil timings receives each lookup's
// duration.
func (h *SectionHandler) buildSectionsWithUserStates(ctx context.Context, withItems []sections.SectionWithItems, libraryID *int, viewerAccess catalog.AccessFilter, art imagesize.Request, knownUserStates map[string]*itemUserStateResponse, includeAvailability bool, timings *sectionBuildTimings) homeSectionsResponse {
	deduplicateSectionItems(ctx, withItems)
	contentIDs := uniqueSectionContentIDs(withItems)

	allItems := make([]*models.MediaItem, 0)
	for _, s := range withItems {
		allItems = append(allItems, s.Items...)
	}

	// These lookups read shared inputs and own separate results. Wait before
	// assembling cards so v1 and v2 both pay the slowest lookup, not their sum.
	overlaySummaries := make(map[string]*models.OverlaySummary)
	var playTargets map[string]string
	var userStates map[string]*itemUserStateResponse
	var imageURLs map[sectionItemImageKey]sectionItemImageURLs
	var episodeMeta map[string]sections.SectionItemMeta
	var mangaChapterMeta map[string]sections.SectionItemMeta

	var wg sync.WaitGroup

	goSectionLookup(ctx, &wg, sectionLookupOverlaySummaries, timings, func() {
		if len(contentIDs) == 0 || h.fetcher == nil {
			return
		}
		summaries, err := h.fetcher.ListOverlaySummaries(ctx, contentIDs, viewerAccess)
		if err != nil {
			slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "loading overlay summaries", "component", "api", "error", err)
			return
		}
		overlaySummaries = summaries
	})

	goSectionLookup(ctx, &wg, sectionLookupPlayTargets, timings, func() { playTargets = h.resolveSectionPlayableTargets(ctx, allItems, libraryID, viewerAccess) })

	if knownUserStates != nil {
		userStates = knownUserStates
	} else {
		goSectionLookup(ctx, &wg, sectionLookupUserStates, timings, func() { userStates = h.listSectionItemUserStates(ctx, allItems) })
	}
	// localizedItems lines up with allItems: a content ID can sit in several
	// rows with different artwork, so each row keeps its own clone.
	var localizedItems []*models.MediaItem
	var pendingTranslations map[string]string
	localizationAccess := sectionLocalizationAccess(viewerAccess, libraryID)
	goSectionLookup(ctx, &wg, sectionLookupLocalization, timings, func() {
		localizedItems, pendingTranslations = h.localizeSectionItems(ctx, allItems, localizationAccess)
	})
	goSectionLookup(ctx, &wg, sectionLookupImageURLs, timings, func() { imageURLs = h.resolveSectionItemImageURLs(ctx, withItems, art) })
	goSectionLookup(ctx, &wg, sectionLookupEpisodeMeta, timings, func() { episodeMeta = h.listSectionEpisodeItemMeta(ctx, withItems, viewerAccess) })
	goSectionLookup(ctx, &wg, sectionLookupMangaChapterMeta, timings, func() { mangaChapterMeta = h.listSectionMangaChapterItemMeta(ctx, allItems) })
	availability := h.startSectionAvailability(ctx, &wg, timings, includeAvailability, viewerAccess, allItems)

	wg.Wait()
	h.resolveFallbackParentArtwork(ctx, withItems, episodeMeta, art, imageURLs)

	resp := homeSectionsResponse{
		Sections: make([]resolvedSectionResponse, 0, len(withItems)),
	}
	position := 0
	for _, s := range withItems {
		items := make([]sectionItemResponse, 0, len(s.Items))
		for _, item := range s.Items {
			card := item
			if position < len(localizedItems) && localizedItems[position] != nil {
				card = localizedItems[position]
			}
			position++
			meta := sectionCardMeta(s, item.ContentID, episodeMeta, mangaChapterMeta)
			imageKey := sectionItemImageKey{sectionID: s.ID, contentID: item.ContentID}
			response := h.toSectionItemResponse(s.SectionType, card, meta, overlaySummaries[item.ContentID], userStates[item.ContentID], imageURLs[imageKey], playTargets[playableTargetKeyForItem(item)])
			response.PendingTranslationLanguage = pendingTranslations[item.ContentID]
			items = append(items, response)
		}
		resp.Sections = append(resp.Sections, resolvedSectionResponse{
			ID:          s.ID,
			SectionType: string(s.SectionType),
			Title:       s.Title,
			Featured:    s.Featured,
			ItemLimit:   s.ItemLimit,
			TotalCount:  s.TotalCount,
			IsCustom:    s.IsCustom,
			Customized:  s.Customized,
			Items:       items,
			Collections: s.Collections,
			TitleKey:    s.TitleKey,
			TitleArgs:   s.TitleArgs,
			LibraryID:   s.SingleLibraryID(viewerAccess),
		})
	}
	availability.attach(ctx, resp.Sections)
	return resp
}

// uniqueSectionContentIDs lists each content ID on the rows once, in row order.
func uniqueSectionContentIDs(withItems []sections.SectionWithItems) []string {
	contentIDs := make([]string, 0)
	seen := make(map[string]struct{})
	for _, section := range withItems {
		for _, item := range section.Items {
			if item == nil || item.ContentID == "" {
				continue
			}
			if _, ok := seen[item.ContentID]; ok {
				continue
			}
			seen[item.ContentID] = struct{}{}
			contentIDs = append(contentIDs, item.ContentID)
		}
	}
	return contentIDs
}

// goSectionLookup runs one of buildSectionsWithUserStates' card lookups on
// wg. The lookups run on their own goroutines, out of reach of the request's
// panic recovery, so a panic is logged and leaves the lookup's result empty,
// as its errors do. When requested, the duration covers the lookup itself.
func goSectionLookup(ctx context.Context, wg *sync.WaitGroup, lookup sectionLookup, timings *sectionBuildTimings, run func()) {
	wg.Go(func() {
		var start time.Time
		if timings != nil {
			start = time.Now()
		}
		defer func() {
			if timings != nil {
				timings[lookup] = time.Since(start)
			}
			if rec := recover(); rec != nil {
				name := strings.TrimSuffix(sectionLookupTimingKeys[lookup], "_ms")
				slog.ErrorContext(ctx, "section card lookup panicked", "component", "api", "lookup", name,
					"panic", logredact.SanitizeText(fmt.Sprint(rec)), "stack", string(debug.Stack()))
			}
		}()
		run()
	})
}

// resolveSectionPlayableTargets resolves the play target of every section
// card, or nil when there is no resolver or resolution fails.
func (h *SectionHandler) resolveSectionPlayableTargets(ctx context.Context, allItems []*models.MediaItem, libraryID *int, viewerAccess catalog.AccessFilter) map[string]string {
	if h.playableTargets == nil {
		return nil
	}
	inputs := make([]catalog.PlayableTargetInput, 0, len(allItems))
	for _, item := range allItems {
		if item == nil || item.ContentID == "" {
			continue
		}
		// Section items can come from the process-global resolved-list
		// cache, so their hint is profile-independent: the resolver
		// validates it instead of the response emitting it directly.
		inputs = append(inputs, playableTargetInputForItem(item))
	}
	var libraryIDs []int
	if libraryID != nil && *libraryID > 0 {
		libraryIDs = []int{*libraryID}
	}
	resolvedTargets, err := h.playableTargets.ResolvePlayableTargets(ctx, catalog.PlayableTargetQuery{
		UserID:        apimw.GetUserID(ctx),
		ProfileID:     apimw.GetProfileID(ctx),
		LibraryIDs:    libraryIDs,
		Access:        viewerAccess,
		Items:         inputs,
		ProgressStore: h.sectionProgressStore(ctx),
	})
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "resolving section playable targets", "component", "api", "error", err)
		return nil
	}
	return resolvedTargets
}

// sectionCardMeta is a section card's item meta: the section's own, else the
// episode meta, with a manga chapter's series linkage laid on top.
func sectionCardMeta(section sections.SectionWithItems, contentID string, episodeMeta, mangaChapterMeta map[string]sections.SectionItemMeta) *sections.SectionItemMeta {
	var meta *sections.SectionItemMeta
	if section.ItemMeta != nil {
		if value, ok := section.ItemMeta[contentID]; ok {
			meta = &value
		}
	}
	if meta == nil {
		if value, ok := episodeMeta[contentID]; ok {
			meta = &value
		}
	}
	// Manga chapters carry their series linkage on top of whatever meta (e.g.
	// reading progress) the section already resolved, so continue-reading
	// cards can head to the series.
	if value, ok := mangaChapterMeta[contentID]; ok {
		if meta == nil {
			empty := sections.SectionItemMeta{}
			meta = &empty
		}
		meta.SeriesID = value.SeriesID
		meta.SeriesTitle = value.SeriesTitle
	}
	return meta
}

// deduplicateSectionItems enforces the wire-level invariant that a non-empty
// content ID appears at most once within one section. Invalid cards are dropped
// because downstream enrichment and keyed client layouts require a usable
// content ID. The first occurrence wins so query ordering and per-card fields
// such as PlayContentID stay intact. Each section has its own seen set because
// overlap between different rows is controlled separately by
// applyDiversityFilter.
func deduplicateSectionItems(ctx context.Context, withItems []sections.SectionWithItems) {
	for i := range withItems {
		if len(withItems[i].Items) == 0 {
			continue
		}

		originalCount := len(withItems[i].Items)
		seen := make(map[string]struct{}, len(withItems[i].Items))
		kept := withItems[i].Items[:0]
		duplicateCount := 0
		invalidCount := 0
		for _, item := range withItems[i].Items {
			if item == nil || item.ContentID == "" {
				invalidCount++
				continue
			}
			if _, duplicate := seen[item.ContentID]; duplicate {
				duplicateCount++
				continue
			}
			seen[item.ContentID] = struct{}{}
			kept = append(kept, item)
		}
		if duplicateCount == 0 && invalidCount == 0 {
			continue
		}

		withItems[i].Items = kept
		// A total no larger than the rendered slice is a rendered-count total
		// and can be repaired exactly. A larger total describes the full source,
		// which this limited slice cannot safely recompute; its producer owns the
		// unique full-count invariant.
		if withItems[i].TotalCount <= originalCount {
			withItems[i].TotalCount = len(kept)
		}
		slog.WarnContext(ctx, "removed invalid or duplicate section items",
			"component", "api",
			"section_id", withItems[i].ID,
			"type", withItems[i].SectionType,
			"duplicate_count", duplicateCount,
			"invalid_count", invalidCount,
		)
	}
}

// sectionProgressStore resolves the acting profile's store so play-target
// resolution can rank series and season candidates by watch progress. A missing
// provider, an anonymous request, or a lookup failure yields nil, which the
// resolver tolerates by falling back to the first available episode.
func (h *SectionHandler) sectionProgressStore(ctx context.Context) userstore.UserStore {
	if h == nil || h.StoreProvider == nil {
		return nil
	}
	userID := apimw.GetUserID(ctx)
	if userID == 0 || apimw.GetProfileID(ctx) == "" {
		return nil
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil || store == nil {
		return nil
	}
	return store
}

// listSectionMangaChapterItemMeta resolves series linkage for every manga
// chapter (type='ebook' linked via manga_chapters) among the section items.
// Non-chapter ebooks simply get no entry.
func (h *SectionHandler) listSectionMangaChapterItemMeta(ctx context.Context, items []*models.MediaItem) map[string]sections.SectionItemMeta {
	if h == nil || h.fetcher == nil {
		return map[string]sections.SectionItemMeta{}
	}
	ids := make([]string, 0)
	seen := make(map[string]struct{})
	for _, item := range items {
		if item == nil || item.Type != "ebook" || strings.TrimSpace(item.ContentID) == "" {
			continue
		}
		if _, ok := seen[item.ContentID]; ok {
			continue
		}
		seen[item.ContentID] = struct{}{}
		ids = append(ids, item.ContentID)
	}
	meta, err := h.fetcher.FetchMangaChapterSeriesMeta(ctx, ids)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "loading section manga chapter metadata", "component", "api", "error", err)
		return map[string]sections.SectionItemMeta{}
	}
	return meta
}

func (h *SectionHandler) listSectionEpisodeItemMeta(ctx context.Context, withItems []sections.SectionWithItems, filter catalog.AccessFilter) map[string]sections.SectionItemMeta {
	if h == nil || h.episodeFetcher == nil {
		return map[string]sections.SectionItemMeta{}
	}

	ids := make([]string, 0)
	seen := make(map[string]struct{})
	for _, section := range withItems {
		for _, item := range section.Items {
			if item == nil || item.Type != "episode" || strings.TrimSpace(item.ContentID) == "" {
				continue
			}
			if section.ItemMeta != nil {
				if _, ok := section.ItemMeta[item.ContentID]; ok {
					continue
				}
			}
			if _, ok := seen[item.ContentID]; ok {
				continue
			}
			seen[item.ContentID] = struct{}{}
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return map[string]sections.SectionItemMeta{}
	}

	_, meta, err := h.episodeFetcher.FetchEpisodesByContentIDs(ctx, ids, filter)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "loading section episode metadata", "component", "api", "error", err)
		return map[string]sections.SectionItemMeta{}
	}
	return meta
}

func (h *SectionHandler) resolveSectionItemImageURLs(ctx context.Context, withItems []sections.SectionWithItems, art imagesize.Request) map[sectionItemImageKey]sectionItemImageURLs {
	if h.DetailSvc == nil {
		return map[sectionItemImageKey]sectionItemImageURLs{}
	}
	cards := make([]featuredArtworkCard[sectionItemImageKey], 0)
	for _, section := range withItems {
		for _, item := range section.Items {
			if item == nil {
				continue
			}
			cards = append(cards, featuredArtworkCard[sectionItemImageKey]{
				key:         sectionItemImageKey{sectionID: section.ID, contentID: item.ContentID},
				item:        item,
				sectionType: section.SectionType,
			})
		}
	}
	return resolveFeaturedArtwork(ctx, h.DetailSvc, cards, art)
}

// resolveFallbackParentArtwork signs the parent artwork of episode cards from
// queries that don't load it (custom filters, collections), which
// listSectionEpisodeItemMeta found alongside their other episode metadata. It
// runs after that lookup, so these cards pay one more signing batch; episode
// rows that load their own parent artwork add nothing.
func (h *SectionHandler) resolveFallbackParentArtwork(ctx context.Context, withItems []sections.SectionWithItems, episodeMeta map[string]sections.SectionItemMeta, art imagesize.Request, imageURLs map[sectionItemImageKey]sectionItemImageURLs) {
	if h.DetailSvc == nil || imageURLs == nil || len(episodeMeta) == 0 {
		return
	}
	cards := make([]featuredArtworkCard[sectionItemImageKey], 0)
	for _, section := range withItems {
		for _, item := range section.Items {
			if item == nil || item.Type != "episode" || item.ParentArtwork != nil {
				continue
			}
			meta := sectionCardMeta(section, item.ContentID, episodeMeta, nil)
			if meta == nil || meta.ParentArtwork == nil {
				continue
			}
			cards = append(cards, featuredArtworkCard[sectionItemImageKey]{
				key:         sectionItemImageKey{sectionID: section.ID, contentID: item.ContentID},
				item:        &models.MediaItem{ContentID: item.ContentID, Type: item.Type, ParentArtwork: meta.ParentArtwork},
				sectionType: section.SectionType,
			})
		}
	}
	if len(cards) == 0 {
		return
	}
	for key, urls := range resolveFeaturedArtwork(ctx, h.DetailSvc, cards, art) {
		card := imageURLs[key]
		card.parents = urls.parents
		imageURLs[key] = card
	}
}

// featuredArtworkCard is one card on a featured surface whose artwork is
// resolved in a batch, keyed however the surface looks it up.
type featuredArtworkCard[K comparable] struct {
	key         K
	item        *models.MediaItem
	sectionType sections.SectionType
}

// resolveFeaturedArtwork resolves every card's poster, backdrop and logo
// together, each slot at the request's size or target width for it: cached
// keys in one batch and plugin-hosted art once per slot hint (see
// catalog.ArtworkBatch). Home and library sections and recommendations share
// it so a title's card artwork is the same file on every featured surface.
func resolveFeaturedArtwork[K comparable](ctx context.Context, svc catalog.ArtworkPresigner, cards []featuredArtworkCard[K], art imagesize.Request) map[K]sectionItemImageURLs {
	posterHint := requestVariantHint("featured", art.For(imagesize.SlotPoster))
	backdropHint := requestVariantHint("featured", art.For(imagesize.SlotBackdrop))
	logoHint := requestVariantHint("featured", art.For(imagesize.SlotLogo))
	var batch catalog.ArtworkBatch
	pending := make([]featuredArtworkPaths, len(cards))
	for i, card := range cards {
		pending[i] = featuredItemArtworkPaths(card.item, card.sectionType, art)
		batch.Add(pending[i].posterPath, posterHint)
		batch.Add(pending[i].backdropPath, backdropHint)
		batch.Add(pending[i].logoPath, logoHint)
		batch.Add(pending[i].seriesPosterPath, posterHint)
		batch.Add(pending[i].seriesBackdropPath, backdropHint)
		batch.Add(pending[i].seasonPosterPath, posterHint)
		batch.Add(pending[i].seasonBackdropPath, backdropHint)
	}
	resolved := batch.Resolve(ctx, svc, requestVariantHint("featured", art.Size))
	result := make(map[K]sectionItemImageURLs, len(cards))
	for i, card := range cards {
		result[card.key] = sectionItemImageURLs{
			posterURL:   resolved.Get(pending[i].posterPath, posterHint).URL,
			backdropURL: resolved.Get(pending[i].backdropPath, backdropHint).URL,
			logoURL:     resolved.Get(pending[i].logoPath, logoHint).URL,
			parents: episodeParentImageURLs{
				seriesPosterURL:   resolved.Get(pending[i].seriesPosterPath, posterHint).URL,
				seriesBackdropURL: resolved.Get(pending[i].seriesBackdropPath, backdropHint).URL,
				seasonPosterURL:   resolved.Get(pending[i].seasonPosterPath, posterHint).URL,
				seasonBackdropURL: resolved.Get(pending[i].seasonBackdropPath, backdropHint).URL,
			},
		}
	}
	return result
}

// sectionItemFromMediaItem maps an item's own catalog fields onto a card.
// Home and library sections, recommendations and Watch Tonight all start from
// it, so their cards carry the same catalog fields and poster badges. It copies
// the item as given: only Home and library rows localize their items first.
// Callers add the per-request parts: artwork URLs, overlay summary, user state
// and row metadata. The frozen v1 recommendation and Watch Tonight routes drop
// the badge fields again (v1RecommendationCard).
func sectionItemFromMediaItem(item *models.MediaItem) sectionItemResponse {
	resp := sectionItemResponse{
		ContentID:              item.ContentID,
		Type:                   item.Type,
		Title:                  item.Title,
		Year:                   item.Year,
		Runtime:                item.Runtime,
		Genres:                 item.Genres,
		Studios:                item.Studios,
		Networks:               item.Networks,
		ContentRating:          item.ContentRating,
		AdvisoryAge:            item.AdvisoryAge,
		AdvisorySource:         item.AdvisorySource,
		Status:                 item.Status,
		ShowStatus:             item.ShowStatus,
		EpisodeLabels:          item.EpisodeLabels,
		RatingIMDB:             item.RatingIMDB,
		RatingTMDB:             item.RatingTMDB,
		RatingRTCritic:         item.RatingRTCritic,
		RatingRTAudience:       item.RatingRTAudience,
		OriginalLanguage:       item.OriginalLanguage,
		Overview:               item.Overview,
		ReleaseDate:            item.ReleaseDate,
		LastAirDate:            item.LastAirDate,
		PosterThumbhash:        item.PosterThumbhash,
		BackdropThumbhash:      item.BackdropThumbhash,
		PosterIsEpisodeStill:   item.PosterIsEpisodeStill,
		BackdropIsEpisodeStill: item.BackdropIsEpisodeStill,

		MachineTranslatedFields: item.MachineTranslatedFields,
	}
	if resp.Genres == nil {
		resp.Genres = []string{}
	}
	if item.Type == itemTypeEpisode && item.EpisodeLabels != "" && item.ReleaseDate != nil {
		// An episode catalog row's release date is its air date. Rows from
		// the episode-target query carry it in their meta instead
		// (applyEpisodeCardMeta).
		resp.AirDate = *item.ReleaseDate
	}
	return resp
}

func (h *SectionHandler) toSectionItemResponse(sectionType sections.SectionType, item *models.MediaItem, meta *sections.SectionItemMeta, overlaySummary *models.OverlaySummary, userState *itemUserStateResponse, imageURLs sectionItemImageURLs, resolvedPlayContentID string) sectionItemResponse {
	resp := sectionItemFromMediaItem(item)
	// The resolver validated the item's own hint against this profile, so
	// its answer replaces the unvalidated one carried by the item.
	resp.PlayContentID = resolvedPlayContentID
	resp.OverlaySummary = overlaySummary
	resp.UserState = userState
	if meta != nil {
		if item.Type == "episode" && item.PosterIsEpisodeStill == nil && meta.EpisodeStillPath != nil {
			// Items from queries that don't mark provenance compare their
			// artwork with the episode's still. The episode query marks it on
			// the item, so a cached item keeps the provenance of its own paths.
			resp.PosterIsEpisodeStill = new(*meta.EpisodeStillPath != "" && item.PosterPath == *meta.EpisodeStillPath)
			resp.BackdropIsEpisodeStill = new(*meta.EpisodeStillPath != "" && item.BackdropPath == *meta.EpisodeStillPath)
		}
		if meta.SeriesID != nil {
			resp.SeriesID = *meta.SeriesID
		}
		resp.SeriesTitle = meta.SeriesTitle
		resp.SeasonNumber = meta.SeasonNumber
		resp.EpisodeNumber = meta.EpisodeNumber
		resp.Badges = meta.Badges
		resp.PositionSeconds = meta.PositionSeconds
		resp.DurationSeconds = meta.DurationSeconds
		resp.ProgressUpdatedAt = meta.ProgressUpdatedAt
		resp.ItemSource = meta.ItemSource
		resp.applyEpisodeCardMeta(meta)
	}

	resp.PosterURL = imageURLs.posterURL
	resp.BackdropURL = imageURLs.backdropURL
	resp.LogoURL = imageURLs.logoURL
	parent := item.ParentArtwork
	if parent == nil && item.Type == "episode" && meta != nil {
		parent = meta.ParentArtwork
	}
	resp.ParentArtwork = episodeParentArtworkView(parent, imageURLs.parents)

	return resp
}

// EpisodeParentArtworkView is an episode card's signed season and series
// artwork. Zero on every other card.
type EpisodeParentArtworkView struct {
	SeriesPosterURL         string
	SeriesPosterThumbhash   string
	SeriesBackdropURL       string
	SeriesBackdropThumbhash string
	SeasonPosterURL         string
	SeasonPosterThumbhash   string
	SeasonBackdropURL       string
	SeasonBackdropThumbhash string
}

// episodeParentArtworkView pairs an episode's parent artwork with its signed
// URLs. The thumbhashes come from the same row as the paths, so a cached card
// never pairs one image's URL with another's placeholder.
func episodeParentArtworkView(p *models.EpisodeParentArtwork, urls episodeParentImageURLs) EpisodeParentArtworkView {
	if p == nil {
		return EpisodeParentArtworkView{}
	}
	return EpisodeParentArtworkView{
		SeriesPosterURL: urls.seriesPosterURL, SeriesPosterThumbhash: p.SeriesPosterThumbhash,
		SeriesBackdropURL: urls.seriesBackdropURL, SeriesBackdropThumbhash: p.SeriesBackdropThumbhash,
		SeasonPosterURL: urls.seasonPosterURL, SeasonPosterThumbhash: p.SeasonPosterThumbhash,
		SeasonBackdropURL: urls.seasonBackdropURL, SeasonBackdropThumbhash: p.SeasonBackdropThumbhash,
	}
}

// sectionLocalizationAccess scopes a library's rows to that library, so its
// cards localize like a detail page opened there: a profile without a
// metadata language falls back to the library's. Home rows stay unscoped.
func sectionLocalizationAccess(viewerAccess catalog.AccessFilter, libraryID *int) catalog.AccessFilter {
	if libraryID != nil && *libraryID > 0 {
		id := *libraryID
		viewerAccess.PresentationLibraryID = &id
	}
	return viewerAccess
}

// localizeSectionItems localizes the section cards for the viewer in one
// batch and returns the clones in input order. Section items are shared across
// profiles (the resolved-list cache is process-global), so localized clones
// are kept per request and never written back. A failure keeps the base text:
// localization must not fail Home.
func (h *SectionHandler) localizeSectionItems(ctx context.Context, items []*models.MediaItem, viewerAccess catalog.AccessFilter) ([]*models.MediaItem, map[string]string) {
	if h == nil || h.DetailSvc == nil || len(items) == 0 {
		return nil, nil
	}
	localized, pending, err := h.DetailSvc.LocalizeSectionItems(ctx, items, withProfileMetadataLanguage(ctx, viewerAccess))
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "localizing section items", "component", "api", "error", err)
		return nil, nil
	}
	return localized, pending
}

// sizedSectionBackdropPath applies the request's image size to a section
// backdrop. An explicit size wins over the per-section default, including the
// Continue Watching / Next Up special case below: a client that asked for one
// size gets that size in every row.
func sizedSectionBackdropPath(sectionType sections.SectionType, path string, size imagesize.Size) string {
	return sizedImagePath(path, artworkkey.ImageBackdrop, size, sectionBackdropPath(sectionType, path))
}

// featuredArtworkPaths are an item card's poster, backdrop and logo keys on a
// featured surface: home and library sections and recommendations.
type featuredArtworkPaths struct {
	posterPath   string
	backdropPath string
	logoPath     string
	// An episode's parent artwork, sized like the poster and backdrop slots.
	seriesPosterPath   string
	seriesBackdropPath string
	seasonPosterPath   string
	seasonBackdropPath string
}

// featuredItemArtworkPaths sizes an item card's artwork for a featured surface,
// each slot at the request's size or target width for it. sectionType picks the
// unsized backdrop default; recommendations pass none.
func featuredItemArtworkPaths(item *models.MediaItem, sectionType sections.SectionType, art imagesize.Request) featuredArtworkPaths {
	paths := featuredArtworkPaths{
		posterPath:   sizedPosterPath(item.PosterPath, art.For(imagesize.SlotPoster)),
		backdropPath: sizedSectionBackdropPath(sectionType, item.BackdropPath, art.For(imagesize.SlotBackdrop)),
		logoPath:     sizedFeaturedLogoPath(item.LogoPath, art.For(imagesize.SlotLogo)),
	}
	if p := item.ParentArtwork; p != nil {
		paths.seriesPosterPath = sizedPosterPath(p.SeriesPosterPath, art.For(imagesize.SlotPoster))
		paths.seriesBackdropPath = sizedSectionBackdropPath(sectionType, p.SeriesBackdropPath, art.For(imagesize.SlotBackdrop))
		paths.seasonPosterPath = sizedPosterPath(p.SeasonPosterPath, art.For(imagesize.SlotPoster))
		paths.seasonBackdropPath = sizedSectionBackdropPath(sectionType, p.SeasonBackdropPath, art.For(imagesize.SlotBackdrop))
	}
	return paths
}

// sectionBackdropPath keeps featured-style backdrops for most sections, but
// uses the cached w1280 backdrop for Continue Watching / Next Up rows.
func sectionBackdropPath(sectionType sections.SectionType, path string) string {
	if sectionType == sections.SectionContinueWatching || sectionType == sections.SectionNextUp {
		return catalog.BackdropVariantPath(path, "w1280")
	}
	return featuredBackdropPath(path)
}

func (h *SectionHandler) listSectionItemUserStates(ctx context.Context, items []*models.MediaItem) map[string]*itemUserStateResponse {
	return h.listSectionItemUserStatesFor(ctx, apimw.GetUserID(ctx), apimw.GetProfileID(ctx), items)
}

// listSectionItemUserStatesFor is listSectionItemUserStates for the profile
// profileID of account userID rather than the request's.
func (h *SectionHandler) listSectionItemUserStatesFor(ctx context.Context, userID int, profileID string, items []*models.MediaItem) map[string]*itemUserStateResponse {
	if h.StoreProvider == nil {
		return map[string]*itemUserStateResponse{}
	}
	if userID == 0 || profileID == "" {
		return map[string]*itemUserStateResponse{}
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil || store == nil {
		return map[string]*itemUserStateResponse{}
	}
	states, err := resolveItemUserStatesWithOptions(ctx, store, profileID, h.EpisodeRepo, items, itemUserStateOptions{
		UserID:             userID,
		EbookProgressStore: h.EbookProgress,
	})
	if err != nil {
		return map[string]*itemUserStateResponse{}
	}
	return states
}

// maybeInjectNextUp injects a SectionNextUp entry after SectionContinueWatching
// if the profile's ui.next_up_mode setting resolves to "separate". config, when
// set, answers the config the row takes.
func (h *SectionHandler) maybeInjectNextUp(ctx context.Context, resolved []sections.ResolvedSection, userID int, config func() json.RawMessage) []sections.ResolvedSection {
	if h.StoreProvider == nil || userID <= 0 {
		return resolved
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		return resolved
	}
	if sections.NextUpMode(ctx, store, h.sectionAdminDefaults(), apimw.GetProfileID(ctx)) == sections.NextUpModeSeparate {
		var rowConfig json.RawMessage
		if config != nil {
			rowConfig = config()
		}
		return injectNextUpSection(resolved, rowConfig)
	}
	return resolved
}

// nextUpSectionID is the id of the injected Next Up row.
const nextUpSectionID = "system-next-up"

// injectNextUpSection inserts a synthetic SectionNextUp entry after the
// contiguous continue rows that start with the video Continue Watching row.
// The row has no override of its own, so it shows as many items as that
// Continue Watching row.
func injectNextUpSection(resolved []sections.ResolvedSection, config json.RawMessage) []sections.ResolvedSection {
	nextUp := sections.ResolvedSection{
		ID:          nextUpSectionID,
		SectionType: sections.SectionNextUp,
		Title:       "Next Up",
		TitleKey:    sections.TitleKeyNextUp,
		ItemLimit:   20,
		Config:      config,
	}

	for i, s := range resolved {
		if s.SectionType == sections.SectionContinueWatching && sections.ContinueTypeFromConfig(s.Config) == sections.ContinueTypeWatching {
			if s.ItemLimit > 0 {
				nextUp.ItemLimit = s.ItemLimit
			}
			insertAt := i + 1
			for insertAt < len(resolved) && resolved[insertAt].SectionType == sections.SectionContinueWatching {
				insertAt++
			}
			result := make([]sections.ResolvedSection, 0, len(resolved)+1)
			result = append(result, resolved[:insertAt]...)
			result = append(result, nextUp)
			result = append(result, resolved[insertAt:]...)
			return result
		}
	}

	for i, s := range resolved {
		if s.SectionType == sections.SectionContinueWatching {
			result := make([]sections.ResolvedSection, 0, len(resolved)+1)
			result = append(result, resolved[:i+1]...)
			result = append(result, nextUp)
			result = append(result, resolved[i+1:]...)
			return result
		}
	}

	// If no resume row is found, prepend.
	return append([]sections.ResolvedSection{nextUp}, resolved...)
}

func toSectionOverrides(storeOverrides []userstore.SectionOverride) []sections.ProfileSectionOverride {
	result := make([]sections.ProfileSectionOverride, len(storeOverrides))
	for i, o := range storeOverrides {
		var cfg json.RawMessage
		if o.Config != "" {
			cfg = json.RawMessage(o.Config)
		}
		var userCfg json.RawMessage
		if o.UserConfig != "" {
			userCfg = json.RawMessage(o.UserConfig)
		}
		result[i] = sections.ProfileSectionOverride{
			ID:          o.ID,
			ProfileID:   o.ProfileID,
			Scope:       o.Scope,
			LibraryID:   o.LibraryID,
			SectionID:   o.SectionID,
			Position:    o.Position,
			Hidden:      o.Hidden,
			Removed:     o.Removed,
			SectionType: sections.SectionType(o.SectionType),
			Title:       o.Title,
			Featured:    o.Featured,
			ItemLimit:   o.ItemLimit,
			Config:      cfg,
			CreatedAt:   o.CreatedAt,
			UpdatedAt:   o.UpdatedAt,
			// User-added recipe fields. Without these the resolver sees
			// SectionType="" / IsUserAdded=false on every load and silently
			// drops profile-built sections.
			IsUserAdded:     o.IsUserAdded,
			UserSectionType: sections.SectionType(o.UserSectionType),
			UserConfig:      userCfg,
			UserTitle:       o.UserTitle,
		}
	}
	return result
}

// Only the shared PostgreSQL provider stores every account's overrides in the
// same transaction domain as page_sections. SQLite and mixed providers cannot
// participate in the atomic all-profile reset.
func (h *SectionHandler) canResetAllSectionProfileOverrides() bool {
	return h.repo.CanResetAllProfileOverrides(h.StoreProvider)
}

func jsonConfigEqual(left, right json.RawMessage) bool {
	var leftValue, rightValue any
	if json.Unmarshal(left, &leftValue) == nil && json.Unmarshal(right, &rightValue) == nil {
		return reflect.DeepEqual(leftValue, rightValue)
	}
	return bytes.Equal(bytes.TrimSpace(left), bytes.TrimSpace(right))
}
