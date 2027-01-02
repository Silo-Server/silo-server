package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/directconn"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/keptsub"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/playback/parttimeline"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// SessionManagerInterface defines the operations the PlaybackHandler needs
// on the session manager.
type SessionManagerInterface interface {
	StartSession(userID int, profileID string, fileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error)
	StartSessionWithFiles(userID int, profileID string, effectiveFileID int, requestedFileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error)
	// StartSessionWithFilesContext is required rather than probed for at run
	// time: the context is how the reporting client's identity reaches the new
	// session, so an implementation without it would start sessions that
	// silently carry no client name, version, build or channel.
	StartSessionWithFilesContext(ctx context.Context, userID int, profileID string, effectiveFileID int, requestedFileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error)
	UpdateProgress(sessionID string, position float64, isPaused bool) error
	UpdateAudioTrack(sessionID string, audioTrackIndex int, method playback.PlayMethod) error
	UpdateStreamState(sessionID string, state playback.SessionStreamState) error
	MarkPlanCommitted(sessionID string) error
	TouchActivity(sessionID string) error
	// TouchPlayback is required rather than probed for at run time: segments
	// are how an HLS play shows it is still playing, so an implementation
	// without it would release the stream slot of a play that is being watched.
	TouchPlayback(sessionID string, segment int)
	// TouchPosition records a report that shows playback moving, for a client
	// that already has all its media (see playback.SessionManager.TouchPosition).
	TouchPosition(sessionID string, report playback.PositionReport)
	BeginTransport(sessionID string) error
	EndTransport(sessionID string) error
	// WatchTransportStop is required rather than probed for at run time: it is
	// the only thing that can interrupt a single-response transport, so an
	// implementation without it would serve progressive remuxes that no session
	// stop can withdraw.
	WatchTransportStop(sessionID string) (<-chan struct{}, func())
	SetRemoteTransport(sessionID string, remote bool) error
	SetTranscodeNodeURL(sessionID, url string) error
	SetTranscodeRoute(sessionID string, route playback.TranscodeRoute) error
	ApplyReplacement(sessionID string, replacement playback.SessionReplacement) (playback.SessionReplacementRollback, error)
	ApplyReplacementIfRoute(sessionID string, expected playback.TranscodeRoute, replacement playback.SessionReplacement) (playback.SessionReplacementRollback, bool, error)
	RollbackReplacement(sessionID string, rollback playback.SessionReplacementRollback) error
	SetRealtimeConnection(sessionID string, connected bool) error
	SetProgressPersistenceDisabled(sessionID string, disabled bool) error
	StopSession(sessionID string) error
	GetSession(sessionID string) (*playback.Session, error)
}

type transcodePermissionChecker interface {
	CheckTranscodingAllowed(ctx context.Context, userID int, requiresVideoTranscode bool) error
}

type PlaybackItemAccessChecker interface {
	EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
}

type PlaybackEpisodeLookup interface {
	GetByID(ctx context.Context, contentID string) (*models.Episode, error)
}

// PlaybackExtraLookup resolves local extras (media_extras) so their files
// authorize through the parent item, like episodes authorize through their
// series.
type PlaybackExtraLookup interface {
	GetByID(ctx context.Context, contentID string) (*models.MediaExtra, error)
}

type PlaybackSessionSyncer interface {
	SyncNow(ctx context.Context) error
}

// PlaybackSettingsReader reads server settings for playback decisions.
type PlaybackSettingsReader interface {
	Get(ctx context.Context, key string) (string, error)
}

// PlaybackFileVersionFetcher retrieves alternate file versions for a content item.
type PlaybackFileVersionFetcher interface {
	GetByContentID(ctx context.Context, contentID string) ([]*models.MediaFile, error)
	GetByEpisodeID(ctx context.Context, episodeID string) ([]*models.MediaFile, error)
}

// PlaybackProbeEnsurer repairs probe metadata and stamps the H.264 copy-safety
// verdict when it is already known.
//
// It deliberately exposes no blocking variant: a play must never wait on the
// multi-second bitstream scan, so an unknown verdict is planned optimistically
// and resolved behind the play (see PlaybackCopySafetyRacer).
//
// EnsureProbeOnly is declared because this interface is also the type the
// router carries the shared ensurer in when handing it to the catalog and
// chapter-thumbnail services, which repair probe metadata and nothing else.
type PlaybackProbeEnsurer interface {
	EnsureProbeOnly(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error)
	EnsureCopySafetyCached(ctx context.Context, file *models.MediaFile) (*models.MediaFile, error)
}

// PlaybackCopySafetyRacer resolves an unknown H.264 copy-safety verdict out of
// band, after a plan that stream-copies video has already been issued.
// *playback.CopySafetyRace implements it.
type PlaybackCopySafetyRacer interface {
	RaceScanForPlan(fileID int, plan *playback.PlanV3)
}

type PlaybackChapterThumbnailQueuer interface {
	QueuePriorityFileAtPosition(ctx context.Context, fileID int, targetSeconds float64)
}

// SubtitleTrackFactsLoaderV3 loads, for one plan, what reading a file's
// embedded subtitle tracks taught the server (keptsub.Store).
type SubtitleTrackFactsLoaderV3 interface {
	SubtitleTrackFacts(ctx context.Context, file *models.MediaFile) playback.SubtitleTrackFactsV3
}

// SubtitlePrefetcherV3 reads, when a playback starts, the embedded subtitle
// tracks it will likely want (keptsub.Prefetcher).
type SubtitlePrefetcherV3 interface {
	SessionStarted(req keptsub.PrefetchRequest)
	SessionEnded(sessionID string)
}

// PlaybackOriginalLanguageLookup fetches the original language for a content item.
type PlaybackOriginalLanguageLookup interface {
	GetOriginalLanguage(ctx context.Context, contentID string) (string, error)
}

type copySeekAnchorResolver func(
	ctx context.Context,
	ffmpegPath string,
	inputPath string,
	requestedSeekSeconds float64,
	segmentDuration int,
) (float64, int, error)

// transcodeStartResolver is playback.ResolveTranscodeStart's signature.
type transcodeStartResolver func(
	ctx context.Context,
	ffmpegPath string,
	inputPath string,
	requestedSeconds float64,
	durationSeconds float64,
	segmentDuration int,
) (float64, error)

// PlaybackHandler handles playback session HTTP endpoints.
type PlaybackHandler struct {
	Connections *connectionstore.Store
	// DirectState answers one device's direct-connection questions. Nil means
	// no direct state: every request plans as a regular one.
	DirectState directconn.DirectState
	// NodeReceiptKeys returns the node key of the proxy a connection receipt's
	// kid names (node:<id>), and an error for a node that is no keyed proxy.
	// Nil refuses every receipt a proxy signed with its own key; receipts
	// without a kid keep the shared secret.
	NodeReceiptKeys func(nodeID int) (string, error)
	// SourceBitrates sets the connection speed test's target; nil sends none.
	SourceBitrates         SourceBitratePercentiler
	probeTargets           probeTargetCache
	sessionMgr             SessionManagerInterface
	fileResolver           FilePathResolver            // optional; enables stream_url in responses
	StoreProvider          userstore.UserStoreProvider // optional; enables progress/history persistence
	DeviceSightings        *DeviceSightings            // optional; registers the device that starts playback
	WatchScrobbler         PlaybackWatchScrobbler
	StableIdentityResolver *watchstate.StableIdentityResolver
	CompletionObserver     watchstate.CompletionObserver // optional; auto-removes watched items from the watchlist
	signalsNotifier        SignalsChangedNotifier
	AdminStore             PlaybackAdminStore    // optional; enables admin playback history/live session cleanup
	SessionSyncer          PlaybackSessionSyncer // optional; enables immediate session sync to shared admin view
	EventsHub              *evt.Hub
	// LifecycleEncoder and LifecycleViews render and read the session.*
	// events on the admin sessions channel; without both, no lifecycle
	// transition is announced.
	LifecycleEncoder PlaybackLifecycleEncoder
	LifecycleViews   PlaybackLifecycleViews
	// LiveRowJSON renders a session as the live row a sync would store for
	// it (worker.SessionSyncRowJSON), for a start announced before a sync.
	LiveRowJSON   func(*playback.Session) (json.RawMessage, error)
	MissingMarker MissingFileMarker
	NodePlanner   nodepool.SessionPlanner // optional; enables proxy/transcode node selection
	JWTSecret     string                  // needed for signing stream tokens
	// StreamTokens mints and verifies stream tokens in both formats; the
	// Ed25519 one only for a proxy that verifies it (stream_tokens.go). Nil
	// keeps every token HS256 under JWTSecret.
	StreamTokens *auth.StreamTokens
	// NodeKeys signs calls to transcode nodes with each node's own key.
	NodeKeys nodeauth.Keyring
	// SourceGrants grants transcode nodes the source of each start and move;
	// nil sends none.
	SourceGrants    nodesource.FileGranter
	StreamTelemetry *streamtelemetry.Registry // local observation-only telemetry
	// StreamDeny revokes a session's stream tokens before they expire (see
	// docs/architecture/restart-resilient-playback.md). Nil-safe: without Redis
	// a stopped session keeps serving from a valid token until the token expires.
	StreamDeny *playback.StreamDeny
	// InstallationID is diagnostics.ServerInstanceID; v2 playback mutations
	// carry it and are refused when it differs. Empty leaves v2 unconfigured.
	InstallationID string
	// ReportingNode identifies this API node on finalized admin playback
	// history rows when the session itself does not carry one recovered from
	// playback_sessions_sync.
	ReportingNode string
	// RemoteHistoryEnabled is set when this server coordinates Remote devices.
	RemoteHistoryEnabled bool
	// WatchTogetherAvailable is set when the room service and authenticated
	// socket are wired, so capability discovery reflects their dependencies.
	WatchTogetherAvailable bool
	WatchPartyRooms        partyRoomReader
	partyPreparations      sync.Map      // local session IDs, until the first advancing frame or stop
	partyPrepared          chan struct{} // tells the preparation sweep that partyPreparations gained one
	// progressSideEffectLocks serializes v2 progress side effects per session
	// (see persistProgressV2).
	progressSideEffectLocks sync.Map
	// realtimeResultQueues orders completed realtime command results per
	// session off the socket reader (see runRealtimeResult).
	realtimeResultMu     sync.Mutex
	realtimeResultQueues map[string]*realtimeResultQueue
	// ProxyGrantStore hands a proxy the recipe it serves a header-authenticated
	// session from. Optional: without it (or without Redis behind it) an attempt
	// that negotiated authorized_media_origins_v1 simply stays on the API origin.
	ProxyGrantStore recipeCardStoreV3
	// NodeRecipeStore hands a transcode node the recipe it rebuilds a
	// header-authenticated remote transcode from after its own restart, keyed by
	// the transport id the node serves it under. It is also the active authority
	// for transcode-executed progressive remuxes, whose signed tokens otherwise
	// outlive a node's in-memory stop fence. Without a usable store those remuxes
	// use another legal route; tokenless HLS sessions replan instead of recovering.
	NodeRecipeStore recipeCardStoreV3
	// SessionRecipeStore keeps the committed recipe of every native session,
	// keyed by playback session id, so this server (after a restart, or any
	// replica) can rebuild one from a request that carries no stream token. See
	// playback_session_recipe.go. Without Redis behind it a header-authenticated
	// session answers 404 after a restart and the client starts a new attempt,
	// and a control ticket waits for a media request to rebuild the session.
	SessionRecipeStore sessionRecipeStoreV3
	ItemAccess         PlaybackItemAccessChecker // optional; enables file authorization checks
	// FileNamesVisible reports whether the caller may see file names
	// (ItemsHandler.CanViewFilePaths). Optional: without it no caller does, and
	// an untitled external subtitle is labeled by its language.
	FileNamesVisible   func(context.Context) bool
	EpisodeLookup      PlaybackEpisodeLookup // optional; resolves episode files to their series
	ExtraLookup        PlaybackExtraLookup   // optional; resolves extras files to their parent item
	OriginalLangLookup PlaybackOriginalLanguageLookup
	// AdminDefaults is the node's shared cached snapshot of server settings
	// (including playback progress thresholds). Optional; nil falls back to
	// SettingsRepo.
	AdminDefaults      *config.AdminDefaults
	SettingsRepo       PlaybackSettingsReader     // optional; reads server settings (e.g., allow_4k_transcode)
	FileVersionFetcher PlaybackFileVersionFetcher // optional; queries sibling file versions for 4K guard
	ProbeEnsurer       PlaybackProbeEnsurer       // optional; repairs missing probe metadata on demand
	// StreamEnds stores where a transcode found a file's media ends; nil
	// stores nothing.
	StreamEnds *playback.StreamEndRecorder
	// CopySafetyRacer resolves an unknown H.264 copy-safety verdict behind an
	// already-issued stream-copy plan. Optional: without it an unknown verdict
	// stays unknown, and strict web decoders and downloads treat the file as
	// copy-safe.
	CopySafetyRacer        PlaybackCopySafetyRacer
	ChapterThumbnailQueuer PlaybackChapterThumbnailQueuer
	IntroAnalyzer          PlaybackEpisodeAnalyzer
	IntroRepository        PlaybackIntroEligibilityChecker
	MarkerRegistry         *markers.Registry
	MarkerPopulation       MarkerPopulationService
	MarkerUpdateNotifier   PlaybackMarkerUpdateNotifier
	MarkerLazyContext      context.Context
	MarkerLazyInFlight     sync.Map
	SubtitleRepo           subtitles.Repository       // optional; enables downloaded subtitles in playback
	SubtitleTrackFacts     SubtitleTrackFactsLoaderV3 // optional; what reading embedded tracks taught the server, for native_embedded limitations
	SubtitlePrefetch       SubtitlePrefetcherV3       // optional; reads the subtitle tracks a playback will likely want, at its start
	RealtimeHub            *playback.RealtimeHub
	CommandTracker         *playback.CommandTracker
	CommandDispatcher      *playback.CommandDispatcher
	// PlaybackConfig returns the current playback config (ffmpeg path,
	// hwaccel, transcode dir). Wired to the live config in integrated mode
	// so admin changes apply to newly started transcodes. Read it through
	// playbackConfig(), which falls back to defaults when unset.
	PlaybackConfig func() config.PlaybackConfig
	FFmpegLogSink  playback.FFmpegLogSink
	copySeekAnchor copySeekAnchorResolver
	// plannedCopySeconds is a test seam; nil uses playback.PlannedCopySeconds.
	plannedCopySeconds func(context.Context, playback.TranscodeOpts) float64
	// transcodeStart is a test seam; nil uses playback.ResolveTranscodeStart.
	transcodeStart transcodeStartResolver
	// autoTranscodePipelineV3 is a test seam for the hw_accel=auto fallback
	// pipeline; nil uses playback.NewAutoTranscodePipeline.
	autoTranscodePipelineV3 func(context.Context, playback.TranscodeOpts) *playback.AutoTranscodePipeline
	// beforeIdentityLifecycleLockV3 is a test seam for proving that identity
	// route authority remains unpublished until the shared lifecycle boundary.
	beforeIdentityLifecycleLockV3 func()
	realtimeCommandMu             sync.Mutex
	realtimeCommands              map[string]playbackCommandRecord
	// realtimeResultWaiters holds the commands an administrator request is
	// waiting on a player's result for, keyed by session and command
	// (playback_realtime.go). Guarded by realtimeCommandMu.
	realtimeResultWaiters map[realtimeResultKey]chan playback.RealtimeResultStatus
	// tm owns the transcode-session lifecycle (live map, recipe cards, and
	// restart reconstruct) shared with the jellycompat handler. The handler
	// delegates all transcode-session and recipe operations to it.
	tm *playback.TranscodeManager
	// PlanStoreV3 owns the short-lived protocol-v3 control-plane state. Router
	// wiring replaces the in-memory default with PostgreSQL in integrated mode.
	PlanStoreV3          playback.PlanStoreV3
	v3RegistryMu         sync.Mutex
	v3Registry           *playback.TransformationRegistryV3
	v3RegistryProbe      func(context.Context, string, tonemap.Capabilities) (*playback.TransformationRegistryV3, error)
	v3ToneMapProbe       func(context.Context, string, string, string) (tonemap.ProbeResult, error)
	v3RouteNodeProbe     func(context.Context, string) bool // nil: probeRouteNodeV3
	v3NodeCapabilitiesMu sync.Mutex
	v3NodeCapabilities   map[v3NodeCapabilityKey]v3NodeCapabilityCache
	v3NodeCapFlight      singleflight.Group
	// v3NodeProbeBudgets holds what each node last said a capability read of it
	// costs, guarded by v3NodeCapabilitiesMu. It is kept apart from the
	// inventory above because the two are invalidated for different reasons: an
	// acceleration change makes the inventory wrong and the next read slow,
	// while how long that node takes to answer is unchanged. See
	// remoteToneMapProbeTimeoutV3.
	v3NodeProbeBudgets map[string]time.Duration
	// v3NodeCapabilityInvalidations counts invalidations per node URL, guarded
	// by v3NodeCapabilitiesMu. A probe that started before the count moved
	// describes hardware the health sweep has already reported as changed, so
	// its result must not be installed. See RefreshNodeCapabilitiesV3.
	v3NodeCapabilityInvalidations map[string]uint64
	// v3NodeCapabilityRefresh holds the nodes with a background refresh in
	// flight, one at a time each. Guarded by v3NodeCapabilitiesMu, the same
	// lock as the invalidation counter, so a refresh cannot release its slot in
	// between an invalidation and that invalidation's claim on it.
	v3NodeCapabilityRefresh map[v3NodeCapabilityKey]struct{}
	v3EventOnce             sync.Once
	v3EventQueue            chan playback.RouteEventRecordV3
	v3StartEffectsOnce      sync.Once
	v3StartEffectsQueue     chan playbackStartSideEffectsV3
	v3StartEffectsMu        sync.Mutex
	v3StartEffectsPending   map[string]*playbackStartSideEffectsStateV3
	v3AudioPreferenceMu     sync.Mutex
	v3ReplanMu              sync.Mutex
	v3ReplanLocks           map[string]*v3ReplanLock
	v3ReplanSlotsOnce       sync.Once
	v3ReplanSlots           chan struct{}
	v3DirectPreflights      map[directDeviceV3]*directPreflightV3
	v3DirectLookups         int // active preliminary reads, guarded by v3ReplanMu
	v3EventRateMu           sync.Mutex
	v3EventRates            map[string]v3EventRate
	// pausedTimeoutSetting caches the paused-session timeout the lifecycle
	// sweep enforces; built on first use from SettingsRepo.
	pausedTimeoutOnce    sync.Once
	pausedTimeoutSetting *config.CachedSetting[time.Duration]
	// lifecycleCursor is the session id the lifecycle sweep's next candidate
	// page starts after; "" starts over. Only the sweep uses it.
	lifecycleCursor string
	// pausedTimeoutCursor is where the paused timeout's next candidate page
	// starts; nil starts from the oldest pause.
	pausedTimeoutCursorMu sync.Mutex
	pausedTimeoutCursor   *pausedTimeoutCursor
	// leftBehindCursor is the session id the left-behind sweep's next page
	// starts after; "" starts over. Only the sweep uses it.
	leftBehindCursor string
}

