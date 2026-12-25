package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oklog/ulid/v2"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/librarymonitor"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/rootcheck"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// LibraryHandler handles HTTP endpoints for library (media folder) management
// and scan triggering.
type LibraryHandler struct {
	folderRepo            *catalog.FolderRepository
	ingester              libraryIngester
	userRepo              *auth.UserRepository
	AccessGroups          access.GroupPolicyProvider // optional; resolves inherited library access when no scope is in context
	pool                  *pgxpool.Pool
	refresher             AdminMetadataRefresher
	chainCacheInvalidator interface{ InvalidateChainCache() }
	JobRepo               AdminJobCreator
	ChainRepo             *metadata.ChainRepository
	PluginInstallations   pluginInstallationLister
	SkippedRootRepo       *metadata.SkippedRootRepository
	StaleIDRepo           *metadata.StaleMediaIDRepository
	MovieMatchQueueRepo   libraryMovieMatchQueue
	SeriesMatchQueueRepo  librarySeriesMatchQueue
	RawMatchBacklogRepo   libraryRawMatchBacklog
	TVSeriesRootQueue     bool
	ScannedGroupRepo      *scanner.ScannedGroupRepository
	GroupOverrideRepo     *scanner.MediaGroupOverrideRepository
	ObservedLocationRepo  *scanner.ObservedLocationRepository
	SectionRepo           *sections.Repository
	StoreProvider         userstore.UserStoreProvider
	ArtworkStore          blobstore.Store
	ArtworkResolver       artworkurl.Resolver
	appCtx                context.Context
	EventBus              cache.EventBus
	EventsHub             *evt.Hub
	// ArtworkReservations reserves a poster upload's key with the artwork
	// collector before the object is written. NewLibraryHandler sets it when
	// it has a pool; an upload refuses to write while it is nil.
	ArtworkReservations collectionArtworkReserver
	// RealtimeHub, when set, publishes catalog.library.changed when a
	// library is turned on or off.
	RealtimeHub  *notifications.Hub
	ScanRegistry *evt.ScanRegistry
	ScanQueue    libraryScanQueuer
	// RealtimeMonitor, when set, reconciles real-time library monitoring
	// right after a library create, update or delete handled on this node.
	RealtimeMonitor libraryMonitorPoker
	// BookWorks, when set, lets the books that lost or regained an edition
	// choose their text and cover again after a library's formats changed.
	// *bookworks.Service implements it.
	BookWorks interface {
		RefreshPending(ctx context.Context) error
	}
	// Trickplay, when set, queues or removes seek previews right after a
	// library's trickplay setting changes on this node.
	Trickplay libraryTrickplayReconciler
	// BoxSets, when set, looks up the TMDB collections of a library's
	// movies right after box sets are turned on for it.
	BoxSets libraryBoxSetSyncer
	// seedPlacement resolves a provider's default chain placement; nil uses
	// metadata.LookupSeedPlacementChecked. Tests replace it.
	seedPlacement seedPlacementLookup
}

// libraryBoxSetSyncer starts the box set sync task.
type libraryBoxSetSyncer interface {
	SyncBoxSetsSoon()
}

func (h *LibraryHandler) syncBoxSets() {
	if h.BoxSets != nil {
		h.BoxSets.SyncBoxSetsSoon()
	}
}

// libraryTrickplayReconciler is the slice of *trickplay.Service the library
// mutations use.
type libraryTrickplayReconciler interface {
	ReconcileSoon()
}

func (h *LibraryHandler) reconcileTrickplay() {
	if h.Trickplay != nil {
		h.Trickplay.ReconcileSoon()
	}
}

// libraryMonitorPoker is the slice of *librarymonitor.Monitor the library
// mutations use.
type libraryMonitorPoker interface {
	Poke()
}

// pokeRealtimeMonitor asks the monitor, if any, to reconcile now.
func (h *LibraryHandler) pokeRealtimeMonitor() {
	if h.RealtimeMonitor != nil {
		h.RealtimeMonitor.Poke()
	}
}

// pluginInstallationLister provides access to plugin installations and capabilities
// for seeding default provider chains from manifest metadata.
type pluginInstallationLister interface {
	ListEnabled(ctx context.Context) ([]*plugins.Installation, error)
	ListCapabilities(ctx context.Context, installationID int) ([]*plugins.Capability, error)
}

type libraryIngester interface {
	IngestFolder(ctx context.Context, folder *models.MediaFolder) (*libraryingest.Result, error)
	IngestSubtree(ctx context.Context, folder *models.MediaFolder, subtreePath string) (*libraryingest.Result, error)
	IngestFile(ctx context.Context, folder *models.MediaFolder, filePath string) (*libraryingest.Result, error)
	CancelLibrary(folderID int) int
}

type libraryScanQueuer interface {
	EnqueueLibraryScan(ctx context.Context, folderID int, trigger string) (bool, error)
	EnqueueScan(ctx context.Context, folderID int, mode, path, trigger string) (bool, error)
	CancelAcceptedByLibrary(ctx context.Context, libraryID int) (int, error)
	CancelByLibrary(ctx context.Context, libraryID int) (int, error)
}

type libraryMovieMatchQueue interface {
	EnqueueMovieFile(ctx context.Context, fileID int) error
	SyncForFolder(ctx context.Context, folderID int) error
	DeleteByFolder(ctx context.Context, folderID int) (int, error)
	CountStatesByFolders(ctx context.Context, folderIDs []int) (map[int]metadata.MatchQueueStateCounts, error)
	ListByFolder(ctx context.Context, folderID int, limit int, offset int) ([]models.MovieMatchQueueEntry, int, error)
	RetryNowByFolder(ctx context.Context, folderID int) (int, error)
}

type librarySeriesMatchQueue interface {
	EnqueueSeriesRoot(ctx context.Context, folderID int, observedRootPath string) error
	WakeRoot(ctx context.Context, folderID int, observedRootPath string) error
	SyncForFolder(ctx context.Context, folderID int) error
	DeleteByFolder(ctx context.Context, folderID int) (int, error)
	CountStatesByFolders(ctx context.Context, folderIDs []int) (map[int]metadata.MatchQueueStateCounts, error)
	ListByFolder(ctx context.Context, folderID int, limit int, offset int) ([]models.SeriesRootMatchQueueEntry, int, error)
	RetryNowByFolder(ctx context.Context, folderID int) (int, error)
}

type libraryRawMatchBacklog interface {
	CountUnmatchedMatchBacklogByFolder(ctx context.Context, folderID int, mode scanner.RawMatchBacklogMode) (int, error)
	CountUnmatchedMatchBacklogByFolders(ctx context.Context, folderIDs []int, mode scanner.RawMatchBacklogMode) (map[int]int, error)
	ListUnmatchedMatchBacklogByFolder(ctx context.Context, folderID int, mode scanner.RawMatchBacklogMode, limit int, offset int) ([]*models.MediaFile, int, error)
	SuppressUnmatchedMatchBacklogByFolder(ctx context.Context, folderID int, mode scanner.RawMatchBacklogMode) (int, error)
	RetryUnmatchedMatchBacklogByFolder(ctx context.Context, folderID int, mode scanner.RawMatchBacklogMode) (int, error)
}

