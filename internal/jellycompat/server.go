package jellycompat

import (
	"context"
	"io/fs"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/artworkserve"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/profileedits"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// Dependencies holds the pluggable pieces used by the compat server.
type Dependencies struct {
	Config *config.Config
	// ArtworkHandler serves signed native asset URLs after compatibility redirects.
	ArtworkHandler http.Handler
	// AppContext is the process lifecycle context. When set, it bounds the
	// periodic orphan-transcode sweep so it stops on shutdown; nil (tests) makes
	// the sweep a single boot-time run instead of a long-lived ticker.
	AppContext context.Context
	// RegisterShutdownWork retains asynchronous cleanup completion until the
	// owning process's graceful-shutdown deadline. Nil is valid for embeddings.
	RegisterShutdownWork func(<-chan struct{})
	// LiveConfig returns the current hot-reloaded config. May be nil (tests,
	// worker modes); read through CurrentConfig(), which falls back to Config.
	LiveConfig       func() *config.Config
	DB               *pgxpool.Pool
	SecretCipher     *secret.Cipher // at-rest credential cipher (required when DB is set)
	ClientIPResolver *clientip.Resolver
	// IngressTokens validates the X-Silo-Ingress-Token network access
	// provider plugins stamp on proxied requests. Nil accepts no tokens.
	IngressTokens *netaccess.Registry
	// ActivityLogWriter records compat requests in the same activity log as the
	// native API, attributed to the compat session's account. Nil disables it.
	ActivityLogWriter activitylog.Writer
	// ProfileEditsWaker is the native API's (Dependencies.ProfileEditsWaker).
	ProfileEditsWaker profileedits.Waker
	// NodeID stamps activity log entries with the serving node.
	NodeID string
	// StreamTelemetry is the local observation-only registry shared with the
	// native API process. May be nil, which makes every media route unobserved.
	StreamTelemetry *streamtelemetry.Registry
	Now             func() time.Time
	TokenGenerator  func() string
	SessionStore    *SessionStore
	IDCodec         *ResourceIDCodec
	DeviceProfiles  *DeviceProfileStore
	PlaybackStore   CompatPlaybackStore
	// RecipeNodeStore hands remote-transcode reconstruction recipes to the
	// control-plane recipe store (Redis) so a restarted transcode node can rebuild
	// a jellycompat session. Optional; nil disables the handoff.
	RecipeNodeStore recipeNodePutter
	// StreamDeny is the shared playback deny marker store the relays to
	// transcode nodes check. Nil denies nothing.
	StreamDeny *playback.StreamDeny
	// OpenStreams is the process's registry of media responses in flight,
	// which a deny ends. Nil ends none.
	OpenStreams *playback.OpenStreams
	// EventBus carries cluster events. The playback handler subscribes to
	// proxies' requests to move a transcode off a node they cannot reach. Nil
	// leaves proxy-egress transcodes without that failover.
	EventBus      cache.EventBus
	LoginResolver loginResolver
	// ProfilePINAttempts is the native API's profile PIN limiter, shared so
	// password#pin guesses count against the same per-profile budget. Nil
	// gets a process-local limiter.
	ProfilePINAttempts *ratelimit.AttemptLimiter
	// RateLimit is the native API's request rate limiter, shared (not copied)
	// so admin budget changes reload in place for both listeners and a client
	// IP spends one set of counters across them. Nil disables rate limiting on
	// this listener, as on the native API when rate limiting is off.
	RateLimit     *ratelimit.Middleware
	Authenticator *Authenticator
	WebFS         fs.FS
	// FrontendFS is the embedded Silo frontend asset filesystem (web/dist),
	// used to serve app-relative artwork such as bundled collection-template
	// posters that have no remote origin. Optional.
	FrontendFS fs.FS
	// HTTPClient fetches images the compat image routes proxy. The default
	// uses a netguard transport; see ArtworkStore.
	HTTPClient *http.Client
	// ArtworkStore is the artwork blob store. A proxied image URL may reach
	// the server's local network only when it is a direct URL to this store
	// (artworkurl.FetchContext); every other URL reaches public addresses only.
	ArtworkStore blobstore.Store
	// StreamStoredArtwork makes the image routes answer a stored image with its
	// bytes, read from ArtworkStore, instead of a redirect to a link. It is set
	// where the links point back at this server (a local store) or at a token
	// endpoint, so a stored image never leaves through a link a cache keeps.
	// Other S3 installs redirect.
	StreamStoredArtwork bool
	// ArtworkRepair queues the repair of a stored image a streamed request finds
	// missing. Nil queues none.
	ArtworkRepair artworkserve.Repairer
	// AvatarStore holds uploaded profile avatars (the store
	// handlers.NewProfileAvatarStore returns). Nil disables uploaded avatars.
	AvatarStore blobstore.Store

	// Direct service dependencies (replaces Client)
	ContentService  ContentService
	UserDataService UserDataService
	AuthService     *auth.Service
	// DeviceLogin serves Jellyfin Quick Connect on Silo's device sign-in
	// (auth.DeviceLoginService). Nil turns Quick Connect off:
	// /QuickConnect/Enabled answers false.
	DeviceLogin QuickConnectService

	// WatchCompletionObserver is notified when a Jellyfin-compat mark-played
	// completes a watch, so fully-watched items leave the watchlist. Optional.
	WatchCompletionObserver watchstate.CompletionObserver

	// UserStateEvents, when set, carries watched-state changes between the
	// compatibility layer, first-party clients and API replicas, and feeds the
	// socket's UserDataChanged notifications.
	UserStateEvents UserStateEvents

	// Autoscan / admin compatibility support.
	APIKeyValidator  apiKeyValidator
	APIKeyUserLoader apiKeyUserLoader
	ScanQueue        scantrigger.Queuer

	// Catalog repos (for ContentService construction)
	BrowseRepo            *catalog.BrowseRepository
	ItemRepo              *catalog.ItemRepository
	SeasonRepo            *catalog.SeasonRepository
	EpisodeRepo           *catalog.EpisodeRepository
	ProviderIDRepo        *catalog.ProviderIDRepository
	DetailSvc             *catalog.DetailService
	FolderRepo            *catalog.FolderRepository
	CatalogSearchProvider catalog.CatalogSearchProvider

	// Person repository
	PersonRepo *catalog.PersonRepository

	// LibraryArtwork resolves library poster and collection artwork keys. Nil
	// resolves none.
	LibraryArtwork LibraryArtworkResolver

	// Playback
	SessionMgr SessionManagerInterface
	// SessionSyncer flushes native session-manager state into the shared
	// admin live-session table right after compat playback starts/stops, so
	// the activity dashboard doesn't wait for the periodic reconciler tick.
	// Optional.
	SessionSyncer PlaybackSessionSyncer

	// RestoreReconstructedWatch returns the watch-time measurement saved for
	// a native session, so one this server rebuilds after a restart keeps
	// measuring the same play. Optional.
	RestoreReconstructedWatch func(ctx context.Context, sessionID string) (playback.WatchTime, bool)
	// StreamEnds stores where a transcode found a file's media ends; nil
	// stores nothing.
	StreamEnds *playback.StreamEndRecorder

	MarkerPopulation  MarkerPopulationService
	FileResolver      FilePathResolver
	MediaSourceOwners MediaSourceOwnerLookup // optional; resolves media-source ids sent as item ids
	Downloads         DownloadServer         // serves /Items/{id}/Download; nil refuses every download
	UserStoreProvider userstore.UserStoreProvider
	// AdminDefaults supplies the administrator's defaults for settings that
	// declare admin_default, such as Next Up ordering (the node's shared
	// *config.AdminDefaults). Nil uses the contract defaults.
	AdminDefaults          settingsresolve.ServerSettings
	WatchScrobbler         PlaybackWatchScrobbler
	StableIdentityResolver watchsync.ScrobbleIdentityResolver
	AccessFilterFn         AccessFilterResolver
	PlaybackScopeResolver  ScopeResolver
	NodePlanner            nodepool.SessionPlanner
	JWTSecret              string
	// StreamTokens mints proxy stream tokens in the format the proxy
	// verifies; nil keeps every token HS256 under JWTSecret.
	StreamTokens *auth.StreamTokens
	// NodeKeys signs calls to transcode nodes; see nodeauth.Keyring.
	NodeKeys nodeauth.Keyring
	// SourceGrants grants transcode nodes the sources they start on.
	SourceGrants *nodesource.Grants
	Recommender  recommendations.Recommender
	RecWorker    *recommendations.Worker
	// RecommendationReader serves /Movies/Recommendations from the cached
	// rows the native API reads; nil answers an empty list.
	RecommendationReader RecommendationRowReader

	// CollectionPosters picks each viewer's BoxSet poster; without it BoxSets
	// show only uploaded and template posters.
	CollectionPosters CollectionPosterResolver

	// Settings (optional; reads server_settings for watched threshold, etc.)
	SettingsRepo SettingsReader

	// RatingSources is the administrator's choice of external ratings, the
	// native API's. Items carry CriticRating only when it shows the Rotten
	// Tomatoes critic score. Nil shows only IMDb and TMDB.
	RatingSources *ratingsources.Policy

	// Subtitle support (optional)
	SubtitleRepo  subtitles.Repository // optional; downloaded subtitle support
	SubtitleBlobs subtitles.BlobStore  // optional; backs downloaded subtitle reads
	// KeptSubtitles reads embedded tracks from kept copies or through the
	// file's index before the subtitle cache demuxes a source; nil demuxes.
	KeptSubtitles playback.EmbeddedSubtitleSource
	// AudioPreferences and SubtitlePreferences save the tracks Jellyfin
	// clients play as the series' remembered tracks (optional).
	AudioPreferences    AudioPreferenceWriter
	SubtitlePreferences SubtitlePreferenceWriter
	// SubtitlePlaySync aligns a subtitle the first time a client is served
	// it, when it was never synced; nil leaves that to a request.
	SubtitlePlaySync subtitles.PlaySyncer
	// Trickplay serves seek-bar preview sheets; nil answers 404.
	Trickplay TrickplaySheets
}

// CurrentConfig returns the live config when hot reload is wired, falling
// back to the startup snapshot otherwise.
func (d *Dependencies) CurrentConfig() *config.Config {
	if d.LiveConfig != nil {
		if cfg := d.LiveConfig(); cfg != nil {
			return cfg
		}
	}
	return d.Config
}

// RealtimeMonitoringEnabled reads the hot-reloaded server-wide
// scanner.realtime_monitoring switch. Without any config it reports the
// setting's default, on.
func (d *Dependencies) RealtimeMonitoringEnabled() bool {
	if cfg := d.CurrentConfig(); cfg != nil {
		return cfg.Scanner.RealtimeMonitoring
	}
	return true
}

// Server wraps the compat HTTP handler.
type Server struct {
	cfg     *config.Config
	handler http.Handler
	deps    Dependencies
}

// NewServer creates a new Jellyfin-compatibility server.
func NewServer(cfg *config.Config) *Server {
	return NewServerWithDependencies(NewDependencies(cfg))
}

// NewServerWithDependencies creates a new Jellyfin-compatibility server using explicit dependencies.
func NewServerWithDependencies(deps Dependencies) *Server {
	deps = withDefaults(deps)
	return &Server{
		cfg:     deps.Config,
		handler: NewRouter(deps),
		deps:    deps,
	}
}

// Handler returns the compat HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// HTTPServer builds an http.Server using the compat listen address.
func (s *Server) HTTPServer() *http.Server {
	return &http.Server{
		Addr:    s.cfg.JellyfinCompat.Listen,
		Handler: s.handler,
	}
}

// Dependencies returns the resolved dependency set.
func (s *Server) Dependencies() Dependencies {
	return s.deps
}

// SessionStore returns the compat session store for external revocation hooks.
func (s *Server) SessionStore() *SessionStore {
	return s.deps.SessionStore
}

// StartBackgroundTasks starts background goroutines tied to the server lifecycle.
// Call this once after constructing the server; goroutines stop when ctx is cancelled.
// The returned channel closes after the initial terminal recovery scan so
// callers can order broader stale-session sweeps behind authoritative compat
// recovery without delaying HTTP startup.
func (s *Server) StartBackgroundTasks(ctx context.Context, queues *workpoll.Poller) <-chan struct{} {
	if s.deps.DB != nil {
		repo := NewSessionRepository(s.deps.DB, s.deps.SecretCipher)
		StartSessionCleanupWithPlaybackStore(ctx, repo, s.deps.PlaybackStore, s.deps.DeviceProfiles, 1*time.Hour)
	}
	if durable, ok := s.deps.PlaybackStore.(*DurableCompatPlaybackStore); !ok || durable.pool == nil {
		queues = nil // The pending stops are in memory, not in the database.
	}
	return StartTerminalScrobbleRecovery(ctx, s.deps.PlaybackStore, s.deps.WatchScrobbler, queues.Watch(workpoll.Queue{
		Name:    "jellycompat_pending_terminals",
		HasWork: `EXISTS (SELECT 1 FROM jellycompat_playback_sessions WHERE expires_at > now() AND ` + pendingTerminalSQL + `)`,
		Every:   30 * time.Second,
	}))
}

// NewDependencies fills in sensible defaults for optional compat dependencies.
func NewDependencies(cfg *config.Config) Dependencies {
	return Dependencies{
		Config:         cfg,
		Now:            time.Now,
		TokenGenerator: uuid.NewString,
	}
}