type PlaybackWatchScrobbler interface {
	ScrobbleStart(ctx context.Context, event watchsync.ScrobbleEvent) error
	ScrobblePause(ctx context.Context, event watchsync.ScrobbleEvent) error
	ScrobbleStop(ctx context.Context, event watchsync.ScrobbleEvent) error
	// SaveSpannedStop stores the stop of another episode of a multi-episode
	// file that ScrobbleStop sends later.
	SaveSpannedStop(ctx context.Context, event watchsync.ScrobbleEvent) error
}

type sessionExpirationHookAdder interface {
	AddExpirationHook(func(*playback.Session))
}

type sessionFinishHookAdder interface {
	AddFinishHook(func(context.Context, *playback.Session))
}

// NewPlaybackHandler creates a new PlaybackHandler backed by the given
// session manager. Pass optional FilePathResolver to enable stream_url
// and subtitle_urls in start playback responses.
func NewPlaybackHandler(sessionMgr SessionManagerInterface, opts ...FilePathResolver) *PlaybackHandler {
	h := &PlaybackHandler{
		sessionMgr:       sessionMgr,
		realtimeCommands: make(map[string]playbackCommandRecord),
		partyPrepared:    make(chan struct{}, 1),
		tm:               playback.NewTranscodeManager(),
		PlanStoreV3:      playback.NewMemoryPlanStoreV3(),
	}
	if len(opts) > 0 {
		h.fileResolver = opts[0]
	}
	// Wire the shared transcode manager with closures so it reads the handler's
	// (often late-set) config/store/secret fields lazily at call time, avoiding a
	// field-ordering hazard during router setup.
	h.tm.NodeKeysFn = func() nodeauth.Keyring { return h.NodeKeys }
	h.tm.NodeRecipesFn = func() playback.NodeRecipeDeleter {
		deleter, _ := h.NodeRecipeStore.(playback.NodeRecipeDeleter)
		return deleter
	}
	h.tm.LogSinkFn = func() playback.FFmpegLogSink { return h.FFmpegLogSink }
	h.tm.Config = func() playback.TranscodeRuntimeConfig {
		c := h.playbackConfig()
		return playback.TranscodeRuntimeConfig{
			TranscodeDir:            c.TranscodeDir,
			FFmpegPath:              c.FFmpegPath,
			HWAccel:                 c.HWAccel,
			HWDevice:                c.HWDevice,
			TranscodePreset:         c.TranscodePreset,
			SegmentRetentionSeconds: c.SegmentRetentionSeconds,
		}
	}
	h.tm.StartThrottler = func(ctx context.Context, ts *playback.TranscodeSession) {
		h.maybeStartThrottler(ctx, ts)
	}
	h.tm.RestoreReconstructedClient = h.restoreReconstructedClient
	h.tm.StreamEndsFn = func() *playback.StreamEndRecorder { return h.StreamEnds }
	h.tm.RestoreReconstructedWatch = h.restoreReconstructedWatch
	h.tm.TrackPartyPreparation = h.trackPartyPreparation
	if reg, ok := sessionMgr.(interface {
		RegisterReconstructed(s *playback.Session) *playback.Session
		RegisterReconstructedWithLimits(ctx context.Context, s *playback.Session) (*playback.Session, error)
	}); ok {
		h.tm.Sessions = reg
	}
	if adder, ok := sessionMgr.(sessionExpirationHookAdder); ok {
		adder.AddExpirationHook(h.handleExpiredSession)
	}
	if adder, ok := sessionMgr.(sessionFinishHookAdder); ok {
		adder.AddFinishHook(h.handleFinishedSession)
	}
	if adder, ok := sessionMgr.(interface{ AddLifecycleHooks(playback.LifecycleHooks) }); ok {
		adder.AddLifecycleHooks(playback.LifecycleHooks{Started: h.SessionStarted, PauseReported: h.SessionPauseReported})
	}
	return h
}

// TranscodeManager returns the shared transcode/reconstruct manager so sibling
// handlers (e.g. StreamHandler) can reuse the same recipe-card store, live
// transcode map, and reconstruct front door rather than wiring a second one.
func (h *PlaybackHandler) TranscodeManager() *playback.TranscodeManager {
	return h.tm
}

// SetSignalsChangedNotifier configures where changes to a profile's
// recommendation signals are reported. Without it they are not reported.
func (h *PlaybackHandler) SetSignalsChangedNotifier(notifier SignalsChangedNotifier) {
	h.signalsNotifier = notifier
}

// playbackConfig returns the current playback config, falling back to the
// same defaults as config loading (transcode enabled, temp transcode dir)
// when no provider is wired (tests, minimal setups).
func (h *PlaybackHandler) playbackConfig() config.PlaybackConfig {
	if h.PlaybackConfig != nil {
		return h.PlaybackConfig()
	}
	return config.PlaybackConfig{
		TranscodeEnabled: true,
		TranscodeDir:     filepath.Join(os.TempDir(), "silo-transcode"),
		Routing:          config.DefaultPlaybackRoutingPolicy(),
	}
}

// CleanupOrphanedTranscodes removes stale per-session temp directories for
// transcodes that are no longer tracked in memory, sparing dirs whose recipe
// card still exists. Delegates to the shared transcode manager.
func (h *PlaybackHandler) CleanupOrphanedTranscodes() (int, error) {
	return h.tm.CleanupOrphanedTranscodes()
}

// playbackThresholds reads the watched and min-resume threshold settings.
// Zero values mean "use defaults".
func (h *PlaybackHandler) playbackThresholds(ctx context.Context) userstore.ProgressThresholds {
	if h.AdminDefaults != nil {
		return userstore.ThresholdsFromSettings(ctx, h.AdminDefaults)
	}
	return userstore.ThresholdsFromSettings(ctx, h.SettingsRepo)
}

// playbackThresholdsForFile is playbackThresholds with file's end credits,
// for session's position measured on a timeline of duration seconds. The
// credits count only when file is the one session streams and the timeline is
// that file's own. A session that streams another file than the one it loaded,
// such as a lower-bitrate version or the next part of a multipart title, one
// whose streamed file is unknown (a detached Jellyfin stop that only guessed
// its version), or a longer timeline such as a whole audiobook, keeps the
// percentage rule.
func (h *PlaybackHandler) playbackThresholdsForFile(ctx context.Context, session *playback.Session, file *models.MediaFile, duration float64) userstore.ProgressThresholds {
	t := h.playbackThresholds(ctx)
	if file == nil || duration != float64(file.Duration) {
		return t
	}
	if session != nil && (session.MediaFileID != file.ID && (session.MediaFileID > 0 || session.RequestedMediaFileID > 0) ||
		session.TimelineDuration > 0 && session.TimelineDuration != duration) {
		return t
	}
	t.CreditsStartSeconds = markers.CreditsLimitsForFile(file).EndCreditsStart(models.EffectiveMarkerSegments(file), duration)
	return t
}

// --- Request/Response types ---

func semanticPlayMethod(s *playback.Session) playback.PlayMethod {
	if s == nil {
		return ""
	}
	if s.BasePlayMethod != "" {
		return s.BasePlayMethod
	}
	return s.PlayMethod
}

// reconstructTransportForServe rebuilds a lost local transport from the token
// recipe for the manifest and segment serve routes. A nil card yields a nil
// result, which is the caller's not-found: to a client, a recipe it cannot
// present and a recipe that no longer rebuilds are the same thing.
// Return the rebuild error so the serve handler can distinguish a lost
// plan, a temporary read failure and a tone-map refusal from a plain miss.
func (h *PlaybackHandler) reconstructTransportForServe(ctx context.Context, sessionID string, requestedSegment int, card *playback.RecipeCard) (*playback.TranscodeSession, error) {
	if card == nil {
		return nil, nil
	}
	runtime, err := h.tm.ReconstructTranscodeWithError(ctx, sessionID, requestedSegment, *card)
	// A stop or an expiry since the request loaded the session found no
	// transcode to close, and nothing else would close this one.
	if runtime != nil && h.tm.CloseTranscodeSessionIfSessionGone(sessionID, runtime, func() bool { return h.hasLiveSessionV3(sessionID) }) {
		return nil, nil
	}
	return runtime, err
}

// ensurePlaybackProbe repairs probe metadata and stamps the H.264 copy-safety
// verdict when it is already known. It never runs the bitstream scan: an
// unknown verdict plans optimistically (the planner reads nil MultiplePPS as
// "copy is allowed") and is resolved asynchronously once the plan is issued, so
// starting playback never waits on a multi-second read of the source.
func (h *PlaybackHandler) ensurePlaybackProbe(ctx context.Context, file *models.MediaFile) *models.MediaFile {
	if h == nil || h.ProbeEnsurer == nil || file == nil {
		return file
	}
	repaired, err := h.ProbeEnsurer.EnsureCopySafetyCached(ctx, file)
	if err != nil {
		slog.WarnContext(ctx, "playback probe repair failed", "component", "api", "file_id", file.ID, "path", file.FilePath, "error", err)
		return file
	}
	if repaired != nil {
		return repaired
	}
	return file
}

// streamTokenParam names the signed stream token on the native integrated
// serve path. The token is the durable reconstruction descriptor: a front-end
// that lost its in-memory session rebuilds from it. Progressive URLs carry it
// as a query parameter. HLS URLs carry it as a path segment
// (transcodeManifestURL), because a playlist's relative URIs inherit the path
// but not the query: echoed onto every segment line, the ~1 KB token turned a
// two-hour title's media playlist into several MB, past the 4 MiB Roku accepts
// and re-fetched about once a second. A session whose client negotiated
// hls_variable_substitution_v1, or whose output is a Cast receiver, keeps the
// query form (transcodeManifestURL).
// The proxy/node path keeps the token in the URL path too (see the proxy
// server).
const streamTokenParam = "st"

// streamTokenFromRequest returns the stream token a native serve request
// carries, from the HLS route's path segment or else the query.
func streamTokenFromRequest(r *http.Request) string {
	return apimw.StreamReference(r)
}

// transcodeManifestURL is the API-local HLS manifest URL of a session. A
// non-empty token rides the path, /playback/transcode/{id}/st/{token}/, so the
// playlist's relative segment, init and rendition URIs resolve under it and
// every request they make carries the token without the playlist repeating
// it. A URL that carries the token as ?st= (one issued before this form) is
// still served, and its playlist still echoes the query onto every URI.
//
// queryToken keeps the ?st= form (mediaAuthModeV3.hlsQueryStreamToken). A
// session whose client negotiated hls_variable_substitution_v1 keeps it: its
// playlist already names the token once (EXT-X-DEFINE), and such a client may
// tell two plans of one stream apart by their URL with only that query
// removed, so a token in the path would make each re-signed plan read as
// another stream. A session whose output is a Cast receiver keeps it too: the
// Cast sender takes the token it signs sidecar subtitle URLs with from the
// plan URL's query, so the path form would leave the receiver's subtitles
// unauthorized. Without the feature, its playlists repeat the query on every
// URI.
func transcodeManifestURL(sessionID, token string, queryToken bool) string {
	if token == "" {
		return fmt.Sprintf("/playback/transcode/%s/master.m3u8", sessionID)
	}
	if queryToken {
		return appendStreamToken(fmt.Sprintf("/playback/transcode/%s/master.m3u8", sessionID), token)
	}
	return streamtoken.HLSReferencePath(sessionID, token) + "/master.m3u8"
}

// signSessionToken mints a stream token carrying the session's full
// reconstruction recipe. Returns "" when no signing secret is configured
// (reconstruct effectively disabled, e.g. in tests), or when the attempt
// negotiated header-authenticated media.
//
// requireMediaAuth is the attempt's negotiated media-auth mode, threaded from
// the session/recipe state the caller holds. It is refused here, at the mint,
// rather than only at the call sites that build URLs: a token that is never
// signed cannot leak into a client-visible URL by way of a builder that forgot
// to ask. Call sites keep their own checks as defense in depth.
//
// The token is the shared-secret HS256 one, for media this server serves
// itself; signSessionTokenFor mints the token a client presents to a proxy.
func (h *PlaybackHandler) signSessionToken(card playback.RecipeCard, requireMediaAuth bool) string {
	return h.signSessionTokenFor(nil, card, requireMediaAuth)
}

// markerNamesLiveNodeTransportV3 reports whether a request whose
// silo_transport differs from this copy's generation names a node transport
// of the session that still runs. Without session affinity, this replica's
// copy can miss a replan another replica made onto a transcode node (#4601):
// it keeps its own generation while the client's current player names the
// node transport, and the serve handler relays that player to the node.
// Every teardown and replan deletes a node transport's stored recipe before
// stopping it, so a stored recipe marks the transport current. A copy with a
// node or local runtime of its own never relays, so it keeps the refusal.
func (h *PlaybackHandler) markerNamesLiveNodeTransportV3(r *http.Request, session *playback.Session) bool {
	if session.TranscodeNodeURL != "" || h.tm.GetTranscodeSession(session.ID) != nil {
		return false
	}
	marker := r.URL.Query().Get(playback.TransportQueryParam)
	return marker != "" && h.storedTransportNodeV3(r, session, session.ID+"-"+marker) != ""
}

// loadTranscodeServeSession resolves the playback Session for the transcode
// manifest/segment serve routes while keeping stream-token verification off the
// hot path. A V3 session that negotiated header-authenticated media requires a
// live authenticated owner on every request; a legacy session retains its UUID
// bearer behavior. The overwhelmingly common case is a live in-memory session,
// which needs no token at all, so the cheap GetSession lookup runs first and the
// (HMAC + JSON) token decode is performed only when the session cannot serve by
// itself: on a not-found miss where a reconstruct is required, and on a live
// session with no runtime, where any valid recipe card (plain or tone-mapped)
// joins the manager's atomic playback+runtime reconstruction operation. On the
// miss it delegates to the shared LoadOrReconstructSession front door so
// reconstruct/ownership semantics stay identical. The returned card (nil on the
// live-session path when no token is presented) is the decoded recipe the
// caller's own reconstruct branch consumes.
func (h *PlaybackHandler) loadTranscodeServeSession(r *http.Request, sessionID string, requestedSegment int) (*playback.Session, playback.SessionLoadStatus, *playback.RecipeCard, *streamtoken.Claims, error) {
	requestUserID := apimw.GetUserID(r.Context())
	// A denied session is over everywhere: neither the live entry nor a valid
	// token may serve or reconstruct it.
	if h.StreamDeny.Denied(r.Context(), sessionID) {
		return nil, playback.SessionUnavailable, nil, nil, errPlaybackSessionEnded
	}
	session, err := h.sessionMgr.GetSession(sessionID)
	if err == nil {
		// Defense in depth: LoadOrReconstructSession enforces the same rule for
		// every serve handler, but this fast path never reaches it.
		if session.RequireMediaAuthorization && requestUserID == 0 {
			return nil, playback.SessionUnauthorized, nil, nil, nil
		}
		// Live session: secure transports require a user above; legacy bearer
		// routes allow zero. Either way, a present but mismatched identity is
		// forbidden. No token verification on this hot path.
		if requestUserID != 0 && session.UserID != requestUserID {
			return nil, playback.SessionForbidden, nil, nil, nil
		}
		// A request from a superseded plan's playlist must not drive the
		// current transport: no wait, restart, relay or reconstruct.
		if playback.TransportSuperseded(session.ID, session.TransportGeneration, r.URL.Query()) &&
			!h.markerNamesLiveNodeTransportV3(r, session) {
			return nil, playback.SessionUnavailable, nil, nil, errPlaybackTransportSuperseded
		}
		// A non-API or incomplete route is returned to the handler for the
		// committed-egress guard below. Do not rebuild a local runtime first:
		// even discarded output would cross the route's execution boundary.
		if nativeAPIEgressStatusV3(session.RoutingWorkload, session.RoutingExecution, session.RoutingEgress) != 0 {
			return session, playback.SessionLoaded, nil, nil, nil
		}
		if session.TranscodeNodeURL == "" && h.tm.GetTranscodeSession(sessionID) == nil {
			// A live session whose runtime died can recover from the client's
			// recipe token. Tone-mapped cards may back a provisional capability
			// reconstruction; plain cards just respawn the encode. Either way the
			// atomic playback+runtime operation is the same front door.
			card, claims := h.verifiedStreamCard(streamTokenFromRequest(r), sessionID)
			h.withRecordedRenditionTracksV3(r.Context(), card)
			if card == nil && session.RequireMediaAuthorization {
				var recipeErr error
				if card, recipeErr = h.storedSessionRecipeV3(r.Context(), sessionID, requestUserID); recipeErr != nil {
					return nil, playback.SessionLoadFailed, nil, nil, recipeErr
				}
			}
			if card != nil && nativeAPIEgressStatusV3(card.RoutingWorkload, card.RoutingExecution, card.RoutingEgress) != 0 {
				// The live session may have been replanned since this token was
				// issued. Its API assignment is authoritative; a stale proxy card
				// cannot revive the old runtime on this origin.
				return session, playback.SessionLoaded, nil, nil, nil
			}
			if card != nil {
				if card.TranscodeNodeURL != "" {
					if !movedHereFromCardNode(session, *card) {
						// The card runs on a node this copy does not know
						// about: another replica replanned the session there.
						// The serve handler relays to the card's node; nothing
						// is rebuilt here (#4601).
						return session, playback.SessionLoaded, card, claims, nil
					}
					// This copy moved the card's transport off its node to
					// this server, and the client still presents the token
					// minted for that node. The local runtime was lost since:
					// rebuild it here, as the move did.
					local := localTranscodeCard(*card)
					card = &local
				}
				session, _, status, reconstructErr := h.tm.LoadOrReconstructTranscodeWithError(r.Context(), h.sessionMgr.GetSession, sessionID, requestUserID, requestedSegment, card)
				return session, status, card, claims, reconstructErr
			}
		}
		return session, playback.SessionLoaded, nil, nil, nil
	}
	if !errors.Is(err, playback.ErrSessionNotFound) {
		return nil, playback.SessionLoadFailed, nil, nil, nil
	}
	// Genuine miss (e.g. after a restart): now — and only now — pay for the token
	// decode so the recipe is available for reconstruction. A header-authenticated
	// session carries no token; its recipe is the server-side recovery card.
	card, claims := h.verifiedStreamCard(streamTokenFromRequest(r), sessionID)
	h.withRecordedRenditionTracksV3(r.Context(), card)
	if card == nil {
		var recipeErr error
		if card, recipeErr = h.storedSessionRecipeV3(r.Context(), sessionID, requestUserID); recipeErr != nil {
			return nil, playback.SessionLoadFailed, nil, nil, recipeErr
		}
	}
	if card != nil {
		if routeStatus := nativeAPIEgressStatusV3(card.RoutingWorkload, card.RoutingExecution, card.RoutingEgress); routeStatus != 0 {
			return nil, playback.SessionUnavailable, card, claims, &nativeRouteBindingErrorV3{status: routeStatus}
		}
	}
	// A tone-mapped or keyframe-planned rebuild can fail for a reason the
	// player has to hear (a terminal tone-map verdict, a playlist that can no
	// longer be rebuilt). The atomic path rebuilds the runtime with the
	// session and removes the session again when it can't, so a failed
	// rebuild doesn't hold a stream slot and its error reaches the client.
	if card != nil && (card.ToneMapMode != "" || card.KeyframePlaylist) {
		session, _, status, reconstructErr := h.tm.LoadOrReconstructTranscodeWithError(r.Context(), h.sessionMgr.GetSession, sessionID, requestUserID, requestedSegment, card)
		return session, status, card, claims, reconstructErr
	}
	session, status := h.tm.LoadOrReconstructSession(r.Context(), h.sessionMgr.GetSession, sessionID, requestUserID, card)
	return session, status, card, claims, nil
}