// NewLibraryHandler creates a new LibraryHandler backed by the given folder
// repository and ingest executor. The ingester may be nil if scan endpoints are not needed.
func NewLibraryHandler(
	folderRepo *catalog.FolderRepository,
	ingester libraryIngester,
	userRepo *auth.UserRepository,
	pool *pgxpool.Pool,
	refresher AdminMetadataRefresher,
	appCtx ...context.Context,
) *LibraryHandler {
	ctx := context.Background()
	if len(appCtx) > 0 && appCtx[0] != nil {
		ctx = appCtx[0]
	}
	var scannedGroupRepo *scanner.ScannedGroupRepository
	var groupOverrideRepo *scanner.MediaGroupOverrideRepository
	var observedLocationRepo *scanner.ObservedLocationRepository
	if pool != nil {
		scannedGroupRepo = scanner.NewScannedGroupRepository(pool)
		groupOverrideRepo = scanner.NewMediaGroupOverrideRepository(pool)
		observedLocationRepo = scanner.NewObservedLocationRepository(pool)
	}
	h := &LibraryHandler{
		folderRepo:           folderRepo,
		ingester:             ingester,
		userRepo:             userRepo,
		pool:                 pool,
		refresher:            refresher,
		ScannedGroupRepo:     scannedGroupRepo,
		GroupOverrideRepo:    groupOverrideRepo,
		ObservedLocationRepo: observedLocationRepo,
		appCtx:               ctx,
	}
	if pool != nil {
		h.ArtworkReservations = catalog.NewArtworkReservations(pool)
	}
	return h
}

func (h *LibraryHandler) SetChainCacheInvalidator(invalidator interface{ InvalidateChainCache() }) {
	if h == nil {
		return
	}
	h.chainCacheInvalidator = invalidator
}

// validMetadataLanguages is the set of ISO 639-1 codes accepted for
// per-library metadata language. Kept in sync with the frontend LANGUAGES list.
var validMetadataLanguages = map[string]bool{
	"en": true, "es": true, "fr": true, "de": true, "it": true, "pt": true,
	"nl": true, "pl": true, "ru": true, "zh": true, "ja": true, "ko": true,
	"ar": true, "tr": true, "sv": true, "da": true, "no": true, "fi": true,
	"hu": true, "cs": true, "ro": true, "he": true, "th": true, "vi": true,
	"el": true, "bg": true, "hr": true, "sk": true, "sl": true, "uk": true,
	"id": true, "ms": true, "hi": true, "ta": true, "te": true, "bn": true,
	"fa": true,
}

// --- Request/Response types ---

// createLibraryRequest represents the JSON body for POST /libraries.
type createLibraryRequest struct {
	Providers map[string][]ProviderChainEntryInput `json:"-"`

	Paths []string `json:"paths"`
	Type  string   `json:"type"`
	// BookFormats is set only by the v2 createLibrary operation. Nil on a
	// books library means both formats.
	BookFormats              []string `json:"-"`
	Name                     string   `json:"name"`
	MetadataLanguage         string   `json:"metadata_language,omitempty"`
	ChapterThumbnailsEnabled bool     `json:"chapter_thumbnails_enabled,omitempty"`
	IntroDetectionEnabled    bool     `json:"intro_detection_enabled,omitempty"`
	// TrailerKinds is the allow-list of remote video kinds fetched during
	// metadata refresh; omitted = default (all provider kinds).
	TrailerKinds []string `json:"trailer_kinds,omitempty"`
	// RealtimeMonitoring is set only by the v2 createLibrary operation; the
	// frozen /api/v1 body never carries it. nil means on.
	RealtimeMonitoring *bool `json:"-"`
	// TrickplayEnabled and TrickplayGenerate are set only by the v2
	// createLibrary operation. TrickplayGenerate nil means on.
	TrickplayEnabled  bool  `json:"-"`
	TrickplayGenerate *bool `json:"-"`
	// The box set settings are set only by the v2 createLibrary operation.
	BoxSetsEnabled  bool  `json:"-"`
	BoxSetMinMovies int   `json:"-"`
	BoxSetsInSearch *bool `json:"-"`
	// DialogueProcessingEnabled is set only by the v2 createLibrary operation.
	DialogueProcessingEnabled bool `json:"-"`
}

// updateLibraryRequest represents the JSON body for PUT /libraries/{id}.
type updateLibraryRequest struct {
	Paths *[]string `json:"paths,omitempty"`
	Type  *string   `json:"type,omitempty"`
	// BookFormats is set only by the v2 updateLibrary operation.
	BookFormats              *[]string `json:"-"`
	Name                     *string   `json:"name,omitempty"`
	Enabled                  *bool     `json:"enabled,omitempty"`
	MetadataLanguage         *string   `json:"metadata_language,omitempty"`
	AutoTranslateMetadata    *bool     `json:"auto_translate_metadata,omitempty"`
	ChapterThumbnailsEnabled *bool     `json:"chapter_thumbnails_enabled,omitempty"`
	IntroDetectionEnabled    *bool     `json:"intro_detection_enabled,omitempty"`
	// TrailerKinds is the allow-list of remote video kinds fetched during
	// metadata refresh (ExtraKind values); empty array disables remote videos.
	TrailerKinds *[]string `json:"trailer_kinds,omitempty"`
	// RealtimeMonitoring is set only by the v2 updateLibrary operation; the
	// frozen /api/v1 body never carries it, so v1 updates leave it unchanged.
	RealtimeMonitoring *bool `json:"-"`
	// TrickplayEnabled and TrickplayGenerate are set only by the v2
	// updateLibrary operation.
	TrickplayEnabled  *bool `json:"-"`
	TrickplayGenerate *bool `json:"-"`
	// The box set settings are set only by the v2 updateLibrary operation.
	BoxSetsEnabled  *bool `json:"-"`
	BoxSetMinMovies *int  `json:"-"`
	BoxSetsInSearch *bool `json:"-"`
	// EpisodeOrderProvider is set only by the v2 updateLibrary operation.
	EpisodeOrderProvider *string `json:"-"`
	// DialogueProcessingEnabled is set only by the v2 updateLibrary operation.
	DialogueProcessingEnabled *bool `json:"-"`
}

// affectsTrickplay reports whether the update can change which of the
// library's files get seek previews: the setting itself, the library type,
// or whether the library is enabled.
func (r updateLibraryRequest) affectsTrickplay() bool {
	return r.TrickplayEnabled != nil || r.TrickplayGenerate != nil || r.Type != nil || r.Enabled != nil
}

const (
	scanControlInternalCode    = "internal_error"
	scanControlUnavailableCode = "unavailable"
	scanControlBadRequestCode  = "bad_request"
)

type ScanAdmission struct {
	Status    string `json:"status"`
	Mode      string `json:"mode"`
	LibraryID int    `json:"library_id"`
}

type ScanCancellation struct {
	Canceled  int `json:"cancelled"` //nolint:misspell // Preserve the established wire member.
	LibraryID int `json:"library_id"`
}

// libraryResponse represents a library (media folder) in JSON responses.
type libraryResponse struct {
	ID    int      `json:"id"`
	Paths []string `json:"paths"`
	Type  string   `json:"type"`
	// BookFormats is read by the v2 library views only; nil unless the
	// library is a books library.
	BookFormats                []string   `json:"-"`
	Name                       string     `json:"name"`
	Enabled                    bool       `json:"enabled"`
	MetadataLanguage           string     `json:"metadata_language"`
	AutoTranslateMetadata      bool       `json:"auto_translate_metadata"`
	ChapterThumbnailsEnabled   bool       `json:"chapter_thumbnails_enabled"`
	ChapterThumbnailsSupported bool       `json:"chapter_thumbnails_supported"`
	IntroDetectionEnabled      bool       `json:"intro_detection_enabled"`
	TrailerKinds               []string   `json:"trailer_kinds"`
	SortOrder                  int        `json:"sort_order"`
	PosterURL                  string     `json:"poster_url,omitempty"`
	LastScannedAt              *time.Time `json:"last_scanned_at,omitempty"`
	ScanWarningCode            *string    `json:"scan_warning_code,omitempty"`
	ScanWarningMessage         *string    `json:"scan_warning_message,omitempty"`
	ScanWarningAt              *time.Time `json:"scan_warning_at,omitempty"`
	// RealtimeMonitoring is read by the v2 library view only; the frozen
	// /api/v1 response does not carry it.
	RealtimeMonitoring bool `json:"-"`
	// TrickplayEnabled, TrickplayGenerate, and TrickplaySupported are read by the v2 library
	// view only.
	TrickplayEnabled   bool `json:"-"`
	TrickplayGenerate  bool `json:"-"`
	TrickplaySupported bool `json:"-"`
	// The box set settings are read by the v2 library view only.
	BoxSetsEnabled  bool `json:"-"`
	BoxSetMinMovies int  `json:"-"`
	BoxSetsInSearch bool `json:"-"`
	// EpisodeOrderProvider is read by the v2 library view only.
	EpisodeOrderProvider string `json:"-"`
	// DialogueProcessingEnabled is read by the v2 library view only.
	DialogueProcessingEnabled bool `json:"-"`
}

type libraryMountCheckRootResponse struct {
	Path         string  `json:"path"`
	Reachable    bool    `json:"reachable"`
	ErrorCode    *string `json:"error_code"`
	ErrorMessage *string `json:"error_message"`
	// SuspectEmpty is set when the root is reachable but the library holds
	// only missing-marked files under it — the signature of a lost mount
	// exposing an empty mountpoint directory, which a reachability probe
	// alone cannot detect. Additive field; absent/false for healthy roots.
	SuspectEmpty bool `json:"suspect_empty"`
}

type libraryMountCheckResponse struct {
	Status      string                          `json:"status"`
	LibraryID   int                             `json:"library_id"`
	LibraryName string                          `json:"library_name"`
	Healthy     bool                            `json:"healthy"`
	CheckedAt   time.Time                       `json:"checked_at"`
	Summary     string                          `json:"summary"`
	Roots       []libraryMountCheckRootResponse `json:"roots"`
}

type librarySkippedRootResponse struct {
	LibraryID      int       `json:"library_id"`
	LibraryName    string    `json:"library_name"`
	RootPath       string    `json:"root_path"`
	Reason         string    `json:"reason"`
	SampleFilePath string    `json:"sample_file_path"`
	FileCount      int       `json:"file_count"`
	FirstSeenAt    time.Time `json:"first_seen_at"`
	LastSeenAt     time.Time `json:"last_seen_at"`
}

type staleMediaIDResponse struct {
	ContentID   string `json:"content_id"`
	LibraryID   int    `json:"library_id"`
	LibraryName string `json:"library_name"`
	Title       string `json:"title"`
	Year        int    `json:"year"`
	ContentType string `json:"content_type"`
	Provider    string `json:"provider"`
	ProviderID  string `json:"provider_id"`
	FirstSeenAt string `json:"first_seen_at"`
	LastSeenAt  string `json:"last_seen_at"`
	// FirstSeen and LastSeen carry the instants the formatted strings above
	// render, for the v2 view; they are not part of the v1 document.
	FirstSeen time.Time `json:"-"`
	LastSeen  time.Time `json:"-"`
}

type libraryRootResponse struct {
	LibraryID      int             `json:"library_id"`
	LibraryName    string          `json:"library_name"`
	RootPath       string          `json:"root_path"`
	State          string          `json:"state"`
	InferredType   string          `json:"inferred_type"`
	TypeConfidence string          `json:"type_confidence"`
	Title          string          `json:"title"`
	Year           int             `json:"year"`
	TmdbID         string          `json:"tmdb_id,omitempty"`
	ImdbID         string          `json:"imdb_id,omitempty"`
	TvdbID         string          `json:"tvdb_id,omitempty"`
	ObservedFiles  int             `json:"observed_file_count"`
	SampleFilePath string          `json:"sample_file_path,omitempty"`
	Evidence       json.RawMessage `json:"evidence_json,omitempty"`
	OverrideSource string          `json:"override_source,omitempty"`
	FirstSeenAt    time.Time       `json:"first_seen_at"`
	LastSeenAt     time.Time       `json:"last_seen_at"`
	ActiveOverride *rootOverride   `json:"active_override,omitempty"`
	// ContentID is the catalog item this group matched to, when known — it
	// lets the admin UI jump from an ambiguous root to the item's split flow.
	ContentID string `json:"content_id,omitempty"`
}

type rootOverride struct {
	ForcedType   string `json:"forced_type,omitempty"`
	ForcedTitle  string `json:"forced_title,omitempty"`
	ForcedYear   int    `json:"forced_year,omitempty"`
	ForcedTmdbID string `json:"forced_tmdb_id,omitempty"`
	ForcedImdbID string `json:"forced_imdb_id,omitempty"`
	ForcedTvdbID string `json:"forced_tvdb_id,omitempty"`
	Note         string `json:"note,omitempty"`
}

type rootOverrideUpsertRequest struct {
	LibraryID    int    `json:"library_id"`
	RootPath     string `json:"root_path"`
	ForcedType   string `json:"forced_type,omitempty"`
	ForcedTitle  string `json:"forced_title,omitempty"`
	ForcedYear   int    `json:"forced_year,omitempty"`
	ForcedTmdbID string `json:"forced_tmdb_id,omitempty"`
	ForcedImdbID string `json:"forced_imdb_id,omitempty"`
	ForcedTvdbID string `json:"forced_tvdb_id,omitempty"`
	Note         string `json:"note,omitempty"`
}

type rootOverrideDeleteRequest struct {
	LibraryID int    `json:"library_id"`
	RootPath  string `json:"root_path"`
}

func groupOverrideLookupKey(groupKeyVersion int, contentGroupKey string) string {
	return strconv.Itoa(groupKeyVersion) + "|" + contentGroupKey
}

// bookFormatsOf returns the formats of a books library, and nil for a library
// of another type, where they mean nothing.
func bookFormatsOf(f *models.MediaFolder) []string {
	if !librarykind.IsBooks(f.Type) {
		return nil
	}
	return f.BookFormats
}