// requireNativeAPIEgressV3 enforces the origin frozen into a v3 playback
// assignment. Empty assignments predate node routing and remain API-compatible;
// a partially populated assignment is a failed commit and must not fail open.
func requireNativeAPIEgressV3(w http.ResponseWriter, workload, execution, egress string) bool {
	status := nativeAPIEgressStatusV3(workload, execution, egress)
	if status == 0 {
		return true
	}
	writeNativeRouteStatusV3(w, status)
	return false
}

func writeNativeRouteStatusV3(w http.ResponseWriter, status int) {
	switch status {
	case http.StatusConflict:
		writeError(w, status, "playback_route_unbound", "Request a new playback plan before serving media")
	default:
		writeError(w, status, string(noderouting.OutcomePolicyUnsatisfied), "The media request does not match the route bound by the playback plan")
	}
}

func nativeAPIEgressStatusV3(workload, execution, egress string) int {
	workload = strings.TrimSpace(workload)
	execution = strings.TrimSpace(execution)
	egress = strings.TrimSpace(egress)
	if workload == "" && execution == "" && egress == "" {
		return 0
	}
	if workload == "" || execution == "" || egress == "" {
		return http.StatusConflict
	}
	if egress != string(noderouting.EgressAPI) {
		return http.StatusServiceUnavailable
	}
	return 0
}

func requireNativeSessionAPIEgressV3(w http.ResponseWriter, session *playback.Session) bool {
	if session == nil {
		return false
	}
	return requireNativeAPIEgressV3(w, session.RoutingWorkload, session.RoutingExecution, session.RoutingEgress)
}

func requireNativeRecipeAPIEgressV3(w http.ResponseWriter, card *playback.RecipeCard) bool {
	if card == nil {
		return true
	}
	return requireNativeAPIEgressV3(w, card.RoutingWorkload, card.RoutingExecution, card.RoutingEgress)
}

type nativeRouteBindingErrorV3 struct {
	status int
}

func (e *nativeRouteBindingErrorV3) Error() string {
	return "media request does not match its bound playback route"
}

func writeNativeRouteBindingErrorV3(w http.ResponseWriter, err error) bool {
	var routeErr *nativeRouteBindingErrorV3
	if !errors.As(err, &routeErr) {
		return false
	}
	writeNativeRouteStatusV3(w, routeErr.status)
	return true
}

func attachPlaybackSession(ctx context.Context, session *playback.Session, claims *streamtoken.Claims) {
	if session == nil {
		return
	}
	startedAt := session.StartedAt
	startedSource := streamtelemetry.StartedAtSourceSession
	tokenIssuedAt := time.Time{}
	tokenSource := streamtelemetry.TokenIssuedAtSourceNone
	if claims != nil {
		if resolved, source := claims.StartedAt(); !resolved.IsZero() {
			switch source {
			case streamtoken.StartedAtSourceClaim:
				startedAt = resolved
				startedSource = streamtelemetry.StartedAtSourceClaim
			case streamtoken.StartedAtSourceIssuedAt:
				if startedAt.IsZero() {
					startedAt = resolved
					startedSource = streamtelemetry.StartedAtSourceIssuedAt
				}
			}
		}
		if claims.IssuedAt != nil {
			tokenIssuedAt = claims.IssuedAt.Time
			tokenSource = streamtelemetry.TokenIssuedAtSourceVerified
		}
	}
	streamtelemetry.Attach(ctx, streamtelemetry.Attachment{Subject: streamtelemetry.UserSubject(session.UserID),
		ProfileID: session.ProfileID, SessionID: session.ID, MediaFileID: session.MediaFileID,
		PlayMethod: string(session.PlayMethod), StartedAt: startedAt, StartedAtSource: startedSource,
		TokenIssuedAt: tokenIssuedAt, TokenIssuedAtSource: tokenSource})
}

func attachTransfer(ctx context.Context, userID int, profileID string, mediaFileID int) {
	streamtelemetry.Attach(ctx, streamtelemetry.Attachment{Subject: streamtelemetry.UserSubject(userID),
		ProfileID: profileID, MediaFileID: mediaFileID, StartedAtSource: streamtelemetry.StartedAtSourceFirstSeen,
		TokenIssuedAtSource: streamtelemetry.TokenIssuedAtSourceNone})
}

// appendStreamToken adds the ?st=<token> parameter to a native serve URL.
func appendStreamToken(rawURL, token string) string {
	if token == "" {
		return rawURL
	}
	sep := "?"
	if strings.ContainsRune(rawURL, '?') {
		sep = "&"
	}
	return rawURL + sep + streamTokenParam + "=" + token
}

// playbackStreamURL builds the native serve URL for a session and appends an
// identity stream token so a direct-play/remux session survives a restart (the
// client re-supplies its byte position). Transcode sessions are told which URL
// to play by their v3 plan; the URL here is an informational placeholder that
// the plan's delivery URL supersedes.
//
// A session that requires media authorization gets the bare relative URL: it
// authenticates every media request with the caller's own access token, so no
// client-visible URL may carry a playback credential. Its reconstruction recipe
// is kept server-side instead (see playback_session_recipe.go).
func (h *PlaybackHandler) playbackStreamURL(s *playback.Session) string {
	if s == nil {
		return ""
	}
	if s.PlayMethod == playback.PlayTranscode {
		return fmt.Sprintf("/playback/transcode/%s/master.m3u8", s.ID)
	}
	streamURL := fmt.Sprintf("/stream/%s", s.ID)
	if s.RequireMediaAuthorization {
		return streamURL
	}
	card := identityRecipeCard(s)
	return appendStreamToken(streamURL, h.signSessionToken(card, s.RequireMediaAuthorization))
}

// identityRecipeCard builds the identity-only recipe for a direct-play or remux
// session: reconstruction needs only ownership plus the audio selection, since
// the bytes are served by HTTP Range / a re-spawned remux pipe at the
// client-supplied position.
func identityRecipeCard(s *playback.Session) playback.RecipeCard {
	var card playback.RecipeCard
	switch s.PlayMethod {
	case playback.PlayRemux:
		card = playback.NewRemuxRecipeCard(s.ID, s.UserID, s.ProfileID, s.MediaFileID, s.TranscodeAudio, s.AudioTrackIndex, s.RemuxDVMode)
		card.RemuxResumeLeadingPictureDrop = s.RemuxResumeLeadingPictureDrop
		card.TargetCodecAudio = s.TargetAudioCodec
		if !s.TranscodeAudio {
			// A copied track's planned codec is the source track's codec.
			card.CopyAudioCodec = s.TargetAudioCodec
		}
		card.TargetAudioChannels = s.TargetAudioChannels
		card.TargetAudioBitrateKbps = s.TargetAudioBitrateKbps
		if s.TranscodeAudio && playback.IsAudioToAACStereoDownmixV3(s.SourceAudioChannels, s.TargetAudioCodec, s.TargetAudioChannels) {
			card.SourceAudioChannels = s.SourceAudioChannels
		}
	default:
		card = playback.NewDirectRecipeCard(s.ID, s.UserID, s.ProfileID, s.MediaFileID)
	}
	card.OriginalStartedAt = s.StartedAt
	card.RoutingNetworkProvider = s.RoutingNetworkProvider
	card.StreamLocation = s.StreamLocation
	card.RoutingWorkload = s.RoutingWorkload
	card.RoutingExecution = s.RoutingExecution
	card.RoutingExecutionNodeID = s.RoutingExecutionNodeID
	card.RoutingEgress = s.RoutingEgress
	card.RoutingEgressNodeID = s.RoutingEgressNodeID
	card.MediaTransport = s.MediaTransport
	card.PathGeneration = s.PathGeneration
	card.TranscodeNodeURL = s.TranscodeNodeURL
	card.TranscodeTransportID = s.TranscodeTransportID
	return card
}

func fileBitrateKbps(file *models.MediaFile) int {
	if file == nil || file.Bitrate <= 0 {
		return 0
	}
	return file.Bitrate
}

func effectiveMediaFileID(session *playback.Session) int {
	if session == nil {
		return 0
	}
	if session.MediaFileID > 0 {
		return session.MediaFileID
	}
	return session.RequestedMediaFileID
}

func requestedMediaFileID(session *playback.Session) int {
	if session == nil {
		return 0
	}
	if session.RequestedMediaFileID > 0 {
		return session.RequestedMediaFileID
	}
	return session.MediaFileID
}

func remoteTransportID(session *playback.Session) string {
	if session != nil && session.TranscodeTransportID != "" {
		return session.TranscodeTransportID
	}
	if session == nil {
		return ""
	}
	return session.ID
}

func (h *PlaybackHandler) closeTranscodeForSession(session *playback.Session) {
	if session == nil {
		return
	}
	// Local sessions remain keyed by the public playback session. Remote v3
	// processes use a plan-scoped transport identity so a prepared successor can
	// coexist with its predecessor until commit.
	h.tm.CloseTranscodeSession(session.ID, "")
	if session.TranscodeNodeURL != "" {
		h.tm.StopRemoteTranscode(remoteTransportID(session), session.TranscodeNodeURL)
	}
}

func (h *PlaybackHandler) loadFileByPreferredID(
	ctx context.Context,
	preferredID int,
	fallbackID int,
) (*models.MediaFile, error) {
	if h.fileResolver == nil {
		return nil, fmt.Errorf("file resolver not configured")
	}
	if preferredID > 0 {
		file, err := h.fileResolver.GetByID(ctx, preferredID)
		if err == nil && file != nil {
			return file, nil
		}
		if err != nil && (fallbackID == 0 || fallbackID == preferredID) {
			return nil, err
		}
	}
	if fallbackID > 0 && fallbackID != preferredID {
		return h.fileResolver.GetByID(ctx, fallbackID)
	}
	return nil, nil
}

func normalizeAudioTrackIndex(file *models.MediaFile, audioTrackIndex int) int {
	if file == nil || len(file.AudioTracks) == 0 {
		return 0
	}
	if audioTrackIndex >= 0 && audioTrackIndex < len(file.AudioTracks) {
		return audioTrackIndex
	}
	return playback.SelectAudioTrack(file.AudioTracks, "", nil)
}

func (h *PlaybackHandler) resolveSeriesID(ctx context.Context, file *models.MediaFile) string {
	if file.EpisodeID == "" || h.EpisodeLookup == nil {
		return ""
	}
	ep, err := h.EpisodeLookup.GetByID(ctx, file.EpisodeID)
	if err != nil || ep == nil {
		return ""
	}
	return ep.SeriesID
}

// playbackPreferenceKey names the content a file's audio and version choices
// are remembered under: the parent series for an episode, the item itself for
// anything else. A movie therefore keeps its own choice, as its subtitle
// choice already does. It returns "" when neither is known.
func (h *PlaybackHandler) playbackPreferenceKey(ctx context.Context, file *models.MediaFile) string {
	if file.EpisodeID != "" {
		return h.resolveSeriesID(ctx, file)
	}
	return file.ContentID
}

// originalLanguage fetches a movie's or series' original language. Returns
// empty string if unavailable.
func (h *PlaybackHandler) originalLanguage(ctx context.Context, contentID string) string {
	if h.OriginalLangLookup == nil || contentID == "" {
		return ""
	}
	lang, err := h.OriginalLangLookup.GetOriginalLanguage(ctx, contentID)
	if err != nil {
		// The file's default track still plays; say why it was not the
		// original-language one.
		slog.WarnContext(ctx, "original language lookup failed", "component", "api", "content_id", contentID, "error", err)
		return ""
	}
	return lang
}

// resolvedPlaybackAudioLanguage returns the effective playback.audio_language
// for one canonical settings context. It returns "" when nothing is stored
// (the contract default is null) or an original-language alias; the caller
// resolves both with playback.ResolveAudioLanguage. Resolution and decoding
// failures are returned so playback does not silently substitute a different
// track.
func resolvedPlaybackAudioLanguage(ctx context.Context, store userstore.UserStore, rc settingsresolve.Context) (string, error) {
	if store == nil || rc.ProfileID == "" {
		return "", nil
	}
	contract, err := settingscontract.Load()
	if err != nil {
		return "", fmt.Errorf("loading settings contract: %w", err)
	}
	resolved, err := settingsresolve.New(contract).Resolve(ctx, store, rc,
		[]string{settingskeys.PlaybackAudioLanguage}, nil)
	if err != nil {
		return "", fmt.Errorf("resolving playback audio language: %w", err)
	}
	if len(resolved) == 0 {
		return "", nil
	}
	var language string
	if err := json.Unmarshal(resolved[0].Value, &language); err != nil {
		return "", fmt.Errorf("decoding playback audio language: %w", err)
	}
	return strings.TrimSpace(language), nil
}

// --- Persistence helpers ---

// persistProgress saves the current playback position to the UserStore.
// It resolves the mediaFileID to a mediaItemID via the file resolver.
// Errors are logged but do not fail the HTTP request. It reports whether the
// store checked, as it handled the sample, that it was still its attempt's
// latest. The store may have saved nothing: a client that stays paused repeats
// its position, and a start can be below its hold (holdUntilV3).
func (h *PlaybackHandler) persistProgress(ctx context.Context, session *playback.Session, sample playback.ProgressSampleV3, acceptedAt time.Time, holdUntil float64) bool {
	if h.StoreProvider == nil || h.fileResolver == nil {
		return false
	}
	if session == nil || session.DisableProgressPersistence {
		return false
	}
	// Position 0 carries no resume information (mirrors persistStopAndHistory
	// and the jellycompat report path). Progress is last-write-wins, so an
	// early zero heartbeat — e.g. before a client finishes seeking to its
	// resume point — must not wipe the stored resume position.
	if sample.Position <= 0 {
		return false
	}
	owner, err := h.playbackHistory(ctx, session)
	if err != nil || !owner.Accepts(acceptedAt) {
		return false
	}

	file, err := h.loadFileByPreferredID(ctx, requestedMediaFileID(session), session.MediaFileID)
	targetID := playbackProgressTarget(file)
	if err != nil || targetID == "" {
		return false // file not found or not yet matched to a media item
	}

	store, err := h.StoreProvider.ForUser(ctx, session.UserID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to get user store", "component", "api", "user_id", session.UserID, "error", err)
		return false
	}

	frame, err := h.sessionProgressFrame(ctx, session, file, sample.Position)
	if err != nil {
		return false // a part whose place on the item's timeline is unknown
	}
	accepted := userstore.PlaybackSample{SessionID: session.ID, Sequence: sample.Sequence, AcceptedAt: acceptedAt, HoldUntil: holdUntil, Paused: sample.IsPaused}
	written, completed, err := userstore.WritePlaybackProgress(ctx, store, accepted, session.ProfileID, targetID, frame.position, frame.duration, frame.thresholds, frame.hints)
	if errors.Is(err, userstore.ErrPlaybackSampleNotLatest) {
		return false
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to persist progress", "component", "api", "session", session.ID, "error", err)
	}
	if written && holdUntil > 0 {
		h.releaseMultipartHold(ctx, session.ID)
	}
	if completed {
		// A heartbeat that only moves the position leaves the taste profile
		// alone; the stop (persistStopAndHistory) refreshes it for the play,
		// and marking the item watched refreshes it here.
		notifySignalsChanged(ctx, h.signalsNotifier, session.UserID, session.ProfileID)
		// Report the watch here too, not only at the stop: a play whose stop
		// never arrives (closed tab, killed app) still finished the item, and
		// the observer takes a finished movie off the watchlist.
		if h.CompletionObserver != nil {
			h.CompletionObserver.HandleWatchedCompleted(ctx, session.UserID, session.ProfileID, []string{targetID})
		}
		evt.PublishProfileState(context.WithoutCancel(ctx), h.EventsHub, session.UserID, session.ProfileID)
	}
	return err == nil && userstore.OrdersPlaybackSamples(store)
}

type nativeStopKey struct{}