// toLibraryResponse converts a MediaFolder model to a libraryResponse.
func toLibraryResponse(f *models.MediaFolder) libraryResponse {
	paths := f.Paths
	if paths == nil {
		paths = []string{}
	}
	trailerKinds := f.TrailerKinds
	if trailerKinds == nil {
		trailerKinds = []string{}
	}
	return libraryResponse{
		ID:                         f.ID,
		Paths:                      paths,
		Type:                       f.Type,
		BookFormats:                bookFormatsOf(f),
		Name:                       f.Name,
		Enabled:                    f.Enabled,
		MetadataLanguage:           f.MetadataLanguage,
		AutoTranslateMetadata:      f.AutoTranslateMetadata,
		ChapterThumbnailsEnabled:   f.ChapterThumbnailsEnabled,
		ChapterThumbnailsSupported: false,
		IntroDetectionEnabled:      f.IntroDetectionEnabled,
		TrailerKinds:               trailerKinds,
		SortOrder:                  f.SortOrder,
		LastScannedAt:              f.LastScannedAt,
		ScanWarningCode:            f.ScanWarningCode,
		ScanWarningMessage:         f.ScanWarningMessage,
		ScanWarningAt:              f.ScanWarningAt,
		RealtimeMonitoring:         f.RealtimeMonitoring,
		TrickplayEnabled:           f.TrickplayEnabled,
		TrickplayGenerate:          f.TrickplayGenerate,
		BoxSetsEnabled:             f.BoxSetsEnabled,
		BoxSetMinMovies:            f.BoxSetMinMovies,
		BoxSetsInSearch:            f.BoxSetsInSearch,
		EpisodeOrderProvider:       f.EpisodeOrderProvider,
		DialogueProcessingEnabled:  f.DialogueProcessingEnabled,
	}
}

// toLibraryResponseWithPoster converts a MediaFolder model to a libraryResponse
// and presigns the poster URL if a poster path is set.
func (h *LibraryHandler) toLibraryResponseWithPoster(ctx context.Context, f *models.MediaFolder) libraryResponse {
	resp := toLibraryResponse(f)
	resp.ChapterThumbnailsSupported = h.ArtworkStore != nil
	resp.TrickplaySupported = h.ArtworkStore != nil
	if f.PosterPath != "" && h.ArtworkResolver != nil {
		resp.PosterURL = h.ArtworkResolver.ResolveURLs(ctx, []string{f.PosterPath})[f.PosterPath].URL
	}
	return resp
}

// StartLibraryScan resolves the existing scan target and preserves queue/local dispatch.
func (h *LibraryHandler) StartLibraryScan(ctx context.Context, libraryID *int, path string) (ScanAdmission, error) {
	return h.startLibraryScan(ctx, scantrigger.Request{LibraryID: libraryID, Path: path})
}

// StartWatchedLibraryScan handles a file event like the real-time monitor.
// Even if a removed file is already back, it must respect the library's exclusions.
func (h *LibraryHandler) StartWatchedLibraryScan(ctx context.Context, libraryID int, path string, vanished bool) (ScanAdmission, error) {
	req := scantrigger.Request{LibraryID: &libraryID, Path: path, Trigger: librarymonitor.Trigger}
	if !vanished {
		return h.startLibraryScan(ctx, req)
	}
	target, err := scantrigger.NewResolver(h.folderRepo).ResolveVanishedPath(ctx, path, req.Trigger)
	if reqErr, ok := errors.AsType[*scantrigger.RequestError](err); ok && reqErr.Reason == scantrigger.ReasonPathStillExists {
		return h.startLibraryScan(ctx, req)
	}
	if err == nil && (target.Folder == nil || target.Folder.ID != libraryID) {
		return ScanAdmission{}, &APIError{Status: http.StatusBadRequest, Code: scanControlBadRequestCode, Message: "Path is not within the requested library"}
	}
	return h.admitLibraryScan(ctx, target, err)
}

func (h *LibraryHandler) startLibraryScan(ctx context.Context, req scantrigger.Request) (ScanAdmission, error) {
	target, err := scantrigger.NewResolver(h.folderRepo).Resolve(ctx, req)
	return h.admitLibraryScan(ctx, target, err)
}

func (h *LibraryHandler) admitLibraryScan(ctx context.Context, target *scantrigger.Target, err error) (ScanAdmission, error) {
	if err != nil {
		if reqErr, ok := errors.AsType[*scantrigger.RequestError](err); ok {
			return ScanAdmission{}, (&APIError{Status: reqErr.Status, Code: reqErr.Code, Message: reqErr.Message}).WithCause(reqErr)
		}
		slog.ErrorContext(ctx, "resolving scan target", "component", "api", "error", err)
		return ScanAdmission{}, &APIError{Status: http.StatusInternalServerError, Code: scanControlInternalCode, Message: "Failed to resolve scan target"}
	}
	return h.dispatchLibraryScanTarget(ctx, target)
}

func (h *LibraryHandler) dispatchLibraryScanTarget(ctx context.Context, target *scantrigger.Target) (ScanAdmission, error) {
	if h.ScanQueue != nil {
		if _, err := h.ScanQueue.EnqueueScan(ctx, target.Folder.ID, target.Mode, target.Path, target.Trigger); err != nil {
			slog.ErrorContext(ctx, "queueing library scan", "component", "api", "library_id", target.Folder.ID, "error", err)
			return ScanAdmission{}, &APIError{Status: http.StatusInternalServerError, Code: scanControlInternalCode, Message: "Failed to queue scan"}
		}
	} else if h.ingester != nil {
		scanID := ulid.Make().String()
		h.recordAcceptedScan(scanID, target)
		switch target.Mode {
		case scantrigger.ModeFile:
			h.runFileScanAsync(scanID, target.Folder, target.Path, target.Trigger)
		case scantrigger.ModeSubtree:
			h.runSubtreeScanAsync(scanID, target.Folder, target.Path, target.Trigger)
		default:
			h.runFolderScanAsync(scanID, target.Folder, target.Trigger)
		}
	} else {
		return ScanAdmission{}, &APIError{Status: http.StatusServiceUnavailable, Code: scanControlUnavailableCode, Message: "Scanner not available"}
	}

	return ScanAdmission{
		Status:    "accepted",
		Mode:      target.Mode,
		LibraryID: target.Folder.ID,
	}, nil
}

// CancelLibraryScans applies the existing library-wide queue and local cancellation.
// It is not a replayable cancellation of a stable command identity.
func (h *LibraryHandler) CancelLibraryScans(ctx context.Context, libraryID int) (ScanCancellation, error) {
	if libraryID <= 0 {
		return ScanCancellation{}, &APIError{Status: http.StatusBadRequest, Code: scanControlBadRequestCode, Message: "library_id is required"}
	}
	if h.ingester == nil && h.ScanQueue == nil {
		return ScanCancellation{}, &APIError{Status: http.StatusServiceUnavailable, Code: scanControlUnavailableCode, Message: "Scanner not available"}
	}

	canceled := 0
	if h.ScanQueue != nil {
		queuedCanceled, err := h.ScanQueue.CancelByLibrary(ctx, libraryID)
		if err != nil {
			slog.ErrorContext(ctx, "cancel library scans", "component", "api", "library_id", libraryID, "error", err)
			return ScanCancellation{}, &APIError{Status: http.StatusInternalServerError, Code: scanControlInternalCode, Message: "Failed to cancel scans"}
		}
		canceled += queuedCanceled
	}
	if h.ingester != nil {
		canceled += h.ingester.CancelLibrary(libraryID)
	}
	for _, run := range h.cancelActiveScans(libraryID) {
		h.publishScanEvent(ctx, "scan.cancelled", run)
	}
	slog.InfoContext(ctx, "scan: canceled running scans", "component", "api",
		"library_id", libraryID,
		"cancelled", canceled, //nolint:misspell // Preserve the established scan log field.
	)

	return ScanCancellation{
		Canceled:  canceled,
		LibraryID: libraryID,
	}, nil
}