// nativeStop is what an arbitrated native stop's receipt fixes for its watch
// state, whichever server finishes it.
type nativeStop struct {
	historyID string
	// sample is the last accepted position. Screens that play together save by
	// it, and only the stop it names may.
	sample userstore.PlaybackSample
	// expiry or stop orders the final position against other sessions.
	expiry *userstore.PlaybackSample
	stop   *userstore.PlaybackSample
}

var nativeStopHistoryNamespace = uuid.MustParse("fd1d7ea1-cd63-4ddd-98af-4b07fe0a5346")

func (h *PlaybackHandler) withNativeStop(ctx context.Context, record *playback.AttemptRecordV3, sessionID string, receipt playback.StopReceiptV3) context.Context {
	if holdUntilV3(record) > 0 {
		// A heartbeat can release the hold after record was read. On Postgres it
		// does so together with its progress, before the attempt can stop.
		if sealed, err := h.PlanStoreV3.GetAttempt(ctx, sessionID); err == nil && sealed != nil {
			record = sealed
		}
	}
	stop := nativeStop{historyID: uuid.NewSHA1(nativeStopHistoryNamespace, []byte(sessionID+":"+receipt.StopID)).String()}
	sample := &userstore.PlaybackSample{SessionID: sessionID, AcceptedAt: receipt.AcceptedSampleAt, HoldUntil: holdUntilV3(record), StopID: receipt.StopID}
	if receipt.Accepted != nil {
		sample.Sequence = receipt.Accepted.Sequence
	}
	stop.sample = *sample
	if endReasonForStop(sessionID, receipt.StopID) == PlaybackEndExpired {
		stop.expiry = sample
	} else {
		sample.AcceptedAt = receipt.PlayedAt
		if sample.AcceptedAt.IsZero() && record != nil {
			// An older server sealed this stop and didn't say when it last
			// played. Its start gives way to any session that saved since.
			sample.AcceptedAt = record.CreatedAt
		}
		stop.stop = sample
	}
	return context.WithValue(ctx, nativeStopKey{}, stop)
}

func nativeStopFromContext(ctx context.Context) nativeStop {
	stop, _ := ctx.Value(nativeStopKey{}).(nativeStop)
	return stop
}

// persistStopAndHistory saves the final position and adds a watch history entry
// when a playback session is stopped. Errors are logged but do not fail the
// HTTP request.
func (h *PlaybackHandler) persistStopAndHistory(ctx context.Context, session *playback.Session) watchstate.PlaybackStopResult {
	if h.StoreProvider == nil || h.fileResolver == nil {
		return watchstate.PlaybackStopResult{}
	}
	if session == nil || session.DisableProgressPersistence || session.Position <= 0 {
		return watchstate.PlaybackStopResult{}
	}

	owner, err := h.playbackHistory(ctx, session)
	if err != nil {
		return watchstate.PlaybackStopResult{WatchStateErr: err}
	}
	nativeEnd := nativeStopFromContext(ctx)
	historyID := nativeEnd.historyID
	if owner.ViewingID != "" {
		// A torn-down transport can still be rebuilt. Only the durable
		// stop, with a sample this writer accepted, can finish a viewing.
		if nativeEnd.sample.SessionID != session.ID || nativeEnd.sample.Sequence == 0 ||
			!owner.AcceptsStop(nativeEnd.sample.AcceptedAt, nativeEnd.sample.StopID) {
			return watchstate.PlaybackStopResult{}
		}
		historyID = uuid.NewSHA1(nativeStopHistoryNamespace, []byte("remote:"+owner.ViewingID)).String()
		// Order the last position by acceptance, not by when a replica
		// eventually recovers the stop. Both user stores enforce this.
		nativeEnd.expiry, nativeEnd.stop = &nativeEnd.sample, nil
	}
	file, err := h.loadFileByPreferredID(ctx, requestedMediaFileID(session), session.MediaFileID)
	targetID := playbackProgressTarget(file)
	if err != nil || targetID == "" {
		if historyID != "" && err != nil && !isPlaybackFileLookupMissing(err) {
			return watchstate.PlaybackStopResult{WatchStateErr: err}
		}
		return watchstate.PlaybackStopResult{}
	}

	// A part of a multipart presentation is saved on its item's whole
	// timeline; one that cannot be placed there is not saved at all.
	frame, frameErr := h.sessionProgressFrame(ctx, session, file, session.Position)
	if frameErr != nil {
		// A failed lookup of the part's timeline is retried like a failed
		// write, so the stop does not finish without its history.
		if historyID != "" && !session.IsJellyfinCompat && !parttimeline.IsError(frameErr) {
			return watchstate.PlaybackStopResult{WatchStateErr: frameErr}
		}
		return watchstate.PlaybackStopResult{}
	}
	duration, position, thresholds := frame.duration, frame.position, frame.thresholds
	watchSvc := watchstate.NewService(h.StoreProvider).
		WithStableIdentityResolver(h.StableIdentityResolver).
		WithCompletionObserver(h.CompletionObserver)
	stoppedAt := time.Now().UTC()
	hints := frame.hints
	var result watchstate.PlaybackStopResult
	if owner.Checkpoint {
		store, storeErr := h.StoreProvider.ForUser(ctx, session.UserID)
		if storeErr != nil {
			return watchstate.PlaybackStopResult{WatchStateErr: storeErr}
		}
		written, completed, writeErr := userstore.WritePlaybackProgress(ctx, store, nativeEnd.sample, session.ProfileID, targetID, position, duration, thresholds, hints)
		if errors.Is(writeErr, userstore.ErrPlaybackSampleNotLatest) {
			writeErr = nil // Another screen of the viewing saves from here on.
		}
		if completed && h.CompletionObserver != nil {
			h.CompletionObserver.HandleWatchedCompleted(ctx, session.UserID, session.ProfileID, []string{targetID})
		}
		return watchstate.PlaybackStopResult{ProgressWritten: written, WatchStateErr: writeErr}
	}
	if session.IsJellyfinCompat {
		result, err = watchSvc.RecordPlaybackStopOnce(ctx, session.UserID, session.ProfileID, targetID, duration, position, stoppedAt, thresholds, compatPlayHistoryID(session.ID))
	} else if historyID != "" {
		var targets []watchstate.LeafWatchTarget
		if (nativeEnd.expiry == nil || nativeEnd.expiry.Sequence > 0) && thresholds.Watched(position, duration) {
			targets, err = h.spannedEpisodeTargets(ctx, file)
		}
		if err == nil {
			// Attempts expire within MaxTokenTTL. Keep the marker that
			// long from the write, including a finalization near expiry.
			replayUntil := stoppedAt.Add(playback.MaxTokenTTL)
			result, err = watchSvc.RecordFinalPlaybackStop(ctx, session.UserID, session.ProfileID, targetID, duration, position, stoppedAt, replayUntil, nativeEnd.expiry, nativeEnd.stop, hints, thresholds, historyID, targets)
		}
	} else {
		// The attempt couldn't be read, so nothing says when the session last
		// played. Its start gives way to anything saved since, including its own
		// reports, which carry the same position.
		sample := &userstore.PlaybackSample{SessionID: session.ID, Sequence: 1, AcceptedAt: session.StartedAt}
		if hints.FilePositionSeconds != nil {
			// Nor does anything say whether a part had passed a saved point.
			sample.HoldUntil = math.MaxFloat64
		}
		result, err = watchSvc.RecordPlaybackStop(ctx, session.UserID, session.ProfileID, targetID, duration, position, stoppedAt, sample, hints, thresholds)
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to persist playback stop", "component", "api", "session", session.ID, "error", err)
		if historyID != "" && !session.IsJellyfinCompat {
			result.WatchStateErr = err
			return result
		}
	}
	// A completed play marks the rest of a multi-episode file's range. A
	// repeated stop of a play already in history marks it again, so a range
	// an earlier stop failed to mark is not lost; the mark skips episodes
	// already completed.
	if (historyID == "" || session.IsJellyfinCompat) && (result.Completed || (result.AlreadyRecorded &&
		thresholds.Watched(position, duration))) {
		targets, spanErr := h.spannedEpisodeTargets(ctx, file)
		if spanErr == nil {
			result.Spanned, spanErr = watchSvc.RecordSpannedEpisodesWatched(ctx, session.UserID, session.ProfileID, targets, stoppedAt)
		}
		if spanErr != nil {
			slog.ErrorContext(ctx, "failed to mark multi-episode file episodes watched", "component", "api", "session", session.ID, "error", spanErr)
		}
		played := playback.PlayedItemFromContext(ctx)
		if result.Completed && played != nil && slices.ContainsFunc(targets, func(target watchstate.LeafWatchTarget) bool {
			return target.MediaItemID == played.MediaItemID
		}) {
			// The client opened a later episode. Its frontend reports that one, so
			// the first is among the others.
			others := []userstore.WatchHistoryEntry{{ID: result.HistoryID, MediaItemID: targetID}}
			for _, entry := range result.Spanned {
				if entry.MediaItemID != played.MediaItemID {
					others = append(others, entry)
				}
			}
			result.Spanned = others
		}
	}
	// Let other clients re-read after the final writes, including when an
	// earlier progress sample already marked the first episode watched.
	if (result.ProgressWritten || result.HistoryID != "" || len(result.Spanned) != 0) && h.EventsHub != nil && session.UserID > 0 && session.ProfileID != "" {
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		publishErr := h.EventsHub.PublishJSON(publishCtx, evt.ChannelUserState, userStateChangedEvent, userStateEventPayload{
			ProfileID:       session.ProfileID,
			ContentID:       targetID,
			SeriesID:        h.resolveSeriesID(publishCtx, file),
			Change:          userStateChangeProgress,
			PlaybackStopped: true,
		}, evt.PublishOptions{UserID: session.UserID, ProfileID: session.ProfileID, V2Only: true})
		if publishErr != nil {
			slog.WarnContext(publishCtx, "failed to publish playback watch-state change", "component", "api", "session", session.ID, "error", publishErr)
		}
	}
	// A history row this stop wrote still counts when a later write failed:
	// no later stop of a once-recorded play refreshes the profile for it.
	if (err == nil && !result.AlreadyRecorded) || result.HistoryID != "" {
		notifySignalsChanged(ctx, h.signalsNotifier, session.UserID, session.ProfileID)
	}
	return result
}

func (h *PlaybackHandler) scrobbleEventForSession(ctx context.Context, session *playback.Session, mediaItemID string, duration, position float64) watchsync.ScrobbleEvent {
	event := watchsync.ScrobbleEvent{
		PlaybackSessionID: session.ID,
		UserID:            session.UserID,
		ProfileID:         session.ProfileID,
		MediaItemID:       mediaItemID,
		PositionSeconds:   position,
		DurationSeconds:   duration,
		OccurredAt:        time.Now().UTC(),
	}
	return watchsync.ResolveScrobbleIdentity(ctx, h.StableIdentityResolver, event)
}

func (h *PlaybackHandler) scrobbleEventForStoppedSession(
	ctx context.Context,
	session *playback.Session,
	stopResult watchstate.PlaybackStopResult,
) (watchsync.ScrobbleEvent, bool) {
	if session == nil || session.DisableProgressPersistence {
		return watchsync.ScrobbleEvent{}, false
	}

	owner, err := h.playbackHistory(ctx, session)
	if err != nil || (!owner.Writer && !owner.LastFollower) || owner.Checkpoint {
		return watchsync.ScrobbleEvent{}, false
	}
	// A stop below the resume threshold has no history row but still
	// ends the provider session. Require a durable stop so tearing down
	// a transport for recovery cannot close the viewing.
	if owner.ViewingID != "" && (owner.StopID == "" || stopResult.AlreadyRecorded) {
		return watchsync.ScrobbleEvent{}, false
	}
	mediaItemID := stopResult.MediaItemID
	duration := stopResult.DurationSeconds
	position := stopResult.FinalPositionSeconds
	if mediaItemID == "" {
		if h.fileResolver == nil {
			return watchsync.ScrobbleEvent{}, false
		}
		file, err := h.loadFileByPreferredID(ctx, requestedMediaFileID(session), session.MediaFileID)
		if err != nil || file == nil {
			return watchsync.ScrobbleEvent{}, false
		}
		event, ok := h.sessionScrobbleEvent(ctx, session, file)
		if !ok {
			return watchsync.ScrobbleEvent{}, false
		}
		if owner.ViewingID != "" {
			event.PlaybackSessionID = owner.ViewingID
		}
		event.HistoryID = stopResult.HistoryID
		event.Completed = stopResult.Completed
		return event, true
	}

	event := h.scrobbleEventForSession(ctx, session, mediaItemID, duration, position)
	if owner.ViewingID != "" {
		event.PlaybackSessionID = owner.ViewingID
	}
	event.HistoryID = stopResult.HistoryID
	event.Completed = stopResult.Completed
	return event, true
}

func (h *PlaybackHandler) resolveHistoryOutputFormat(
	ctx context.Context,
	session *playback.Session,
	file *models.MediaFile,
	effFileID int,
	playMethod playback.PlayMethod,
) (outputContainer, outputProtocol string) {
	outputContainer = session.OutputContainer
	outputProtocol = session.OutputProtocol
	if playMethod != playback.PlayDirect {
		return outputContainer, outputProtocol
	}
	if outputProtocol == "" {
		outputProtocol = playback.OutputProtocolHTTP
	}
	if outputContainer != "" {
		return outputContainer, outputProtocol
	}
	effFile := file
	if effFileID > 0 && (effFile == nil || effFile.ID != effFileID) {
		if loaded, loadErr := h.fileResolver.GetByID(ctx, effFileID); loadErr == nil && loaded != nil {
			effFile = loaded
		}
	}
	if effFile != nil {
		outputContainer = effFile.Container
	}
	return outputContainer, outputProtocol
}

func (h *PlaybackHandler) buildAdminHistoryEntry(
	ctx context.Context,
	session *playback.Session,
) (*AdminPlaybackHistoryEntry, error) {
	if h.AdminStore == nil || h.fileResolver == nil || session == nil {
		return nil, nil
	}

	// A play whose file left the catalog (a library deleted before the play
	// was recorded) is still recorded, without the item and duration only
	// the file gave.
	file, err := h.loadFileByPreferredID(ctx, requestedMediaFileID(session), session.MediaFileID)
	switch {
	case isPlaybackFileLookupMissing(err):
		slog.WarnContext(ctx, "recording admin history without its media file", "component", "api", "session", session.ID, "error", err)
		file = nil
	case err != nil:
		// A lookup that failed for another reason may succeed on a retry,
		// and the history upsert never repairs the item it lacks.
		return nil, fmt.Errorf("loading media file: %w", err)
	}

	targetID := playbackProgressTarget(file)
	profileName := session.ProfileID
	if h.StoreProvider != nil {
		store, storeErr := h.StoreProvider.ForUser(ctx, session.UserID)
		if storeErr != nil {
			slog.ErrorContext(ctx, "failed to get user store for admin history", "component", "api", "session", session.ID, "error", storeErr)
		} else if store != nil {
			profile, profileErr := store.GetProfile(ctx, session.ProfileID)
			if profileErr != nil {
				slog.ErrorContext(ctx, "failed to load profile for admin history", "component", "api", "session", session.ID, "error", profileErr)
			} else if profile != nil && strings.TrimSpace(profile.Name) != "" {
				profileName = profile.Name
			}
		}
	}

	var durationPtr *float64
	completed := false
	if file != nil {
		duration := float64(file.Duration)
		if session.TimelineDuration > 0 {
			duration = session.TimelineDuration
		}
		durationPtr = &duration
		if expiry := nativeStopFromContext(ctx).expiry; expiry == nil || expiry.Sequence > 0 {
			completed = h.playbackThresholdsForFile(ctx, session, file, duration).Watched(session.Position, duration)
		}
	}

	playMethod := semanticPlayMethod(session)
	var adaptationReasons []string
	if playMethod != playback.PlayDirect {
		adaptationReasons = playback.NormalizeAdaptationReasons(session.AdaptationReasons)
	}
	reportingNode := session.ReportingNode
	if reportingNode == "" {
		reportingNode = h.ReportingNode
	}
	effFileID := effectiveMediaFileID(session)
	outputContainer, outputProtocol := h.resolveHistoryOutputFormat(ctx, session, file, effFileID, playMethod)
	var audioTrackIndex *int
	if session.AudioTrackIndex >= 0 {
		idx := session.AudioTrackIndex
		audioTrackIndex = &idx
	}

	entry := &AdminPlaybackHistoryEntry{
		SessionID:              session.ID,
		UserID:                 session.UserID,
		ProfileID:              session.ProfileID,
		ProfileName:            profileName,
		MediaItemID:            targetID,
		MediaFileID:            requestedMediaFileID(session),
		EffectiveMediaFileID:   effFileID,
		AudioTrackIndex:        audioTrackIndex,
		PlayMethod:             string(playMethod),
		StartedAt:              session.StartedAt.UTC().Format(time.RFC3339Nano),
		EndedAt:                time.Now().UTC().Format(time.RFC3339Nano),
		EndPositionSeconds:     session.Position,
		DurationSeconds:        durationPtr,
		Completed:              completed,
		ClientIP:               session.ClientIP,
		Watch:                  session.Watch,
		DeviceID:               session.DeviceID,
		DevicePlatform:         session.DevicePlatform,
		Origin:                 session.Origin,
		ClientName:             session.ClientName,
		ClientVersion:          session.ClientVersion,
		ClientBuild:            session.ClientBuild,
		Subtitle:               session.Subtitle,
		TargetVideoCodec:       session.TargetVideoCodec,
		TargetResolution:       session.TargetResolution,
		TargetAudioCodec:       session.TargetAudioCodec,
		TargetAudioChannels:    session.TargetAudioChannels,
		OutputContainer:        outputContainer,
		OutputProtocol:         outputProtocol,
		TargetBitrateKbps:      session.TargetBitrateKbps,
		TranscodeHWAccel:       session.TranscodeHWAccel,
		ToneMapMode:            string(session.ToneMapMode),
		AdaptationReasons:      adaptationReasons,
		ReportingNode:          reportingNode,
		StreamLocation:         session.StreamLocation,
		MediaTransport:         session.MediaTransport,
		CompatOrigin:           session.IsJellyfinCompat,
		RoutingExecution:       session.RoutingExecution,
		RoutingExecutionNodeID: session.RoutingExecutionNodeID,
		RoutingEgress:          session.RoutingEgress,
		RoutingEgressNodeID:    session.RoutingEgressNodeID,
		RouteFactsRecorded:     true,
	}
	// The decisions the live admin row showed for the transport the play
	// ended on.
	entry.VideoDecision, entry.AudioDecision = sessionComponentDecision(string(session.PlayMethod), session.TranscodeAudio, session.TargetVideoCodec)
	return entry, nil
}

func (h *PlaybackHandler) syncSessionsNow(ctx context.Context, reason string) {
	if h.SessionSyncer == nil {
		return
	}
	if err := h.SessionSyncer.SyncNow(ctx); err != nil {
		slog.ErrorContext(ctx, "failed to sync sessions", "component", "api", "reason", reason, "error", err)
	}
}

// syncSessionsOnPauseChange syncs after a progress sample only when it flips
// the pause state. A sync upserts every session on this node and invalidates
// the admin session caches on every replica, which is too much for each
// heartbeat; position alone waits for the periodic reconcile tick.
func (h *PlaybackHandler) syncSessionsOnPauseChange(ctx context.Context, wasPaused, isPaused bool) {
	if wasPaused != isPaused {
		h.syncSessionsNow(ctx, "progress_pause")
	}
}

func (h *PlaybackHandler) touchSessionActivity(sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	if err := h.sessionMgr.TouchActivity(sessionID); err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		slog.Warn("failed to refresh playback activity", "session", sessionID, "error", err, "playback_session_id", sessionID)
	}
}

// finalizeSessionStopWithResult ends a playback session and reports the
// history writer's result, which the v2 stop receipt carries. reason is why the
// attempt ended; a system teardown the client can rebuild under the same id
// passes none.
func (h *PlaybackHandler) finalizeSessionStopWithResult(ctx context.Context, session *playback.Session, syncNow bool, syncReason string, reason PlaybackEndReason) watchstate.PlaybackStopResult {
	if h == nil || session == nil || session.ID == "" {
		return watchstate.PlaybackStopResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	h.cancelPlaybackStartSideEffectsV3(ctx, session.ID)
	h.cleanupStoppedSessionTransport(ctx, session)
	if reason.userInitiated() || session.TranscodeNodeURL != "" {
		// A system teardown (a copy-safety stop) leaves the
		// attempt live for the client's next request to rebuild, as a stream
		// token would; only a real stop retires the recovery card. A remote
		// transport is the exception: the teardown above stopped its node job
		// and dropped the node's recipe, so the card could only rebuild a
		// session the node refuses.
		h.deleteSessionRecipeV3(ctx, session.ID)
	}
	stopResult := h.recordStoppedSession(ctx, session, reason)
	if syncNow {
		h.syncSessionsNow(ctx, syncReason)
	}
	return stopResult
}

func (h *PlaybackHandler) recordStoppedSession(ctx context.Context, session *playback.Session, reason PlaybackEndReason) watchstate.PlaybackStopResult {
	if session.PreparingParty {
		return watchstate.PlaybackStopResult{}
	}
	stopResult := h.recordStopHistory(ctx, session, reason)
	if stopResult.WatchStateErr == nil {
		h.notifyStoppedSession(ctx, session, stopResult, reason)
	}
	return stopResult
}

// notifyStoppedSession tells watch providers and the live admin view that the
// session stopped. An abort or an expiry ends the attempt for good, except
// for a Jellyfin play's upstream session: its client's Stopped report still
// finds the play after an expiry and sends that play's own stop, so its
// expiry stays a plain pause.
func (h *PlaybackHandler) notifyStoppedSession(ctx context.Context, session *playback.Session, stopResult watchstate.PlaybackStopResult, reason PlaybackEndReason) {
	if h.WatchScrobbler != nil {
		if event, ok := h.scrobbleEventForStoppedSession(ctx, session, stopResult); ok && (reason.userInitiated() || stopResult.Completed) {
			if err := h.WatchScrobbler.ScrobbleStop(ctx, event); err != nil {
				slog.WarnContext(ctx, "failed to queue watch provider stop scrobble", "component", "api", "session", session.ID, "error", err)
			}
			h.scrobbleStops(ctx, h.spannedEpisodeEvents(ctx, event, stopResult.Spanned))
		} else if ok {
			event.SessionEnded = reason == PlaybackEndAborted || (reason == PlaybackEndExpired && !session.IsJellyfinCompat)
			if err := h.WatchScrobbler.ScrobblePause(ctx, event); err != nil {
				slog.WarnContext(ctx, "failed to queue watch provider pause scrobble", "component", "api", "session", session.ID, "error", err)
			}
		}
	}
	if h.AdminStore != nil {
		if err := h.AdminStore.DeleteSession(ctx, session.ID); err != nil {
			slog.ErrorContext(ctx, "failed to delete synced session", "component", "api", "session", session.ID, "error", err)
		}
	}
}

// spannedEpisodeEvents are the stops of the episodes a finished multi-episode
// file also played. The play's own event names one episode, and a provider
// cannot know that the file holds more.
func (h *PlaybackHandler) spannedEpisodeEvents(ctx context.Context, play watchsync.ScrobbleEvent, spanned []userstore.WatchHistoryEntry) []watchsync.ScrobbleEvent {
	events := make([]watchsync.ScrobbleEvent, 0, len(spanned))
	for _, entry := range spanned {
		events = append(events, watchsync.ResolveScrobbleIdentity(ctx, h.StableIdentityResolver, play.SpannedEpisode(entry.MediaItemID, entry.ID)))
	}
	return events
}

func (h *PlaybackHandler) scrobbleStops(ctx context.Context, events []watchsync.ScrobbleEvent) {
	for _, event := range events {
		if err := h.WatchScrobbler.ScrobbleStop(ctx, event); err != nil {
			slog.WarnContext(ctx, "failed to queue watch provider stop scrobble", "component", "api", "session", event.PlaybackSessionID, "error", err)
		}
	}
}

func (h *PlaybackHandler) cleanupStoppedSessionTransport(ctx context.Context, session *playback.Session) {
	h.closeTranscodeForSession(session)
	// A session that ends must stop egressing everywhere, not just here: the
	// grant is a proxy's whole authority to serve these bytes, and unlike the
	// recipe card it is never a reconstruction aid, so it is revoked on every
	// stop and abort.
	h.deleteProxyGrantV3(ctx, session.ID)
	// The teardown above stopped the remote job, so its stored recipe must not
	// outlive it: a buffered or retrying request would otherwise rebuild ffmpeg on
	// the node for a transport that no longer exists.
	h.deleteNodeRecipeV3(ctx, session.TranscodeTransportID)
}

// TeardownSession stops what a session that another handler aborted still runs:
// its start side effects, its local or remote transcode, and the proxy grant
// and node recipe that could serve or rebuild it. It records nothing.
func (h *PlaybackHandler) TeardownSession(ctx context.Context, session *playback.Session) {
	h.cancelPlaybackStartSideEffectsV3(ctx, session.ID)
	h.cleanupStoppedSessionTransport(ctx, session)
}

// recordStopHistory writes a stopped session to watch history and the admin
// playback log. The admin log keeps one row per session.
//
// An aborted or replaced play goes to the admin log only: an abort never
// wrote watch history, and a replaced play continues under the session that
// replaced it.
func (h *PlaybackHandler) recordStopHistory(ctx context.Context, session *playback.Session, reason PlaybackEndReason) watchstate.PlaybackStopResult {
	if session.PreparingParty || compatCopyWithoutProgress(session) {
		return watchstate.PlaybackStopResult{}
	}
	if reason == PlaybackEndAborted || reason == PlaybackEndReplaced {
		h.recordAdminStopHistory(ctx, session, reason)
		return watchstate.PlaybackStopResult{}
	}
	result := h.persistStopAndHistory(ctx, session)
	if result.WatchStateErr == nil {
		_ = h.recordAdminStopHistory(ctx, session, reason)
	}
	return result
}

// recordCommittedPlan gives a native play's entry the subtitle and media
// transport its attempt's last replan committed. History keeps the ones
// recorded latest, and a copy that missed a replan on another server, or whose
// own replan failed, still holds older ones. A copy rebuilt from a stream
// token has no transport at all.
func (h *PlaybackHandler) recordCommittedPlan(ctx context.Context, session *playback.Session, entry *AdminPlaybackHistoryEntry) {
	// Only a native play's session ID, a UUID, can name an attempt.
	if h.PlanStoreV3 == nil || session.IsJellyfinCompat || lifecycleIDParam(session.ID) == nil {
		return
	}
	record, err := h.PlanStoreV3.GetAttempt(ctx, session.ID)
	if err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		slog.WarnContext(ctx, "failed to read the attempt for a session's admin history", "component", "api", "session", session.ID, "error", err)
	}
	if err != nil || record == nil || record.UserID != session.UserID || record.ProfileID != session.ProfileID || record.CurrentPlanID == "" {
		return
	}
	entry.Subtitle = playback.SessionSubtitleFromPlanV3(&record.CurrentPlan)
	if transport := record.CurrentPlan.MediaTransport; transport != "" {
		entry.MediaTransport = transport
	}
}

// recordAdminStopHistory records a session's end in the admin log; see
// recordAdminEnd.
func (h *PlaybackHandler) recordAdminStopHistory(ctx context.Context, session *playback.Session, reason PlaybackEndReason) error {
	return h.recordAdminEnd(ctx, session, reason, time.Time{})
}

// recordAdminEnd logs a failed write itself and also returns it, so the
// lifecycle sweep can hold back its next attempt. subtitleAt is when the
// session's subtitle was last known, when that is before its end
// (AdminPlaybackHistoryEntry.SubtitleAt).
func (h *PlaybackHandler) recordAdminEnd(ctx context.Context, session *playback.Session, reason PlaybackEndReason, subtitleAt time.Time) error {
	entry, err := h.buildAdminHistoryEntry(ctx, session)
	if err != nil {
		slog.ErrorContext(ctx, "failed to build admin history", "component", "api", "session", session.ID, "error", err)
		return err
	}
	if entry == nil || h.AdminStore == nil {
		return nil
	}
	entry.EndReason = reason
	entry.SubtitleAt = subtitleAt
	// The sweep reads the route facts from the same row as the subtitle.
	entry.RouteFactsAt = subtitleAt
	if subtitleAt.IsZero() {
		h.recordCommittedPlan(ctx, session, entry)
	}
	// An end goes through the session's lifecycle, which announces it;
	// a teardown the client can recover from records its stretch only.
	if reason != "" {
		if handled, err := h.recordEnd(ctx, session, *entry); handled {
			return err
		}
	}
	if err := h.AdminStore.RecordHistory(ctx, *entry); err != nil {
		slog.ErrorContext(ctx, "failed to record admin history", "component", "api", "session", session.ID, "error", err)
		return err
	}
	return nil
}

// compatPlayHistoryNamespace derives a Jellyfin play's watch-history row ID
// from its native session ID.
var compatPlayHistoryNamespace = uuid.MustParse("5d0f2b8e-3c4a-4f61-9e7b-2a8c1d6e4b90")

// compatPlayHistoryID names the watch-history row of a Jellyfin session. The
// replica that receives the client's stop finishes its copy, and any replica
// holding another copy of the session expires that copy once the play is
// over; with one row ID per session, the first copy that can record the play
// does and the rest change nothing.
func compatPlayHistoryID(sessionID string) string {
	return uuid.NewSHA1(compatPlayHistoryNamespace, []byte(sessionID)).String()
}

// scrobbleAbortedSession reports an aborted session to watch providers.
// abortPlaybackSession marks the attempt stopped, so a reconnect starts a
// new session and the pause reaches providers that mirror live sessions
// as ended. A session that keeps no progress is not scrobbled, as on stop.
func (h *PlaybackHandler) scrobbleAbortedSession(ctx context.Context, session *playback.Session) {
	if h.WatchScrobbler == nil || h.fileResolver == nil || session.DisableProgressPersistence {
		return
	}
	file, err := h.loadFileByPreferredID(ctx, requestedMediaFileID(session), session.MediaFileID)
	if err != nil || file == nil {
		return
	}
	event, ok := h.sessionScrobbleEvent(ctx, session, file)
	if !ok {
		return
	}
	owner, err := h.playbackHistory(ctx, session)
	if err != nil || (!owner.Writer && !owner.LastFollower) || owner.Checkpoint {
		return
	}
	if owner.ViewingID != "" {
		event.PlaybackSessionID = owner.ViewingID
	}
	event.SessionEnded = true
	if err := h.WatchScrobbler.ScrobblePause(ctx, event); err != nil {
		slog.WarnContext(ctx, "failed to queue watch provider abort scrobble", "component", "api", "session", session.ID, "error", err)
	}
}

// finalizeSessionAbort tears down an aborted session. Its watch-provider
// event and admin history row are written only when claim owns the end:
// another stop that already won the attempt row records the play itself.
func (h *PlaybackHandler) finalizeSessionAbort(ctx context.Context, session *playback.Session, syncNow bool, syncReason string, claim nativeEndClaim) {
	if h == nil || session == nil || session.ID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	h.cancelPlaybackStartSideEffectsV3(ctx, session.ID)

	if claim.owned && !session.PreparingParty {
		h.scrobbleAbortedSession(ctx, session)
		// An abort writes no watch history, but the play happened: the admin
		// log records it as aborted, unless it is a Jellyfin copy that never
		// saw it.
		h.recordStopHistory(ctx, session, claim.reason(session.ID, PlaybackEndAborted))
	}

	if h.AdminStore != nil {
		if err := h.AdminStore.DeleteSession(ctx, session.ID); err != nil {
			slog.ErrorContext(ctx, "failed to delete synced session", "component", "api", "session", session.ID, "error", err)
		}
	}

	// Abort has no user-visible stop, but its callers end the attempt, so no
	// recipe here is a reconstruction aid any more.
	h.closeTranscodeForSession(session)
	// A session that ends must stop egressing everywhere, not just here: the
	// grant is a proxy's whole authority to serve these bytes, and unlike the
	// recipe card it is never a reconstruction aid, so it is revoked on every
	// stop and abort.
	h.deleteProxyGrantV3(ctx, session.ID)
	// The teardown above stopped the remote job, so its stored recipe must not
	// outlive it: a buffered or retrying request would otherwise rebuild ffmpeg on
	// the node for a transport that no longer exists.
	h.deleteNodeRecipeV3(ctx, session.TranscodeTransportID)
	// Every caller ends the attempt too, which refuses the card on any replica;
	// drop it here like the node recipe rather than leave it to lapse.
	h.deleteSessionRecipeV3(ctx, session.ID)
	if syncNow {
		h.syncSessionsNow(ctx, syncReason)
	}
}

func (h *PlaybackHandler) handleExpiredSession(session *playback.Session) {
	if h == nil || session == nil {
		return
	}
	sessionCopy := *session
	go h.expireSessionCopy(context.Background(), &sessionCopy)
}

// expireSessionCopy finishes a liveness reap of this replica's copy of a
// session. handleExpiredSession runs it off the session manager's goroutine.
//
//nolint:goconst // slog keys used verbatim across the package
func (h *PlaybackHandler) expireSessionCopy(ctx context.Context, session *playback.Session) {
	slog.InfoContext(ctx, "expired inactive playback session", append([]any{
		"session", session.ID, "playback_session_id", session.ID,
	}, session.ClientInfo().LogAttrs()...)...)
	// Another replica may own the live copy: its progress and media
	// requests never touch this replica's activity clock. A row that saw
	// progress after this copy went idle, or that is already stopped,
	// means this copy is stale, not the session. Drop it without writing
	// history, the deny marker, or a stop over the other replica's.
	//
	// A stopped row goes to the claim below when the store arbitrates ends:
	// a stop whose finalizer died before finishing is finished here as that
	// stop once its lease lapses, and a finished one drops this copy.
	_, arbitrated := h.PlanStoreV3.(playback.ProgressStoreV3)
	stopped := h.attemptStoppedElsewhere(ctx, session.ID)
	if stopped && !arbitrated {
		slog.InfoContext(ctx, "dropped stale local playback session copy", "session", session.ID, "playback_session_id", session.ID)
		// The attempt is over, so nothing still serves this copy's transport,
		// and the replica that recorded the stop may not have known it.
		h.closeTranscodeForSession(session)
		return
	}
	// For a stalled copy that was settled before it was reaped, by every
	// server's progress: its own contact, which is fresh, cannot tell.
	if !stopped && !session.ExpiredStalled && h.attemptActiveElsewhere(ctx, session) {
		slog.InfoContext(ctx, "dropped stale local playback session copy", "session", session.ID, "playback_session_id", session.ID)
		// Only this replica's own transcode goes. The remote transport is the
		// other replica's to keep or stop: a stop here would kill the job it is
		// serving, and the node then refuses to rebuild that transport. A
		// request can have rebuilt the session here since the reap, and its
		// transcode is not this copy's to close.
		h.tm.CloseTranscodeSessionIfSessionGone(session.ID, h.tm.GetTranscodeSession(session.ID), func() bool {
			return h.hasLiveSessionV3(session.ID)
		})
		return
	}
	if session.IsJellyfinCompat && h.playEndedElsewhere(ctx, session.ID) {
		// A Jellyfin play has no attempt row; its history row says another
		// replica already ended it (a stop, a method switch), so this copy
		// must not record a later expiry over that end.
		slog.InfoContext(ctx, "dropped stale local playback session copy", "session", session.ID, "playback_session_id", session.ID)
		h.closeTranscodeForSession(session)
		return
	}
	// Expiry is a liveness reap, not a user stop, but it ends the attempt all
	// the same: the row is stopped under a server-minted stop id first, so a
	// start replay reports session_expired on every replica and no replica
	// serves or reconstructs the session again. A stop that won the row
	// before this expiry owns the play's history instead. A play that made no
	// progress ends under its own stop id, which tells its client to leave.
	stopID := expiredStopID(session.ID)
	if session.ExpiredStalled {
		stopID = stalledStopID(session.ID)
	}
	claim := claimNativeEnd(ctx, h.PlanStoreV3, h.StreamDeny, session.ID, stopID)
	defer h.forgetProgressSideEffectLock(session.ID)
	// A row already stopped has its own end; one this copy cannot confirm it
	// owns through the store is left to that end, never recorded again here.
	// A failed stop may have committed, so native expiry is left to the
	// stop's recovery. A failed read stopped nothing and records the expiry
	// from this copy. A Jellyfin copy has no native attempt to recover.
	if !claim.owned || (stopped && !claim.leased()) || (claim.uncertain && !session.IsJellyfinCompat) {
		slog.InfoContext(ctx, "dropped stale local playback session copy", "session", session.ID, "playback_session_id", session.ID)
		h.closeTranscodeForSession(session)
		return
	}
	if !claim.ownEnd(stopID) {
		h.FinishOtherEnd(withEndWatch(ctx, session), claim, session.ID)
		h.closeTranscodeForSession(session)
		return
	}
	claim.applyAccepted(session)
	if session.ExpiredStalled && claim.leased() {
		h.restoreStalledFacts(ctx, session, claim.record)
	}
	if claim.leased() {
		ctx = h.withNativeStop(ctx, claim.record, session.ID, claim.receipt)
	}
	result := h.finalizeSessionStopWithResult(ctx, session, false, "", PlaybackEndExpired)
	if result.WatchStateErr == nil {
		claim.finish(ctx, session.ID, result.HistoryID)
	}
}