func (h *LibraryHandler) runFolderScanAsync(scanID string, folder *models.MediaFolder, trigger string) {
	go func() {
		h.markScanRunning(scanID)
		slog.Info("scan: starting library scan",
			"trigger", trigger,
			"library_id", folder.ID,
			"name", folder.Name,
			"paths", folder.Paths,
		)

		start := time.Now()

		result, ingestErr := h.ingester.IngestFolder(h.appCtx, folder)
		if ingestErr != nil {
			if errors.Is(ingestErr, context.Canceled) {
				h.markScanCancelled(scanID)
				slog.Info("scan: library scan canceled",
					"trigger", trigger,
					"library_id", folder.ID,
					"elapsed", time.Since(start).Round(time.Millisecond),
				)
				return
			}
			h.markScanFailed(scanID, ingestErr)
			slog.Error("scan: library ingest failed",
				"trigger", trigger,
				"library_id", folder.ID,
				"paths", folder.Paths,
				"error", ingestErr,
				"elapsed", time.Since(start).Round(time.Millisecond),
			)
			return
		}
		h.markScanCompleted(scanID, result)

		slog.Info("scan: library ingest complete",
			"trigger", trigger,
			"library_id", folder.ID,
			"name", folder.Name,
			"new", scanMetric(result, func(r *scanner.ScanResult) int { return r.New }),
			"updated", scanMetric(result, func(r *scanner.ScanResult) int { return r.Updated }),
			"unchanged", scanMetric(result, func(r *scanner.ScanResult) int { return r.Unchanged }),
			"missing", scanMetric(result, func(r *scanner.ScanResult) int { return r.Missing }),
			"files_deleted", scanMetric(result, func(r *scanner.ScanResult) int { return r.FilesDeleted }),
			"memberships_removed", scanMetric(result, func(r *scanner.ScanResult) int { return r.MembershipsRemoved }),
			"items_deleted", scanMetric(result, func(r *scanner.ScanResult) int { return r.ItemsDeleted }),
			"empty_root_guarded", scanBoolMetric(result, func(r *scanner.ScanResult) bool { return r.EmptyRootGuarded }),
			"errors", scanMetric(result, func(r *scanner.ScanResult) int { return r.Errors }),
			"matched_files", result.MatchedFiles,
			"retried_items", result.RetriedItems,
			"still_unmatched_warnings", result.StillUnmatchedWarnings,
			"elapsed", time.Since(start).Round(time.Millisecond),
		)
	}()
}

func (h *LibraryHandler) runSubtreeScanAsync(scanID string, folder *models.MediaFolder, subtreePath, trigger string) {
	go func() {
		h.markScanRunning(scanID)
		slog.Info("scan: starting subtree scan",
			"trigger", trigger,
			"library_id", folder.ID,
			"name", folder.Name,
			"path", subtreePath,
		)

		start := time.Now()

		result, ingestErr := h.ingester.IngestSubtree(h.appCtx, folder, subtreePath)
		if ingestErr != nil {
			if errors.Is(ingestErr, context.Canceled) {
				h.markScanCancelled(scanID)
				slog.Info("scan: subtree scan canceled",
					"trigger", trigger,
					"library_id", folder.ID,
					"path", subtreePath,
					"elapsed", time.Since(start).Round(time.Millisecond),
				)
				return
			}
			h.markScanFailed(scanID, ingestErr)
			slog.Error("scan: subtree ingest failed",
				"trigger", trigger,
				"library_id", folder.ID,
				"path", subtreePath,
				"error", ingestErr,
				"elapsed", time.Since(start).Round(time.Millisecond),
			)
			return
		}
		h.markScanCompleted(scanID, result)

		slog.Info("scan: subtree ingest complete",
			"trigger", trigger,
			"library_id", folder.ID,
			"name", folder.Name,
			"path", subtreePath,
			"new", scanMetric(result, func(r *scanner.ScanResult) int { return r.New }),
			"updated", scanMetric(result, func(r *scanner.ScanResult) int { return r.Updated }),
			"unchanged", scanMetric(result, func(r *scanner.ScanResult) int { return r.Unchanged }),
			"missing", scanMetric(result, func(r *scanner.ScanResult) int { return r.Missing }),
			"files_deleted", scanMetric(result, func(r *scanner.ScanResult) int { return r.FilesDeleted }),
			"memberships_removed", scanMetric(result, func(r *scanner.ScanResult) int { return r.MembershipsRemoved }),
			"items_deleted", scanMetric(result, func(r *scanner.ScanResult) int { return r.ItemsDeleted }),
			"errors", scanMetric(result, func(r *scanner.ScanResult) int { return r.Errors }),
			"matched_files", result.MatchedFiles,
			"retried_items", result.RetriedItems,
			"still_unmatched_warnings", result.StillUnmatchedWarnings,
			"elapsed", time.Since(start).Round(time.Millisecond),
		)
	}()
}

func (h *LibraryHandler) runFileScanAsync(scanID string, folder *models.MediaFolder, filePath, trigger string) {
	go func() {
		h.markScanRunning(scanID)
		slog.Info("scan: starting file scan",
			"trigger", trigger,
			"library_id", folder.ID,
			"name", folder.Name,
			"path", filePath,
		)

		result, ingestErr := h.ingester.IngestFile(scantrigger.FileScanContext(h.appCtx, trigger), folder, filePath)
		if ingestErr != nil {
			if errors.Is(ingestErr, context.Canceled) {
				h.markScanCancelled(scanID)
				slog.Info("scan: file scan canceled",
					"trigger", trigger,
					"library_id", folder.ID,
					"path", filePath,
				)
				return
			}
			h.markScanFailed(scanID, ingestErr)
			slog.Error("scan: file ingest failed",
				"trigger", trigger,
				"library_id", folder.ID,
				"path", filePath,
				"error", ingestErr,
			)
			return
		}
		h.markScanCompleted(scanID, result)

		slog.Info("scan: file ingest complete",
			"trigger", trigger,
			"library_id", folder.ID,
			"name", folder.Name,
			"path", filePath,
			"matched_files", result.MatchedFiles,
			"retried_items", result.RetriedItems,
			"still_unmatched_warnings", result.StillUnmatchedWarnings,
		)
	}()
}

func (h *LibraryHandler) recordAcceptedScan(scanID string, target *scantrigger.Target) {
	if h == nil || h.ScanRegistry == nil || target == nil || target.Folder == nil {
		return
	}
	h.ScanRegistry.Upsert(evt.ScanRun{
		ID:        scanID,
		LibraryID: target.Folder.ID,
		Mode:      target.Mode,
		Path:      target.Path,
		Trigger:   target.Trigger,
		Status:    "accepted",
	})
	if run, ok := h.ScanRegistry.Get(scanID); ok {
		h.publishScanEvent(context.Background(), "scan.accepted", run)
	}
}

func (h *LibraryHandler) markScanRunning(scanID string) {
	if h == nil || h.ScanRegistry == nil {
		return
	}
	run, ok := h.ScanRegistry.Get(scanID)
	if !ok {
		return
	}
	now := time.Now().UTC()
	run.Status = "running"
	run.StartedAt = &now
	h.ScanRegistry.Upsert(run)
	h.publishScanEvent(context.Background(), "scan.started", run)
}