// historyEndReader reads the end reason the admin log recorded for a session.
type historyEndReader interface {
	HistoryEndReason(ctx context.Context, sessionID string) (PlaybackEndReason, error)
}

// playEndedElsewhere reports whether the admin log already holds a definite
// end for the session: a stop, a replacement, a termination or an abort.
// A failed read reports false: the expiry then records as before.
func (h *PlaybackHandler) playEndedElsewhere(ctx context.Context, sessionID string) bool {
	reader, ok := h.AdminStore.(historyEndReader)
	if !ok {
		return false
	}
	reason, err := reader.HistoryEndReason(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "failed to read a session's recorded end", "component", "api", "session", sessionID, "error", err)
		return false
	}
	// An earlier expiry is not the play's end: an older copy may have expired
	// first, and this copy can still record further progress over it.
	return reason != "" && reason != PlaybackEndExpired
}

// handleFinishedSession records a play that another playback frontend ended
// through FinishSession or FinishDetached. That frontend owns the rest of its
// stop: transcode and transport teardown, the watch-provider scrobble of the
// item its client played, and the live-session sync. The end reason travels in
// ctx; without one the client stopped the play.
func (h *PlaybackHandler) handleFinishedSession(ctx context.Context, session *playback.Session) {
	if h == nil || session == nil || session.ID == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Clients often drop the connection right after reporting a stop.
	ctx = context.WithoutCancel(ctx)
	reason := PlaybackEndReason(playback.EndReasonFromContext(ctx))
	if reason == "" {
		reason = PlaybackEndStopped
	}
	if playback.IsDetachedFinish(ctx) {
		reported := session.Position >= 0
		h.fillDetachedSession(ctx, session, time.Time{})
		if session.UserID == 0 {
			return // nothing left that says whose play it was
		}
		if reported {
			// The end's own report (a Jellyfin Stopped report, or the
			// sample an abort settled on) reached no copy that measures.
			observeEndSample(session, session.Position, session.IsPaused, time.Now())
		}
	}
	result := h.recordStopHistory(ctx, session, reason)
	if len(result.Spanned) == 0 || h.WatchScrobbler == nil {
		return
	}
	event, ok := h.scrobbleEventForStoppedSession(ctx, session, result)
	if !ok {
		return
	}
	events := h.spannedEpisodeEvents(ctx, event, result.Spanned)
	played := playback.PlayedItemFromContext(ctx)
	if played == nil {
		h.scrobbleStops(ctx, events)
		return
	}
	for _, event := range events {
		if err := h.WatchScrobbler.SaveSpannedStop(ctx, event); err != nil {
			slog.WarnContext(ctx, "failed to save watch provider stop scrobble", "component", "api", "session", event.PlaybackSessionID, "error", err)
		}
	}
	played.AfterReport = func() { h.scrobbleStops(ctx, events) }
}

// detachedFinisher runs the session manager's finish hooks for a play this
// replica no longer holds (playback.SessionManager.FinishDetached).
type detachedFinisher interface {
	FinishDetached(ctx context.Context, s playback.Session)
}

// liveSessionReader reads the shared live row a replica synced for a
// session, which outlives the replica's copy of it.
type liveSessionReader interface {
	LiveSession(ctx context.Context, sessionID string) (*playback.Session, error)
}

// fillDetachedSession completes a session synthesized for a play this
// replica does not hold, so its admin history row carries what the play's
// own copy would have: the start time, client, device and stream facts come
// from the shared live row when one is left, whatever the snapshot already
// carries (an Audiobookshelf close knows its start but not its client).
// Fields the snapshot already has are kept, and so is a reported position,
// zero included; only a
// playback.PositionUnknown is filled. A snapshot that names no account (one
// built from a Jellyfin play row, which keeps only a pseudo-account) takes
// the live row's. A start time still unknown after that is startedAt, then
// now.
// liveSessionOriginReader is liveSessionReader plus whether the row came from
// the live playback_sessions_sync table rather than the start-time fallback.
type liveSessionOriginReader interface {
	LiveSessionWithOrigin(ctx context.Context, sessionID string) (*playback.Session, bool, error)
}

func (h *PlaybackHandler) fillDetachedSession(ctx context.Context, session *playback.Session, startedAt time.Time) bool {
	fromLiveRow := false
	var live *playback.Session
	var err error
	if originReader, ok := h.AdminStore.(liveSessionOriginReader); ok {
		live, fromLiveRow, err = originReader.LiveSessionWithOrigin(ctx, session.ID)
	} else if reader, ok := h.AdminStore.(liveSessionReader); ok {
		live, err = reader.LiveSession(ctx, session.ID)
	}
	if err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		slog.WarnContext(ctx, "failed to read the live row of a detached session", "component", "api", "session", session.ID, "error", err)
	}
	if live != nil && session.UserID == 0 {
		session.UserID, session.ProfileID = live.UserID, live.ProfileID
	}
	if live != nil && live.UserID == session.UserID {
		fillEmptySessionFacts(session, live)
	}
	if session.Position < 0 {
		session.Position = 0
	}
	if session.StartedAt.IsZero() {
		session.StartedAt = startedAt
	}
	if session.StartedAt.IsZero() {
		session.StartedAt = time.Now()
	}
	h.restoreSavedWatch(ctx, session)
	return fromLiveRow
}

// Another server may have received the reports and committed a replan
// while this copy served retries. Only a stopped attempt has the final plan.
func (h *PlaybackHandler) restoreStalledFacts(ctx context.Context, session *playback.Session, record *playback.AttemptRecordV3) {
	h.restoreSavedWatch(ctx, session)
	if record == nil || record.StoppedAt == nil {
		if latest, err := h.PlanStoreV3.GetAttempt(ctx, session.ID); err == nil && latest != nil {
			record = latest
		}
	}
	applyAttemptPlanFacts(session, record, true)
}

func (h *PlaybackHandler) restoreSavedWatch(ctx context.Context, session *playback.Session) {
	// The saved measurement wins over none, and over an older one carried by
	// a copy that stopped receiving reports while another server measured on.
	if watch, ok := h.savedWatch(ctx, session.ID); ok && (!session.Watch.Measured || watch.Until.After(session.Watch.Until)) {
		session.Watch = watch
	}
}

// sessionWatchReader reads the watch-time measurement a session's server
// saved on its lifecycle row (PGPlaybackAdminStore.SessionWatch).
type sessionWatchReader interface {
	SessionWatch(ctx context.Context, sessionID string) (playback.WatchTime, bool, error)
}

// savedWatch is the measurement the play's last live copy saved. A session
// rebuilt after a restart, or recorded on a server that never held it,
// carries on from it rather than ending unmeasured.
func (h *PlaybackHandler) savedWatch(ctx context.Context, sessionID string) (playback.WatchTime, bool) {
	reader, ok := h.AdminStore.(sessionWatchReader)
	if !ok {
		return playback.WatchTime{}, false
	}
	return readSavedWatch(ctx, reader, sessionID)
}

func readSavedWatch(ctx context.Context, reader sessionWatchReader, sessionID string) (playback.WatchTime, bool) {
	watch, found, err := reader.SessionWatch(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "failed to read a session's saved watch time", "component", "api",
			"session", sessionID, "playback_session_id", sessionID, "error", err)
		return playback.WatchTime{}, false
	}
	return watch, found
}

// restoreReconstructedWatch is savedWatch for a session rebuilt from a stream
// token, bounded like restoreReconstructedClient.
func (h *PlaybackHandler) restoreReconstructedWatch(ctx context.Context, sessionID string) (playback.WatchTime, bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reconstructedClientTimeout)
	defer cancel()
	return h.savedWatch(ctx, sessionID)
}

// ReconstructedWatchRestorer is restoreReconstructedWatch for a transcode
// manager this handler does not own, such as jellycompat's, which rebuilds
// the same native sessions after a restart.
func ReconstructedWatchRestorer(store *PGPlaybackAdminStore) func(context.Context, string) (playback.WatchTime, bool) {
	return func(ctx context.Context, sessionID string) (playback.WatchTime, bool) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reconstructedClientTimeout)
		defer cancel()
		return readSavedWatch(ctx, store, sessionID)
	}
}

// observeEndSample measures a sample an end recorded from outside the live
// copy, which the copy, if any, never saw: the player was at position, paused
// or not, at the time at. A sample from before the measurement's latest one
// is left out.
func observeEndSample(session *playback.Session, position float64, paused bool, at time.Time) {
	if session.Watch.Measured && !at.After(session.Watch.Until) {
		return
	}
	session.Watch.Observe(position, paused, at)
}

type endWatchKey struct{}

// withEndWatch carries the measurement of the live copy an end removed
// before it writes the play's history from the attempt row (an
// administrator stop the player confirmed, an abort or an expiry that
// finishes an earlier stop), so that history is measured like the copy's.
func withEndWatch(ctx context.Context, session *playback.Session) context.Context {
	if session == nil || !session.Watch.Measured {
		return ctx
	}
	return context.WithValue(ctx, endWatchKey{}, session.Watch)
}

// endWatch is the measurement withEndWatch carried, or none.
func endWatch(ctx context.Context) playback.WatchTime {
	watch, _ := ctx.Value(endWatchKey{}).(playback.WatchTime)
	return watch
}

func fillEmptySessionFacts(session, live *playback.Session) {
	fill := func(dst *string, src string) {
		if *dst == "" {
			*dst = src
		}
	}
	if session.StartedAt.IsZero() {
		session.StartedAt = live.StartedAt
	}
	if session.PlayMethod == "" {
		session.PlayMethod = live.PlayMethod
		session.TranscodeAudio = live.TranscodeAudio
		session.TargetVideoCodec = live.TargetVideoCodec
		session.Subtitle = live.Subtitle
	}
	fill(&session.TargetVideoCodec, live.TargetVideoCodec)
	fill(&session.TargetResolution, live.TargetResolution)
	fill(&session.TargetAudioCodec, live.TargetAudioCodec)
	if session.TargetAudioChannels == 0 {
		session.TargetAudioChannels = live.TargetAudioChannels
	}
	fill(&session.OutputContainer, live.OutputContainer)
	fill(&session.OutputProtocol, live.OutputProtocol)
	if session.TargetBitrateKbps == 0 {
		session.TargetBitrateKbps = live.TargetBitrateKbps
	}
	fill(&session.TranscodeHWAccel, live.TranscodeHWAccel)
	if session.ToneMapMode == "" {
		session.ToneMapMode = live.ToneMapMode
	}
	if len(session.AdaptationReasons) == 0 && len(live.AdaptationReasons) > 0 && session.PlayMethod != playback.PlayDirect {
		session.AdaptationReasons = append([]string(nil), live.AdaptationReasons...)
	}
	fill(&session.ReportingNode, live.ReportingNode)
	fill(&session.PlanID, live.PlanID)
	fill(&session.StreamLocation, live.StreamLocation)
	fill(&session.MediaTransport, live.MediaTransport)
	fill(&session.RoutingExecution, live.RoutingExecution)
	if session.RoutingExecutionNodeID == 0 {
		session.RoutingExecutionNodeID = live.RoutingExecutionNodeID
	}
	fill(&session.RoutingEgress, live.RoutingEgress)
	if session.RoutingEgressNodeID == 0 {
		session.RoutingEgressNodeID = live.RoutingEgressNodeID
	}
	fill(&session.ClientIP, live.ClientIP)
	fill(&session.ClientName, live.ClientName)
	fill(&session.ClientVersion, live.ClientVersion)
	fill(&session.ClientBuild, live.ClientBuild)
	fill(&session.ClientChannel, live.ClientChannel)
	fill(&session.ClientUserAgent, live.ClientUserAgent)
	fill(&session.DeviceID, live.DeviceID)
	fill(&session.DevicePlatform, live.DevicePlatform)
	fill(&session.Origin, live.Origin)
	session.IsJellyfinCompat = session.IsJellyfinCompat || live.IsJellyfinCompat
	if session.Position < 0 {
		session.Position = live.Position
	}
	if session.MediaFileID == 0 {
		session.MediaFileID = live.MediaFileID
	}
	if session.RequestedMediaFileID == 0 {
		session.RequestedMediaFileID = live.RequestedMediaFileID
	}
	if session.AudioTrackIndex == 0 && live.AudioTrackIndex > 0 {
		session.AudioTrackIndex = live.AudioTrackIndex
	}
	if session.TimelineDuration <= 0 {
		session.TimelineDuration = live.TimelineDuration
	}
}

// reconstructedClientTimeout bounds the attempt and live-row reads a rebuild
// makes, so a stalled database delays a recovering stream by at most this much.
const reconstructedClientTimeout = 2 * time.Second

// restoreReconstructedClient fills the client of a session rebuilt from a
// stream token, whose recipe card leaves client metadata out to keep stream
// URLs short. The client comes from the session's shared live row, or from
// its start row once no live row is left, and only from a row of the card's
// own account and profile. The subtitle comes from the session's attempt
// instead: a restart can leave only the start row, and the attempt holds the
// plan the last replan committed. A failed read costs the session its client
// label, never its playback.
func (h *PlaybackHandler) restoreReconstructedClient(ctx context.Context, card *playback.RecipeCard) {
	if card == nil {
		return
	}
	// The rebuild registers the session even when the player abandons the
	// request that started it, so the reads must not end with that request.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reconstructedClientTimeout)
	defer cancel()
	subtitleFromAttempt := false
	if h.PlanStoreV3 != nil {
		record, err := h.PlanStoreV3.GetAttempt(ctx, card.SessionID)
		if err == nil && record != nil && record.UserID == card.UserID && record.ProfileID == card.ProfileID {
			card.PreparingParty = record.PartyPreparationRevision != 0
			card.Subtitle, subtitleFromAttempt = playback.SessionSubtitleFromPlanV3(&record.CurrentPlan), true
		}
	}
	reader, ok := h.AdminStore.(liveSessionReader)
	if !ok {
		return
	}
	live, err := reader.LiveSession(ctx, card.SessionID)
	if err != nil {
		if !errors.Is(err, playback.ErrSessionNotFound) {
			slog.WarnContext(ctx, "failed to restore the client of a rebuilt playback session", "component", "api",
				"session", card.SessionID, "playback_session_id", card.SessionID, "error", err)
		}
		return
	}
	if live.UserID != card.UserID || live.ProfileID != card.ProfileID {
		return
	}
	fill := func(dst *string, src string) {
		if *dst == "" {
			*dst = src
		}
	}
	fill(&card.ClientName, live.ClientName)
	fill(&card.ClientVersion, live.ClientVersion)
	fill(&card.ClientBuild, live.ClientBuild)
	fill(&card.ClientChannel, live.ClientChannel)
	fill(&card.ClientUserAgent, live.ClientUserAgent)
	fill(&card.DeviceID, live.DeviceID)
	fill(&card.DevicePlatform, live.DevicePlatform)
	fill(&card.Origin, live.Origin)
	if len(card.AdaptationReasons) == 0 {
		card.AdaptationReasons = live.AdaptationReasons
	}
	if !subtitleFromAttempt {
		card.Subtitle = live.Subtitle
	}
}

// compatCopyWithoutProgress reports a Jellyfin session copy that never saw
// the play's progress: a start that failed to route, or a replica that only
// served media while another replica took the reports. It must not record
// the play in place of a copy that did.
func compatCopyWithoutProgress(session *playback.Session) bool {
	return session.IsJellyfinCompat && session.Position <= 0
}

// playbackSpannedEpisodeLister lists the later episodes a multi-episode file
// serves. The catalog episode repository behind EpisodeLookup implements it
// (catalog.SpannedEpisodesSQL, the span every other reader uses).
type playbackSpannedEpisodeLister interface {
	SpannedEpisodeIDs(ctx context.Context, fileID int) ([]string, error)
}

var _ playbackSpannedEpisodeLister = (*catalog.EpisodeRepository)(nil)

// spannedEpisodeTargets finds the later episodes of a completed
// multi-episode file watched. Playback records the file against its first
// episode only, and each later episode of the range resolves to the same file,
// so leaving them unwatched would offer the file again as the next episode.
// The range is in the numbers the file is named with, which a series shown in
// another order does not show.
func (h *PlaybackHandler) spannedEpisodeTargets(ctx context.Context, file *models.MediaFile) ([]watchstate.LeafWatchTarget, error) {
	if file.EpisodeID == "" || file.MultiEpisodeEnd <= file.MultiEpisodeStart {
		return nil, nil
	}
	lister, ok := h.EpisodeLookup.(playbackSpannedEpisodeLister)
	if !ok {
		return nil, nil
	}
	ids, err := lister.SpannedEpisodeIDs(ctx, file.ID)
	if err != nil {
		return nil, fmt.Errorf("list episodes spanned by file %d: %w", file.ID, err)
	}
	targets := make([]watchstate.LeafWatchTarget, 0, len(ids))
	for _, id := range ids {
		targets = append(targets, watchstate.LeafWatchTarget{MediaItemID: id})
	}
	return targets, nil
}

func playbackProgressTarget(file *models.MediaFile) string {
	if file == nil {
		return ""
	}
	if file.EpisodeID != "" {
		return file.EpisodeID
	}
	return file.ContentID
}

func (h *PlaybackHandler) persistSeriesPlaybackPreference(
	ctx context.Context,
	userID int,
	profileID string,
	file *models.MediaFile,
) {
	if h.StoreProvider == nil || file == nil {
		return
	}

	key := h.playbackPreferenceKey(ctx, file)
	if key == "" {
		return
	}

	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to access user store for series playback preference", "component", "api", "user_id", userID, "error", err)
		return
	}

	pref := userstore.SeriesPlaybackPreference{
		ProfileID:  profileID,
		SeriesID:   key,
		Resolution: file.Resolution,
		HDR:        file.HDR,
		CodecVideo: file.CodecVideo,
	}
	// Only a row for the item itself can name one file; a series row spans
	// episodes that each have their own.
	if file.EpisodeID == "" {
		pref.FileID = file.ID
		pref.EditionKey = file.EditionKey
	}
	if err := store.SetSeriesPlaybackPreference(ctx, pref); err != nil {
		slog.ErrorContext(ctx, "failed to persist series playback preference", "component", "api", "series_id", key, "profile_id", profileID, "error", err)
	}
}

func (h *PlaybackHandler) persistAudioPreference(
	ctx context.Context,
	userID int,
	profileID string,
	file *models.MediaFile,
	trackIndex int,
) {
	if h.StoreProvider == nil || file == nil || trackIndex < 0 || trackIndex >= len(file.AudioTracks) {
		return
	}

	key := h.playbackPreferenceKey(ctx, file)
	if key == "" {
		return
	}

	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to access user store for audio preference", "component", "api", "user_id", userID, "error", err)
		return
	}

	track := file.AudioTracks[trackIndex]
	if err := store.SetAudioPreference(ctx, userstore.AudioPreference{
		ProfileID:       profileID,
		SeriesID:        key,
		AudioTrackIndex: trackIndex,
		AudioLanguage:   track.Language,
		TrackSignature:  playback.AudioTrackSignatureFromTrack(track),
	}); err != nil {
		slog.ErrorContext(ctx, "failed to persist audio preference", "component", "api", "series_id", key, "profile_id", profileID, "error", err)
	}
}

// --- Handler methods ---

func (h *PlaybackHandler) loadAuthorizedFile(r *http.Request, fileID int) (*models.MediaFile, error) {
	if h.fileResolver == nil || h.ItemAccess == nil {
		return nil, fmt.Errorf("playback authorization dependencies not configured")
	}
	file, err := h.fileResolver.GetByID(r.Context(), fileID)
	if err != nil {
		return nil, mapMediaFileLookupError(err)
	}
	if file == nil || file.MissingSince != nil {
		return nil, catalog.ErrItemNotFound
	}

	filter := requestAccessFilter(r)
	switch {
	case file.EpisodeID != "":
		if h.EpisodeLookup == nil {
			return nil, fmt.Errorf("episode lookup not configured")
		}
		episode, err := h.EpisodeLookup.GetByID(r.Context(), file.EpisodeID)
		if err != nil {
			return nil, err
		}
		if episode == nil {
			return nil, catalog.ErrEpisodeNotFound
		}
		if err := h.ItemAccess.EnsureAccessible(r.Context(), episode.SeriesID, filter); err != nil {
			return nil, err
		}
	case file.ContentID != "":
		if err := h.ItemAccess.EnsureAccessible(r.Context(), file.ContentID, filter); err != nil {
			return nil, err
		}
	case file.ExtraID != "":
		if h.ExtraLookup == nil {
			return nil, fmt.Errorf("extra lookup not configured")
		}
		extra, err := h.ExtraLookup.GetByID(r.Context(), file.ExtraID)
		if err != nil {
			if errors.Is(err, catalog.ErrExtraNotFound) {
				return nil, catalog.ErrItemNotFound
			}
			return nil, err
		}
		if extra == nil {
			return nil, catalog.ErrItemNotFound
		}
		if err := h.ItemAccess.EnsureAccessible(r.Context(), extra.ParentID, filter); err != nil {
			return nil, err
		}
	default:
		return nil, catalog.ErrItemNotFound
	}

	if !catalog.FileAllowedByAccess(file, filter) {
		return nil, catalog.ErrItemNotFound
	}

	return file, nil
}

// computeStartSegment returns the HLS segment number corresponding to a seek
// position given the segment duration. Both remote and local transcode paths
// use this to align ffmpeg output filenames with the VOD manifest.
func computeStartSegment(seekSeconds float64, segmentDuration int) int {
	if segmentDuration <= 0 {
		segmentDuration = 2
	}
	if seekSeconds <= 0 {
		return 0
	}
	return int(seekSeconds / float64(segmentDuration))
}

// alignedSeekSeconds snaps an encoded transcode's ffmpeg start position down
// to the boundary of the segment computeStartSegment assigns it. The synthetic
// VOD manifest declares segment N to begin at exactly N×segmentDuration;
// spawning ffmpeg at the raw seek position makes segment N actually begin up
// to one segment later, and hls.js aligns that content to the declared
// position — shifting the session's entire timeline (audio, video, and every
// out-of-band subtitle cue) late by seek mod segmentDuration. Copy-mode
// sessions serve ffmpeg's real manifest, whose declared timings match the
// fragments it produces, so they keep the raw seek.
func alignedSeekSeconds(seekSeconds float64, segmentDuration int, targetVideoCodec string) float64 {
	if strings.EqualFold(targetVideoCodec, "copy") || seekSeconds <= 0 {
		return seekSeconds
	}
	if segmentDuration <= 0 {
		segmentDuration = 2
	}
	return float64(computeStartSegment(seekSeconds, segmentDuration) * segmentDuration)
}

// HandleGetTranscodeManifest handles GET /playback/transcode/{session_id}/master.m3u8,
// and HEAD, whose body net/http drops.
// Legacy transports allow the session UUID to act as the access capability.
// Header-authenticated V3 transports require the live session owner on every
// request; their UUID is only a route identifier.
//
// Known-duration encoded sessions expose a synthetic full VOD manifest so the
// player can seek immediately. Copy-video sessions expose FFmpeg's real
// keyframe-aligned manifest and use the resolved stream origin the v3 plan
// reports as the timeline's stream_origin_seconds.
//
// Errors: 404 (playback_session_not_found / not_found) when the session is
// missing or cannot be reconstructed, 503 (unavailable) while the transcode is
// temporarily unavailable, and — for tone-map execution failures — 422
// (unsupported) with an X-Silo-Tone-Map-Execution-Error header of
// source_revision_changed or source_preflight_rejected. The 422 responses are
// additive to the existing 404 and 503 cases; the Jellyfin-compatible 415
// mapping is a separate surface and unchanged.
func (h *PlaybackHandler) HandleGetTranscodeManifest(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "session_id")
	// Before anything is loaded or rebuilt: loading a live session whose
	// encode has died restarts it, so a refusal after the load would already
	// have spent another device's transcode.
	if !requireGrantedAppOwnStream(w, r, h.PlanStoreV3, sessionID) {
		return
	}
	session, status, card, claims, reconstructErr := h.loadTranscodeServeSession(r, sessionID, -1)
	switch status {
	case playback.SessionMissing:
		writePlaybackSessionNotFound(w)
		return
	case playback.SessionLoadFailed:
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to load playback session")
		return
	case playback.SessionForbidden:
		writeError(w, http.StatusForbidden, "forbidden", "Session belongs to another user")
		return
	case playback.SessionUnauthorized:
		writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	case playback.SessionUnavailable:
		if writePlaybackTransportSupersededError(w, reconstructErr) || writePlaybackReconstructionError(w, r, h.PlanStoreV3, sessionID, reconstructErr) || writeNativeRouteBindingErrorV3(w, reconstructErr) {
			return
		}
		if writePlaybackToneMapExecutionError(w, reconstructErr) {
			return
		}
		if card == nil || card.ToneMapMode == "" {
			// A plain (non-tone-mapped) transcode whose token recipe cannot be
			// rebuilt is served the same 404 the second-chance reconstruct
			// branch produces: the session is effectively gone, and the client
			// re-plans rather than retrying a dead encode.
			writeError(w, http.StatusNotFound, "not_found", "Transcode session not found")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Transcode session is temporarily unavailable")
		return
	}
	if !requireOwningProfile(w, r, session) {
		return
	}
	if !requireNativeSessionAPIEgressV3(w, session) {
		return
	}
	attachPlaybackSession(r.Context(), session, claims)

	transcodeSession := h.tm.GetTranscodeSession(sessionID)
	if transcodeSession == nil && session.TranscodeNodeURL != "" {
		// No local session — relay to the remote transcode node, moving the
		// transcode to another executor if that node cannot be reached.
		h.touchSessionActivity(sessionID)
		var served bool
		transcodeSession, served = h.relayOrRehomeTranscode(w, r, session, clientRecipeCard(card, claims), -1, "/master.m3u8")
		if served {
			return
		}
	}
	if transcodeSession == nil && h.relayStaleCopyToCardNode(w, r, session, card, "/master.m3u8") {
		return
	}
	if transcodeSession == nil {
		// Local transcode whose process state was lost: reconstruct it from the
		// token recipe. The manifest path has no segment context, so pass -1 (use
		// the token's seek position).
		var secondChanceErr error
		transcodeSession, secondChanceErr = h.reconstructTransportForServe(r.Context(), sessionID, -1, card)
		if writePlaybackReconstructionError(w, r, h.PlanStoreV3, sessionID, secondChanceErr) || writePlaybackToneMapExecutionError(w, secondChanceErr) {
			return
		}
		if transcodeSession == nil {
			writeError(w, http.StatusNotFound, "not_found", "Transcode session not found")
			return
		}
	}
	h.touchSessionActivity(sessionID)

	rawQuery := r.URL.RawQuery
	if chi.URLParam(r, streamTokenParam) != "" {
		// The token rides the path, which the playlist's relative URIs
		// inherit. A copy in the query, such as one a sender appends to the
		// plan URL, would otherwise be repeated on every URI.
		rawQuery = playback.WithoutQueryParam(rawQuery, streamTokenParam)
	}
	manifest, err := transcodeSession.BuildPlaybackManifestContext(r.Context(), "segment/", rawQuery)
	if writeManifestQueryTooLong(w, err) {
		return
	}
	if errors.Is(err, playback.ErrSubtitleRenditionNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "Subtitle rendition not found")
		return
	}
	if err != nil {
		slog.Log(r.Context(), ctxerr.LogLevel(r.Context(), err, slog.LevelError), "build transcode manifest", "component", "api", "error", err, "session", sessionID, "playback_session_id", sessionID)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Transcode manifest not ready")
		return
	}
	playback.WarnIfPlaylistOversized(r.Context(), "api", sessionID, manifest)
	playback.WriteHLSManifest(w, r, manifest)
}

func writePlaybackToneMapExecutionError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, tonemap.ErrSourceRevisionChanged) {
		w.Header().Set(transcodenode.ToneMapExecutionErrorHeader, transcodenode.ToneMapSourceRevisionChangedCode)
		writeError(w, http.StatusUnprocessableEntity, "unsupported", "Tone-map source changed")
		return true
	}
	if errors.Is(err, playback.ErrToneMapSourceValidationUnavailable) {
		w.Header().Set(transcodenode.ToneMapExecutionErrorHeader, transcodenode.ToneMapSourceValidationUnavailableCode)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Transcode session is temporarily unavailable")
		return true
	}
	if errors.Is(err, tonemap.ErrSourcePreflightRejected) {
		w.Header().Set(transcodenode.ToneMapExecutionErrorHeader, transcodenode.ToneMapSourcePreflightRejectedCode)
		writeError(w, http.StatusUnprocessableEntity, "unsupported", "Tone-map source is unsupported by the selected executor")
		return true
	}
	return false
}

// HandleGetTranscodeSegment handles GET /playback/transcode/{session_id}/segment/{name}.
// Authorization follows the same negotiated legacy-versus-header-authenticated
// rule as the manifest endpoint above.
//
// Errors: 404 (playback_session_not_found / not_found) when the session is
// missing or cannot be reconstructed, or the segment does not exist; 404
// (playback_transport_superseded) when the URL's silo_transport names a
// transport a replan replaced; 503
// (unavailable) while the transcode is temporarily unavailable; and — for
// tone-map execution failures — 422 (unsupported) with an
// X-Silo-Tone-Map-Execution-Error header of source_revision_changed or
// source_preflight_rejected. The 422 responses are additive to the existing
// 404 and 503 cases; the Jellyfin-compatible 415 mapping is a separate surface
// and unchanged.
func (h *PlaybackHandler) HandleGetTranscodeSegment(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "session_id")
	// Before anything is loaded or rebuilt: loading a live session whose
	// encode has died restarts it, so a refusal after the load would already
	// have spent another device's transcode.
	if !requireGrantedAppOwnStream(w, r, h.PlanStoreV3, sessionID) {
		return
	}
	requestedSegment := -1
	subtitleSegment, isSubtitleSegment := playback.ParseSubtitleSegmentNumber(chi.URLParam(r, "name"))
	if segNum, parseErr := playback.ParseSegmentNumber(chi.URLParam(r, "name")); parseErr == nil {
		requestedSegment = segNum
	} else if isSubtitleSegment {
		requestedSegment = subtitleSegment
	}
	session, status, card, claims, reconstructErr := h.loadTranscodeServeSession(r, sessionID, requestedSegment)
	switch status {
	case playback.SessionMissing:
		writePlaybackSessionNotFound(w)
		return
	case playback.SessionLoadFailed:
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to load playback session")
		return
	case playback.SessionForbidden:
		writeError(w, http.StatusForbidden, "forbidden", "Session belongs to another user")
		return
	case playback.SessionUnauthorized:
		writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	case playback.SessionUnavailable:
		if writePlaybackTransportSupersededError(w, reconstructErr) || writePlaybackReconstructionError(w, r, h.PlanStoreV3, sessionID, reconstructErr) || writeNativeRouteBindingErrorV3(w, reconstructErr) {
			return
		}
		if writePlaybackToneMapExecutionError(w, reconstructErr) {
			return
		}
		if card == nil || card.ToneMapMode == "" {
			// A plain (non-tone-mapped) transcode whose token recipe cannot be
			// rebuilt is served the same 404 the second-chance reconstruct
			// branch produces: the session is effectively gone, and the client
			// re-plans rather than retrying a dead encode.
			writeError(w, http.StatusNotFound, "not_found", "Transcode session not found")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Transcode session is temporarily unavailable")
		return
	}
	if !requireOwningProfile(w, r, session) {
		return
	}
	if !requireNativeSessionAPIEgressV3(w, session) {
		return
	}
	attachPlaybackSession(r.Context(), session, claims)
	if !isSubtitleSegment && requestedSegment >= 0 {
		// Whichever path below serves or relays the segment, it is playback
		// progress once its bytes are out. A name without an index is an init
		// segment, which a player that is playing follows with media.
		w = httpstream.NotifySegmentDelivery(w, r, func() { h.sessionMgr.TouchPlayback(sessionID, requestedSegment) })
	}

	transcodeSession := h.tm.GetTranscodeSession(sessionID)
	if transcodeSession == nil && session.TranscodeNodeURL != "" {
		h.touchSessionActivity(sessionID)
		var served bool
		transcodeSession, served = h.relayOrRehomeTranscode(w, r, session, clientRecipeCard(card, claims), requestedSegment,
			"/segment/"+chi.URLParam(r, "name"))
		if served {
			return
		}
	}
	if transcodeSession == nil && h.relayStaleCopyToCardNode(w, r, session, card, "/segment/"+chi.URLParam(r, "name")) {
		return
	}
	if transcodeSession == nil {
		// Resume near the segment the client is fetching so reconstruct does not
		// restart from the original seek point and stall. A non-segment name
		// (e.g. init.mp4) parses as negative and falls back to the token position.
		var secondChanceErr error
		transcodeSession, secondChanceErr = h.reconstructTransportForServe(r.Context(), sessionID, requestedSegment, card)
		if writePlaybackReconstructionError(w, r, h.PlanStoreV3, sessionID, secondChanceErr) || writePlaybackToneMapExecutionError(w, secondChanceErr) {
			return
		}
		if transcodeSession == nil {
			writeError(w, http.StatusNotFound, "not_found", "Transcode session not found")
			return
		}
	}
	h.touchSessionActivity(sessionID)

	segmentName := chi.URLParam(r, "name")
	if isSubtitleSegment {
		// Subtitle rendition segments never wait out or restart the video
		// pipeline: they are answered from the cues already on disk, or read
		// through the source's index.
		transcodeSession.ServeSubtitleSegment(w, r, segmentName)
		return
	}
	segmentLease, err := playback.OpenSegmentWithRecovery(r.Context(), transcodeSession, segmentName, playback.SegmentRecoveryOptions{
		SessionID: sessionID,
		Component: "api",
		Restart: func(ctx context.Context, segNum int, seenGeneration time.Time) (playback.SegmentRecoveryTarget, bool, error) {
			return h.tm.RestartSegmentLocked(ctx, sessionID, transcodeSession, segNum, seenGeneration)
		},
		CopyLookaheadTimeout: 1200 * time.Millisecond,
	})
	if err != nil {
		if h.tm.ServePastEndOfStream(r.Context(), w, transcodeSession, transcodeSession.Opts().MediaFileID, segmentName, err) {
			return
		}
		if r.Context().Err() != nil {
			// net/http also ends the context of a client that only
			// half-closed and is still reading. Answer it as a timed-out
			// wait would: writing nothing reaches it as an empty 200.
			err = playback.ErrSegmentNotFound
		}
		if writePlaybackToneMapExecutionError(w, err) {
			return
		}
		if errors.Is(err, playback.ErrSegmentNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "Segment not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to load segment")
		return
	}

	w.Header().Set("Cache-Control", "no-store, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	defer func() { _ = segmentLease.Close() }()
	sw := httpstream.NewRollingDeadlineWriter(w)
	http.ServeContent(sw, r, segmentLease.Info.Name(), segmentLease.Info.ModTime(), segmentLease.File)
	if r.Method == http.MethodGet &&
		sw.CompletedFullResponse(segmentLease.Info.Size()) {
		if segNum, parseErr := playback.ParseSegmentNumber(segmentName); parseErr == nil {
			transcodeSession.ReportSegmentDownloadedForGeneration(segNum, segmentLease.Generation)
		}
	}
}

// buildProxyManifestURL signs a stream token carrying the session's full
// reconstruction recipe and builds the manifest URL. proxyNode is the planner's
// pick; when nil the URL falls back to the API-local path, where the token rides
// a path segment (transcodeManifestURL) so the integrated server can
// reconstruct from it.
//
// requireMediaAuth is the attempt's negotiated media-auth mode: such a session
// never receives a token, and therefore never a proxy origin either, since a
// proxy authenticates from the token in the URL path alone. It gets the
// API-local manifest path, which the client fetches with its own credential.
//
// queryToken keeps an API-local URL's token in the ?st= query
// (transcodeManifestURL).
//
// path is the client's access path. A proxy with no origin on it is the same
// as no proxy: the manifest stays API-local and this server relays the node.
// So is a proxy this server cannot sign a token for (no current signing keys,
// or no usable key for that row): the client gets this server's manifest with
// this server's own token, never a URL without a credential.
func (h *PlaybackHandler) buildProxyManifestURL(card playback.RecipeCard, proxyNode *nodepool.Node, requireMediaAuth, queryToken bool, path netaccess.Path, direct nodepool.DirectMedia) string {
	base := proxyNode.MediaURLFor(path, direct)
	if base == "" || requireMediaAuth {
		return h.apiManifestURL(card, requireMediaAuth, queryToken)
	}
	card.RoutingEgressNodeID = proxyNode.ID
	token := h.signSessionTokenFor(proxyNode, card, requireMediaAuth)
	if token == "" {
		return h.apiManifestURL(card, requireMediaAuth, queryToken)
	}
	return nodepool.NodeEndpoint(base, "/stream/transcode/"+token+"/master.m3u8")
}

// apiManifestURL is the manifest on this server for a session no proxy
// serves. Its token names this server as the egress, as the session the
// caller records does, so this server can rebuild from it.
func (h *PlaybackHandler) apiManifestURL(card playback.RecipeCard, requireMediaAuth, queryToken bool) string {
	card.RoutingEgress = string(noderouting.EgressAPI)
	card.RoutingEgressNodeID = 0
	return transcodeManifestURL(card.SessionID, h.signSessionToken(card, requireMediaAuth), queryToken)
}

// writeManifestQueryTooLong answers a playlist request refused with
// playback.ErrManifestQueryTooLong, and reports whether err was that.
func writeManifestQueryTooLong(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, playback.ErrManifestQueryTooLong) {
		return false
	}
	writeError(w, http.StatusBadRequest, "bad_request", "Playlist request query is too long")
	return true
}