func (h *LibraryHandler) markScanCompleted(scanID string, result *libraryingest.Result) {
	if h == nil || h.ScanRegistry == nil {
		return
	}
	run, ok := h.ScanRegistry.Get(scanID)
	if !ok {
		return
	}
	now := time.Now().UTC()
	run.Status = "completed"
	run.CompletedAt = &now
	run.Result = scanRunResultFromIngest(result)
	h.ScanRegistry.MarkTerminal(run)
	h.publishScanEvent(context.Background(), "scan.completed", run)
}

func (h *LibraryHandler) markScanFailed(scanID string, err error) {
	if h == nil || h.ScanRegistry == nil {
		return
	}
	run, ok := h.ScanRegistry.Get(scanID)
	if !ok {
		return
	}
	now := time.Now().UTC()
	run.Status = "failed"
	run.CompletedAt = &now
	if err != nil {
		run.ErrorMessage = err.Error()
	}
	h.ScanRegistry.MarkTerminal(run)
	h.publishScanEvent(context.Background(), "scan.failed", run)
}

func (h *LibraryHandler) markScanCancelled(scanID string) {
	if h == nil || h.ScanRegistry == nil {
		return
	}
	run, ok := h.ScanRegistry.Get(scanID)
	if !ok {
		return
	}
	now := time.Now().UTC()
	run.Status = "cancelled"
	run.CompletedAt = &now
	h.ScanRegistry.MarkTerminal(run)
	h.publishScanEvent(context.Background(), "scan.cancelled", run)
}

func (h *LibraryHandler) cancelActiveScans(libraryID int) []evt.ScanRun {
	if h == nil || h.ScanRegistry == nil {
		return nil
	}
	return h.ScanRegistry.CancelLibrary(libraryID, time.Now().UTC())
}

func (h *LibraryHandler) publishScanEvent(ctx context.Context, eventName string, run evt.ScanRun) {
	if h == nil || h.EventsHub == nil {
		return
	}
	_ = h.EventsHub.PublishJSON(ctx, evt.ChannelScans, eventName, run, evt.PublishOptions{
		AdminOnly: true,
	})
}

func scanRunResultFromIngest(result *libraryingest.Result) *evt.ScanRunResult {
	if result == nil {
		return nil
	}
	resp := &evt.ScanRunResult{
		MatchedFiles:           result.MatchedFiles,
		RetriedItems:           result.RetriedItems,
		StillUnmatchedWarnings: result.StillUnmatchedWarnings,
	}
	if result.ScanResult != nil {
		resp.New = result.ScanResult.New
		resp.Updated = result.ScanResult.Updated
		resp.Unchanged = result.ScanResult.Unchanged
		resp.Missing = result.ScanResult.Missing
		resp.MissingSkippedProtected = result.ScanResult.MissingSkippedProtected
		resp.FilesDeleted = result.ScanResult.FilesDeleted
		resp.MembershipsRemoved = result.ScanResult.MembershipsRemoved
		resp.ItemsDeleted = result.ScanResult.ItemsDeleted
		resp.Errors = result.ScanResult.Errors
	}
	return resp
}

func scanMetric(result *libraryingest.Result, pick func(*scanner.ScanResult) int) int {
	if result == nil || result.ScanResult == nil {
		return 0
	}
	return pick(result.ScanResult)
}

func scanBoolMetric(result *libraryingest.Result, pick func(*scanner.ScanResult) bool) bool {
	if result == nil || result.ScanResult == nil {
		return false
	}
	return pick(result.ScanResult)
}

// mountCheckTimeout bounds one Check Mount across all of a library's roots.
const mountCheckTimeout = 60 * time.Second

func (h *LibraryHandler) checkLibraryMount(ctx context.Context, folder *models.MediaFolder) libraryMountCheckResponse {
	resp := libraryMountCheckResponse{
		Status:      "ok",
		LibraryID:   folder.ID,
		LibraryName: folder.Name,
		Healthy:     true,
		CheckedAt:   time.Now().UTC(),
		Roots:       make([]libraryMountCheckRootResponse, 0, len(folder.Paths)),
	}

	if len(folder.Paths) == 0 {
		resp.Healthy = false
		resp.Summary = "Library has no configured roots"
		return resp
	}

	unreachable := 0
	emptyPaths := make([]string, 0, len(folder.Paths))
	// Leave the catalog query and warning update well inside the API
	// listener's 120 s write timeout even when many roots list slowly: a root
	// still listing when this runs out reports a probe timeout.
	probeCtx, cancel := context.WithTimeout(ctx, mountCheckTimeout)
	defer cancel()
	probes := rootcheck.ProbeRoots(probeCtx, folder.Paths)
	for i, path := range folder.Paths {
		probe := probes[i]
		root := libraryMountCheckRootResponse{
			Path:      path,
			Reachable: probe.Reachable,
		}
		if !probe.Reachable {
			root.ErrorCode = stringPtr(probe.ErrorCode)
			root.ErrorMessage = stringPtr(probe.ErrorMessage)
			unreachable++
			resp.Healthy = false
		} else if probe.Empty {
			emptyPaths = append(emptyPaths, path)
		}
		resp.Roots = append(resp.Roots, root)
	}

	// A reachable but literally empty root can be a lost mount that left its
	// bare mountpoint behind. Cross-check against the catalog: an empty root
	// holding only missing-marked files is suspect, and reporting it healthy
	// would both mislead the operator and wrongly clear the dead_root
	// warning. Best-effort — probe results stand on a query error.
	suspect := 0
	if h.pool != nil && len(emptyPaths) > 0 {
		suspectRoots, err := scanner.NewFileRepository(h.pool).ListRootsWithOnlyMissingFiles(ctx, folder.ID, emptyPaths)
		if err != nil {
			slog.WarnContext(ctx, "mount check: suspect-empty root query failed", "component", "api", "library_id", folder.ID, "error", err)
		} else if len(suspectRoots) > 0 {
			suspectSet := make(map[string]bool, len(suspectRoots))
			for _, root := range suspectRoots {
				suspectSet[root] = true
			}
			for i := range resp.Roots {
				if resp.Roots[i].Reachable && suspectSet[resp.Roots[i].Path] {
					resp.Roots[i].SuspectEmpty = true
					suspect++
					resp.Healthy = false
				}
			}
		}
	}

	switch {
	case unreachable == 0 && suspect == 0:
		resp.Summary = "All configured roots are reachable"
	case unreachable == 0:
		resp.Summary = fmt.Sprintf("%d of %d roots reachable but empty while the library still has cataloged files (lost mount?)", suspect, len(folder.Paths))
	case suspect > 0:
		resp.Summary = fmt.Sprintf("%d of %d roots unreachable; %d more reachable but empty while the library still has cataloged files", unreachable, len(folder.Paths), suspect)
	case unreachable == 1:
		resp.Summary = fmt.Sprintf("1 of %d roots unreachable", len(folder.Paths))
	default:
		resp.Summary = fmt.Sprintf("%d of %d roots unreachable", unreachable, len(folder.Paths))
	}

	return resp
}

func stringPtr(v string) *string {
	return &v
}

func boolPtr(v bool) *bool {
	return &v
}

type libraryMetadataMatchQueueStatusResponse struct {
	LibraryID    int `json:"library_id"`
	MovieCount   int `json:"movie_count"`
	SeriesCount  int `json:"series_count"`
	RawFileCount int `json:"raw_file_count"`
	TotalCount   int `json:"total_count"`
	PendingCount int `json:"pending_count"`
	ParkedCount  int `json:"parked_count"`
}

type libraryMetadataMatchQueueActionResponse struct {
	Status           string                                  `json:"status"`
	LibraryID        int                                     `json:"library_id"`
	MovieCancelled   int                                     `json:"movie_cancelled,omitempty"`
	SeriesCancelled  int                                     `json:"series_cancelled,omitempty"`
	RawFileCancelled int                                     `json:"raw_file_cancelled,omitempty"`
	RawFileRetried   int                                     `json:"raw_file_retried,omitempty"`
	TotalCancelled   int                                     `json:"total_cancelled,omitempty"`
	Queue            libraryMetadataMatchQueueStatusResponse `json:"queue"`
}

type libraryMetadataMatchQueueDetailResponse struct {
	libraryMetadataMatchQueueStatusResponse
	Limit    int                                    `json:"limit"`
	Offset   int                                    `json:"offset"`
	Movies   []libraryMovieMatchQueueEntryResponse  `json:"movies"`
	Series   []librarySeriesMatchQueueEntryResponse `json:"series"`
	RawFiles []libraryRawMatchBacklogEntryResponse  `json:"raw_files"`
	// The list totals are not on the v1 wire; the v2 listener pages on them.
	MovieTotal   int `json:"-"`
	SeriesTotal  int `json:"-"`
	RawFileTotal int `json:"-"`
}

type libraryMovieMatchQueueEntryResponse struct {
	MediaFileID               int             `json:"media_file_id"`
	MediaFolderID             int             `json:"media_folder_id"`
	FilePath                  string          `json:"file_path"`
	FirstQueuedAt             time.Time       `json:"first_queued_at"`
	AvailableAt               time.Time       `json:"available_at"`
	LastAttemptedAt           *time.Time      `json:"last_attempted_at,omitempty"`
	AttemptCount              int             `json:"attempt_count"`
	LastError                 string          `json:"last_error,omitempty"`
	State                     string          `json:"state"`
	FailureKind               string          `json:"failure_kind,omitempty"`
	FailureDetail             json.RawMessage `json:"failure_detail,omitempty"`
	DeterministicAttemptCount int             `json:"deterministic_attempt_count"`
	MatcherRevision           int             `json:"matcher_revision"`
	ParkedAt                  *time.Time      `json:"parked_at,omitempty"`
	UpdatedAt                 time.Time       `json:"updated_at"`
}

type librarySeriesMatchQueueEntryResponse struct {
	MediaFolderID             int             `json:"media_folder_id"`
	ObservedRootPath          string          `json:"observed_root_path"`
	FirstQueuedAt             time.Time       `json:"first_queued_at"`
	AvailableAt               time.Time       `json:"available_at"`
	LastAttemptedAt           *time.Time      `json:"last_attempted_at,omitempty"`
	AttemptCount              int             `json:"attempt_count"`
	LastError                 string          `json:"last_error,omitempty"`
	State                     string          `json:"state"`
	FailureKind               string          `json:"failure_kind,omitempty"`
	FailureDetail             json.RawMessage `json:"failure_detail,omitempty"`
	DeterministicAttemptCount int             `json:"deterministic_attempt_count"`
	MatcherRevision           int             `json:"matcher_revision"`
	ParkedAt                  *time.Time      `json:"parked_at,omitempty"`
	UpdatedAt                 time.Time       `json:"updated_at"`
}