func writeTranscodeNodeUnavailable(w http.ResponseWriter) {
	http.Error(w, "transcode node unavailable", http.StatusBadGateway)
}

// relayToTranscodeNode forwards a request to the remote transcode node and
// writes the response. It writes nothing and returns an error wrapping
// errTranscodeNodeUnreachable when the node could not be reached at all, so the
// caller can move the transcode elsewhere before answering; every other outcome,
// node HTTP errors included, is written and returns nil.
func (h *PlaybackHandler) relayToTranscodeNode(w http.ResponseWriter, r *http.Request, transcodeNodeURL, path string) error {
	sessionID := chi.URLParam(r, "session_id")
	targetURL := transcodeNodeURL + path
	isSegmentRoute := strings.Contains(path, "/segment/")
	_, segmentParseErr := playback.ParseSegmentNumber(filepath.Base(path))
	isMediaSegment := segmentParseErr == nil
	isPlaylist := strings.HasSuffix(path, ".m3u8")
	// Capture the signed stream token ("st") before stripping it from the URL.
	// We forward it out-of-band as a header so the node can reconstruct after a
	// self-restart, while keeping it out of the forwarded/logged URL.
	stToken := streamTokenFromRequest(r)
	// A token in the request path is inherited by the relative URIs of the
	// node's playlist, so the playlist needs no rewrite.
	tokenInPath := chi.URLParam(r, streamTokenParam) != ""
	// Strip the signed stream token ("st") before forwarding/logging: it is a
	// 24h bearer reconstruction descriptor exposing media path + recipe claims.
	// Other query params are preserved, including an account "token" the node
	// echoes into segment URIs for players that cannot send headers, so log
	// targetURL only through logredact.
	query := r.URL.Query()
	query.Del("st")
	if encoded := query.Encode(); encoded != "" {
		targetURL += "?" + encoded
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, targetURL, nil)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return nil
	}
	if err := nodeauth.SignTranscode(req, transcodeNodeURL, h.NodeKeys); err != nil {
		if transcodeproxy.NodeUnsignable(err) {
			// A node without a key, or no longer registered at the URL, is
			// unavailable to this server. It is not moved off: a registry
			// that is empty or stale here could sign for no node at all, and
			// moving would restart a healthy transcode on every hop.
			transcodeproxy.WarnNodeUnsignable(r.Context(), "api", transcodeNodeURL, err)
			writeTranscodeNodeUnavailable(w)
			return nil
		}
		slog.WarnContext(r.Context(), "cannot sign the relay to a transcode node", "component", "playback",
			"node", logredact.SanitizeURL(transcodeNodeURL), "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return nil
	}
	if isSegmentRoute {
		// The node's immediate transport peer is this API process, so receiving a
		// complete response there does not prove that the browser received it.
		// Suppress node-local accounting and acknowledge only after the downstream
		// writer completes. Forward range validators so both hops serve the same
		// representation.
		transcodeproxy.PrepareRequest(req, r)
	}
	// Best-effort forward of the stream token as a header so the node's
	// reconstruct path (X-Silo-Stream-Token) can rebuild after a self-restart.
	// Verify at the API boundary and confirm it belongs to this session; an
	// invalid or missing token never blocks the live proxy. validToken is kept so
	// the same verified token can be re-injected into the node's manifest segment
	// URIs below.
	var validToken string
	var validClaims *streamtoken.Claims
	if stToken != "" && h.JWTSecret != "" {
		claims, verifyErr := auth.VerifyStreamToken(h.StreamTokens, h.JWTSecret, stToken)
		if verifyErr == nil && claims.SessionID == sessionID {
			req.Header.Set("X-Silo-Stream-Token", stToken)
			validToken = stToken
			validClaims = claims
		} else if verifyErr != nil {
			slog.WarnContext(r.Context(), "stream token not forwarded to transcode node", "component", "api", "error", verifyErr, "playback_session_id", sessionID)
		}
	}
	reinjectToken := validToken != "" && !tokenInPath
	if isPlaylist && !reinjectToken {
		// The playlist passes through, so ask the node only for codings the
		// client accepts (an answer the client still refuses is encoded
		// again below). A playlist this relay rewrites leaves the field to
		// Go's transport, which asks for gzip and decodes the body.
		req.Header.Set("Accept-Encoding", playback.ManifestRelayAcceptEncoding(r))
	}

	resp, err := transcodeproxy.DoNode(transcodeproxy.NodeClient(), req, transcodeNodeURL, "stream")
	if err != nil {
		nodepool.ReportConnectFailure(h.NodePlanner, transcodeNodeURL, err)
		if r.Context().Err() == nil && h.transcodeNodeUnreachable(transcodeNodeURL, err) {
			slog.WarnContext(r.Context(), "transcode node unreachable from the relay", "component", "api", "error", logredact.SanitizeText(err.Error()), "url", logredact.SanitizeURL(targetURL), "playback_session_id", sessionID)
			return fmt.Errorf("%w: %w", errTranscodeNodeUnreachable, err)
		}
		slog.Log(r.Context(), ctxerr.LogLevel(r.Context(), err, slog.LevelError), "proxy to transcode node", "component", "api", "error", logredact.SanitizeURLError(err), "url", logredact.SanitizeURL(targetURL), "playback_session_id", sessionID)
		writeTranscodeNodeUnavailable(w)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()

	if isRedirectStatus(resp.StatusCode) && refusesRelayRedirects(r.Context()) {
		// The Location is not logged: it may carry a signed token.
		slog.WarnContext(r.Context(), "transcode node answered a redirect; not relayed", "component", "api", "status", resp.StatusCode, "playback_session_id", sessionID)
		writeTranscodeNodeUnavailable(w)
		return nil
	}
	if transcodeproxy.NodeRefusedRelay(resp.StatusCode) {
		// The client authenticated with this server; the node refused this
		// server's signature or the token it forwarded.
		transcodeproxy.WarnNodeRefusedRelay(r.Context(), "api", transcodeNodeURL, resp.StatusCode, h.NodeKeys)
		writeTranscodeNodeUnavailable(w)
		return nil
	}

	// The node strips "st" from the request query (kept out of node URLs/logs),
	// so the segment/init URIs in the manifest it builds carry no token. Without
	// it, a segment fetched after a node or API restart cannot reconstruct the
	// session and 404s. Re-inject the client-facing token into every URI at this
	// boundary so the client's later segment requests carry "st" again. Only the
	// manifest body is rewritten; segments stream through untouched. For a
	// client that negotiated hls_variable_substitution_v1, a long title's
	// playlist carries the token once (EXT-X-DEFINE) instead of on every segment
	// URI, which would put it over the 4 MiB some players accept. A request that
	// carries the token in its path (transcodeManifestURL) needs none of this:
	// the node's relative URIs resolve under that path, so its playlist is
	// relayed as it is.
	if reinjectToken && resp.StatusCode == http.StatusOK && isPlaylist {
		writeTokenReinjectedNodeManifest(w, r, resp, validToken, validClaims.HLSVariableSubstitution, targetURL, sessionID)
		return nil
	}

	if isPlaylist && resp.StatusCode == http.StatusOK {
		playlist, recode, err := playback.RecodeRelayedManifest(r, resp)
		if writeManifestQueryTooLong(w, err) {
			return nil
		}
		if err != nil {
			slog.Log(r.Context(), ctxerr.LogLevel(r.Context(), err, slog.LevelError), "read transcode node manifest", "component", "api", "error", err, "url", logredact.SanitizeURL(targetURL), "playback_session_id", sessionID)
			writeTranscodeNodeUnavailable(w)
			return nil
		}
		if recode {
			transcodeproxy.CopyResponseHeaders(w.Header(), resp.Header)
			playback.WriteHLSManifest(w, r, playlist)
			return nil
		}
	}

	generation := resp.Header.Get(transcodeproxy.GenerationHeader)
	transcodeproxy.CopyResponseHeaders(w.Header(), resp.Header)
	// Proxied transcode output can stream past the server's absolute
	// WriteTimeout; roll the write deadline with progress instead.
	sw := httpstream.NewRollingDeadlineWriter(w)
	sw.WriteHeader(resp.StatusCode)
	if _, copyErr := io.Copy(sw, resp.Body); copyErr != nil {
		if r.Context().Err() == nil && errors.Is(copyErr, nodepool.ErrNodeNotAnswering) {
			slog.WarnContext(r.Context(), "transcode node stopped answering during relay body read", "component", "api", "error", logredact.SanitizeText(copyErr.Error()), "node", logredact.SanitizeURL(transcodeNodeURL), "playback_session_id", sessionID)
		}
		if r.Context().Err() == nil {
			// A clean end would let a chunked client accept the short body as complete.
			panic(http.ErrAbortHandler)
		}
		return nil
	}
	fullSize := transcodeproxy.FullRepresentationSize(resp)
	if isMediaSegment && generation != "" && r.Method == http.MethodGet &&
		sw.CompletedFullResponse(fullSize) {
		_ = http.NewResponseController(w).Flush()
		transcodeproxy.AcknowledgeAsync(r.Context(), transcodeproxy.NodeClient(), transcodeNodeURL, path, h.NodeKeys, generation, func(ackErr error) {
			slog.WarnContext(context.WithoutCancel(r.Context()), "acknowledge transcode segment completion", "component", "api", "error", ackErr, "playback_session_id", sessionID)
		})
	}
	return nil
}

// writeTokenReinjectedNodeManifest answers a relayed node playlist with the
// client's stream token appended to every URI (relayToTranscodeNode), carried
// once through EXT-X-DEFINE when the token's claims negotiated it. A playlist
// too large to read or rewrite is refused as the node itself refuses one.
func writeTokenReinjectedNodeManifest(w http.ResponseWriter, r *http.Request, resp *http.Response, token string, substitute bool, targetURL, sessionID string) {
	appendToken := playback.AppendManifestQueryParam
	if substitute {
		appendToken = playback.AppendManifestQueryParamWithSubstitution
	}
	var rewritten []byte
	body, err := playback.ReadRelayedManifest(resp)
	if err == nil {
		rewritten, err = appendToken(body, streamTokenParam, token)
	}
	if writeManifestQueryTooLong(w, err) {
		return
	}
	if err != nil {
		slog.Log(r.Context(), ctxerr.LogLevel(r.Context(), err, slog.LevelError), "read transcode node manifest", "component", "api", "error", err, "url", logredact.SanitizeURL(targetURL), "playback_session_id", sessionID)
		writeTranscodeNodeUnavailable(w)
		return
	}
	playback.WarnIfPlaylistOversized(r.Context(), "api", sessionID, rewritten)
	for k, vv := range resp.Header {
		canonical := http.CanonicalHeaderKey(k)
		if canonical == "Content-Length" || canonical == "Content-Encoding" || canonical == "Content-Type" ||
			canonical == "Cache-Control" || canonical == "Pragma" || canonical == "Vary" {
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	playback.WriteHLSManifest(w, r, rewritten)
}

// maybeStartThrottler reads throttle settings and starts the throttler if enabled.
func (h *PlaybackHandler) maybeStartThrottler(ctx context.Context, session *playback.TranscodeSession) {
	playback.StartConfiguredTranscodeThrottler(ctx, h.SettingsRepo, session)
}

// findAlternateFiles returns every compatible edition/version candidate in
// fallback order. Non-4K versions come first because they can escape a
// disabled-4K-transcode terminal; within each class SDR comes first, then
// resolution, then bitrate. Callers that plan candidates must keep trying
// after a terminal: a lower-resolution candidate can still fail while a later
// 4K candidate direct-plays or remuxes without forbidden video encoding.
//
// Only versions the viewer may play are returned: the per-file checks
// loadAuthorizedFile applies to a requested file (library access and the
// maximum playback quality), and present on disk as far as the catalog and
// this start or replan know. The sibling query itself is
// unfiltered, and the requested file's authorization says nothing about which
// library a sibling version lives in or how high its resolution is.
func (h *PlaybackHandler) findAlternateFiles(ctx context.Context, source *models.MediaFile, filter catalog.AccessFilter) ([]*models.MediaFile, error) {
	if h.FileVersionFetcher == nil {
		return nil, fmt.Errorf("file version fetcher not configured")
	}

	var files []*models.MediaFile
	var err error
	if source.EpisodeID != "" {
		files, err = h.FileVersionFetcher.GetByEpisodeID(ctx, source.EpisodeID)
	} else {
		files, err = h.FileVersionFetcher.GetByContentID(ctx, source.ContentID)
	}
	if err != nil {
		return nil, err
	}

	aliases := catalog.ResolveEditionAliases(files, filter)
	sourceIndex := slices.IndexFunc(files, func(file *models.MediaFile) bool {
		return file != nil && file.ID == source.ID && file.EditionKey == source.EditionKey &&
			file.MissingSince == nil && catalog.FileAllowedByAccess(file, filter)
	})
	candidates := make([]*models.MediaFile, 0, len(files))
	for _, f := range files {
		if f == nil || f.ID == source.ID {
			continue
		}
		if f.MissingSince != nil || !catalog.FileAllowedByAccess(f, filter) || sourceOutOfReachV3(ctx, f) {
			continue
		}
		// Only a copy of the same part shares the clock of the file it replaces.
		// Any library the viewer may use can hold one.
		if (parttimeline.IsVideoPart(source) || parttimeline.IsVideoPart(f)) && !parttimeline.SamePart(source, f) {
			continue
		}
		if f.EditionKey != source.EditionKey && (sourceIndex < 0 || !aliases.AllowsSubstitution(files[sourceIndex], f)) {
			continue
		}
		if source.PresentationGroupKey != "" && f.PresentationGroupKey != "" && f.PresentationGroupKey != source.PresentationGroupKey {
			continue
		}
		if source.PresentationKind != "" && f.PresentationKind != "" && f.PresentationKind != source.PresentationKind {
			continue
		}
		candidates = append(candidates, f)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	// Prefer non-4K before 4K so a lower-resolution sibling is tried first.
	// Keep 4K siblings at the end: when no non-4K sibling exists, the planner
	// may still direct-play or remux one because the policy only forbids video
	// encoding.
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		a4K := playback.Is4KMediaFileV3(a)
		b4K := playback.Is4KMediaFileV3(b)
		if a4K != b4K {
			return !a4K
		}
		// Prefer SDR over HDR (SDR = !HDR, so !HDR < HDR means SDR first).
		if a.HDR != b.HDR {
			return !a.HDR
		}
		aRes := resolutionRank(a.Resolution)
		bRes := resolutionRank(b.Resolution)
		if aRes != bRes {
			return aRes > bRes
		}
		return a.Bitrate > b.Bitrate
	})

	return candidates, nil
}

const (
	transcodeResolution2160p = "2160p"
	transcodeResolution1080p = "1080p"
	transcodeResolution720p  = "720p"
	transcodeResolution480p  = "480p"
	transcodeResolution420p  = "420p"
	transcodeResolution328p  = "328p"
)

// resolutionRank returns a numeric rank for resolution sorting.
func resolutionRank(res string) int {
	height, known := transcodeResolutionHeight(res)
	if !known {
		return 0
	}

	switch {
	case height >= 2160:
		return 4
	case height >= 1080:
		return 3
	case height >= 720:
		return 2
	case height >= 480:
		return 1
	default:
		return 0
	}
}

func transcodeResolutionHeight(resolution string) (int, bool) {
	switch resolution {
	case transcodeResolution2160p:
		return 2160, true
	case transcodeResolution1080p:
		return 1080, true
	case transcodeResolution720p:
		return 720, true
	case transcodeResolution480p:
		return 480, true
	case transcodeResolution420p:
		return 420, true
	case transcodeResolution328p:
		return 328, true
	default:
		return 0, false
	}
}