type libraryRawMatchBacklogEntryResponse struct {
	MediaFileID     int        `json:"media_file_id"`
	MediaFolderID   int        `json:"media_folder_id"`
	FilePath        string     `json:"file_path"`
	BaseTitle       string     `json:"base_title,omitempty"`
	BaseYear        int        `json:"base_year,omitempty"`
	BaseType        string     `json:"base_type,omitempty"`
	LastAttemptedAt *time.Time `json:"last_attempted_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

func (h *LibraryHandler) metadataMatchBacklogConfigured() bool {
	return h.folderRepo != nil &&
		(h.MovieMatchQueueRepo != nil || h.SeriesMatchQueueRepo != nil || h.RawMatchBacklogRepo != nil)
}

func (h *LibraryHandler) metadataMatchQueueStatus(ctx context.Context, libraryID int) (libraryMetadataMatchQueueStatusResponse, error) {
	statuses, err := h.metadataMatchQueueStatuses(ctx, []int{libraryID})
	if err != nil {
		return libraryMetadataMatchQueueStatusResponse{LibraryID: libraryID}, err
	}
	return statuses[libraryID], nil
}

func (h *LibraryHandler) metadataMatchQueueStatuses(ctx context.Context, libraryIDs []int) (map[int]libraryMetadataMatchQueueStatusResponse, error) {
	statuses := make(map[int]libraryMetadataMatchQueueStatusResponse, len(libraryIDs))
	for _, libraryID := range libraryIDs {
		statuses[libraryID] = libraryMetadataMatchQueueStatusResponse{LibraryID: libraryID}
	}
	if h.MovieMatchQueueRepo != nil {
		counts, err := h.MovieMatchQueueRepo.CountStatesByFolders(ctx, libraryIDs)
		if err != nil {
			return nil, err
		}
		for libraryID, count := range counts {
			status := statuses[libraryID]
			status.MovieCount = count.Pending + count.Parked
			status.PendingCount += count.Pending
			status.ParkedCount += count.Parked
			statuses[libraryID] = status
		}
	}
	if h.SeriesMatchQueueRepo != nil {
		counts, err := h.SeriesMatchQueueRepo.CountStatesByFolders(ctx, libraryIDs)
		if err != nil {
			return nil, err
		}
		for libraryID, count := range counts {
			status := statuses[libraryID]
			status.SeriesCount = count.Pending + count.Parked
			status.PendingCount += count.Pending
			status.ParkedCount += count.Parked
			statuses[libraryID] = status
		}
	}
	if h.RawMatchBacklogRepo != nil {
		counts, err := h.RawMatchBacklogRepo.CountUnmatchedMatchBacklogByFolders(ctx, libraryIDs, h.rawMatchBacklogMode())
		if err != nil {
			return nil, err
		}
		for libraryID, count := range counts {
			status := statuses[libraryID]
			status.RawFileCount = count
			status.PendingCount += count
			statuses[libraryID] = status
		}
	}
	for libraryID, status := range statuses {
		status.TotalCount = status.MovieCount + status.SeriesCount + status.RawFileCount
		statuses[libraryID] = status
	}
	return statuses, nil
}

func (h *LibraryHandler) rawMatchBacklogMode() scanner.RawMatchBacklogMode {
	if h.TVSeriesRootQueue && h.MovieMatchQueueRepo != nil {
		return scanner.RawMatchBacklogMixed
	}
	if h.TVSeriesRootQueue {
		return scanner.RawMatchBacklogNonSeries
	}
	return scanner.RawMatchBacklogGeneric
}

// --- Library poster handlers ---

// posterExtension returns the file extension for a valid poster content type.
func posterExtension(contentType string) string {
	switch contentType {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	default:
		return ""
	}
}

// --- Provider chain types ---

// chainLevelEntry represents a single entry in a per-level provider chain response.
type chainLevelEntry struct {
	PluginInstallationID int    `json:"plugin_installation_id"`
	CapabilityID         string `json:"capability_id"`
	ProviderSlug         string `json:"provider_slug"`
	Priority             int    `json:"priority"`
	Enabled              bool   `json:"enabled"`
	// Local marks the built-in local metadata provider (NFO text and sidecar
	// artwork), which always runs first. v2 exposes it; the frozen v1 shape
	// does not.
	Local bool `json:"-"`
}

// chainEntryInput is a single entry in a set-chain request.
type chainEntryInput struct {
	PluginInstallationID int    `json:"plugin_installation_id"`
	CapabilityID         string `json:"capability_id"`
	Priority             int    `json:"priority"`
	Enabled              bool   `json:"enabled"`
}

func (h *LibraryHandler) wakeMetadataMatcher(ctx context.Context, libraryID int) {
	if h.MovieMatchQueueRepo != nil {
		if _, err := h.MovieMatchQueueRepo.RetryNowByFolder(ctx, libraryID); err != nil {
			slog.WarnContext(ctx, "wake movie metadata matcher", "component", "api", "library_id", libraryID, "error", err)
		}
	}
	if h.SeriesMatchQueueRepo != nil {
		if _, err := h.SeriesMatchQueueRepo.RetryNowByFolder(ctx, libraryID); err != nil {
			slog.WarnContext(ctx, "wake series metadata matcher", "component", "api", "library_id", libraryID, "error", err)
		}
	}
}

// seedDefaultChain builds a default provider chain from plugin manifest defaults
// for the given content levels. Returns entries for all of them.
func (h *LibraryHandler) seedDefaultChain(ctx context.Context, levels []string) []metadata.ChainEntry {
	entries, err := h.buildDefaultChain(ctx, levels, func(ctx context.Context, pool *pgxpool.Pool, installationID int, capabilityID, level string) (metadata.SeedPlacement, error) {
		return metadata.LookupSeedPlacement(ctx, pool, installationID, capabilityID, level), nil
	})
	if err != nil {
		slog.WarnContext(ctx, "seed chain: failed to list metadata capabilities", "component", "api", "error", err)
		return nil
	}
	return entries
}

// defaultChain is the restore's default chain: unlike the editor's
// seedDefaultChain, a provider whose placement cannot be read fails it, so
// no chain computed from a fallback placement is saved.
func (h *LibraryHandler) defaultChain(ctx context.Context, levels []string) ([]metadata.ChainEntry, error) {
	lookup := h.seedPlacement
	if lookup == nil {
		lookup = metadata.LookupSeedPlacementChecked
	}
	return h.buildDefaultChain(ctx, levels, lookup)
}

// buildDefaultChain builds the default provider chain of the given content
// levels from the enabled metadata providers, placing each with lookup.
func (h *LibraryHandler) buildDefaultChain(ctx context.Context, levels []string, lookup seedPlacementLookup) ([]metadata.ChainEntry, error) {
	if h.ChainRepo == nil {
		return nil, nil
	}

	caps, err := metadata.ListEnabledMetadataCapabilities(ctx, h.ChainRepo.Pool())
	if err != nil {
		return nil, err
	}

	if len(levels) == 0 {
		return nil, nil
	}

	var entries []metadata.ChainEntry
	for _, level := range levels {
		candidates := make([]seedCandidate, 0, len(caps))
		for _, c := range caps {
			p, err := lookup(ctx, h.ChainRepo.Pool(), c.PluginInstallationID, c.CapabilityID, level)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, seedCandidate{
				installationID:   c.PluginInstallationID,
				capabilityID:     c.CapabilityID,
				local:            c.Builtin,
				supportsLevel:    p.SupportsLevel,
				declaredPriority: p.DefaultPriority,
				defaultEnabled:   p.DefaultEnabled,
			})
		}
		entries = append(entries, buildSeededChainEntries(level, candidates)...)
	}

	return entries, nil
}

// seedPlacementLookup resolves where a provider sits in a freshly seeded
// chain at one content level, failing when its manifest cannot be read.
type seedPlacementLookup func(ctx context.Context, pool *pgxpool.Pool, pluginInstallationID int, capabilityID, contentLevel string) (metadata.SeedPlacement, error)

// seedCandidate is a metadata provider under consideration for a freshly seeded
// chain at one content level, carrying the manifest-declared values that decide
// its placement.
type seedCandidate struct {
	installationID   int
	capabilityID     string
	local            bool // builtin-host provider (the local tier): always first
	supportsLevel    bool // provider handles this content level (declared it, or is a legacy catch-all)
	declaredPriority int  // manifest default_priority for this level; 0 = level not declared
	defaultEnabled   bool // manifest default_enabled; false = specialist opts out of auto-enable
}

// buildSeededChainEntries orders the providers for one content level and assigns
// positional priorities. Providers that do not handle this level are dropped
// outright — a single-purpose provider (e.g. audiobook/ebook/manga metadata)
// never clutters a library type it cannot serve. Of the remaining providers, one
// that declares this level (declaredPriority>0) is placed by that priority and
// seeded enabled unless it opted out via default_enabled; a legacy provider that
// declares no levels at all is parked last and disabled. Keeping an opted-out
// provider at its declared priority (rather than forcing it last) means that when
// a user does enable it, it slots in where the manifest intends instead of
// jumping to the top of the chain. A builtin (local) provider goes ahead of all
// of them, as chain resolution runs it.
func buildSeededChainEntries(level string, candidates []seedCandidate) []metadata.ChainEntry {
	ranked := make([]seedCandidate, 0, len(candidates))
	for _, c := range candidates {
		if !c.supportsLevel {
			continue
		}
		if c.declaredPriority > 0 {
			ranked = append(ranked, c)
		} else {
			// Legacy provider that declares no levels — park last, disabled.
			ranked = append(ranked, seedCandidate{installationID: c.installationID, capabilityID: c.capabilityID, local: c.local, supportsLevel: true, declaredPriority: 999, defaultEnabled: false})
		}
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].local != ranked[j].local {
			return ranked[i].local
		}
		return ranked[i].declaredPriority < ranked[j].declaredPriority
	})

	entries := make([]metadata.ChainEntry, len(ranked))
	for i, c := range ranked {
		entries[i] = metadata.ChainEntry{
			PluginInstallationID: c.installationID,
			CapabilityID:         c.capabilityID,
			CapabilityType:       "metadata_provider.v1",
			ContentLevel:         level,
			Priority:             i,
			Enabled:              c.declaredPriority > 0 && c.defaultEnabled,
			Local:                c.local,
		}
	}
	return entries
}

// unmatchedItemResponse represents an item in the unmatched-items list.
type unmatchedItemResponse struct {
	ContentID   string `json:"content_id"`
	Title       string `json:"title"`
	Year        int    `json:"year"`
	ContentType string `json:"content_type"`
	LibraryID   int    `json:"library_id"`
	LibraryName string `json:"library_name"`
	Status      string `json:"status"`
	// IgnoredAt is when an admin marked the item as intentionally unmatched,
	// for the v2 view; it is not part of the v1 document.
	IgnoredAt *time.Time `json:"-"`
}

// ScanControlAvailable reports whether either existing scan execution path exists.
func (h *LibraryHandler) ScanControlAvailable() bool { return h.ScanQueue != nil || h.ingester != nil }
