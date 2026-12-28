// Package api provides the HTTP router and middleware setup for Silo.
package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/animeids"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/apiusage"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/autoscan"
	"github.com/Silo-Server/silo-server/internal/backup"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/branding"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalogseed"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/demomode"
	"github.com/Silo-Server/silo-server/internal/diagnostics"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/dialogue/companion"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/downloads"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/imagecache"
	"github.com/Silo-Server/silo-server/internal/intromarkers"
	"github.com/Silo-Server/silo-server/internal/invitations"
	"github.com/Silo-Server/silo-server/internal/issues"
	"github.com/Silo-Server/silo-server/internal/jellycompat"
	"github.com/Silo-Server/silo-server/internal/keptsub"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/literaryworks"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/logstream"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mdblist"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	metadatatranslation "github.com/Silo-Server/silo-server/internal/metadata/translation"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodemetrics"
	"github.com/Silo-Server/silo-server/internal/nodepairing"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderecipe"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/onboarding"
	"github.com/Silo-Server/silo-server/internal/opslog"
	"github.com/Silo-Server/silo-server/internal/overlays"
	"github.com/Silo-Server/silo-server/internal/passwordreset"
	"github.com/Silo-Server/silo-server/internal/pgstext"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/playback/remote"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/profileedits"
	"github.com/Silo-Server/silo-server/internal/progresssync"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requests/discoverrows"
	"github.com/Silo-Server/silo-server/internal/s3client"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/shuffle"
	"github.com/Silo-Server/silo-server/internal/signinlinks"
	"github.com/Silo-Server/silo-server/internal/storagetransition"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/subtitlefont"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	subtitleai "github.com/Silo-Server/silo-server/internal/subtitles/ai"
	"github.com/Silo-Server/silo-server/internal/subtitles/opensubtitles"
	"github.com/Silo-Server/silo-server/internal/subtitles/subdl"
	"github.com/Silo-Server/silo-server/internal/subtitles/subsource"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/taskmanager/repository"
	"github.com/Silo-Server/silo-server/internal/taskmanager/tasks"
	"github.com/Silo-Server/silo-server/internal/themedelivery"
	"github.com/Silo-Server/silo-server/internal/themesongs"
	"github.com/Silo-Server/silo-server/internal/transferlog"
	"github.com/Silo-Server/silo-server/internal/trickplay"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/usercollections"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchlist"
	"github.com/Silo-Server/silo-server/internal/watchstate"
	"github.com/Silo-Server/silo-server/internal/watchsync"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
	"github.com/Silo-Server/silo-server/internal/webhooksync"
)

// The media request service answers the administrator request-usage read.
var _ apiv2.AdminRequestUsageService = (*mediarequests.Service)(nil)

// Dependencies holds all shared dependencies that handlers need.
// ArtworkDelivery describes how clients read artwork. External is true only
// when reads go through a separately configured public or token endpoint, the
// one case seek-preview sheets confirm before clients read them there (see
// internal/trickplay). Scope changes when the delivery configuration does,
// invalidating earlier confirmations.
type ArtworkDelivery struct {
	Scope    string
	External bool
}

type Dependencies struct {
	// WorkQueues tells this process's background workers when their durable
	// queues hold work; nil leaves each to poll its own.
	WorkQueues        *workpoll.Poller
	DirectConnections apiv2.DirectConnectionsService
	// DirectCoordination enrolls devices for direct connections and describes
	// them to clients; DirectRevoker withdraws their enrollments on sign-out and
	// device removal. Both are nil when this process is not an API host.
	DirectCoordination apiv2.DirectCoordinationService
	DirectRevoker      handlers.DirectRevoker
	// DirectState answers playback's direct-connection questions; nil when this
	// process is not an API host.
	DirectState directconn.DirectState
	Config      *config.Config
	// SubtitlePlaySync receives subtitles a player is served, so one never
	// synced is aligned the first time it is played. The routes here connect
	// it to the subtitle sync service; the Jellyfin routes share it. May be nil.
	SubtitlePlaySync *subtitles.PlaySyncHook
	// LiveConfig returns the current hot-reloaded config. May be nil (tests,
	// worker modes); read through CurrentConfig(), which falls back to Config.
	LiveConfig func() *config.Config
	// ShuttingDown reports whether this process has begun shutting down.
	// /api/v1/ready fails once it does, while the server still answers
	// requests. May be nil.
	ShuttingDown func() bool
	// OnConfigChange registers a callback fired after a live config reload
	// actually changes the config. May be nil when hot reload is not wired.
	OnConfigChange               func(fn func(old, updated *config.Config))
	BootstrapSensitiveConfigured map[string]bool
	BootstrapSensitiveValues     map[string]string
	BootstrapEnvVars             map[string]string
	RedisBootstrapAvailable      bool
	AppContext                   context.Context
	// RegisterShutdownWork retains asynchronous cleanup completion until main's
	// graceful-shutdown deadline. Nil is valid in tests and embedded routers.
	RegisterShutdownWork func(<-chan struct{})

	DB              *pgxpool.Pool
	SecretCipher    *secret.Cipher // at-rest credential cipher (required when DB is set)
	FrontendFS      fs.FS
	S3Public        *s3client.Client // public assets bucket client (may be nil)
	Blobs           blobstore.Stores // backend-neutral blob stores (assets and operational)
	ArtworkBackend  string           // resolved blob storage backend name
	ArtworkDelivery ArtworkDelivery
	ArtworkSigner   *artworkurl.Signer
	// liveCore is set by newChiRouter and filled in once the router has built
	// its live TV core (adoptLiveHop).
	liveCore *atomic.Pointer[liveTV]
	// presetAvatars is built from FrontendFS by newChiRouter.
	presetAvatars   *profileavatar.PresetImages
	ArtworkResolver artworkurl.Resolver
	ArtworkRepair   interface {
		EnqueueArtworkRepair(context.Context, []string, int) (int, error)
	}
	S3Private         *s3client.Client              // private internal bucket client (may be nil)
	BrandingService   *branding.Service             // white-label branding (nil when DB unavailable)
	OverlayImages     *overlays.ImageLibrary        // card overlay image library (nil when DB unavailable)
	CustomOverlays    *overlays.CustomStore         // custom card overlays (nil when DB unavailable)
	EmailBrand        *mail.BrandLoader             // server branding for outgoing email (nil sends Silo's default)
	FolderRepo        *catalog.FolderRepository     // media folder repository (may be nil)
	FileRepo          *scanner.FileRepository       // media file repository (may be nil)
	StreamEnds        *playback.StreamEndRecorder   // stores where a transcode found a file's media ends (may be nil)
	Scanner           *scanner.Scanner              // scanner instance (may be nil)
	LibraryIngester   *libraryingest.Executor       // shared library ingest executor (may be nil)
	ProbeEnsurer      handlers.PlaybackProbeEnsurer // on-demand probe repair for playback/detail (may be nil)
	UserStoreProvider userstore.UserStoreProvider   // user store provider (may be nil)
	SessionMgr        *playback.SessionManager      // playback session manager (may be nil)
	StreamTelemetry   *streamtelemetry.Registry     // local observation-only stream telemetry (may be nil)
	// StreamTelemetryViewCache serves the merged global view with bounded
	// staleness so the admin parity endpoint never rebuilds it per request.
	StreamTelemetryViewCache *streamtelemetry.ViewCache
	SkippedRootRepo          *metadata.SkippedRootRepository  // skipped root repository (may be nil)
	StaleIDRepo              *metadata.StaleMediaIDRepository // stale media ID repository (may be nil)
	MovieMatchQueueRepo      *metadata.MovieMatchQueueRepository
	SeriesRootMatchQueueRepo *metadata.SeriesRootMatchQueueRepository
	Refresher                handlers.AdminMetadataRefresher // metadata refresher (may be nil)
	NodeRepo                 *nodepool.Repository            // stream node repository (may be nil)
	ProxyPool                *nodepool.ProxyPool             // proxy node pool (may be nil)
	TranscodePool            *nodepool.TranscodePool         // transcode node pool (may be nil)
	NodePlanner              *nodepool.Planner               // group/cap-aware node selection (may be nil)
	NodeHealthChecker        *nodepool.HealthChecker         // periodic node health/capability sweep (may be nil)
	NodeKeyRegistry          *nodepool.KeyRegistry           // every stream node's credential, enabled or not (may be nil)
	// StreamTokens mints and verifies stream tokens in both formats (see
	// stream_tokens.go). Nil keeps every token HS256 under auth.jwt_secret.
	StreamTokens *auth.StreamTokens
	// NodeKeys signs every call to a stream node with that node's own key.
	// Nil leaves calls to nodes unsigned-for, so they fail rather than fall
	// back.
	NodeKeys nodeauth.Keyring
	// SourceGrants mints the source grant every piece of transcode-node work
	// carries, and verifies and renews it at sources/open (may be nil: work
	// is then dispatched without one, and resolve and sources/open answer
	// 503).
	SourceGrants *nodesource.Grants
	// NodeCapabilityInvalidator drops one node's cached capability inventory
	// outside the playback handler — the prepared-download preparer holds its
	// own. nil where downloads are not wired; set before NewRouter runs.
	NodeCapabilityInvalidator func(nodeURL string)
	ResourceSampler           *nodemetrics.Sampler           // this host's own resource sampler (may be nil)
	SessionSyncer             handlers.PlaybackSessionSyncer // optional; immediate playback session sync trigger
	// LiveSessionRowJSON renders a session as the live row a sync would
	// store for it, so a session.started event can carry it before a sync.
	LiveSessionRowJSON      func(*playback.Session) (json.RawMessage, error)
	EventBus                cache.EventBus
	AdminStatsProvider      handlers.AdminStatsSource
	Recommender             recommendations.Recommender // nil when disabled
	RecWorker               *recommendations.Worker     // nil when disabled
	CatalogSearchVectorizer catalog.CatalogSearchQueryVectorizer
	// CatalogSearchSettings is the process-lifetime startup snapshot shared by
	// every native/jellycompat provider and the index maintenance worker.
	CatalogSearchSettings *catalog.CatalogSearchSettings
	RatingsRepo           *catalog.RatingsRepo
	PersonRepo            *catalog.PersonRepository
	PersonRefreshQueue    handlers.PersonRefreshQueue
	PersonRefresher       handlers.PersonRefresher
	RateLimitMW           *ratelimit.Middleware
	// ProfilePINAttempts bounds wrong profile PIN guesses per profile,
	// shared with the Jellyfin login so both count against one budget.
	// Nil gets a process-local limiter.
	ProfilePINAttempts *ratelimit.AttemptLimiter
	// GrantedAppPINAttempts bounds the PIN guesses of a login session
	// another app's key opened, per profile and app key, apart from
	// ProfilePINAttempts. Nil falls back to a process-local limiter.
	GrantedAppPINAttempts *ratelimit.AttemptLimiter
	// QuickConnectCodeAttempts bounds the six-digit Jellyfin Quick Connect
	// codes each account tries, shared with the Jellyfin-compatible API's
	// Authorize route. Nil gets a process-local limiter.
	QuickConnectCodeAttempts *ratelimit.AttemptLimiter
	// DevicePreapprovalAttempts bounds wrong binding secrets per
	// pre-approved device sign-in. Nil gets a process-local limiter.
	DevicePreapprovalAttempts *ratelimit.AttemptLimiter
	// SignInAttempts bounds password sign-ins per sign-in name, shared with
	// the Jellyfin and Audiobookshelf sign-ins so every surface counts against
	// one budget. Nil gets a process-local limiter.
	SignInAttempts *ratelimit.SignInLimiter
	// DemoMode reads demo.enabled for every surface that enforces demo mode
	// (the v2 gate, external sign-in, the Audiobookshelf-compatible
	// sign-out), remembering the last value read for when a read fails.
	// Nil reads the settings store directly.
	DemoMode         *demomode.Setting
	ClientIPResolver *clientip.Resolver
	// NetworkAccess is the ingress-token registry and provider status cache
	// for network access provider plugins on this host. The token middleware
	// runs on every native request and connected overlay origins are known
	// OAuth start origins. Nil disables both (tests, worker modes).
	NetworkAccess     *netaccess.Broker
	NodeID            string
	LogStreamHub      *logstream.Hub
	RealtimeHub       *notifications.Hub
	Notifications     *notifications.System // user-facing release notifications (may be nil)
	PolicySystem      *policy.System        // policy engine lifecycle (may be nil)
	EventsHub         *evt.Hub
	ScanRegistry      *evt.ScanRegistry
	LibraryScanQueue  *scanqueue.Service
	LibraryMonitor    interface{ Poke() }            // real-time library monitor, reconciled after library mutations (nil when this node runs none)
	Trickplay         interface{ ReconcileSoon() }   // seek preview service, reconciled after a library's trickplay setting changes (nil when not configured)
	TrickplayReader   *trickplay.Reader              // published seek previews for players (nil when not configured)
	TrickplayAdmin    *trickplay.Admin               // seek preview status and regeneration for administrators (nil when not configured)
	KeptSubtitles     *keptsub.Store                 // embedded subtitle tracks kept in the assets store, read before demuxing a source (nil without a database or blob storage)
	SubtitlePrefetch  *keptsub.Prefetcher            // reads the subtitle tracks a playback will likely want, at playback start (nil without KeptSubtitles)
	DialogueIndex     *keptsub.IndexReader           // reads embedded subtitle tracks for dialogue transcripts without a kept-track store (set on every API server)
	LibraryMonitoring apiv2.LibraryMonitoringService // real-time monitoring status for the v2 admin read (may be nil)
	ActivityLogWriter activitylog.Writer
	// ProfileEditsWaker tells an account's apps that a profile from its
	// profile set changed on this server. Nil wakes nothing.
	ProfileEditsWaker         profileedits.Waker
	ActivityLogRepo           *activitylog.Repo
	APIUsage                  *apiusage.Store // per-session API request summaries (nil without a database)
	OpsLogRepo                *opslog.Repo
	FFmpegLogSink             playback.FFmpegLogSink
	AutoscanSuppressor        *autoscan.RedisSuppressor
	RedisClient               *redis.Client              // for session listing (may be nil)
	DownloadBandwidthRedis    *redis.Client              // deadline-enabled client for shared download budgets (may be nil)
	TaskManager               *taskmanager.TaskManager   // task manager (may be nil)
	Issues                    *issues.Service            // reported issues (nil without a database)
	IssueTrackers             *issues.Trackers           // issue tracker connections (nil without a database)
	ArtifactManager           *downloads.ArtifactManager // download prepare-to-file pipeline (may be nil)
	AdminJobCancelRegistry    *adminjob.CancelRegistry
	IntroRepository           *intromarkers.Repository
	IntroAnalyzer             *intromarkers.Analyzer
	MarkerRegistry            *markers.Registry
	MarkerResolver            markers.ExternalIDResolver
	MarkerProviderConfig      *markers.ProviderConfigStore
	MarkerContributionStore   *markers.ContributionStore
	MarkerContributionService *markers.ContributionService
	MarkerPopulation          *markers.PopulationService
	MarkerUpdateNotifier      *playback.MarkerUpdateNotifier
	WatchProviderService      handlers.WatchProviderService
	// WatchProviderRegistry is the watchsync registry, used by the admin stats
	// to list every provider — built-in or plugin-contributed — even when none
	// of them has any activity yet.
	WatchProviderRegistry   handlers.WatchProviderLister
	WatchCompletionObserver watchstate.CompletionObserver
	PluginService           *plugins.Service
	PluginProvisionStatus   func(context.Context) ([]plugins.ProvisionStatus, error)
	PluginHTTPProxy         *plugins.HTTPProxy
	PluginUserConfig        *plugins.UserConfigStore
	AuthProviders           []auth.RegisteredProvider
	// AuthProviderSource supplies the auth-plugin sign-in providers, rebuilt
	// without a restart; OnAuthProvidersChanged rebuilds them on every node
	// after an auth binding write.
	AuthProviderSource     auth.PluginProviderSource
	OnAuthProvidersChanged func(context.Context)
	// OnPluginTasksChanged re-syncs plugin tasks on every API server after a
	// task binding write; nil leaves the binding to the next restart.
	OnPluginTasksChanged func(context.Context)
	// AuthProviderRecheck re-checks sessions opened through an external
	// sign-in provider at refresh (nil skips it).
	AuthProviderRecheck *auth.ProviderRecheck
	// PublicURL is the externally-reachable origin (scheme + host) for this
	// silo instance. Used to build redirect_uri values handed to OAuth
	// IdPs. Empty disables the /oauth/{install_id}/{init,callback} routes.
	PublicURL              string
	ImageResolver          catalog.ImageResolver             // plugin-based image URL resolver (may be nil)
	PluginImageResolver    *metadata.PluginImageResolver     // concrete resolver for runtime source registration (may be nil)
	MetadataService        handlers.MatchMetadataService     // metadata search+process (may be nil)
	CollectionService      *catalog.LibraryCollectionService // collection service (may be nil)
	ChapterThumbnailQueuer catalog.ChapterThumbnailQueuer
	PlaybackRealtimeHub    *playback.RealtimeHub
	OnUserSessionsRevoked  func(ctx context.Context, userID int)
	// OnUserOtherSessionsRevoked runs after a password change signed the
	// account out of its other login sessions; keptSessionID is the session
	// that made the change and stays signed in.
	OnUserOtherSessionsRevoked func(ctx context.Context, userID int, keptSessionID string)
	// OnLoginSessionEnded runs after one or more login sessions of an account
	// ended while the account stays signed in elsewhere: a sign-out, an
	// administrator ending one session. It announces the end, so every
	// server ends the media responses those sessions are still being sent.
	OnLoginSessionEnded func(ctx context.Context, userID int)
	// OnDownloadService receives the configured download service when the
	// router builds one, so the Jellyfin-compatible listener serves its
	// downloads under the same policy and bandwidth limiters. Optional.
	OnDownloadService func(*downloads.Service)
	// OnAdminHandlers receives the router's library editor, admin handler
	// and email handler once they are built. May be nil.
	OnAdminHandlers func(AdminHandlers)
	// OnAccountAdministration receives the account administration and
	// password services the router builds, so the Audiobookshelf-compatible
	// listener changes accounts under the same rules. Optional.
	OnAccountAdministration func(*handlers.AdminHandler, *handlers.AuthHandler)
	// v2Wiring observes the sealed v2 dependency set right before
	// apiv2.NewHandler consumes it; tests only. It is the one way to assert
	// that a v1 handler reached the v2 listener, since NewRouter returns a
	// sealed handler.
	v2Wiring               func(apiv2.Dependencies)
	v2RouteSnapshot        func([]streamtelemetry.WalkedRoute)
	OnServerSettingUpdated func(ctx context.Context, key, value string)
	// BeforeServerSettingCommit runs inside an admin settings save's
	// transaction for each changed setting; an error rolls the save back.
	BeforeServerSettingCommit func(ctx context.Context, tx pgx.Tx, key, value string) error
	// AdminDefaults is the node's shared snapshot of the administrator's
	// setting defaults. Without it the router builds one from its settings
	// repo, which then refreshes only on its own admin writes and its TTL.
	AdminDefaults        *config.AdminDefaults
	RequestServerRestart func(ctx context.Context) error
	StorageTransition    *storagetransition.Service
	// Backups owns the Backups page: listing, back up now, delete, and
	// downloads. Nil when no database is wired.
	Backups             *backup.Service
	ServerRestartStatus *handlers.ServerRestartStatusTracker
	// ProfileTransfer exports and imports a profile's own data; nil on the
	// SQLite user store.
	ProfileTransfer *backup.ProfileTransfer

	// UserCollectionSync handles per-profile imported collections (TMDB /
	// MDBList) — the user-facing counterpart of CollectionService.
	UserCollectionSync      *usercollections.Service
	UserCollectionScheduler *usercollections.Scheduler
	// PersonalCollectionCollages serves and builds personal collection
	// collages. main.go builds it beside UserCollectionSync, before scheduled
	// syncs start, and hands it to both; the router gives it its generator
	// once the poster signer exists. Nil builds one here when artwork
	// storage is configured.
	PersonalCollectionCollages *catalog.PersonalCollectionCollages

	// TrendingRefresher refreshes the persisted trending_discover snapshots.
	// Built in main.go with TMDB wired.
	TrendingRefresher *sections.TrendingRefresher

	// SeasonalListRefresher downloads the MDBList lists seasonal rows show.
	// Built in main.go alongside the trending refresher.
	SeasonalListRefresher *sections.SeasonalListRefresher

	// MDBListClient is used by user-facing list discovery endpoints
	// (search/top). May be nil; the handlers report "not configured" in
	// that case rather than failing.
	MDBListClient *mdblist.Client

	// TMDB is the process's one TMDB client, built in main.go: request
	// discovery, the collection sources, and their syncs share its response
	// caches and its request budget. Nil builds one for this router.
	TMDB *tmdb.Client

	// Admin dashboard aggregates, cached like AdminStatsProvider. Each is
	// optional: without one, the matching route queries Postgres per request.
	AdminPlaybackActivityProvider handlers.AdminPlaybackActivitySource
	AdminTopActivityProvider      handlers.AdminTopActivitySource
	AdminTimeseriesProvider       handlers.AdminTimeseriesSource
	AdminDownloadsStatsProvider   handlers.AdminDownloadsStatsSource
	AdminInsightsProvider         handlers.AdminInsightsSource

	// ABSHandler is the Audiobookshelf-compatible HTTP handler. When non-nil
	// it is mounted at the root router level (not under /api/v1/) so that ABS
	// clients hitting /login, /api/*, /abs/api/*, and /abs/socket.io/* all
	// resolve correctly. May be nil; no ABS routes are registered in that case.
	ABSHandler absHandler

	// LocalTLSPin is the pin of the key the API listener presents over TLS on
	// its own port (internal/lantls), published in the connections document.
	// Empty when the listener does not answer TLS (tests).
	LocalTLSPin string

	// PlaybackControlRedisClient records playback control lane ownership. Its
	// sockets honor context deadlines (cache.NewDeadlineRedisClientForRole),
	// so a stalled Redis cannot hold an administrator request or the
	// ownership worker past the relay's one-second bound. Without it there is
	// no control relay (may be nil).
	PlaybackControlRedisClient *redis.Client
	// RatingSources tells which optional ratings clients are shown. Every reader
	// that orders a list by a rating asks it, so a sort by a hidden rating is
	// skipped everywhere. NewRouter builds one when it is nil.
	RatingSources *ratingsources.Policy
	// StreamDeny is this process's stream deny marker store, already
	// rechecking its open responses, shared by every serve path. Nil builds
	// one from RedisClient that rechecks nothing.
	StreamDeny *playback.StreamDeny
	// OpenStreams is this process's registry of media responses in flight,
	// which a deny or a revoked login session ends. Nil ends none.
	OpenStreams *playback.OpenStreams
}

// absHandler is the narrow interface the router needs from the ABS handler.
// Using an interface avoids a direct import of the abs sub-package from router.go.
type absHandler interface {
	Mount(r chi.Router)
}

// newDialogueService builds this node's dialogue transcripts: the builder that
// reads subtitle sources into transcripts, its queue of at most 512 files and
// the service that reads them. The queue's workers live as long as the server.
// A source the server has no reader for (no kept-track store, no subtitle
// manager) is left out and counts as a failed source when a file needs it.
func newDialogueService(deps *Dependencies, repo *subtitles.PgRepository, manager *subtitles.Manager) (*dialogue.Service, *dialogue.Store, *dialogue.Lister) {
	store := dialogue.NewStore(deps.DB)
	pictures := pgstext.NewReader()
	lister := &dialogue.Lister{Reads: repo, Pictures: pictures, Rows: store}
	cfg := dialogue.BuilderConfig{
		Node:       deps.NodeID,
		Store:      store,
		Lister:     lister,
		FFmpegPath: func() string { return deps.CurrentConfig().Playback.FFmpegPath },
	}
	if deps.KeptSubtitles != nil {
		cfg.Kept = deps.KeptSubtitles
	}
	if deps.DialogueIndex != nil {
		cfg.Index = deps.DialogueIndex
		cfg.Pictures, cfg.PictureText = deps.DialogueIndex, pictures
	}
	if manager != nil {
		cfg.Downloads = manager
	}
	queue := dialogue.NewNodeQueue(deps.AppContext, dialogue.NewBuilder(cfg))
	return dialogue.NewService(store, lister, queue), store, lister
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

// watchCompanionEnabled reads the live watch_companion.enabled setting.
func (d *Dependencies) watchCompanionEnabled() bool {
	cfg := d.CurrentConfig()
	return cfg != nil && cfg.WatchCompanion.Enabled
}

// storedWatchCompanionEnabled reads watch_companion.enabled from the database.
// The live config trails a save until it reloads, up to a minute on a node that
// missed the event, and nothing may be sent once the admin has turned it off.
// No environment variable sets the key, so the row alone decides.
func storedWatchCompanionEnabled(settings interface {
	Get(ctx context.Context, key string) (string, error)
}) func(ctx context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		value, err := settings.Get(ctx, config.WatchCompanionEnabledSettingKey)
		if err != nil || value == "" {
			return false, err
		}
		return strconv.ParseBool(value)
	}
}

// themeRouter routes theme audio with the same planner, token secret, recipe
// store and routing policy as video playback. The local AAC recipe is read
// from the playback handler's cached FFmpeg registry.
func (deps Dependencies) themeRouter(playbackHandler *handlers.PlaybackHandler) *themedelivery.Router {
	router := &themedelivery.Router{
		Secret:  func() string { return deps.CurrentConfig().Auth.JWTSecret },
		Tokens:  deps.StreamTokens,
		Recipes: noderecipe.NewStore(deps.RedisClient, 0),
		Policy:  func() config.PlaybackRoutingPolicy { return deps.CurrentConfig().Playback.Routing },
		LocalConversion: func(ctx context.Context) bool {
			return playbackHandler.LocalTransformationAvailableV3(ctx, playback.TransformationAudioToAACV3)
		},
	}
	// Assigned only when present: a nil *Planner in the interface would read
	// as a worker pool.
	if deps.NodePlanner != nil {
		router.Planner = deps.NodePlanner
	}
	return router
}

// recommendationReader builds a cache-backed recommendations reader. Its
// reads queue profile refreshes only while recommendations are enabled.
func (deps Dependencies) recommendationReader(repo *recommendations.Repo, ratingsRepo *catalog.RatingsRepo) *recommendations.Reader {
	var refresh recommendations.ReadRefreshRequester
	if deps.RecWorker != nil {
		refresh = deps.RecWorker
	}
	return recommendations.NewReader(repo, ratingsRepo, refresh, deps.UserStoreProvider).
		WithUserStoreOutsidePostgres(deps.Config != nil && deps.Config.UserDB.Backend == "sqlite").
		WithPersonalRows(deps.Config == nil || deps.Config.Recommendations.Enabled)
}

// invalidateNodeCapabilities drops every cached view of one node's hardware.
//
// There is more than one: protocol-v3 planning holds an inventory, and prepared
// downloads hold their own with its own TTL. A policy edit or a capability hash
// change invalidates the node itself, not one reader of it, so anything that
// caches the answer has to be told — otherwise a QSV-to-NVENC edit keeps
// selecting the node for a tone-map executor it no longer has, and the
// reconfigured worker rejects the recipe or the download falls back locally for
// no reason.
func (deps Dependencies) invalidateNodeCapabilities(playbackHandler *handlers.PlaybackHandler) func(nodeURL string) {
	return func(nodeURL string) {
		playbackHandler.RefreshNodeCapabilitiesV3(nodeURL)
		if deps.NodeCapabilityInvalidator != nil {
			deps.NodeCapabilityInvalidator(nodeURL)
		}
	}
}

// sealedHandler is what NewRouter hands out: the finished router behind an
// unexported field and a ServeHTTP method, nothing else. Its dynamic type is
// never a router, so no type assertion, alias, embedded interface, type switch
// or generic instantiation recovers a registration surface from it, and the
// route inventory refuses the reflect calls that could (MethodByName, Method,
// NumMethod, NewAt, UnsafePointer, UnsafeAddr, Pointer) and any import of
// unsafe in this package: short of unsafe, nothing gets the router back. That
// is the route inventory's guarantee that every route the API listener serves
// was registered inside newChiRouter, where the generator enumerates it. Do
// not embed http.Handler here: embedding exports the field and promotes its
// methods.
type sealedHandler struct {
	h http.Handler
}

func (s sealedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.h.ServeHTTP(w, r) }

// streamDeny returns the process's deny marker store, or one built from
// RedisClient for a caller that supplied none. That one follows no notices,
// so it acts on another server's deny at its next uncached lookup.
func (deps Dependencies) streamDeny() *playback.StreamDeny {
	if deps.StreamDeny != nil {
		return deps.StreamDeny
	}
	return playback.NewStreamDeny(deps.RedisClient)
}

// NewRouter builds the API listener's handler: the base middleware stack, every
// route under /api/v1/, and the version-neutral paths registered beside it.
//
// It returns a sealed http.Handler, never the chi surface. A caller holding the
// router could register routes on it after the fact — outside the route
// inventory's walk of newChiRouter and outside any gate — leaving the
// inventory short by exactly those routes with nothing to notice. The
// generator checks this shape: NewRouter must return sealedHandler wrapping the
// unexported constructor, and nothing else may call newChiRouter. A test that
// needs to walk the tree calls newChiRouter directly.
func NewRouter(deps Dependencies) http.Handler {
	return sealedHandler{h: newChiRouter(deps)}
}

// newChiRouter is the API listener's registration surface. The route
// inventory generator walks this function; every registration must be
// reachable from its body.
func newChiRouter(deps Dependencies) chi.Router {
	declareNativeMediaRoutes()
	r := chi.NewRouter()
	// Every place that ends a login session or a profile calls the revoker;
	// live TV sessions end with it (tv_live.go).
	liveEnder := &liveSessionEnder{inner: deps.DirectRevoker}
	deps.DirectRevoker = liveEnder
	deps.liveCore = &liveEnder.live

	if deps.TMDB == nil {
		tmdbAPIKey := ""
		if deps.Config != nil {
			tmdbAPIKey = deps.Config.TMDBAPIKey
		}
		deps.TMDB = tmdb.NewClient(tmdbAPIKey, tmdb.RequestsPerSecond)
	}

	if deps.Config != nil {
		cfg := deps.CurrentConfig()
		deps.presetAvatars = profileavatar.NewPresetImages(deps.FrontendFS,
			artworkurl.NewPresetAvatarSigner(cfg.Auth.JWTSecret, cfg.S3.MetadataPresignExpiry))
	}

	useBaseMiddleware(r, deps)

	// Build the readiness handler with optional S3 check.
	var s3Checker handlers.S3HealthChecker
	if deps.S3Public != nil {
		s3Checker = deps.S3Public
	} else if deps.S3Private != nil {
		s3Checker = deps.S3Private
	}

	// PG pinger: use the pool if available.
	var pgPinger handlers.PGPinger
	if deps.DB != nil {
		pgPinger = deps.DB
	}

	readyHandler := handlers.NewReadyHandler(pgPinger, s3Checker, deps.Blobs.Assets)
	readyHandler.SetShuttingDown(deps.ShuttingDown)

	// Resolves whether a declared profile belongs to the user and is the
	// household primary profile. Nil (no user store) disables the
	// acting-admin profile policy, degrading admin routes to the plain
	// role check.
	var checkPrimaryProfile apimw.PrimaryProfileChecker
	// Reports whether a household has a PIN-protected or access-limited
	// profile, which withholds admin powers from a profile-less admin
	// request. Wired with checkPrimaryProfile; nil disables that check.
	var householdRequiresProfile apimw.HouseholdProfileRequirement
	// Both the acting admin check and diagnostics attribution use the account's profile store.
	var lookupProfile diagnostics.ProfileLookup
	if deps.UserStoreProvider != nil {
		userStores := deps.UserStoreProvider
		lookupProfile = func(ctx context.Context, userID int, profileID string) (*userstore.Profile, error) {
			store, err := userStores.ForUser(ctx, userID)
			if err != nil {
				return nil, err
			}
			return store.GetProfile(ctx, profileID)
		}
		checkPrimaryProfile = func(ctx context.Context, userID int, profileID string) (bool, bool, error) {
			profile, err := lookupProfile(ctx, userID, profileID)
			if err != nil {
				return false, false, err
			}
			if profile == nil {
				return false, false, nil
			}
			return profile.IsPrimary, true, nil
		}
		householdRequiresProfile = func(ctx context.Context, userID int) (bool, error) {
			store, err := userStores.ForUser(ctx, userID)
			if err != nil {
				return false, err
			}
			profiles, err := store.ListProfiles(ctx)
			if err != nil {
				return false, err
			}
			return access.HouseholdRequiresProfile(profiles), nil
		}
	}

	var permissionPDP apimw.PermissionDecider
	if deps.PolicySystem != nil {
		permissionPDP = deps.PolicySystem.PDP()
	}

	// Admin authorization for routes: admin role, exercised through the
	// account's primary household profile.
	var actingAdmin apimw.ActingAdminDecider
	if deps.PolicySystem != nil {
		actingAdmin = apimw.NewPolicyActingAdminDecider(permissionPDP, checkPrimaryProfile, householdRequiresProfile)
	} else {
		// Legacy gate: proxy/test wiring without a policy system. Production integrated/api modes always take the policy path. Removed with the legacy cleanup phase.
		actingAdmin = apimw.NewActingAdminDecider(checkPrimaryProfile, householdRequiresProfile)
	}
	// Routes outside the admin groups that widen what an admin sees or may do
	// ask apimw.ActingAdmin, which answers with this same decision.
	r.Use(apimw.ProvideActingAdmin(actingAdmin))

	// Health handler advertises the server's identity so multi-server
	// clients can display a friendly name. Falls back to empty strings
	// if config is absent (tests, minimal fixtures); JSON omits empties.
	var healthServerName, healthServerID string
	if deps.Config != nil {
		healthServerName = deps.Config.JellyfinCompat.ServerName
		healthServerID = deps.Config.JellyfinCompat.ServerID
	}
	healthHandler := handlers.NewHealthHandler(healthServerName, healthServerID)

	// Build server settings repo if DB is available (needed by auth and admin).
	// Wrap it in the encrypting decorator so sensitive keys rest as ciphertext
	// and every consumer transparently reads plaintext.
	var settingsRepo serversettings.SettingsStore
	if deps.DB != nil {
		settingsRepo = serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(deps.DB), deps.SecretCipher)
	}
	// One policy for the administrator's rating-source choice, shared by the
	// native API, the section rails and the collection readers built here.
	// cmd/silo passes its own so the Jellyfin routes share it too.
	if deps.RatingSources == nil && settingsRepo != nil {
		deps.RatingSources = ratingsources.NewPolicy(settingsRepo, func(ctx context.Context) ([]ratingsources.DeclaredSource, error) {
			return metadata.DeclaredRatingSources(ctx, deps.DB)
		})
	}
	// One reader for access.unrated_content shared by every resolver built here.
	unratedContent := config.NewUnratedContentPolicy(settingsRepo)
	adminDefaults := deps.AdminDefaults
	if adminDefaults == nil {
		// Embeddings without cmd/silo's shared instance (tests, tools) get
		// their own, refreshed by this router's admin writes and its TTL.
		var reader config.ManySettingReader
		if many, ok := settingsRepo.(config.ManySettingReader); ok {
			reader = many
		}
		adminDefaults = config.NewAdminDefaults(reader)
	}
	var accessGroupStore *access.GroupStore
	if deps.DB != nil {
		accessGroupStore = access.NewGroupStore(deps.DB)
	}
	// Private S3 keeps its existing keys and presigned delivery. Without it,
	// bundles go to the operational blob store and download by streaming.
	var diagnosticsStore diagnostics.ObjectStore
	if deps.S3Private != nil {
		diagnosticsStore = diagnostics.NewS3ObjectStore(deps.S3Private)
	} else {
		diagnosticsStore = diagnostics.NewLocalObjectStore(deps.Blobs.Operational)
	}
	var diagnosticsHandler *handlers.DiagnosticsHandler
	if deps.DB != nil {
		diagnosticsService := diagnostics.NewService(
			diagnostics.NewPostgresRepository(deps.DB),
			settingsRepo,
			diagnosticsStore,
			slog.Default(),
		)
		diagnosticsService.SetProfileLookup(lookupProfile)
		diagnosticsHandler = handlers.NewDiagnosticsHandler(
			diagnosticsService,
		)
	}

	// Build auth handler and auth middleware if DB and config are available.
	var userRepo *auth.UserRepository
	var inviteCodeRepo *auth.InviteCodeRepository
	var invitationService *invitations.Service
	var passwordResetService *passwordreset.Service
	var apiKeyRepo *auth.APIKeyRepository
	var authService *auth.Service
	var authHandler *handlers.AuthHandler
	var authMiddleware *apimw.AuthMiddleware
	var viewerAccessMiddleware *apimw.ViewerAccessMiddleware
	var metadataCurationAccess func(http.Handler) http.Handler
	// metadataCurationLibraries is the same gate for a request with no
	// single item, such as the Metadata Manager listing.
	var metadataCurationLibraries func(http.Handler) http.Handler
	var markerEditAccess func(http.Handler) http.Handler
	var viewerResolver apimw.ViewerResolver
	var collectionOwners catalog.PersonalCollectionAccess
	var profileTokenService *access.ProfileTokenService
	var jwtService *auth.JWTService
	var sessionRepo *auth.SessionRepository
	var deviceLoginService *auth.DeviceLoginService
	if deps.DB != nil && deps.Config != nil {
		userRepo = auth.NewUserRepository(deps.DB)
		sessionRepo = auth.NewSessionRepository(deps.DB)
		inviteCodeRepo = auth.NewInviteCodeRepository(deps.DB)
		apiKeyRepo = auth.NewAPIKeyRepository(deps.DB)
		jwtService = auth.NewJWTService(
			deps.Config.Auth.JWTSecret,
			deps.Config.Auth.AccessTokenExpiry,
			deps.Config.Auth.RefreshTokenExpiry,
		)
		if deps.OnConfigChange != nil {
			jwtForReload := jwtService
			deps.OnConfigChange(func(_, updated *config.Config) {
				jwtForReload.SetExpiries(updated.Auth.AccessTokenExpiry, updated.Auth.RefreshTokenExpiry)
			})
		}
		provider := auth.NewLocalProvider(userRepo, sessionRepo)
		authService = auth.NewService(
			provider,
			jwtService,
			sessionRepo,
			userRepo,
			inviteCodeRepo,
			settingsRepo,
			deps.UserStoreProvider,
		)
		authService.OnSessionsRevoked(deps.OnUserOtherSessionsRevoked)
		// A key session that renewal ends because the app key switch is off
		// gives up its direct-connection entries, as on sign-out.
		if deps.DirectRevoker != nil {
			authService.SetSessionWithdrawer(deps.DirectRevoker)
		}
		for _, registration := range deps.AuthProviders {
			authService.RegisterProvider(registration.Info, registration.Provider)
		}
		if deps.AuthProviderSource != nil {
			authService.SetPluginProviderSource(deps.AuthProviderSource)
		}
		if deps.AuthProviderRecheck != nil {
			authService.SetProviderRecheck(deps.AuthProviderRecheck)
		}
		signInAttempts := deps.SignInAttempts
		if signInAttempts == nil {
			signInAttempts = ratelimit.NewMemorySignInLimiter(ratelimit.SignInNamePolicy, ratelimit.SignInSourcePolicy)
		}
		authService.SetSignInAttempts(signInAttempts)
		// A Jellyfin password sign-in from a device that signed in to its
		// name from the same address is admitted past the shared login
		// request budget; the name's attempt budget still counts it.
		if deps.RateLimitMW != nil {
			deps.RateLimitMW.AdmitOverEndpointBudget("login", jellycompat.SignInAdmission(authService))
		}
		if settingsRepo != nil {
			invitationService = invitations.NewService(
				invitations.NewRepository(deps.DB),
				userRepo,
				auth.NewAccountProvisioner(userRepo, deps.UserStoreProvider),
				authService,
				mail.NewSMTPSender(settingsRepo),
				settingsRepo,
				deps.EmailBrand,
				"",
			)
			passwordResetService = passwordreset.NewService(
				passwordreset.NewRepository(deps.DB),
				userRepo,
				authService,
				mail.NewSMTPSender(settingsRepo),
				settingsRepo,
				deps.EmailBrand,
				"",
			)
			passwordResetService.OnSessionsRevoked(deps.OnUserSessionsRevoked)
		}
		profileTokenService = access.NewProfileTokenService(deps.Config.Auth.JWTSecret, 0)
		deviceLoginService = auth.NewDeviceLoginService(
			deps.DB,
			userRepo,
			jwtService,
			sessionRepo,
			deps.UserStoreProvider,
			profileTokenService,
		)
		if deviceLoginService != nil {
			quickConnectAttempts := deps.QuickConnectCodeAttempts
			if quickConnectAttempts == nil {
				quickConnectAttempts = ratelimit.NewMemoryAttemptLimiter(ratelimit.QuickConnectCodePolicy)
			}
			deviceLoginService.WithQuickConnectAttempts(quickConnectAttempts)
			preapprovalAttempts := deps.DevicePreapprovalAttempts
			if preapprovalAttempts == nil {
				preapprovalAttempts = ratelimit.NewMemoryAttemptLimiter(ratelimit.DevicePreapprovalPolicy)
			}
			deviceLoginService.WithPreapprovalAttempts(preapprovalAttempts)
		}
		authHandler = handlers.NewAuthHandler(authService, jwtService, deviceLoginService)
		authHandler.SetPrimaryProfileChecker(checkPrimaryProfile)
		authService.OnAuthProvidersChanged(deps.OnAuthProvidersChanged)
		if deps.DirectRevoker != nil {
			authHandler.SetDirectRevoker(deps.DirectRevoker)
		}
		authHandler.SetLoginSessionEnded(deps.OnLoginSessionEnded)
		if accessGroupStore != nil {
			authHandler.SetAccessGroupProvider(accessGroupStore)
		}
		authMiddleware = apimw.NewAuthMiddleware(jwtService, sessionRepo, apiKeyRepo, userRepo)
		if deps.UserStoreProvider != nil {
			if deps.PolicySystem != nil {
				viewerResolver = policy.NewViewerResolver(userRepo, deps.UserStoreProvider, profileTokenService, deps.PolicySystem.PDP(), accessGroupStore).WithUnratedContentPolicy(unratedContent).WithAdminDefaults(adminDefaults).WithSharedTables(deps.DB)
			} else {
				// Legacy resolver: proxy/test wiring without a policy system. Production integrated/api modes always take the policy path. Removed with the legacy cleanup phase.
				viewerResolver = access.NewResolver(userRepo, deps.UserStoreProvider, profileTokenService, accessGroupStore).WithUnratedContentPolicy(unratedContent).WithAdminDefaults(adminDefaults)
			}
			viewerAccessMiddleware = apimw.NewViewerAccessMiddleware(viewerResolver)
			// Shared personal collections are limited to their owner's
			// access, resolved by the same resolver the request gates use.
			collectionOwners = usercollections.NewOwnerAccess(viewerResolver)
		}
		if deps.DB != nil {
			metadataLibraries := apimw.NewPGMetadataTargetLibraryResolver(deps.DB)
			if deps.PolicySystem != nil {
				curation := apimw.NewPolicyPermissionMiddleware(
					userRepo,
					metadataLibraries,
					checkPrimaryProfile,
					householdRequiresProfile,
					permissionPDP,
					accessGroupStore,
				)
				metadataCurationAccess = curation.RequireMetadataCurationForItem
				metadataCurationLibraries = curation.RequireMetadataCurationLibraries
			} else {
				// Legacy permission middleware: proxy/test wiring without a policy system. Production integrated/api modes always take the policy path. Removed with the legacy cleanup phase.
				curation := apimw.NewPermissionMiddleware(
					userRepo,
					metadataLibraries,
					checkPrimaryProfile,
					householdRequiresProfile,
					accessGroupStore,
				)
				metadataCurationAccess = curation.RequireMetadataCurationForItem
				metadataCurationLibraries = curation.RequireMetadataCurationLibraries
			}
		}
		if deps.PolicySystem != nil {
			markerEditAccess = apimw.NewPolicyPermissionMiddleware(
				userRepo,
				nil, // marker gate does not resolve target libraries
				checkPrimaryProfile,
				householdRequiresProfile,
				permissionPDP,
				accessGroupStore,
			).RequireMarkerEdit
		} else {
			// Legacy gate: proxy/test wiring without a policy system. Production integrated/api modes always take the policy path. Removed with the legacy cleanup phase.
			markerEditAccess = apimw.NewPermissionMiddleware(
				userRepo,
				nil,
				checkPrimaryProfile,
				householdRequiresProfile,
				accessGroupStore,
			).RequireMarkerEdit
		}
	}
	if deps.SessionMgr != nil && userRepo != nil {
		deps.SessionMgr.SetLimitProvider(func(ctx context.Context, userID int) (playback.SessionLimits, error) {
			if effective, ok := access.GetResolvedUserPolicy(ctx, userID); ok {
				return playback.SessionLimits{
					MaxStreams:               effective.MaxStreams,
					ReservedLiveStreams:      effective.ReservedLiveStreams,
					ConditionalLiveStreams:   effective.ConditionalLiveStreams,
					LiveStreamPriority:       effective.LiveStreamPriority,
					MaxTranscodes:            effective.MaxTranscodes,
					TranscodingDisabled:      !effective.TranscodeAllowed,
					AudioTranscodingDisabled: !effective.AudioTranscodeAllowed,
				}, nil
			}
			user, err := userRepo.GetByID(ctx, userID)
			if err != nil {
				return playback.SessionLimits{}, err
			}
			effective, err := access.EffectivePolicyForUser(ctx, user, accessGroupStore)
			if err != nil {
				return playback.SessionLimits{}, err
			}
			return playback.SessionLimits{
				MaxStreams:               effective.MaxStreams,
				ReservedLiveStreams:      effective.ReservedLiveStreams,
				ConditionalLiveStreams:   effective.ConditionalLiveStreams,
				LiveStreamPriority:       effective.LiveStreamPriority,
				MaxTranscodes:            effective.MaxTranscodes,
				TranscodingDisabled:      !effective.TranscodeAllowed,
				AudioTranscodingDisabled: !effective.AudioTranscodeAllowed,
			}, nil
		})
		if deps.PolicySystem != nil {
			deps.SessionMgr.SetAdmissionDecider(policy.NewPlaybackAdmissionDecider(deps.PolicySystem.PDP()))
		}
	}

	// Build library handler if folder repo is available.
	var libraryHandler *handlers.LibraryHandler
	if deps.FolderRepo != nil {
		libraryHandler = handlers.NewLibraryHandler(deps.FolderRepo, deps.LibraryIngester, userRepo, deps.DB, deps.Refresher, deps.AppContext)
		if accessGroupStore != nil {
			libraryHandler.AccessGroups = accessGroupStore
		}
		libraryHandler.EventsHub = deps.EventsHub
		libraryHandler.RealtimeHub = deps.RealtimeHub
		libraryHandler.ScanRegistry = deps.ScanRegistry
		libraryHandler.ScanQueue = deps.LibraryScanQueue
		libraryHandler.RealtimeMonitor = deps.LibraryMonitor
		libraryHandler.Trickplay = deps.Trickplay
		if deps.TaskManager != nil {
			libraryHandler.BoxSets = boxSetSyncStarter{tasks: deps.TaskManager}
		}
		libraryHandler.MovieMatchQueueRepo = deps.MovieMatchQueueRepo
		libraryHandler.SeriesMatchQueueRepo = deps.SeriesRootMatchQueueRepo
		libraryHandler.RawMatchBacklogRepo = deps.FileRepo
		if deps.Config != nil {
			libraryHandler.TVSeriesRootQueue = deps.Config.Matcher.EnableTVSeriesRootQueue
		}
		if deps.DB != nil {
			libraryHandler.JobRepo = adminjob.NewRepository(deps.DB)
		}

		// Library poster uploads are writable client-facing assets, so they
		// belong in the public assets bucket.
		libraryHandler.ArtworkStore = deps.Blobs.Assets
		libraryHandler.ArtworkResolver = deps.ArtworkResolver

		// Wire provider chain repos for per-library provider priority management.
		if deps.DB != nil && deps.PluginService != nil {
			libraryHandler.ChainRepo = metadata.NewChainRepository(deps.DB)
			libraryHandler.PluginInstallations = plugins.NewInstallationStore(deps.DB)
		}
		if invalidator, ok := deps.MetadataService.(interface{ InvalidateChainCache() }); ok {
			libraryHandler.SetChainCacheInvalidator(invalidator)
		}
		if deps.SkippedRootRepo != nil {
			libraryHandler.SkippedRootRepo = deps.SkippedRootRepo
		}
		if deps.StaleIDRepo != nil {
			libraryHandler.StaleIDRepo = deps.StaleIDRepo
		}
		if deps.DB != nil {
			libraryHandler.SectionRepo = sections.NewRepository(deps.DB)
		}
		if deps.UserStoreProvider != nil {
			libraryHandler.StoreProvider = deps.UserStoreProvider
		}
	}

	// Build ratings repo if DB is available. Use dep-injected repo when provided
	// (e.g. already constructed in main.go for the recommendations engine).
	var ratingsRepo *catalog.RatingsRepo
	if deps.RatingsRepo != nil {
		ratingsRepo = deps.RatingsRepo
	} else if deps.DB != nil {
		ratingsRepo = catalog.NewRatingsRepo(deps.DB)
	}

	// Build browse/search/items handlers if DB is available.
	var itemsHandler *handlers.ItemsHandler
	var catalogResourceHandler *handlers.CatalogResourceHandler
	var catalogHandler *handlers.CatalogHandler
	var catalogResolver *catalog.CatalogResolver
	var itemCollections *handlers.ItemCollections
	var shuffleService *shuffle.Service
	var literaryWorkHandler *handlers.LiteraryWorkHandler
	var peopleHandler *handlers.PeopleHandler
	var itemRepo *catalog.ItemRepository
	issueSvc := deps.Issues
	var episodeRepo *catalog.EpisodeRepository
	var extraRepo *catalog.ExtraRepository
	var providerIDRepo *catalog.ProviderIDRepository
	var seasonRepo *catalog.SeasonRepository
	var detailSvc *catalog.DetailService
	var calendarRepo *catalog.CalendarRepository
	var calendarHandler *handlers.CalendarHandler
	var catalogSearchService *catalog.CatalogSearchService
	var webhookSyncHandler *handlers.WebhookSyncHandler
	var requestSvc *mediarequests.Service
	// watchlistTitles is the one watchlist.Titles every surface shares: the
	// v2 title operations, promotion on library watchlist reads, the title
	// detail's repair observer and the profile purge.
	var watchlistTitles *watchlist.Titles
	var onboardingHandler *handlers.OnboardingHandler
	// Declared here (assigned in the playback block below) so the onboarding
	// gates closure can reference it before that block runs.
	var watchTogetherHandler *handlers.WatchTogetherHandler
	var partyGuestPlayback *handlers.PartyGuestPlayback
	endPartyGuestStreams := func() {}
	var autoscanHandler *handlers.AutoscanHandler
	var ebookReaderHandler *handlers.EbookReaderHandler
	var ebookProgressStore *handlers.PGEbookReaderProgressStore
	var ebookConfigStore *handlers.PGEbookReaderConfigStore
	var ebookAnnotationStore *handlers.PGEbookReaderAnnotationStore
	var watchlistRequestWithdrawer *mediarequests.Service
	if deps.DB != nil {
		ebookProgressStore = handlers.NewPGEbookReaderProgressStore(deps.DB)
		ebookConfigStore = handlers.NewPGEbookReaderConfigStore(deps.DB)
		ebookAnnotationStore = handlers.NewPGEbookReaderAnnotationStore(deps.DB)
		browseRepo := catalog.NewBrowseRepository(deps.DB)
		itemRepo = catalog.NewItemRepository(deps.DB)
		searchIndexEvents := catalog.NewSearchIndexEventRepository(deps.DB)
		if deps.CatalogSearchSettings != nil {
			catalogSearchService = catalog.NewCatalogSearchServiceFromSettings(
				*deps.CatalogSearchSettings,
				itemRepo,
				searchIndexEvents,
				deps.CatalogSearchVectorizer,
			)
		} else {
			catalogSearchService = catalog.NewCatalogSearchService(
				context.Background(),
				settingsRepo,
				itemRepo,
				searchIndexEvents,
				deps.CatalogSearchVectorizer,
			)
		}
		if catalogSearchService != nil {
			if deps.RedisClient != nil {
				catalogSearchService.WithSearchSessionStore(deps.RedisClient)
			}
			catalogSearchService.StartCoverageRefresh(deps.AppContext)
		}
		activeSearchProvider := catalog.SearchProviderPostgres
		if _, ok := catalogSearchService.Provider().(*catalog.MeilisearchSearchProvider); ok {
			activeSearchProvider = catalog.SearchProviderMeilisearch
		}
		searchIndexEvents.WithActiveProvider(activeSearchProvider)
		// Latch the provider for the package-level enqueue helpers used by
		// metadata/scanner/etc. so they skip the per-call settings lookup.
		catalog.SetActiveSearchIndexProvider(activeSearchProvider)
		itemRepo.WithSearchIndexEvents(searchIndexEvents)
		episodeRepo = catalog.NewEpisodeRepository(deps.DB)
		extraRepo = catalog.NewExtraRepository(deps.DB)
		providerIDRepo = catalog.NewProviderIDRepository(deps.DB)
		calendarRepo = catalog.NewCalendarRepository(deps.DB)

		var fileFetcher catalog.FileVersionFetcher
		if deps.FileRepo != nil {
			fileFetcher = deps.FileRepo
		}

		seasonRepo = catalog.NewSeasonRepository(deps.DB)
		folderRepo := catalog.NewFolderRepository(deps.DB)

		var episodeFileProvider handlers.EpisodeFileProvider
		if deps.FileRepo != nil {
			episodeFileProvider = deps.FileRepo
		}

		rootClaimRepo := catalog.NewRootClaimRepository(deps.DB)
		groupClaimRepo := catalog.NewGroupClaimRepository(deps.DB)
		literaryRepo := literaryworks.NewRepository(deps.DB)
		literaryService := literaryworks.NewService(literaryRepo)
		literaryWorkHandler = &handlers.LiteraryWorkHandler{Service: literaryService}
		detailSvc = catalog.NewDetailService(itemRepo, episodeRepo, seasonRepo, deps.PersonRepo, fileFetcher)
		detailSvc.SetFolderRepository(folderRepo)
		detailSvc.SetRootClaimRepository(rootClaimRepo)
		detailSvc.SetGroupClaimRepository(groupClaimRepo)
		detailSvc.SetWorkSummaryProvider(literaryRepo)
		detailSvc.SetLiteraryWorkLinker(literaryService)
		detailSvc.SetProbeEnsurer(deps.ProbeEnsurer)
		detailSvc.SetChapterThumbnailQueuer(deps.ChapterThumbnailQueuer)
		if deps.TrickplayReader != nil {
			detailSvc.SetTrickplayAvailability(deps.TrickplayReader)
		}
		if deps.ImageResolver != nil {
			detailSvc.SetImageResolver(deps.ImageResolver)
		}
		detailSvc.SetUserStoreProvider(deps.UserStoreProvider)
		itemsHandler = handlers.NewItemsHandler(
			browseRepo,
			itemRepo,
			episodeRepo,
			seasonRepo,
			ratingsRepo,
			episodeFileProvider,
			deps.UserStoreProvider,
			detailSvc,
			providerIDRepo,
		)
		if catalogSearchService != nil {
			itemsHandler.SetCatalogSearchProvider(catalogSearchService.Provider())
		}
		itemsHandler.SetPersonalCollectionAccess(collectionOwners)
		if deps.MarkerPopulation != nil {
			itemsHandler.MarkerPopulation = deps.MarkerPopulation
		}
		itemsHandler.MarkerFileResolver = deps.FileRepo
		itemsHandler.MarkerImageURLs = deps.ArtworkResolver
		itemsHandler.EventsHub = deps.EventsHub
		itemsHandler.UserRepo = userRepo
		if accessGroupStore != nil {
			itemsHandler.AccessGroups = accessGroupStore
		}
		if requester, ok := deps.MetadataService.(handlers.MetadataRefreshRequester); ok {
			itemsHandler.SetMetadataRefreshRequester(requester)
		}
		if requester, ok := deps.MetadataService.(handlers.TrailerRefreshRequester); ok {
			// Share the process's configured limiter so the per-user budget
			// is one budget on Redis deployments rather than one per
			// instance. Nil when rate limiting is disabled; the handler then
			// keeps its private in-memory fallback.
			itemsHandler.SetTrailerRefreshLimiter(deps.RateLimitMW.SharedLimiter())
			itemsHandler.SetTrailerRefreshRequester(requester)
		}
		if dispatcher, ok := deps.WatchProviderService.(handlers.LocalWatchEventDispatcher); ok {
			itemsHandler.SetLocalWatchEventDispatcher(dispatcher)
		}
		if deps.WatchCompletionObserver != nil {
			itemsHandler.SetCompletionObserver(deps.WatchCompletionObserver)
		}
		if ebookProgressStore != nil {
			itemsHandler.SetEbookReaderProgressStore(ebookProgressStore)
		}
		if deps.FileRepo != nil {
			ebookReaderHandler = handlers.NewEbookReaderHandler(&handlers.MediaFileAuthorizer{
				FileResolver:  deps.FileRepo,
				ItemAccess:    itemRepo,
				EpisodeLookup: episodeRepo,
				ExtraLookup:   extraRepo,
			})
			if ebookProgressStore != nil {
				ebookReaderHandler.ProgressStore = ebookProgressStore
			}
			if ebookConfigStore != nil {
				ebookReaderHandler.ConfigStore = ebookConfigStore
			}
			if ebookAnnotationStore != nil {
				ebookReaderHandler.AnnotationStore = ebookAnnotationStore
			}
			if conv := buildEbookConversion(deps, settingsRepo); conv != nil {
				ebookReaderHandler.Conversion = conv
			}
		}
		// deps.UserStoreProvider is the notification-wrapped provider, so a
		// promoted series queues an interest recompute. The promotion effects
		// are the personal data handler, wired once it exists.
		watchlistTitles = watchlist.NewTitles(deps.DB, itemRepo, deps.UserStoreProvider, deps.TMDB, nil)

		catalogResourceHandler = handlers.NewCatalogResourceHandler(itemsHandler)
		catalogResourceHandler.SetWatchlistPromoter(watchlistTitles)
		if resolver, ok := deps.MetadataService.(interface {
			DefaultEpisodeProvider([]catalog.EpisodeProvider) (string, error)
		}); ok {
			catalogResourceHandler.DefaultEpisodeProvider = resolver.DefaultEpisodeProvider
		}
		catalogResolver = catalog.NewCatalogResolver(browseRepo, itemRepo).
			WithEpisodeRepository(episodeRepo).
			WithUserStoreProvider(deps.UserStoreProvider).
			WithSearchProvider(catalogSearchService.Provider()).
			WithWatchlistPromoter(watchlistTitles).
			WithPersonalCollectionAccess(collectionOwners).
			WithRatingSources(deps.RatingSources)
		catalogHandler = handlers.NewCatalogHandler(catalogResolver, itemsHandler)
		shuffleService = shuffle.NewService(deps.DB, catalogResolver)
		catalogHandler.SetWorkSummaryProvider(literaryRepo)
		catalogHandler.SetBoxSetRepository(catalog.NewBoxSetRepository(deps.DB))

		requestsRepo := mediarequests.NewRepository(deps.DB, deps.SecretCipher)
		requestSvc = mediarequests.NewService(
			requestsRepo,
			deps.TMDB,
			mediarequests.NewCatalogPresence(itemRepo, providerIDRepo),
		)
		requestSvc.SetTitleObserver(watchlistTitles)
		discoverLists := discoverrows.NewSnapshotRepository(deps.DB)
		requestSvc.SetDiscoverLists(discoverLists, discoverrows.NewRefresher(requestsRepo, discoverLists, deps.TMDB))
		watchlistRequestWithdrawer = requestSvc
		requestSvc.SetWatchlistPreference(mediarequests.StoreWatchlistPreference{Stores: deps.UserStoreProvider})
		AttachRequestRouter(requestSvc, deps.PluginService)
		requestSvc.SetAnimeIndex(animeids.NewStore(deps.DB))
		requestSvc.SetGroupPolicyProvider(accessGroupStore)
		if userRepo != nil {
			requestSvc.SetUserRepository(userRepo)
		}
		requestSvc.SetProfileStores(deps.UserStoreProvider)
		requestSvc.SetRequesterIdentityResolver(plugins.RequesterIdentityFromLookup(plugins.NewPgUserIdentityLookup(deps.DB)))
		if tvdbResolver, ok := deps.MetadataService.(mediarequests.TVDBIDResolver); ok {
			requestSvc.SetTVDBIDResolver(tvdbResolver)
		}
		if viewerResolver != nil {
			requestSvc.SetEntitlementResolver(scopeEntitlementResolver{resolver: viewerResolver})
		}
		// Request lifecycle notifications (submitted / approved / declined):
		// server-channel broadcasts plus personal deliveries to the requester
		// on manual approve/decline. Fulfilled rides the reconcile service's
		// fulfillment notifier instead.
		if lifecycle := notifications.NewRequestLifecycleNotifier(deps.Notifications); lifecycle != nil {
			requestSvc.SetLifecycleNotifier(lifecycle)
		}

		// Onboarding tour manifest: gates consult live state at request time
		// so admin toggles apply without a restart. The watch-together gate
		// reads the handler variable assigned later in this function — by the
		// time requests are served it is settled.
		if deps.UserStoreProvider != nil {
			onboardingFolderRepo := deps.FolderRepo
			if onboardingFolderRepo == nil {
				onboardingFolderRepo = catalog.NewFolderRepository(deps.DB)
			}
			onboardingGates := onboarding.Gates{
				Requests: func(ctx context.Context) bool {
					settings, err := requestsRepo.GetSettings(ctx)
					return err == nil && settings.RequestsEnabled
				},
				WatchTogether: func(context.Context) bool {
					return watchTogetherHandler != nil
				},
				Audiobooks: func(ctx context.Context) bool {
					if onboardingFolderRepo == nil {
						return false
					}
					folders, err := onboardingFolderRepo.GetEnabled(ctx)
					if err != nil {
						return false
					}
					for _, folder := range folders {
						if librarykind.IsAudiobook(folder.Type) {
							return true
						}
					}
					return false
				},
				Recommendations: func(ctx context.Context) bool {
					if settingsRepo == nil {
						return false
					}
					enabled, err := settingsRepo.Get(ctx, "recommendations.enabled")
					return err == nil && enabled == "true"
				},
				Notifications: func(ctx context.Context) bool {
					// The in-app inbox always exists; the step is about the
					// wider system, so require a configured delivery channel.
					return settingsRepo != nil && mail.NewSMTPSender(settingsRepo).Enabled(ctx)
				},
				JellyfinCompat: func(ctx context.Context) bool {
					if settingsRepo == nil {
						return false
					}
					// Unset means the default applies, and the default is on
					// (config.DefaultAdminSettings) — only an explicit "false"
					// hides the step.
					enabled, err := settingsRepo.Get(ctx, "jellyfin_compat.enabled")
					if err != nil {
						return false
					}
					return strings.TrimSpace(enabled) != "false"
				},
			}
			onboardingHandler = handlers.NewOnboardingHandler(deps.UserStoreProvider, onboardingGates, invitations.NewRepository(deps.DB))
		}

		autoscanRepo := autoscan.NewRepository(deps.DB, deps.SecretCipher)
		if deps.FolderRepo != nil && deps.LibraryScanQueue != nil && deps.PluginService != nil {
			autoscanSvc := BuildAutoscanService(
				autoscanRepo,
				deps.PluginService,
				plugins.NewInstallationStore(deps.DB),
				requestsRepo,
				deps.FolderRepo,
				deps.LibraryScanQueue,
				deps.AutoscanSuppressor,
			)
			autoscanHandler = handlers.NewAutoscanHandler(autoscanRepo, autoscanSvc)
			if deps.OnConfigChange != nil {
				deps.OnConfigChange(func(_, updated *config.Config) { autoscanHandler.SetPublicURL(updated.Server.PublicURL) })
			}
			// Wire the optional poll-task rescheduler so a settings change
			// re-applies the poll interval without a restart.
			if deps.TaskManager != nil {
				autoscanHandler.SetTriggerUpdater(deps.TaskManager)
			}
			// Fully qualify webhook URLs when the public base URL is known.
			autoscanHandler.SetPublicURL(deps.PublicURL)
			// The webhook route's autoscan_webhook budget only refuses unknown
			// tokens: arr does not retry a refused delivery, so one with a real
			// token over it is still admitted.
			if deps.RateLimitMW != nil {
				deps.RateLimitMW.AdmitOverEndpointBudget("autoscan_webhook", autoscanHandler.KnowsWebhookToken)
			}
		}

		if deps.PersonRepo != nil {
			peopleHandler = handlers.NewPeopleHandler(deps.PersonRepo, browseRepo, itemRepo, detailSvc)
			peopleHandler.SetItemsHandler(itemsHandler)
			peopleHandler.SetRefreshQueue(deps.PersonRefreshQueue)
			peopleHandler.SetRefreshService(deps.PersonRefresher)
		}
	}

	// Build profile/personal data handlers if UserStoreProvider is available.
	var profileHandler *handlers.ProfileHandler
	var personalDataHandler *handlers.PersonalDataHandler
	var progressHandler *handlers.ProgressHandler
	var collectionHandler *handlers.CollectionHandler
	var userImportHandler *handlers.UserCollectionImportHandler
	var settingsHandler *handlers.SettingsHandler
	var settingValuesHandler *handlers.SettingValuesHandler
	// One device-sightings recorder for every surface that registers the
	// request's device (legacy and canonical settings, playback start), so
	// they share one throttle window per (profile, device).
	deviceSightings := handlers.NewDeviceSightings()
	// userPluginSettingsHandler is the plugin handler the user-scoped
	// /settings/plugins routes are registered on; v2 shares it.
	var userPluginSettingsHandler *handlers.PluginHandler
	var deviceHandler *handlers.DeviceHandler
	var homeDismissalHandler *handlers.HomeDismissalHandler
	var subtitlePrefHandler *handlers.SubtitlePrefHandler
	var audioPrefHandler *handlers.AudioPrefHandler
	var libraryPlaybackPrefHandler *handlers.LibraryPlaybackPrefHandler
	var playbackSessionsLoader *handlers.PlaybackSessionsLoader
	// Personal collections without an uploaded or imported poster show a
	// collage of their titles; it needs artwork storage and poster signing.
	var personalCollages *catalog.PersonalCollectionCollages
	var personalMemberCounts *catalog.PersonalCollectionMemberCounts
	if deps.DB != nil {
		personalMemberCounts = catalog.NewPersonalCollectionMemberCounts(deps.DB)
	}
	if deps.DB != nil && detailSvc != nil {
		if gen := handlers.NewPersonalCollectionCollageGenerator(deps.Blobs.Assets, detailSvc, deps.ArtworkSigner, nil); gen != nil {
			personalCollages = deps.PersonalCollectionCollages
			if personalCollages == nil {
				personalCollages = catalog.NewPersonalCollectionCollages(deps.DB, nil)
			}
			personalCollages.SetCollageGenerator(gen)
		}
	}
	// Admin reads (session rows, the catalog listing) name posters by a URL
	// this server issued, so a monitoring tool never needs a provider's host.
	var itemPosters *artworkurl.ItemPosters
	if cfg := deps.CurrentConfig(); detailSvc != nil && cfg != nil {
		itemPosters = artworkurl.NewItemPosters(cfg.Auth.JWTSecret, cfg.S3.MetadataPresignExpiry, detailSvc, deps.ArtworkSigner)
	}
	if deps.DB != nil {
		playbackSessionsLoader = handlers.NewPlaybackSessionsLoader(deps.DB, deps.UserStoreProvider, detailSvc)
		playbackSessionsLoader.Posters = itemPosters
	}

	if deps.UserStoreProvider != nil {
		profileHandler = handlers.NewProfileHandler(deps.UserStoreProvider)
		profileHandler.UserRepo = userRepo
		if accessGroupStore != nil {
			profileHandler.AccessGroups = accessGroupStore
		}
		profileHandler.EventsHub = deps.EventsHub
		profileHandler.DirectRevoker = deps.DirectRevoker
		if deps.RecWorker != nil {
			profileHandler.RecWorker = deps.RecWorker
		}
		if deps.DB != nil {
			// Drops live in Postgres whichever store holds the profile.
			profileHandler.DroppedSeriesPurger = catalog.NewDroppedSeriesRepo(deps.DB)
			profileHandler.WatchlistTitlesPurger = watchlistTitles
			if issueSvc != nil {
				profileHandler.IssueReportsPurger = issueSvc
			}
			// So do ratings and recommendation state; the Postgres store
			// already deleted them with the profile.
			profileHandler.RecommendationsPurger = recommendations.NewRepo(deps.DB)
			// Ebook reading data lives there too.
			profileHandler.EbookReaderPurger = handlers.NewPGEbookReaderProgressStore(deps.DB)
			profileHandler.Connections = &connectionstore.Store{Pool: deps.DB}
			// And Jellyfin-compatible sessions.
			profileHandler.JellyfinSessionPurger = jellycompat.NewSessionRepository(deps.DB, deps.SecretCipher)
			// A profile set applies in one transaction only where the
			// profiles live in that database too.
			if shared, ok := deps.UserStoreProvider.(interface{ StoresAccountsIn(*pgxpool.Pool) bool }); ok {
				profileHandler.ProfileSetAvailable = shared.StoresAccountsIn(deps.DB)
			}
		}
		if watchlistRequestWithdrawer != nil {
			profileHandler.WatchlistRequestWithdrawer = watchlistRequestWithdrawer
		}
		profileHandler.ProfileTokens = profileTokenService
		profileHandler.PINAttempts = deps.ProfilePINAttempts
		if profileHandler.PINAttempts == nil {
			profileHandler.PINAttempts = ratelimit.NewMemoryAttemptLimiter(ratelimit.ProfilePINPolicy)
		}
		profileHandler.GrantedAppPINAttempts = deps.GrantedAppPINAttempts
		if profileHandler.GrantedAppPINAttempts == nil {
			profileHandler.GrantedAppPINAttempts = ratelimit.NewMemoryAttemptLimiter(ratelimit.GrantedAppPINPolicy)
		}
		// Private S3 preserves existing avatar keys and presigned delivery. Local
		// avatars use the signed artwork endpoint. Never use public S3 here.
		avatarStore := handlers.NewProfileAvatarStore(deps.Blobs)
		avatarResolver := deps.ArtworkResolver
		if direct, ok := avatarStore.(blobstore.DirectURLer); ok {
			// A private bucket signs its own links, in the same windows as the
			// artwork bucket's.
			var grace time.Duration
			if cfg := deps.CurrentConfig(); cfg != nil {
				grace = cfg.S3.MetadataPresignExpiry
			}
			avatarResolver = artworkurl.NewDirectResolver(direct, grace)
		}
		profileHandler.Avatars = profileavatar.New(profileavatar.Config{
			Store:     avatarStore,
			DB:        deps.DB,
			Users:     deps.UserStoreProvider,
			Resolver:  avatarResolver,
			Presets:   deps.presetAvatars,
			LegacyTTL: 15 * time.Minute,
		})
		profileHandler.ArtworkStore = deps.Blobs.Assets
		profileHandler.SessionsReader = playbackSessionsLoader
		profileHandler.ProfileSetWaker = deps.ProfileEditsWaker
		profileHandler.AdminDefaults = adminDefaults
		personalDataHandler = handlers.NewPersonalDataHandler(deps.UserStoreProvider, itemRepo)
		if detailSvc != nil {
			personalDataHandler.SetDetailService(detailSvc)
		}
		if ebookProgressStore != nil {
			personalDataHandler.SetEbookReaderProgressStore(ebookProgressStore)
		}
		personalDataHandler.SetEpisodeRepo(episodeRepo)
		personalDataHandler.SetSeasonRepo(seasonRepo)
		if watchlistTitles != nil {
			personalDataHandler.SetWatchlistTitles(watchlistTitles)
			watchlistTitles.SetEffects(personalDataHandler)
			if watchSync, ok := deps.WatchProviderService.(interface {
				SetWatchlistTitles(watchsync.WatchlistTitles)
			}); ok {
				watchSync.SetWatchlistTitles(watchlistTitles.WatchSync(nil))
			}
		}
		personalDataHandler.EventsHub = deps.EventsHub
		if dispatcher, ok := deps.WatchProviderService.(handlers.LocalListEventDispatcher); ok {
			personalDataHandler.SetLocalListEventDispatcher(dispatcher)
		}
		progressHandler = handlers.NewProgressHandler(deps.UserStoreProvider)
		progressHandler.EventsHub = deps.EventsHub
		progressHandler.CompletionObserver = deps.WatchCompletionObserver
		if settingsRepo != nil {
			progressHandler.SettingsRepo = settingsRepo
		}
		if deps.DB != nil {
			progressHandler.LibraryLookup = catalog.NewLibraryItemRepository(deps.DB)
		}
		if episodeRepo != nil {
			progressHandler.EpisodeLookup = episodeRepo
		}
		collectionHandler = handlers.NewCollectionHandler(deps.UserStoreProvider)
		// Without a database the reservation stays nil and poster uploads are
		// refused rather than written unreserved.
		var artworkReservations *catalog.ArtworkReservations
		if deps.DB != nil {
			collectionHandler.Executor = &catalog.QueryExecutor{Pool: deps.DB}
			artworkReservations = catalog.NewArtworkReservations(deps.DB)
			collectionHandler.ArtworkReservations = artworkReservations
		}
		collectionHandler.ArtworkStore = deps.Blobs.Assets
		collectionHandler.ArtworkResolver = deps.ArtworkResolver
		if detailSvc != nil {
			collectionHandler.ItemPosters = detailSvc
		}
		collectionHandler.CollectionOwners = collectionOwners
		collectionHandler.Collages = personalCollages
		collectionHandler.MemberCounts = personalMemberCounts
		// The import handler is built beside the collection handler so the v1
		// route group and the v2 operations share one instance; the v1 routes
		// keep their userImportHandler != nil condition.
		if deps.UserCollectionSync != nil {
			userImportHandler = handlers.NewUserCollectionImportHandler(
				deps.UserStoreProvider,
				deps.UserCollectionSync,
				deps.UserCollectionScheduler,
				nil,
				deps.MDBListClient,
				deps.FrontendFS,
			)
			userImportHandler.ArtworkStore = deps.Blobs.Assets
			if artworkReservations != nil {
				userImportHandler.ArtworkReservations = artworkReservations
			}
			userImportHandler.ArtworkResolver = deps.ArtworkResolver
			if lists, ok := deps.WatchProviderService.(interface {
				MDBListProfileLists() *watchsync.MDBListProfileLists
			}); ok {
				userImportHandler.ProfileMDBListLists = lists.MDBListProfileLists()
			}
		}
		settingsHandler = handlers.NewSettingsHandler(deps.UserStoreProvider)
		settingsHandler.DeviceSightings = deviceSightings
		settingsHandler.EventsHub = deps.EventsHub
		// A profile's hidden libraries are part of the scope its
		// recommendations are built under.
		if deps.RecWorker != nil {
			settingsHandler.RecWorker = deps.RecWorker
		}
		if settingsRepo != nil {
			settingsHandler.SetServerSettings(settingsRepo)
		}
		// The canonical settings API. main.go has already loaded and validated
		// the contract by the time the router is built, so a failure here is
		// unreachable — but the handler is simply omitted rather than panicking,
		// which degrades to "no typed settings routes" instead of no server.
		if contract, err := settingscontract.Load(); err == nil {
			settingValuesHandler = handlers.NewSettingValuesHandler(deps.UserStoreProvider, contract)
			settingValuesHandler.DeviceSightings = deviceSightings
			settingValuesHandler.EventsHub = deps.EventsHub
			if deps.RecWorker != nil {
				settingValuesHandler.RecWorker = deps.RecWorker
			}
			// Household management: a primary profile acting for another
			// profile on its own account. Without the token service a
			// PIN-locked primary cannot widen rather than widening unguarded.
			settingValuesHandler.SetAdminDefaults(adminDefaults)
			if deps.FolderRepo != nil {
				settingValuesHandler.SetLibraryLookup(deps.FolderRepo)
			} else if deps.DB != nil {
				settingValuesHandler.SetLibraryLookup(catalog.NewFolderRepository(deps.DB))
			}
			if deps.DB != nil {
				settingValuesHandler.SetLanguageSuggestionSource(catalog.NewBrowseRepository(deps.DB))
			}
		}
		deviceHandler = handlers.NewDeviceHandler(deps.UserStoreProvider)
		deviceHandler.EventsHub = deps.EventsHub
		deviceHandler.DirectRevoker = deps.DirectRevoker
		if deps.DB != nil {
			deviceHandler.Connections = &connectionstore.Store{Pool: deps.DB}
		}
		homeDismissalHandler = handlers.NewHomeDismissalHandler(deps.UserStoreProvider)
		homeDismissalHandler.EventsHub = deps.EventsHub
		if deps.DB != nil {
			homeDismissalHandler.SetSeriesDrops(notifications.TrackDroppedSeries(catalog.NewDroppedSeriesRepo(deps.DB), deps.Notifications), itemRepo)
		}
		if dispatcher, ok := deps.WatchProviderService.(handlers.LocalDroppedEventDispatcher); ok {
			homeDismissalHandler.SetLocalDroppedEventDispatcher(dispatcher)
		}
		subtitlePrefHandler = handlers.NewSubtitlePrefHandler(deps.UserStoreProvider)
		subtitlePrefHandler.EventsHub = deps.EventsHub
		audioPrefHandler = handlers.NewAudioPrefHandler(deps.UserStoreProvider)
		audioPrefHandler.EventsHub = deps.EventsHub
		libraryPlaybackPrefHandler = handlers.NewLibraryPlaybackPrefHandler(deps.UserStoreProvider)
		libraryPlaybackPrefHandler.EventsHub = deps.EventsHub
		if deps.FolderRepo != nil {
			libraryPlaybackPrefHandler.SetLibraryLookup(deps.FolderRepo)
		} else if deps.DB != nil {
			libraryPlaybackPrefHandler.SetLibraryLookup(catalog.NewFolderRepository(deps.DB))
		}
	}

	// Build ratings handler if both repo and itemRepo are available.
	var ratingsHandler *handlers.RatingsHandler
	if ratingsRepo != nil && itemRepo != nil {
		ratingsHandler = handlers.NewRatingsHandler(ratingsRepo, itemRepo)
		if dispatcher, ok := deps.WatchProviderService.(handlers.LocalRatingEventDispatcher); ok {
			ratingsHandler.SetLocalRatingEventDispatcher(dispatcher)
		}
	}
	// Ratings, favorites, watchlist, progress and watched-state writes rebuild
	// the profile's recommendations when they are enabled.
	if deps.RecWorker != nil {
		if ratingsHandler != nil {
			ratingsHandler.SetSignalsChangedNotifier(deps.RecWorker)
		}
		if personalDataHandler != nil {
			personalDataHandler.SetSignalsChangedNotifier(deps.RecWorker)
		}
		if progressHandler != nil {
			progressHandler.SetSignalsChangedNotifier(deps.RecWorker)
		}
		if itemsHandler != nil {
			itemsHandler.SetSignalsChangedNotifier(deps.RecWorker)
		}
	}

	// Create subtitleRepo early — only needs DB, shared with playback handler and subtitle search handler.
	var subtitleRepo *subtitles.PgRepository
	if deps.DB != nil {
		subtitleRepo = subtitles.NewPgRepository(deps.DB, deps.SecretCipher)
	}

	// Notifier that pushes "subtitle ready" events to active sessions when an AI
	// translation completes. Assigned inside the playback handler block where the
	// realtime hub and session manager are in scope; nil when playback is off.
	var subtitleAINotifier *playback.SubtitleReadyNotifier

	// Build playback handler if session manager is available.
	var playbackHandler *handlers.PlaybackHandler
	var remotePlayback apiv2.RemotePlaybackService
	var adminPlaybackControlHandler *handlers.AdminPlaybackControlHandler
	var playbackCommandDispatcher *playback.CommandDispatcher
	var streamHandler *handlers.StreamHandler
	if deps.SessionMgr != nil {
		var playbackAdminStore handlers.PlaybackAdminStore
		if deps.DB != nil {
			playbackAdminStore = handlers.NewPGPlaybackAdminStore(deps.DB, deps.EventsHub)
		}
		if deps.FileRepo != nil {
			playbackHandler = handlers.NewPlaybackHandler(deps.SessionMgr, deps.FileRepo)
			streamHandler = handlers.NewStreamHandler(deps.SessionMgr, deps.FileRepo)
		} else {
			playbackHandler = handlers.NewPlaybackHandler(deps.SessionMgr)
		}
		playbackHandler.StreamTelemetry = deps.StreamTelemetry
		playbackHandler.ReportingNode = deps.NodeID
		playbackHandler.ItemAccess = itemRepo
		if itemsHandler != nil {
			playbackHandler.FileNamesVisible = itemsHandler.CanViewFilePaths
		}
		playbackHandler.EpisodeLookup = episodeRepo
		playbackHandler.ExtraLookup = extraRepo
		playbackHandler.OriginalLangLookup = itemRepo
		playbackHandler.FFmpegLogSink = deps.FFmpegLogSink
		if deps.DirectState != nil {
			playbackHandler.DirectState = deps.DirectState
		}
		if deps.DB != nil {
			playbackHandler.UseSharedPlanStore(planstore.NewPostgres(deps.DB))
			playbackHandler.Connections = &connectionstore.Store{Pool: deps.DB}
			playbackHandler.SourceBitrates = &catalog.SourceBitrates{Pool: deps.DB}
			// The v2 playback contract binds every mutation to this server's
			// installation identity; a client that read capabilities from a
			// different installation is refused. Nothing else depends on it, so a
			// failure to read it only leaves the v2 playback surface unconfigured.
			installationCtx := deps.AppContext
			if installationCtx == nil {
				installationCtx = context.Background()
			}
			if installationID, err := diagnostics.ServerInstanceID(installationCtx, serversettings.NewServerSettingsRepo(deps.DB)); err != nil {
				slog.Warn("playback installation identity unavailable; v2 playback stays unconfigured", "component", "api", "error", err)
			} else {
				playbackHandler.InstallationID = installationID
			}
		}
		// The stream deny marker revokes a stopped session's tokens on every
		// replica. Nil-safe: without Redis a stopped session serves from a valid
		// token until the token expires, as before.
		playbackHandler.StreamDeny = deps.streamDeny()
		if deps.DB != nil && playbackHandler.InstallationID != "" && playbackHandler.StreamDeny != nil {
			playbackHandler.RemoteHistoryEnabled = true
			devices := remote.New(deps.DB, deps.SessionMgr)
			if deps.EventBus != nil {
				busCtx := deps.AppContext
				if busCtx == nil {
					busCtx = context.Background()
				}
				if err := devices.UseEventBus(busCtx, deps.EventBus); err != nil {
					slog.Warn("remote playback devices on other nodes will notice changes more slowly", "component", "api", "error", err)
				}
			}
			remotePlayback = devices
		}
		// Maintenance also bounds the in-memory fallback store: without it a
		// DB-less deployment accumulates attempts and replans forever.
		playbackHandler.StartV3Maintenance(deps.AppContext)

		// Wire UserStoreProvider for progress/history persistence.
		if deps.UserStoreProvider != nil {
			playbackHandler.StoreProvider = deps.UserStoreProvider
			playbackHandler.DeviceSightings = deviceSightings
		}
		playbackHandler.StableIdentityResolver = watchstate.NewStableIdentityResolver(itemRepo, episodeRepo, providerIDRepo)
		playbackHandler.CompletionObserver = deps.WatchCompletionObserver
		if scrobbler, ok := deps.WatchProviderService.(handlers.PlaybackWatchScrobbler); ok {
			playbackHandler.WatchScrobbler = scrobbler
		}
		playbackHandler.AdminStore = playbackAdminStore
		playbackHandler.EventsHub = deps.EventsHub
		playbackHandler.LifecycleEncoder = apiv2.PlaybackLifecycleEncoder{}
		playbackHandler.LiveRowJSON = deps.LiveSessionRowJSON
		if deps.FileRepo != nil {
			playbackHandler.MissingMarker = deps.FileRepo
		}
		if deps.SessionSyncer != nil {
			playbackHandler.SessionSyncer = deps.SessionSyncer
		}
		if streamHandler != nil {
			// Share the playback handler's transcode/reconstruct manager so a
			// direct/remux stream can rebuild its session from the token recipe
			// after a restart (same manager, same SessionManager).
			streamHandler.TM = playbackHandler.TranscodeManager()
			streamHandler.StreamDeny = playbackHandler.StreamDeny
			streamHandler.OpenStreams = deps.OpenStreams
			streamHandler.PlanStoreV3 = playbackHandler.PlanStoreV3
			streamHandler.FinishOtherEnd = playbackHandler.FinishOtherEnd
			streamHandler.TeardownSession = playbackHandler.TeardownSession
			if deps.Config != nil {
				streamHandler.JWTSecret = deps.Config.Auth.JWTSecret
			}
			streamHandler.StreamTokens = deps.StreamTokens
			streamHandler.AdminStore = playbackAdminStore
			streamHandler.EventsHub = deps.EventsHub
			streamHandler.SessionSyncer = deps.SessionSyncer
			if deps.FileRepo != nil {
				streamHandler.MissingMarker = deps.FileRepo
			}
		}

		// Wire the optional node planner and JWT secret for node-aware stream URLs.
		if deps.NodePlanner != nil {
			playbackHandler.NodePlanner = deps.NodePlanner
		}
		deps.wirePlaybackNodeAuth(playbackHandler)
		if deps.SourceGrants != nil {
			playbackHandler.SourceGrants = deps.SourceGrants
		}
		if deps.Config != nil && deps.Config.Auth.JWTSecret != "" {
			playbackHandler.JWTSecret = deps.Config.Auth.JWTSecret
			if authMiddleware != nil && playbackHandler.PlanStoreV3 != nil {
				secret, attempts := deps.Config.Auth.JWTSecret, playbackHandler.PlanStoreV3
				authMiddleware.SetStreamReferenceVerifier(deps.streamReferenceVerifier(secret), func(ctx context.Context, sessionID string) (apimw.StreamReferenceAttempt, error) {
					identity, err := attempts.GetAttemptIdentity(ctx, sessionID)
					if errors.Is(err, playback.ErrSessionNotFound) {
						return apimw.StreamReferenceAttempt{}, nil
					}
					if err != nil {
						return apimw.StreamReferenceAttempt{}, err
					}
					return apimw.StreamReferenceAttempt{UserID: identity.UserID, ProfileID: identity.ProfileID, LoginSessionID: identity.LoginSessionID, Live: !identity.Stopped}, nil
				})
			}
		}
		// Hand proxy nodes the recipes they serve header-authenticated sessions
		// from, so an attempt that negotiated authorized media origins egresses
		// from the pool instead of this server. Nil-safe: without Redis the
		// store reports itself disabled and every such attempt stays API-local.
		playbackHandler.ProxyGrantStore = noderecipe.NewProxyGrantStore(deps.RedisClient, 0)
		// Hand transcode nodes the recipes they rebuild header-authenticated remote
		// transcodes from after a restart. Same nil-safety: without Redis such a
		// session replans instead of recovering, as it did before.
		playbackHandler.NodeRecipeStore = noderecipe.NewStore(deps.RedisClient, 0)
		// Keep every native session's recipe server-side, so a restarted or
		// different API process can rebuild the playback session from a request
		// that carries no stream token. Same nil-safety: without Redis a
		// header-authenticated session answers 404 after a restart and the client
		// starts a new attempt. Every start waits for this write, so it uses the
		// client whose sockets honor the write's deadline.
		playbackHandler.SessionRecipeStore = noderecipe.NewSessionRecipeStore(cmp.Or(deps.PlaybackControlRedisClient, deps.RedisClient), 0)
		if streamHandler != nil {
			streamHandler.SessionRecipeStore = playbackHandler.SessionRecipeStore
		}
		if deps.Config != nil {
			playbackHandler.PlaybackConfig = func() config.PlaybackConfig {
				return deps.CurrentConfig().Playback
			}
			// In integrated mode this and the jellycompat sweep both scan the same
			// TranscodeDir but each snapshots only its own manager's live set, so a
			// >24h idle dir owned by the other manager can be reaped. Bounded and
			// safe: active dirs stay mtime-fresh (spared) and either side rebuilds
			// from its token/recipe, so the worst case is a wasted rebuild. A shared
			// active-set source across both managers would remove even that.
			playback.StartPeriodicOrphanCleanup(deps.AppContext, "api", deps.Config.Playback.TranscodeDir, playbackHandler.CleanupOrphanedTranscodes, playback.OrphanCleanupInterval)
			cleanupDone := playbackHandler.TranscodeManager().StartShutdownCleanup(deps.AppContext)
			if deps.RegisterShutdownWork != nil {
				deps.RegisterShutdownWork(cleanupDone)
			}
		}
		playbackHandler.ProbeEnsurer = deps.ProbeEnsurer
		playbackHandler.StreamEnds = deps.StreamEnds
		playbackHandler.ChapterThumbnailQueuer = deps.ChapterThumbnailQueuer
		if settingsRepo != nil {
			playbackHandler.SettingsRepo = settingsRepo
		}
		if deps.FileRepo != nil {
			playbackHandler.FileVersionFetcher = deps.FileRepo
		}
		if subtitleRepo != nil {
			playbackHandler.SubtitleRepo = subtitleRepo
		}
		if deps.KeptSubtitles != nil {
			playbackHandler.SubtitleTrackFacts = deps.KeptSubtitles
			playbackHandler.SubtitlePrefetch = deps.SubtitlePrefetch
		}
		if deps.RecWorker != nil {
			playbackHandler.SetSignalsChangedNotifier(deps.RecWorker)
		}
		playbackHandler.StartCapabilityWarmupV3(deps.AppContext)
		// The health sweep sees a node's capability hash change long before this
		// cache would expire, so let it invalidate directly. Wired here rather
		// than at checker construction because the handler does not exist yet.
		deps.NodeHealthChecker.SetCapabilitiesChangedCallback(deps.invalidateNodeCapabilities(playbackHandler))

		realtimeHub := deps.PlaybackRealtimeHub
		if realtimeHub == nil {
			realtimeHub = playback.NewRealtimeHub()
		}
		commandTracker := playback.NewCommandTracker()
		playbackHandler.RealtimeHub = realtimeHub
		playbackHandler.CommandTracker = commandTracker
		playbackHandler.CommandDispatcher = playback.NewCommandDispatcher(deps.SessionMgr, realtimeHub, commandTracker)
		playbackCommandDispatcher = playbackHandler.CommandDispatcher
		if deps.IntroAnalyzer != nil {
			playbackHandler.IntroAnalyzer = deps.IntroAnalyzer
		}
		if deps.IntroRepository != nil {
			playbackHandler.IntroRepository = deps.IntroRepository
		}
		playbackHandler.MarkerRegistry = deps.MarkerRegistry
		if deps.MarkerPopulation != nil {
			playbackHandler.MarkerPopulation = deps.MarkerPopulation
		}
		if deps.MarkerUpdateNotifier != nil {
			playbackHandler.MarkerUpdateNotifier = deps.MarkerUpdateNotifier
		} else {
			playbackHandler.MarkerUpdateNotifier = playback.NewMarkerUpdateNotifier(deps.SessionMgr, realtimeHub)
		}
		// A play is never blocked on the H.264 copy-safety scan: the scan runs
		// behind the issued plan and persists its verdict for later replans.
		// It needs the same probe ensurer the playback and detail surfaces use.
		if copySafetyScanner, ok := deps.ProbeEnsurer.(playback.CopySafetyScanner); ok && deps.FileRepo != nil {
			if copySafetyRace := playback.NewCopySafetyRace(copySafetyScanner, deps.FileRepo); copySafetyRace != nil {
				playbackHandler.CopySafetyRacer = copySafetyRace
				if detailSvc != nil {
					detailSvc.SetCopySafetyRacer(copySafetyRace)
				}
			}
		}
		// A resolver lets subtitle realtime events carry the combined ordinal
		// the new track will hold in the next plan. Without a file repository
		// the notifier still fires; its events just omit the track block.
		var subtitleInventoryResolver playback.SubtitleInventoryResolver
		if deps.FileRepo != nil {
			// subtitleRepo is a concrete pointer: pass it only when non-nil so
			// the resolver holds a nil interface rather than a typed nil.
			var subtitleReader subtitles.Repository
			if subtitleRepo != nil {
				subtitleReader = subtitleRepo
			}
			// The attempt store is an interface field: pass it only when set so
			// the resolver never holds a typed nil either.
			var attempts playback.PlanStoreV3
			if playbackHandler.PlanStoreV3 != nil {
				attempts = playbackHandler.PlanStoreV3
			}
			if resolver := handlers.NewSubtitleInventoryResolver(deps.FileRepo, subtitleReader, attempts); resolver != nil {
				subtitleInventoryResolver = resolver
			}
		}
		subtitleAINotifier = playback.NewSubtitleReadyNotifier(deps.SessionMgr, realtimeHub, subtitleInventoryResolver)
		if subtitleAINotifier != nil && deps.EventBus != nil {
			// The bus carries each message under the realtime event it becomes.
			publish := func(ctx context.Context, event playback.RealtimeEventName, payload string) error {
				return deps.EventBus.Publish(ctx, cache.ChannelPlayback, cache.Event{Type: string(event), Payload: payload})
			}
			subscribe := func(ctx context.Context, handler func(playback.RealtimeEventName, string)) error {
				return deps.EventBus.Subscribe(ctx, cache.ChannelPlayback, func(event cache.Event) {
					switch event.Type {
					case cache.EventSubtitleReady, cache.EventSubtitleTimingChanged, cache.EventSubtitleSyncUpdated:
						handler(playback.RealtimeEventName(event.Type), event.Payload)
					}
				})
			}
			busCtx := deps.AppContext
			if busCtx == nil {
				busCtx = context.Background()
			}
			if err := subtitleAINotifier.UseEventBus(busCtx, publish, subscribe); err != nil {
				slog.Warn("subscribe subtitle events failed", "component", "api", "error", err)
			}
		}
		adminPlaybackControlHandler = handlers.NewAdminPlaybackControlHandler(playbackHandler)
		// Administrator commands run on the replica holding the session's
		// control lane; the relay forwards them there over Redis.
		if relay := playback.NewControlRelay(realtimeHub, deps.PlaybackControlRedisClient); relay != nil && deps.EventBus != nil {
			publish := func(ctx context.Context, payload string) error {
				// The relay's own client, so a stalled Redis cannot hold the
				// publish past the reply timeout.
				return cache.PublishEvent(ctx, deps.PlaybackControlRedisClient, cache.ChannelPlaybackControl, cache.Event{Type: cache.EventPlaybackControlRelay, Payload: payload})
			}
			subscribe := func(ctx context.Context, handler func(string)) error {
				return deps.EventBus.Subscribe(ctx, cache.ChannelPlaybackControl, func(event cache.Event) {
					if event.Type == cache.EventPlaybackControlRelay {
						handler(event.Payload)
					}
				})
			}
			relayCtx := deps.AppContext
			if relayCtx == nil {
				relayCtx = context.Background()
			}
			adminPlaybackControlHandler.UseControlRelay(relay)
			if playbackSessionsLoader != nil {
				playbackSessionsLoader.ConnectedPlayers = relay.ConnectedPlayers
			}
			if err := relay.Start(relayCtx, publish, subscribe); err != nil {
				slog.Warn("playback control relay unavailable; retrying subscription; administrator commands reach only sessions on this replica", "component", "api", "error", err)
			}
		}

		if deps.DB != nil && deps.FileRepo != nil && viewerResolver != nil && deps.Config != nil && detailSvc != nil {
			roomTokenService := watchtogether.NewRoomTokenService(deps.Config.Auth.JWTSecret, 24*time.Hour)
			partyRepo := watchtogether.NewRepository(deps.DB)
			if deps.Config.UserDB.Backend == "sqlite" {
				partyRepo.SetExternalProfiles(deps.UserStoreProvider)
			}
			watchTogetherService := watchtogether.NewService(
				partyRepo,
				deps.SessionMgr,
				deps.FileRepo,
				watchtogether.NewCatalogSelectionResolver(detailSvc),
				watchtogether.NewSuggestionRepository(deps.DB),
				watchtogether.NewProfileNameResolver(deps.UserStoreProvider),
			)
			watchTogetherService.SetPlaybackAttemptStore(playbackHandler.PlanStoreV3)
			watchTogetherService.SetHistoryScopeResolver(viewerResolver)
			if settingValuesHandler != nil {
				watchTogetherService.SetGuestControlPreferences(settingValuesHandler.WatchPartyGuestControlPreferences())
			}
			if err := watchTogetherService.SetClusterEventBus(deps.EventBus); err != nil {
				slog.Warn("watch together cluster synchronization unavailable", "error", err)
			}
			watchTogetherService.StartHostExpirySweep(deps.WorkQueues)
			watchTogetherHandler = handlers.NewWatchTogetherHandler(
				watchTogetherService,
				viewerResolver,
				roomTokenService,
			)
			watchTogetherHandler.Playback = playbackHandler
			playbackHandler.WatchPartyRooms = watchTogetherService
			watchTogetherService.SetCancelPreparation(playbackHandler.CancelWatchPartyPreparations)
			playbackHandler.StartPartyPreparationSweep(deps.AppContext, deps.WorkQueues)
			watchTogetherService.SetGuestStore(watchtogether.NewGuestStore(deps.DB))
			playbackHandler.PartyGuests = watchTogetherService
			if playbackSessionsLoader != nil {
				playbackSessionsLoader.PartyGuestNames = watchTogetherService.GuestNames
			}
			partyGuestPlayback = handlers.NewPartyGuestPlayback(playbackHandler, viewerResolver)
			endPartyGuestStreams = playbackHandler.StartPartyGuestSweep(deps.AppContext, deps.WorkQueues)
			watchTogetherService.SetGuestStreamKick(endPartyGuestStreams)
			if authMiddleware != nil {
				authMiddleware.SetPartyGuestStreams(func(ctx context.Context, sessionID string) (apimw.GuestStreamHost, bool, error) {
					stream, ok, err := watchTogetherService.GuestStreamAuthorized(ctx, sessionID)
					return apimw.GuestStreamHost{UserID: stream.HostUserID, ProfileID: stream.HostProfileID}, ok, err
				})
			}
			if deps.UserStoreProvider != nil {
				watchTogetherHandler.MemberState = watchtogether.NewMemberStateReader(
					deps.UserStoreProvider,
					episodeRepo,
					catalog.NewNextUpRepository(deps.DB, deps.UserStoreProvider),
				)
				watchTogetherHandler.Details = detailSvc
				watchTogetherHandler.MemberStateCatalog = itemRepo
			}
			if playbackHandler != nil && playbackHandler.PlanStoreV3 != nil {
				plans := playbackHandler.PlanStoreV3
				watchTogetherHandler.StreamLoginSession = func(ctx context.Context, playbackSessionID string) (string, error) {
					record, err := plans.GetAttempt(ctx, playbackSessionID)
					if err != nil {
						return "", err
					}
					return record.LoginSessionID, nil
				}
			}
		}
	}

	// Wire the subtitle repo and blob store onto streamHandler so downloaded
	// subtitles serve from whichever backend stores them.
	subtitleBlobs := blobstore.NewByteStore(deps.Blobs.Assets)
	if streamHandler != nil && subtitleRepo != nil && subtitleBlobs != nil {
		streamHandler.SubtitleRepo = subtitleRepo
		streamHandler.SubtitleBlobs = subtitleBlobs
	}
	if streamHandler != nil && subtitleRepo != nil {
		streamHandler.ExternalTimings = subtitleRepo
	}
	if streamHandler != nil && deps.SubtitlePlaySync != nil {
		streamHandler.PlaySync = deps.SubtitlePlaySync
	}
	if streamHandler != nil && deps.Config != nil {
		streamHandler.PlaybackConfig = func() config.PlaybackConfig {
			return deps.CurrentConfig().Playback
		}
		streamHandler.SubtitleCache = playback.NewSubtitleCache(func() string {
			return deps.CurrentConfig().Playback.TranscodeDir
		})
		// Downloads and translation share this cache, so they read kept
		// tracks too.
		if deps.KeptSubtitles != nil {
			streamHandler.SubtitleCache.SetEmbeddedSource(deps.KeptSubtitles)
		}
	}

	restartStatus := deps.ServerRestartStatus
	if restartStatus == nil {
		restartStatus = handlers.NewServerRestartStatusTracker()
	}
	serverControlHandler := handlers.NewServerControlHandler(deps.RequestServerRestart, playbackCommandDispatcher, restartStatus)

	// Build admin handler if we have a user repo.
	var adminHandler *handlers.AdminHandler
	var accessGroupHandler *handlers.AccessGroupHandler
	var catalogSeedHandler *handlers.CatalogSeedHandler
	var adminJobsHandler *handlers.AdminJobsHandler
	if userRepo != nil {
		adminHandler = handlers.NewAdminHandler(userRepo, deps.DB, deps.UserStoreProvider)
		adminHandler.BaseContext = deps.AppContext //nolint:fatcontext // set once on a new handler to the app context
		adminHandler.SessionsLoader = playbackSessionsLoader
		adminHandler.DetailSvc = detailSvc
		adminHandler.EventBus = deps.EventBus
		adminHandler.EventsHub = deps.EventsHub
		adminHandler.ImpersonationService = authService
		adminHandler.StatsSource = deps.AdminStatsProvider
		adminHandler.WatchProviders = deps.WatchProviderRegistry
		adminHandler.PlaybackActivitySource = deps.AdminPlaybackActivityProvider
		adminHandler.TopActivitySource = deps.AdminTopActivityProvider
		adminHandler.TimeseriesSource = deps.AdminTimeseriesProvider
		adminHandler.DownloadsStatsSource = deps.AdminDownloadsStatsProvider
		adminHandler.InsightsSource = deps.AdminInsightsProvider
		adminHandler.RedisClient = deps.RedisClient
		adminHandler.RealtimeHub = deps.RealtimeHub
		adminHandler.AccessGroups = accessGroupStore
		adminHandler.BootstrapSensitiveConfigured = deps.BootstrapSensitiveConfigured
		adminHandler.BootstrapSensitiveValues = deps.BootstrapSensitiveValues
		adminHandler.BootstrapEnvVars = deps.BootstrapEnvVars
		adminHandler.RedisBootstrapAvailable = deps.RedisBootstrapAvailable
		adminHandler.RestartStatus = restartStatus
		adminHandler.CatalogSearchStatus = catalogSearchService
		adminHandler.DiagnosticsStore = diagnosticsStore
		if profileHandler != nil {
			adminHandler.ProfileAvatars = profileHandler
		}
		if watchlistTitles != nil && deps.DB != nil {
			adminHandler.WatchlistTitlesSweeper = watchlistTitles
		}
		if settingsRepo != nil {
			adminHandler.SettingsRepo = settingsRepo
		}
		adminHandler.Config = deps.Config
		adminHandler.ArtworkBackend = deps.ArtworkBackend
		adminHandler.ArtworkStore = deps.Blobs.Assets
		adminHandler.OnLoginSessionEnded = deps.OnLoginSessionEnded
		if deps.OnUserSessionsRevoked != nil {
			adminHandler.OnUserSessionsRevoked = deps.OnUserSessionsRevoked
		}
		adminHandler.DirectRevoker = deps.DirectRevoker
		// Refresh the administrator defaults before the handler tells clients
		// to re-read, so their next request already sees the new default.
		adminHandler.OnServerSettingUpdated = func(ctx context.Context, key, value string) {
			adminDefaults.Changed(ctx, key)
			if key == config.WatchPartyGuestsEnabledSettingKey {
				endPartyGuestStreams()
			}
			if deps.OnServerSettingUpdated != nil {
				deps.OnServerSettingUpdated(ctx, key, value)
			}
		}
		adminHandler.BeforeServerSettingCommit = deps.BeforeServerSettingCommit
		if deps.Backups != nil {
			adminHandler.BackupKeyCheck = deps.Backups.KeyCheck()
		}
		if deps.RecWorker != nil {
			adminHandler.RecWorker = deps.RecWorker
		}
		if deps.OnAccountAdministration != nil && authHandler != nil {
			deps.OnAccountAdministration(adminHandler, authHandler)
		}
	}
	if accessGroupStore != nil {
		accessGroupHandler = handlers.NewAccessGroupHandler(accessGroupStore)
		if deps.RecWorker != nil {
			accessGroupHandler.RecWorker = deps.RecWorker
		}
	}
	if deps.DB != nil {
		jobRepo := adminjob.NewRepository(deps.DB)
		// Avoid wrapping a nil store in a non-nil interface; handlers rely on
		// interface-nil checks to gate artifact features.
		var privateStore handlers.CatalogSeedArtifactStore
		if deps.S3Private != nil {
			privateStore = deps.S3Private
		} else if api := blobstore.NewBucketAPI(deps.Blobs.Operational); api != nil {
			privateStore = api
		}
		catalogSeedService := catalogseed.NewService(deps.DB, deps.PersonRepo, recommendations.NewRepo(deps.DB)).
			WithLibraryCreated(sections.NewRepository(deps.DB).SeedNewLibrarySections)
		if deps.Config != nil {
			catalogSeedService.WithEmbeddingModel(deps.Config.Recommendations.EmbeddingModel)
		}
		catalogSeedHandler = handlers.NewCatalogSeedHandler(catalogSeedService, jobRepo, privateStore)
		catalogSeedHandler.RealtimeHub = deps.RealtimeHub
		adminJobsHandler = handlers.NewAdminJobsHandler(jobRepo, privateStore)
		adminJobsHandler.CancelRegistry = deps.AdminJobCancelRegistry
		adminJobsHandler.RealtimeHub = deps.RealtimeHub
		if adminHandler != nil && deps.FolderRepo != nil && deps.FileRepo != nil && itemRepo != nil && episodeRepo != nil {
			adminHandler.JobRepo = jobRepo
			resolver := adminjob.NewItemRefreshResolver(
				itemRepo,
				catalog.NewSeasonRepository(deps.DB),
				episodeRepo,
				deps.FolderRepo,
				deps.FileRepo,
			)
			if guard, ok := deps.MetadataService.(interface {
				CheckChildReset(context.Context, string, int) error
			}); ok {
				resolver.SetResetGuard(guard.CheckChildReset)
			}
			adminHandler.ItemRefreshResolver = resolver
		}
	}

	// Build admin match handler if metadata service and item repo are available.
	var adminMatchHandler *handlers.AdminMatchHandler
	if deps.MetadataService != nil && itemRepo != nil && deps.DB != nil {
		adminMatchHandler = handlers.NewAdminMatchHandler(
			itemRepo,
			&handlers.PoolFolderLookup{Pool: deps.DB},
			deps.MetadataService,
		)
		adminMatchHandler.EventBus = deps.EventBus
		adminMatchHandler.Groups = scanner.NewScannedGroupRepository(deps.DB)
	}

	// Build admin split/merge handler for repairing wrong version groupings.
	var adminSplitHandler *handlers.AdminSplitHandler
	if itemRepo != nil && deps.DB != nil {
		var merger handlers.ItemMerger
		if m, ok := deps.MetadataService.(handlers.ItemMerger); ok {
			merger = m
		}
		adminSplitHandler = handlers.NewAdminSplitHandler(
			deps.DB,
			itemRepo,
			deps.MetadataService,
			merger,
			deps.Refresher,
			deps.Scanner,
			deps.FolderRepo,
		)
		if deps.RecWorker != nil {
			adminSplitHandler.SetRecommendationStaler(recommendations.NewRepo(deps.DB))
		}
		adminSplitHandler.SetEventBus(deps.EventBus)
		if adminMatchHandler != nil {
			adminMatchHandler.Split = adminSplitHandler
		}
	}

	// Build admin image handler for poster/backdrop/logo selection.
	var adminImageHandler *handlers.AdminImageHandler
	if imageSvc, ok := deps.MetadataService.(handlers.ImageService); ok && itemRepo != nil && seasonRepo != nil && episodeRepo != nil && deps.DB != nil && detailSvc != nil {
		adminImageHandler = handlers.NewAdminImageHandler(
			itemRepo,
			seasonRepo,
			episodeRepo,
			&handlers.PoolFolderLookup{Pool: deps.DB},
			imageSvc,
			deps.PluginImageResolver,
			detailSvc,
		)
		adminImageHandler.EventsHub = deps.EventsHub
		adminImageHandler.EventBus = deps.EventBus
	}

	var adminIntroHandler *handlers.AdminIntroHandler
	if deps.IntroAnalyzer != nil && deps.IntroRepository != nil {
		adminIntroHandler = handlers.NewAdminIntroHandler(
			deps.IntroAnalyzer,
			deps.IntroRepository,
			deps.AppContext,
			slog.Default(),
		)
		adminIntroHandler.Settings = settingsRepo
		adminIntroHandler.FileResolver = deps.FileRepo
		if deps.MarkerPopulation != nil {
			adminIntroHandler.OnlineMarkers = deps.MarkerPopulation
		}
		if playbackHandler != nil {
			adminIntroHandler.MarkerUpdateNotifier = playbackHandler.MarkerUpdateNotifier
		}
	}

	var markersHandler *handlers.MarkersHandler
	if deps.FileRepo != nil {
		var notifier handlers.PlaybackMarkerUpdateNotifier
		if playbackHandler != nil {
			notifier = playbackHandler.MarkerUpdateNotifier
		}
		var contributor handlers.MarkerContributor
		if deps.MarkerContributionService != nil {
			contributor = deps.MarkerContributionService
		}
		var contributions handlers.MarkerContributionLister
		if deps.MarkerContributionStore != nil {
			contributions = deps.MarkerContributionStore
		}
		markersHandler = handlers.NewMarkersHandler(
			deps.FileRepo, deps.FileRepo, contributor, contributions, notifier, slog.Default(),
		)
		markersHandler.BaseContext = deps.AppContext //nolint:fatcontext // set once on a new handler to the app context
		if deps.DB != nil {
			markersHandler.Libraries = catalog.NewFolderRepository(deps.DB)
		}
		markersHandler.MarkerImageURLs = deps.ArtworkResolver
		markersHandler.ThumbnailQueuer = deps.ChapterThumbnailQueuer
		if deps.MarkerPopulation != nil {
			markersHandler.MarkerPopulation = deps.MarkerPopulation
		}
		markersHandler.AuditHistory = deps.FileRepo
		if itemRepo != nil {
			markersHandler.Authorizer = &handlers.MediaFileAuthorizer{
				FileResolver:  deps.FileRepo,
				ItemAccess:    itemRepo,
				EpisodeLookup: episodeRepo,
				ExtraLookup:   extraRepo,
			}
		}
	}

	var adminMarkerProvidersHandler *handlers.AdminMarkerProvidersHandler
	if deps.MarkerRegistry != nil && deps.MarkerProviderConfig != nil {
		adminMarkerProvidersHandler = handlers.NewAdminMarkerProvidersHandler(
			deps.MarkerRegistry, deps.MarkerProviderConfig, deps.EventBus, slog.Default(),
		)
	}

	// Admin subtitle config handler only needs the DB repo — no S3 required.
	var adminSubtitleHandler *handlers.AdminSubtitleHandler
	var subtitleManager *subtitles.Manager
	if subtitleRepo != nil {
		adminSubtitleHandler = handlers.NewAdminSubtitleHandler(subtitleRepo)
	}

	// Build the subtitle search handler if we have a database and somewhere to
	// store subtitle files. Either backend will do.
	var subtitleSearchHandler *handlers.SubtitleSearchHandler
	if deps.DB != nil && subtitleBlobs != nil && subtitleRepo != nil {
		subtitleManager = subtitles.NewManager(subtitleRepo, subtitleBlobs)

		// Load provider configs from DB and register enabled providers.
		providerConfigs, _ := subtitleRepo.ListProviderConfigs(deps.AppContext)
		for _, cfg := range providerConfigs {
			if !cfg.Enabled {
				continue
			}
			switch cfg.ProviderName {
			case "opensubtitles":
				if cfg.Username == "" || cfg.Password == "" {
					continue
				}
				subtitleManager.RegisterProvider(opensubtitles.New(opensubtitles.Config{
					Username: cfg.Username,
					Password: cfg.Password,
				}))
			case "subdl":
				if cfg.APIKey == "" {
					continue
				}
				subtitleManager.RegisterProvider(subdl.New(subdl.Config{APIKey: cfg.APIKey}))
			case "subsource":
				if cfg.APIKey == "" {
					continue
				}
				subtitleManager.RegisterProvider(subsource.New(subsource.Config{APIKey: cfg.APIKey}))
			}
		}

		mediaResolver := &pgSubtitleMediaResolver{pool: deps.DB}
		subtitleSearchHandler = handlers.NewSubtitleSearchHandler(subtitleManager, subtitleRepo, mediaResolver)
		if itemsHandler != nil {
			subtitleSearchHandler.FileNamesVisible = itemsHandler.CanViewFilePaths
		}
		if subtitleAINotifier != nil {
			subtitleSearchHandler.SetSubtitleReadyAnnouncer(subtitleAINotifier)
		}
		if deps.FileRepo != nil && settingsRepo != nil {
			syncService := newSubtitleSyncService(&deps, subtitleManager, subtitleRepo, settingsRepo, subtitleAINotifier)
			subtitleSearchHandler.SetSyncService(syncService, subtitleRepo)
			if deps.SubtitlePlaySync != nil {
				deps.SubtitlePlaySync.Set(syncService)
			}
		}
	}

	if adminSubtitleHandler != nil && deps.DB != nil && subtitleManager != nil {
		adminSubtitleHandler.SetDownloadedSubtitleDeps(deps.DB, subtitleManager)
	}

	// Dialogue transcripts are built, stored and read only when a viewer asks,
	// and the v2 operations answer 409 while watch_companion.enabled is off. The
	// services exist either way, so the setting takes effect without a restart.
	dialogueWired := false
	var (
		dialogueService *dialogue.Service
		dialogueStore   *dialogue.Store
		dialogueLister  *dialogue.Lister
	)
	if catalogResourceHandler != nil && subtitleRepo != nil && deps.DB != nil && deps.AppContext != nil {
		dialogueService, dialogueStore, dialogueLister = newDialogueService(&deps, subtitleRepo, subtitleManager)
		catalogResourceHandler.SetWatchCompanion(companion.NewLines(dialogueService, dialogueLister))
		dialogueWired = true
	}

	// Build the AI subtitle handler (on-demand translation). Generated tracks are
	// stored as ordinary downloaded subtitles, so they reach every client through
	// the existing subtitle pipeline with no client changes.
	// Shared AI endpoint client + dispatch semaphore: subtitle translation/ASR
	// and metadata translation draw from one client and one concurrency bound.
	// Connection settings, models, toggles, and quotas hot-reload through
	// OnConfigChange; only the semaphore size (ai.max_concurrent_jobs) is
	// fixed at construction.
	var aiClient *llm.Client
	var chatGPT *chatgpt.Service
	if store, ok := settingsRepo.(chatgpt.Store); ok && deps.SecretCipher != nil {
		chatGPT = chatgpt.NewService(store)
		chatGPT.OnSettingUpdated = func(ctx context.Context, key, value string) {
			if deps.OnServerSettingUpdated != nil {
				deps.OnServerSettingUpdated(ctx, key, value)
			}
			if deps.EventBus != nil {
				_ = deps.EventBus.Publish(ctx, cache.ChannelAdmin, cache.Event{Type: cache.EventSettingsChanged, Payload: key})
			}
		}
	}
	aiConfig := func(cfg *config.Config) llm.Config {
		c := llmConfigFromServer(cfg)
		if chatGPT != nil {
			c.ChatGPTTokenSource = chatGPT.TokenSource
			c.ChatGPTTokenRejected = chatGPT.RejectToken
			c.ChatGPTPlanRejected = chatGPT.RejectPlanToken
			c.TextConfigSource = chatGPT.TextConfig
		}
		return c
	}
	var aiSem chan struct{}
	if deps.Config != nil {
		aiClient = llm.NewClient(aiConfig(deps.Config))
		if deps.DB != nil {
			aiClient.SetUsageRecorder(usage.NewStore(deps.DB, slog.Default()))
		}
		aiSem = jobrunner.NewSemaphore(deps.Config.AI.MaxConcurrentJobs)
		if deps.OnConfigChange != nil {
			clientForReload := aiClient
			deps.OnConfigChange(func(_, updated *config.Config) {
				clientForReload.UpdateConfig(aiConfig(updated))
			})
		}
	}

	// The Watch Companion's recaps write through the shared AI client and
	// semaphore, so they are wired once both exist, and only where there is a
	// playback attempt store to bind a request to.
	var watchCompanionHandler *handlers.WatchCompanionHandler
	if dialogueWired && aiClient != nil && aiSem != nil && playbackHandler != nil && playbackHandler.PlanStoreV3 != nil &&
		deps.FolderRepo != nil && deps.FileRepo != nil {
		var recapLimiter ratelimit.RateLimiter = ratelimit.NewMemoryLimiter()
		if deps.RedisClient != nil {
			recapLimiter = ratelimit.NewRedisLimiter(deps.RedisClient)
		}
		recaps := companion.NewService(companion.Config{
			Node:        deps.NodeID,
			Stop:        deps.AppContext.Done(),
			Store:       companion.NewStore(deps.DB),
			Status:      dialogueStore,
			Sources:     dialogueLister,
			Transcripts: dialogueService,
			Chat:        newCompanionChat(aiClient, chatGPT),
			Consent:     companion.Consent{Enabled: storedWatchCompanionEnabled(settingsRepo), Libraries: deps.FolderRepo, Files: deps.FileRepo},
			Slots:       companion.NewSlots(deps.AppContext, aiSem),
			Payloads:    dialogueStore,
			Freshness:   dialogueLister,
		})
		watchCompanionHandler = &handlers.WatchCompanionHandler{
			CatalogResourceHandler: catalogResourceHandler,
			Recaps:                 recaps,
			Lister:                 dialogueLister,
			Attempts:               playbackHandler.PlanStoreV3,
			Limiter:                recapLimiter,
		}
	}

	var subtitleAIHandler *handlers.SubtitleAIHandler
	var subtitleJobs *subtitleai.PgJobRepository
	var aiService *subtitleai.Service
	if subtitleManager != nil && subtitleRepo != nil && deps.FileRepo != nil && deps.DB != nil && deps.Config != nil {
		aiCfg := effectiveSubtitleAIConfig(deps.Config)
		aiCfg.TextConfigSource = aiClient.TextConfig
		var aiNotifier subtitleai.Notifier
		if subtitleAINotifier != nil {
			aiNotifier = subtitleAINotifier
		}
		aiTranslator := subtitleai.NewLLMTranslator(aiClient, aiCfg.BatchSize, aiCfg.ContextNeighbors)
		aiTranscriber := subtitleai.NewWhisperTranscriber(aiClient, deps.Config.Playback.FFmpegPath, deps.Config.SubtitleAI.ASRChunkSeconds)
		subtitleJobs = subtitleai.NewPgJobRepository(deps.DB)
		aiService = subtitleai.NewService(
			deps.AppContext,
			aiCfg,
			subtitleJobs,
			aiTranslator,
			aiTranscriber,
			subtitleManager,
			subtitleRepo,
			deps.FileRepo,
			aiNotifier,
			deps.Config.Playback.FFmpegPath,
			slog.Default(),
			aiSem,
		)
		aiService.SetExternalTimings(subtitleRepo)
		if streamHandler != nil && streamHandler.SubtitleCache != nil {
			aiService.SetSubtitleCache(streamHandler.SubtitleCache)
		}
		aiService.Recover(deps.WorkQueues)
		if deps.OnConfigChange != nil {
			deps.OnConfigChange(func(_, updated *config.Config) {
				newCfg := effectiveSubtitleAIConfig(updated)
				newCfg.TextConfigSource = aiClient.TextConfig
				aiService.UpdateConfig(newCfg)
				aiTranslator.SetBatching(updated.SubtitleAI.BatchSize, updated.SubtitleAI.ContextNeighbors)
				aiTranscriber.SetExtraction(updated.Playback.FFmpegPath, updated.SubtitleAI.ASRChunkSeconds)
			})
		}
		subtitleAIHandler = handlers.NewSubtitleAIHandler(aiService)
		subtitleAIHandler.StoreProvider = deps.UserStoreProvider
		subtitleAIHandler.LiveNotifier = subtitleAINotifier
	}
	if subtitleSearchHandler != nil && deps.FileRepo != nil && itemRepo != nil {
		fileAuthorizer := &handlers.MediaFileAuthorizer{
			FileResolver:  deps.FileRepo,
			ItemAccess:    itemRepo,
			EpisodeLookup: episodeRepo,
			ExtraLookup:   extraRepo,
		}
		subtitleSearchHandler.FileAuthorizer = fileAuthorizer
		if subtitleAIHandler != nil {
			subtitleAIHandler.FileAuthorizer = fileAuthorizer
		}
	}

	// Metadata AI translation (descriptions into the localization tables).
	var metadataAIHandler *handlers.MetadataAIHandler
	if deps.DB != nil && deps.Config != nil && aiClient != nil {
		mtRepo := metadatatranslation.NewPgRepository(deps.DB)
		mtConfig := func(cfg *config.Config) metadatatranslation.Config {
			c := metadataAIConfigFromServer(cfg)
			c.TextConfigSource = aiClient.TextConfig
			return c
		}
		mtService := metadatatranslation.NewService(
			deps.AppContext,
			mtConfig(deps.Config),
			mtRepo,
			mtRepo,
			&metadatatranslation.CatalogLocalizationStore{
				Items:    catalog.NewMediaItemLocalizationRepository(deps.DB),
				Seasons:  catalog.NewSeasonLocalizationRepository(deps.DB),
				Episodes: catalog.NewEpisodeLocalizationRepository(deps.DB),
			},
			aiClient.SystemUserChat,
			aiSem,
			slog.Default(),
		)
		mtService.Recover(deps.WorkQueues)
		if deps.OnConfigChange != nil {
			deps.OnConfigChange(func(_, updated *config.Config) {
				mtService.UpdateConfig(mtConfig(updated))
			})
		}
		metadataAIHandler = handlers.NewMetadataAIHandler(mtService)
		if itemRepo != nil {
			metadataAIHandler.ItemAccess = itemRepo
			metadataAIHandler.SeasonLookup = seasonRepo
			metadataAIHandler.EpisodeLookup = episodeRepo
			if deps.FolderRepo != nil {
				metadataAIHandler.Libraries = deps.FolderRepo
			} else {
				metadataAIHandler.Libraries = catalog.NewFolderRepository(deps.DB)
			}
			if detailSvc != nil {
				metadataAIHandler.Pending = detailSvc
			}
			metadataAIHandler.ItemLibraries = itemRepo
			// The budget caps provider spend, so like the profile PIN
			// limiter it counts in Redis whenever Redis is configured,
			// whatever ratelimit.backend says, and per node only without
			// Redis.
			if deps.RedisClient != nil {
				metadataAIHandler.Limiter = ratelimit.NewRedisLimiter(deps.RedisClient)
			} else {
				metadataAIHandler.Limiter = ratelimit.NewMemoryLimiter()
			}
		}
		// Wire the refresh fallback: libraries with auto_translate_metadata get
		// missing localizations filled after each metadata refresh.
		if mt, ok := deps.MetadataService.(interface {
			SetAutoTranslator(metadata.AutoTranslator)
		}); ok {
			mt.SetAutoTranslator(mtService)
		}
	}

	// Build section handler if DB is available.
	var sectionHandler *handlers.SectionHandler
	var libraryCollectionHandler *handlers.LibraryCollectionHandler
	var libraryCollectionGroupHandler *handlers.LibraryCollectionGroupHandler
	libraryCollectionService := deps.CollectionService
	if deps.DB != nil {
		sectionRepo := sections.NewRepository(deps.DB)
		sectionFetcher := sections.NewFetcher(deps.DB)
		sectionFetcher.StoreProvider = deps.UserStoreProvider
		sectionFetcher.AdminDefaults = adminDefaults
		sectionFetcher.CollectionOwners = collectionOwners
		sectionFetcher.RatingSources = deps.RatingSources
		if watchlistTitles != nil {
			sectionFetcher.WatchlistPromoter = watchlistTitles
		}
		if requestSvc != nil {
			sectionFetcher.RequestedTitles = requestSvc
		}
		sectionFetcher.CollectionRepo = catalog.NewLibraryCollectionRepository(deps.DB)
		sectionFetcher.NextUpRepo = catalog.NewNextUpRepository(deps.DB, deps.UserStoreProvider)
		sectionFetcher.AudiobookNextRepo = catalog.NewAudiobookNextRepository(deps.DB)
		if deps.DB != nil {
			sectionFetcher.RecommendationRepo = recommendations.NewRepo(deps.DB)
			if ratingsRepo != nil {
				sectionFetcher.RecommendationReader = deps.recommendationReader(sectionFetcher.RecommendationRepo, ratingsRepo)
			}
		}
		sections.InstallRecipeDelegate(sectionFetcher)
		sectionHandler = handlers.NewSectionHandler(sectionRepo, sectionFetcher)
		catalogResolver.WithSectionResolver(sectionHandler)
		if deps.TrendingRefresher != nil {
			sectionHandler.TrendingRefresher = deps.TrendingRefresher
		}
		if deps.SeasonalListRefresher != nil {
			sectionHandler.SeasonalLists = deps.SeasonalListRefresher
		}
		sectionHandler.CollectionRepo = sectionFetcher.CollectionRepo
		sectionHandler.FolderRepo = deps.FolderRepo
		if deps.UserStoreProvider != nil {
			sectionHandler.StoreProvider = deps.UserStoreProvider
		}
		sectionHandler.EpisodeRepo = episodeRepo
		sectionHandler.DetailSvc = detailSvc
		if ebookProgressStore != nil {
			sectionHandler.EbookProgress = ebookProgressStore
		}
		if userRepo != nil {
			sectionHandler.UserRepo = userRepo
		}
		if accessGroupStore != nil {
			sectionHandler.AccessGroups = accessGroupStore
		}

		libraryCollectionRepo := catalog.NewLibraryCollectionRepository(deps.DB)
		var collectionSortCleaner *userstore.CollectionSortPreferenceCleaner
		var collectionRowRenamer *userstore.CollectionRowRenamer
		if userRepo != nil && deps.UserStoreProvider != nil {
			collectionSortCleaner = userstore.NewCollectionSortPreferenceCleaner(userRepo, deps.UserStoreProvider)
			collectionRowRenamer = userstore.NewCollectionRowRenamer(userRepo, deps.UserStoreProvider)
		}
		if collectionHandler != nil {
			collectionHandler.LibraryCollections = libraryCollectionRepo
		}
		sectionHandler.SortPreferenceCleaner = collectionSortCleaner
		if libraryCollectionService == nil {
			libraryCollectionService = catalog.NewLibraryCollectionService(
				libraryCollectionRepo,
				itemRepo,
				catalog.NewLibraryItemRepository(deps.DB),
				nil,
			)
		}
		if libraryCollectionService.RatingSources == nil {
			libraryCollectionService.RatingSources = deps.RatingSources
		}
		if libraryCollectionService.TMDBCollections == nil {
			libraryCollectionService.TMDBCollections = &tmdbCollectionAdapter{client: deps.TMDB}
		}
		if libraryCollectionService.TMDBFranchises == nil {
			libraryCollectionService.TMDBFranchises = &tmdbFranchiseAdapter{client: deps.TMDB}
		}
		if libraryCollectionService.TMDBDiscovers == nil {
			libraryCollectionService.TMDBDiscovers = &tmdbDiscoverAdapter{client: deps.TMDB}
		}
		if libraryCollectionService.TMDBLists == nil {
			libraryCollectionService.TMDBLists = &tmdbListAdapter{client: deps.TMDB}
		}
		// Propagate the now-wired TMDB fetchers to the user-side sync service
		// (constructed earlier in main.go before settingsRepo existed, so its
		// fetcher fields started nil).
		if deps.UserCollectionSync != nil {
			if deps.UserCollectionSync.TMDBCollections == nil {
				deps.UserCollectionSync.TMDBCollections = libraryCollectionService.TMDBCollections
			}
			if deps.UserCollectionSync.TMDBLists == nil {
				deps.UserCollectionSync.TMDBLists = libraryCollectionService.TMDBLists
			}
		}

		// Wire the trending snapshot reader into the section fetcher. The
		// trending_discover home section reads its list from the persisted
		// snapshot table; the upstream fetch happens out-of-band in the refresh
		// task, so the read path never calls the provider.
		sectionFetcher.TrendingSnapshots = sections.NewTrendingSnapshotRepository(deps.DB)
		sectionFetcher.SeasonalLists = sections.NewSeasonalListRepository(deps.DB)
		if sectionFetcher.RecommendationRepo != nil {
			sectionFetcher.SeasonalNeighbors = sectionFetcher.RecommendationRepo
		}

		libraryCollectionHandler = handlers.NewLibraryCollectionHandler(
			libraryCollectionRepo,
			libraryCollectionService,
			itemRepo,
			nil,
		)
		libraryCollectionHandler.ArtworkStore = deps.Blobs.Assets
		libraryCollectionHandler.ArtworkReservations = catalog.NewArtworkReservations(deps.DB)
		libraryCollectionHandler.ArtworkResolver = deps.ArtworkResolver
		libraryCollectionHandler.ArtworkSigner = deps.ArtworkSigner
		libraryCollectionHandler.FrontendFS = deps.FrontendFS
		libraryCollectionHandler.Executor = &catalog.QueryExecutor{Pool: deps.DB}
		libraryCollectionHandler.EpisodeRepo = episodeRepo
		libraryCollectionHandler.SectionRepo = sectionRepo
		libraryCollectionHandler.UserCollectionPool = deps.DB
		libraryCollectionHandler.CollectionOwners = collectionOwners
		libraryCollectionHandler.PersonalCollages = personalCollages
		libraryCollectionHandler.PersonalMemberCounts = personalMemberCounts
		libraryCollectionHandler.EventsHub = deps.EventsHub
		collectionRowCards := &handlers.CollectionRowCards{Library: libraryCollectionHandler, Personal: collectionHandler}
		sectionFetcher.CollectionCards = collectionRowCards
		itemCollections = &handlers.ItemCollections{Cards: collectionRowCards, Items: itemRepo}
		if catalogResolver != nil {
			itemCollections.BoxSets = catalogResolver
		}
		if catalogHandler != nil {
			itemCollections.Browser = catalogHandler
		}
		libraryCollectionHandler.SortPreferenceCleaner = collectionSortCleaner
		libraryCollectionHandler.CollectionRowRenamer = collectionRowRenamer
		if deps.FolderRepo != nil {
			libraryCollectionHandler.FolderRepo = deps.FolderRepo
		} else {
			libraryCollectionHandler.FolderRepo = catalog.NewFolderRepository(deps.DB)
		}
		libraryCollectionGroupRepo := catalog.NewLibraryCollectionGroupRepository(deps.DB)
		libraryCollectionHandler.GroupRepo = libraryCollectionGroupRepo
		if deps.DB != nil {
			libraryCollectionHandler.JobRepo = adminjob.NewRepository(deps.DB)
		}
		libraryCollectionGroupHandler = handlers.NewLibraryCollectionGroupHandler(
			libraryCollectionGroupRepo,
			libraryCollectionRepo,
			deps.DB,
		)
		refresher := &catalog.SmartCountRefresher{
			Pool:     deps.DB,
			Executor: &catalog.QueryExecutor{Pool: deps.DB},
		}
		libraryCollectionHandler.SmartCountRefresher = refresher
		appCtx := deps.AppContext
		if appCtx == nil {
			appCtx = context.Background()
		}
		// The audiobook Authors, Narrators and Series tabs read precomputed
		// groups; the periodic refresh catches enrichment and edits.
		groupStats := catalog.NewAudiobookGroupStatsRefresher(deps.DB, 10*time.Minute, time.Minute, time.Minute)
		go groupStats.Run(appCtx)
		// A scan that adds or removes titles publishes scan_complete with the
		// library ID. Observing the publish, rather than subscribing, counts
		// each scan once on the node that ran it, with or without Redis.
		if observed, ok := deps.EventBus.(interface {
			ObservePublishes(cache.PublishObserver)
		}); ok {
			scheduler := catalog.NewSmartCountScheduler(refresher, 10*time.Second)
			observed.ObservePublishes(func(channel string, event cache.Event) {
				if channel != cache.ChannelCatalog || event.Type != cache.EventScanComplete {
					return
				}
				if libraryID, err := strconv.Atoi(event.Payload); err == nil {
					scheduler.LibraryChanged(libraryID)
					groupStats.LibraryChanged(libraryID)
				}
			})
			go scheduler.Run(appCtx)
		}
		go func() {
			select {
			case <-time.After(15 * time.Second):
			case <-appCtx.Done():
				return
			}
			refreshed, errs := refresher.RefreshAll(appCtx)
			slog.Info("smart-count refresh complete", "refreshed", refreshed, "errors", errs)

			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-appCtx.Done():
					return
				case <-ticker.C:
					refreshed, errs := refresher.RefreshAll(appCtx)
					slog.Debug("smart-count refresh complete", "refreshed", refreshed, "errors", errs)
				}
			}
		}()
		if detailSvc != nil {
			libraryCollectionHandler.SetDetailService(detailSvc)
			libraryCollectionHandler.SetupCollage()
		}
	}

	// Build recommendations handler if ratings repo is available.
	var recsHandler *handlers.RecommendationsHandler
	if ratingsRepo != nil {
		var recsRepo *recommendations.Repo
		var recsReader *recommendations.Reader
		if deps.DB != nil {
			recsRepo = recommendations.NewRepo(deps.DB)
			recsReader = deps.recommendationReader(recsRepo, ratingsRepo)
		}
		recsHandler = handlers.NewRecommendationsHandler(deps.Recommender, recsReader, deps.UserStoreProvider, ratingsRepo, recsRepo, deps.Recommender != nil).
			WithUserStoreOutsidePostgres(deps.Config != nil && deps.Config.UserDB.Backend == "sqlite")
		if deps.DB != nil {
			recsFetcher := sections.NewFetcher(deps.DB)
			recsFetcher.StoreProvider = deps.UserStoreProvider
			recsFetcher.AdminDefaults = adminDefaults
			recsFetcher.CollectionOwners = collectionOwners
			if watchlistTitles != nil {
				recsFetcher.WatchlistPromoter = watchlistTitles
			}
			recsFetcher.NextUpRepo = catalog.NewNextUpRepository(deps.DB, deps.UserStoreProvider)
			recsFetcher.AudiobookNextRepo = catalog.NewAudiobookNextRepository(deps.DB)
			recsHandler.Fetcher = recsFetcher
			recsHandler.WatchTonightFetcher = recsFetcher
		}
		if detailSvc != nil {
			recsHandler.DetailSvc = detailSvc
		}
		recsHandler.CalendarRepo = calendarRepo
		recsHandler.EpisodeRepo = episodeRepo
		if ebookProgressStore != nil {
			recsHandler.EbookProgress = ebookProgressStore
		}
		if deps.PersonRepo != nil {
			recsHandler.CastFetcher = deps.PersonRepo
		}
		if deps.RecWorker != nil {
			recsHandler.RecWorker = deps.RecWorker
		}
	}

	// Build download handler.
	var downloadHandler *handlers.DownloadHandler
	var downloadSvc *downloads.Service
	if deps.DB != nil && deps.FileRepo != nil && deps.Config != nil {
		downloadRepo := downloads.NewRepository(deps.DB)
		downloadBandwidth := downloads.NewBandwidthManager(
			deps.Config.Download.ServerBandwidthBPS,
			deps.Config.Download.UserBandwidthBPS,
		)
		downloadBandwidth.SetSharedBudget(deps.DownloadBandwidthRedis, downloads.BandwidthRates(deps.DB))
		downloadLimiter := downloads.NewQuantityLimiter(
			downloadRepo,
			deps.Config.Download.MaxConcurrentPerUser,
			deps.Config.Download.MaxPerPeriod,
			deps.Config.Download.PeriodDuration,
		)
		downloadSvc = downloads.NewService(
			downloadRepo,
			downloadBandwidth,
			downloadLimiter,
			deps.FileRepo,
			itemRepo,
			episodeRepo,
			userRepo,
			itemRepo,
			settingsRepo,
			&deps.Config.Download,
		)
		downloadSvc.SetGroupPolicyProvider(accessGroupStore)
		if deps.PolicySystem != nil {
			downloadSvc.SetActionDecider(deps.PolicySystem.PDP())
		}
		if detailSvc != nil {
			// Offline manifest + artwork/subtitle proxies (Phase 2). subtitleManager
			// may be nil when subtitles are unconfigured; pass a nil interface so the
			// downloaded-subtitle path reports unavailable instead of panicking.
			var subtitleSource downloads.SubtitleSource
			if subtitleManager != nil {
				subtitleSource = subtitleManager
			}
			downloadSvc.SetOfflineDeps(detailSvc, subtitleSource, nil)
			if subtitleRepo != nil {
				downloadSvc.SetExternalTimings(subtitleRepo)
			}
			if deps.Blobs.Assets != nil {
				downloadSvc.SetArtworkStore(deps.Blobs.Assets, deps.ArtworkSigner, deps.ArtworkRepair)
			}
		}
		if streamHandler != nil {
			downloadSvc.SetSubtitleCache(streamHandler.SubtitleCache)
		}
		if deps.MarkerPopulation != nil {
			downloadSvc.SetMarkerPopulation(deps.MarkerPopulation)
		}
		if deps.ArtifactManager != nil {
			// Prepare-to-file pipeline (Phase 3): remux/transcode-to-single-file.
			downloadSvc.SetArtifactManager(deps.ArtifactManager)
		}
		// Series monitoring (auto-download subscriptions). Client-pull only:
		// devices sync on app open / background refresh; there is no server
		// background worker.
		downloadSvc.SetSubscriptions(downloads.NewSubscriptionRepository(deps.DB))
		if deps.UserStoreProvider != nil {
			// delete_watched monitors skip episodes the profile has finished.
			downloadSvc.SetProgressStores(deps.UserStoreProvider)
		}
		if deps.OnDownloadService != nil {
			deps.OnDownloadService(downloadSvc)
		}
		downloadHandler = handlers.NewDownloadHandler(downloadSvc)
		if itemsHandler != nil {
			downloadHandler.FileNamesVisible = itemsHandler.CanViewFilePaths
		}
		if jwtService != nil {
			downloadHandler.SetDirectDownloadLinks(jwtService)
		}
		if deps.NodePlanner != nil {
			downloadHandler.SetProxyDelivery(deps.NodePlanner, func() string {
				cfg := deps.CurrentConfig()
				if cfg == nil {
					return ""
				}
				return cfg.Auth.JWTSecret
			})
			downloadHandler.SetStreamTokens(deps.StreamTokens)
		}
		if profileHandler != nil {
			// Profiles may live outside Postgres (sqlite userdb backend), so
			// deleting one cannot FK-cascade the shared user_devices table;
			// purge the device library (and its downloads) in-app instead.
			profileHandler.DeviceLibraryPurger = downloadRepo
		}
	} else {
		downloadHandler = handlers.NewDownloadHandler(nil)
	}

	var policyHandler *handlers.PolicyHandler
	if deps.PolicySystem != nil && deps.DB != nil {
		policyHandler = handlers.NewPolicyHandler(
			deps.PolicySystem,
			policy.NewPolicyStore(deps.DB),
			policy.NewDecisionRepository(deps.DB),
			func() bool {
				cfg := deps.CurrentConfig()
				return cfg != nil && cfg.Policy.EditorEnabled
			},
		)
	}

	var historyImportHandler *handlers.HistoryImportHandler
	var historyImportSvc *historyimport.Service
	if deps.DB != nil {
		historyRepo := historyimport.NewRepository(deps.DB, deps.SecretCipher)
		historyImportSvc = historyimport.NewService(deps.AppContext, historyRepo, deps.UserStoreProvider)
		// One policy for every media server address a user supplies.
		localNetworkAccess := historyimport.NewLocalNetworkAccess(settingsRepo, historyRepo)
		historyImportSvc.SetLocalNetworkAccess(localNetworkAccess)
		historyIdentity := watchstate.NewStableIdentityResolver(itemRepo, episodeRepo, providerIDRepo)
		historyImportSvc.SetStableIdentityResolver(historyIdentity)
		historyImportSvc.SetRatingsWriter(ratingsRepo)
		// Shows hidden from the source's Continue Watching are dropped through
		// the same tracker as Home dismissals, so interest recomputes.
		historyImportSvc.SetContinueWatchingStores(
			notifications.TrackDroppedSeries(catalog.NewDroppedSeriesRepo(deps.DB), deps.Notifications),
			catalog.NewNextUpRepository(deps.DB, deps.UserStoreProvider),
		)
		if deps.EventsHub != nil {
			historyImportSvc.AddObserver(evt.NewHistoryImportObserver(deps.EventsHub))
		}
		if deps.RecWorker != nil {
			historyImportSvc.SetSignalsChangedNotifier(deps.RecWorker)
		}
		historyImportSvc.StartBackgroundWork(deps.WorkQueues)
		historyImportHandler = handlers.NewHistoryImportHandler(historyImportSvc)
		if deps.UserStoreProvider != nil {
			webhookSyncSvc := webhooksync.NewService(webhooksync.NewRepository(deps.DB, deps.SecretCipher), historyRepo, deps.UserStoreProvider)
			webhookSyncSvc.SetLocalNetworkAccess(localNetworkAccess)
			webhookSyncSvc.SetSettings(settingsRepo)
			webhookSyncSvc.SetStableIdentityResolver(historyIdentity)
			if deps.RecWorker != nil {
				webhookSyncSvc.SetSignalsChangedNotifier(deps.RecWorker)
			}
			webhookSyncHandler = handlers.NewWebhookSyncHandler(webhookSyncSvc, deps.UserStoreProvider)
		}
	}

	// ABS-compat routes are NOT mounted here — they live on a dedicated
	// http.Server (see absCompatSrv in cmd/silo/main.go) so the discovery
	// probes (/ping, /healthcheck, /status, etc.) don't collide with the
	// SPA fallback. Same pattern as the Jellyfin compat listener on 8096.

	// The native v2 API. The subtree is handed to the sealed apiv2 listener
	// with a single wildcard registration the route inventory records as a
	// delegation; every operation behind it is described by
	// contracts/api/v2/openapi.json, not by an inventory row. All v2
	// operations register at build regardless of the wiring here: a gate the
	// wiring lacks makes its operations fail closed, never disappear.
	// The user-scoped plugin settings handler is built here, before the v2
	// dependencies are sealed, so v2 shares the same instance the v1
	// /settings/plugins routes register below. Constructing it inside that
	// route group left v2 with a nil service and every plugin-settings
	// operation answering 503.
	if deps.PluginUserConfig != nil && deps.PluginService != nil {
		userPluginSettingsHandler = handlers.NewPluginHandler(
			plugins.NewRepositoryStore(deps.DB),
			plugins.NewInstallationStore(deps.DB),
			plugins.NewRuntimeConfigStore(deps.DB, deps.SecretCipher),
			deps.PluginService,
			deps.PluginUserConfig,
			deps.PluginHTTPProxy,
			metadata.NewChainRepository(deps.DB),
			deps.PluginImageResolver,
			restartStatus,
		)
	}
	// The OAuth handler is built whenever the database (oauth_sessions
	// storage), the auth service and the JWT service are available. Until
	// server.public_url is set (the stable redirect_uri origin for IdPs), a
	// v2 start sends the browser or app back with provider_unavailable and
	// the frozen v1 init answers 409; SetHostBaseURL follows config changes. It is built before the v2 listener so
	// completeOAuthLogin shares it with the v1 routes.
	var oauthHandler *auth.OAuthHandler
	if authHandler != nil {
		if deps.DB != nil && authService != nil && jwtService != nil {
			stateSecret := auth.DeriveOAuthStateSecret([]byte(deps.Config.Auth.JWTSecret))
			oauthStore := auth.NewPGOAuthStore(deps.DB, stateSecret)
			resolveClient := func(ctx context.Context, installationID int) (auth.OAuthClient, string, string, error) {
				pp := authService.FindOAuthInstallation(installationID)
				if pp == nil {
					return nil, "", "", auth.ErrUnknownAuthInstallation
				}
				c, err := pp.OAuthClient(ctx)
				if err != nil {
					return nil, "", "", err
				}
				return c, pp.CapabilityID(), pp.CallbackMode(), nil
			}
			identity := serveridentity.New(serversettings.NewServerSettingsRepo(deps.DB))
			oauthHandler = auth.NewOAuthHandler(auth.OAuthHandlerDeps{
				Store:           oauthStore,
				CompletionStore: oauthStore,
				LinkTickets:     oauthStore,
				StateSecret:     stateSecret,
				ResolveClient:   resolveClient,
				LoginCompleter:  authService,
				HostBaseURL:     deps.PublicURL,
				StateTTL:        10 * time.Minute,
				ServerID:        identity.ServerID,
				RevokeSession:   authService.Logout,
				Users:           userRepo,
				ProviderLogout:  authService.ProviderLogoutURL,
				KnownOrigins:    deps.overlayOrigins(),
			})
			if deps.OnConfigChange != nil {
				deps.OnConfigChange(func(_, updated *config.Config) {
					oauthHandler.SetHostBaseURL(updated.Server.PublicURL)
				})
			}
		}
	}

	// authService is a concrete pointer, so it has to stay out of the
	// interface parameter when unset — a typed nil would satisfy the
	// handler's nil check and panic on first use.
	var compatSignIn handlers.CompatPasswordSignIn
	if authService != nil {
		compatSignIn = authService
	}
	compatConnectInfoHandler := handlers.NewCompatConnectInfoHandler(
		deps.Config,
		settingsRepo,
		compatSignIn,
	)
	if authHandler != nil {
		authHandler.SetOAuthRoutesAvailable(oauthHandler != nil)
	}
	if deps.Notifications != nil {
		// Tokenized email links are built against the public URL, and
		// notification artwork resolves through the detail service.
		deps.Notifications.SetPublicURL(deps.PublicURL)
		if detailSvc != nil {
			deps.Notifications.SetImageResolver(detailSvc)
		}
	}
	v2deps := v2Dependencies(deps, authMiddleware, viewerAccessMiddleware, actingAdmin, metadataCurationAccess, metadataCurationLibraries, markerEditAccess, settingsRepo)
	if settingValuesHandler != nil {
		v2deps.TVLiveBufferDefault = settingValuesHandler.TVLiveBufferDefault
	}
	v2deps.CompatConnectInfo = compatConnectInfoHandler
	// Server identity is public discovery data, so it reads through the raw
	// settings repo: a SECRET_KEY rotation must not change who the server is.
	if deps.DB != nil {
		v2deps.ServerIdentity = serveridentity.New(serversettings.NewServerSettingsRepo(deps.DB))
	}
	v2deps.ServerConnections = apiv2.ServerConnections{
		PublicURL: func() string {
			if cfg := deps.CurrentConfig(); cfg != nil {
				return cfg.Server.PublicURL
			}
			return ""
		},
		LocalURL: func() string {
			if cfg := deps.CurrentConfig(); cfg != nil {
				return cfg.Server.LocalURL
			}
			return ""
		},
		LocalTLSPin: deps.LocalTLSPin,
	}
	if deps.NetworkAccess != nil {
		v2deps.ServerConnections.Providers = deps.NetworkAccess.Status
	}
	if deps.OpsLogRepo != nil {
		v2deps.AdminOperationalLogs = deps.OpsLogRepo
	}
	if deps.ActivityLogRepo != nil {
		v2deps.AdminAuditLogs = deps.ActivityLogRepo
	}
	if libraryHandler != nil {
		v2deps.ScanControls = libraryHandler
	}
	if deps.OpsLogRepo != nil && deps.ActivityLogRepo != nil && deps.LogStreamHub != nil && sessionRepo != nil && userRepo != nil {
		v2deps.AdminLogsSocket = handlers.NewAdminLogsSocketV2(handlers.NewAdminLogsHandler(deps.OpsLogRepo, deps.ActivityLogRepo, deps.LogStreamHub), evt.NewSocketTicketStore(deps.RedisClient, evt.SocketAudienceAdminLogs), sessionRepo, userRepo, viewerResolver, actingAdmin)
	}
	if autoscanHandler != nil {
		v2deps.AutoscanDelivery = autoscanHandler
		v2deps.AdminAutoscanSources = autoscanHandler
		v2deps.AdminAutoscanConnections = autoscanHandler
		v2deps.AdminAutoscanConnectionTests = autoscanHandler
		v2deps.AdminAutoscanConnectionCreation = autoscanHandler
		v2deps.AdminAutoscanConnectionUpdate = autoscanHandler
		v2deps.AdminAutoscanConnectionDeletes = autoscanHandler
		v2deps.AdminAutoscanSourceDeletes = autoscanHandler
		v2deps.AdminAutoscanSourceWrites = autoscanHandler
		v2deps.AdminSourceWebhookLifecycle = autoscanHandler
		v2deps.AdminAutoscanScans = autoscanHandler
		v2deps.AdminAutoscanEvents = autoscanHandler
		v2deps.AdminAutoscanSettingsUpdates = autoscanHandler
		v2deps.AdminAutoscanAvailableSources = autoscanHandler
		v2deps.AdminAutoscanRewrites = autoscanHandler
		v2deps.AdminAutoscanInspection = autoscanHandler
	}
	if downloadSvc != nil {
		v2deps.Downloads = downloadSvc
		v2deps.DownloadProxyDelivery = downloadHandler.ProxyDeliveryAvailable
		v2deps.DownloadDelivery = downloadHandler
		v2deps.DownloadManifests = downloadSvc
		v2deps.DownloadSubscriptions = downloadSvc
		v2deps.DownloadSubscriptionMutations = downloadSvc
		v2deps.DownloadSubscriptionSync = downloadSvc
		v2deps.DownloadCreation = downloadSvc
		v2deps.AdminAccountDownloads = downloadSvc
		v2deps.AdminDownloadDevices = downloadSvc
		v2deps.DownloadPrepareAgain = downloadSvc
	}
	if ebookReaderHandler != nil {
		v2deps.EbookProgress = ebookReaderHandler
		v2deps.EbookConfig = ebookReaderHandler
		v2deps.EbookFiles = ebookReaderHandler
		v2deps.EbookAnnotations = ebookReaderHandler
	}
	if diagnosticsHandler != nil {
		v2deps.DiagnosticsIngress = diagnosticsHandler
		v2deps.DiagnosticsChunks = diagnosticsHandler
	}
	if passwordResetService != nil {
		passwordResetHandler := handlers.NewPasswordResetHandler(passwordResetService, userRepo)
		if accessGroupStore != nil {
			passwordResetHandler.SetAccessGroupProvider(accessGroupStore)
		}
		v2deps.PasswordResets = passwordResetHandler
	}
	var invitationHandler *handlers.InvitationHandler
	if invitationService != nil {
		invitationHandler = handlers.NewInvitationHandler(invitationService)
		if accessGroupStore != nil {
			invitationHandler.SetAccessGroupProvider(accessGroupStore)
		}
		v2deps.Invitations = invitationHandler
	}
	if deps.DB != nil && deps.Config != nil && viewerResolver != nil {
		v2deps.ThemeSongs = &handlers.ThemeSongsHandler{
			Service: themesongs.NewService(themesongs.NewRepository(deps.DB), deps.Config.Auth.JWTSecret), Sessions: sessionRepo, Users: userRepo, Resolver: viewerResolver,
			Router:     deps.themeRouter(playbackHandler),
			FFmpegPath: func() string { return deps.CurrentConfig().Playback.FFmpegPath },
		}
	}
	v2deps.ObserveThemeAudio = func(method string, handler http.Handler) http.Handler {
		return observeNative(deps.StreamTelemetry, method, "/api/v2/catalog/items/{id}/themes/{theme_id}/audio", handler.ServeHTTP)
	}
	v2deps.ObserveDownloadDelivery = func(method, pattern string, handler http.Handler) http.Handler {
		return observeNative(deps.StreamTelemetry, method, pattern, handler.ServeHTTP)
	}
	v2deps.ObserveBandwidthProbe = func(handler http.Handler) http.Handler {
		return observeNative(deps.StreamTelemetry, http.MethodGet, "/api/v2/playback/bandwidth-probe", handler.ServeHTTP)
	}
	v2deps.ObserveTVLiveSegment = deps.StreamTelemetry.Observe(nativeMediaRoute(http.MethodGet, liveSegmentPattern))
	v2deps.ObserveTVLiveStream = deps.StreamTelemetry.Observe(nativeMediaRoute(http.MethodGet, liveStreamPattern))

	if deps.BrandingService != nil {
		v2deps.Branding = deps.BrandingService
	}
	if deps.OverlayImages != nil {
		v2deps.OverlayImages = deps.OverlayImages
	}
	if deps.CustomOverlays != nil {
		v2deps.CustomOverlays = deps.CustomOverlays
	}

	if inviteCodeRepo != nil {
		v2deps.AdminInviteCodes = inviteCodeRepo
	}

	if apiKeyRepo != nil {
		adminAPIKeys := handlers.NewAPIKeyHandler(apiKeyRepo)
		if userRepo != nil {
			adminAPIKeys.Owners = userRepo
		}
		v2deps.AdminAPIKeys = adminAPIKeys
		v2deps.PersonalAPIKeys = newPersonalAPIKeyHandler(apiKeyRepo, deps.UserStoreProvider, deps.Config)
	}
	if deps.DB != nil && authHandler != nil && authService != nil {
		// Enrollment is a process opt-in. Keep the service wired for existing
		// devices, recovery and revocation even when new setup is closed.
		enrollment := auth.ExistingAppKeysOnly
		if deps.Config != nil && deps.Config.SyncEnabled {
			enrollment = auth.AllowAppKeyEnrollment
		}
		appKeySignIn := auth.NewAppKeySignIn(deps.DB, authService, enrollment)
		if invitationService != nil {
			appKeySignIn.SetJoinClaimer(invitationService)
		}
		// Revoking a device key ends the sessions it opened; their
		// direct-connection entries go with them, as on sign-out.
		if deps.DirectRevoker != nil {
			appKeySignIn.SetSessionWithdrawer(deps.DirectRevoker)
		}
		authHandler.SetAppKeySignIn(appKeySignIn)
		authHandler.SetHouseholdStores(deps.UserStoreProvider, profilesOutsidePostgres(deps.Config))
		v2deps.AppKeys = authHandler
		v2deps.AdminAppKeys = authHandler
		if userRepo != nil && settingsRepo != nil {
			signInLinks := signinlinks.NewService(appKeySignIn, userRepo, mail.NewSMTPSender(settingsRepo), settingsRepo, deps.EmailBrand)
			signInLinks.OnSessionsRevoked(deps.OnUserSessionsRevoked)
			v2deps.SignInLinks = handlers.NewSignInLinkHandler(signInLinks)
		}
	}
	if markersHandler != nil {
		v2deps.Markers = markersHandler
		v2deps.AdminMarkerHistory = markersHandler
		v2deps.AdminMarkerContributions = markersHandler
	}
	if adminMarkerProvidersHandler != nil {
		v2deps.AdminMarkerProviders = adminMarkerProvidersHandler
	}

	// The pilot operations call the v1 handlers' extracted business logic;
	// a typed nil must not become a non-nil interface, so each is set only
	// when the v1 handler exists.
	if authHandler != nil {
		v2deps.Accounts = authHandler
		v2deps.Devices = authHandler
		v2deps.Sessions = authHandler
		v2deps.PluginLaunch = authHandler
	}
	v2deps.SubtitleFonts = subtitlefont.NewCJK(subtitlefont.DefaultCJKPath)
	if oauthHandler != nil {
		v2deps.OAuth = oauthHandler
	}
	if adminSubtitleHandler != nil {
		v2deps.AdminSubtitleInspection = adminSubtitleHandler
		v2deps.AdminSubtitleProviderConfiguration = adminSubtitleHandler
		v2deps.AdminSubtitleList = adminSubtitleHandler
		v2deps.AdminSubtitleMetadata = adminSubtitleHandler
		v2deps.AdminSubtitleBytes = adminSubtitleHandler
		v2deps.AdminSubtitleDelete = adminSubtitleHandler
	}
	if playbackHandler != nil {
		v2deps.Playback = playbackHandler
		v2deps.PlaybackRemote = remotePlayback
		if sessionRepo != nil && userRepo != nil {
			v2deps.PlaybackControlSocket = handlers.NewPlaybackControlSocketV2(playbackHandler, deps.RedisClient, sessionRepo, userRepo, viewerResolver, actingAdmin)
		}
		// Raw v2 delivery shares the byte-protocol handlers; fonts use the typed
		// service. Both retain token-carried reconstruction and deny markers.
		v2deps.PlaybackMedia = &apiv2.PlaybackMediaHandlers{
			Manifest: methodHandlers(
				observeNative(deps.StreamTelemetry, http.MethodGet, "/api/v2/playback/transcode/{session_id}/master.m3u8", handlers.RefuseRelayRedirects(playbackHandler.HandleGetTranscodeManifest)),
				observeNative(deps.StreamTelemetry, http.MethodHead, "/api/v2/playback/transcode/{session_id}/master.m3u8", handlers.RefuseRelayRedirects(playbackHandler.HandleGetTranscodeManifest)),
			),
			Segment: observeNative(deps.StreamTelemetry, http.MethodGet, "/api/v2/playback/transcode/{session_id}/segment/{name}", handlers.RefuseRelayRedirects(playbackHandler.HandleGetTranscodeSegment)),
			ReferenceManifest: methodHandlers(
				observeNative(deps.StreamTelemetry, http.MethodGet, "/api/v2/playback/transcode/{session_id}/st/{st}/master.m3u8", handlers.RefuseRelayRedirects(playbackHandler.HandleGetTranscodeManifest)),
				observeNative(deps.StreamTelemetry, http.MethodHead, "/api/v2/playback/transcode/{session_id}/st/{st}/master.m3u8", handlers.RefuseRelayRedirects(playbackHandler.HandleGetTranscodeManifest)),
			),
			ReferenceSegment: observeNative(deps.StreamTelemetry, http.MethodGet, "/api/v2/playback/transcode/{session_id}/st/{st}/segment/{name}", handlers.RefuseRelayRedirects(playbackHandler.HandleGetTranscodeSegment)),
		}
		if streamHandler != nil {
			v2deps.PlaybackMedia.Original = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				observeNative(deps.StreamTelemetry, r.Method, "/api/v2/stream/{session_id}", streamHandler.HandleStream)(w, r.WithContext(handlers.WithNativeAPIV2(r.Context())))
			})
			v2deps.PlaybackMedia.Subtitle = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				observeNative(deps.StreamTelemetry, r.Method, "/api/v2/stream/{session_id}/subtitles/{track}", streamHandler.HandleSubtitle)(w, r)
			})
			v2deps.PlaybackMedia.SubtitleFonts = streamHandler
		}
	}
	if progressHandler != nil {
		v2deps.Progress = progressHandler
	}
	if deps.DB != nil && deps.UserStoreProvider != nil {
		snapshotResolver, _ := viewerResolver.(*policy.ViewerResolver)
		bootstrap := progresssync.NewService(deps.DB, deps.UserStoreProvider, settingsRepo, snapshotResolver)
		v2deps.ProgressBootstrap = bootstrap
		if deps.AppContext != nil {
			go bootstrap.RunCleanup(deps.AppContext, deps.WorkQueues, func(error) { slog.Warn("progress bootstrap cleanup unavailable", "component", "progresssync") })
		}
	}

	if personalDataHandler != nil {
		v2deps.History = personalDataHandler
		v2deps.Wrapped = &handlers.WrappedService{
			Pool: deps.DB, Stores: deps.UserStoreProvider, Details: detailSvc,
		}
	}
	if itemsHandler != nil {
		v2deps.Watch = itemsHandler
		if deps.TrickplayReader != nil {
			v2deps.Trickplay = deps.TrickplayReader
		}
	}
	if deps.TrickplayAdmin != nil {
		v2deps.AdminTrickplay = deps.TrickplayAdmin
	}
	if profileHandler != nil {
		v2deps.Profiles = profileHandler
		v2deps.ProfileSet = profileHandler
		v2deps.ProfileSetEdits = profileHandler
		profileHandler.JellyfinCompatEnabled = deps.Config != nil && deps.Config.JellyfinCompat.Enabled && deps.Config.JellyfinCompat.Listen != ""
	}
	if deps.FolderRepo != nil {
		v2deps.Libraries = deps.FolderRepo
	} else if deps.DB != nil {
		v2deps.Libraries = catalog.NewFolderRepository(deps.DB)
	}
	if adminHandler != nil {
		v2deps.AdminUsers = adminHandler
		v2deps.AdminPlaybackHistory = adminHandler
		v2deps.AdminAccounts = adminHandler
		v2deps.AdminLoginSessions = adminHandler
		v2deps.AdminDevices = adminHandler
		if adminHandler.AdminDevicesAvailable() {
			v2deps.AdminAccountDevices = adminHandler
		}
		if deps.DB != nil {
			v2deps.AdminWatchSummary = adminHandler
		}
		v2deps.AdminPlaybackSessions = adminHandler
		// Proxy and transcode processes build no view cache, and one built over
		// a disabled registry never has a view; neither is wired, so the
		// interface never holds a typed nil and a wired one means telemetry
		// is enabled.
		if deps.StreamTelemetry.Enabled() && deps.StreamTelemetryViewCache != nil {
			v2deps.AdminSessionEgress = deps.StreamTelemetryViewCache
			if deps.DB != nil {
				v2deps.AdminMediaTransfers = transferlog.NewStore(deps.DB)
			}
		}
		if playbackHandler != nil && deps.DB != nil {
			playbackHandler.LifecycleViews = adminHandler
			v2deps.PlaybackLifecycleEvents = deps.EventsHub != nil
		}
		if deps.DB != nil && deps.ArtifactManager != nil {
			v2deps.AdminDownloadPreparations = downloads.NewPreparationReader(deps.DB, profileNamesByUser(deps.UserStoreProvider))
			v2deps.AdminDownloadPreparationControls = deps.ArtifactManager
			v2deps.AdminDownloadStorage = deps.ArtifactManager
		}
		if adminPlaybackControlHandler != nil {
			v2deps.AdminPlaybackCommands = adminPlaybackControlHandler
			v2deps.AdminPlaybackTerminate = adminPlaybackControlHandler
		}
		if deps.NodeRepo != nil {
			v2deps.AdminNodeSessions = &handlers.AdminNodeSessionsService{Redis: deps.RedisClient, Nodes: deps.NodeRepo}
		}
		v2deps.AdminSettingRead = adminHandler
		if deps.DB != nil {
			v2deps.ProfileMetadataLanguages = func(ctx context.Context) ([]string, error) {
				return pgstore.ListMetadataLanguages(ctx, deps.DB)
			}
		}

		v2deps.AdminJellyfinCompatStatus = adminHandler
		v2deps.AdminJellyfinCompatSettings = adminHandler
		v2deps.AdminJellyfinCompatWeb = adminHandler
		v2deps.AdminSettingsInspection = adminHandler
		v2deps.AdminSettingsWrite = adminHandler
		v2deps.AdminSignInRisk = adminHandler
		v2deps.AdminSettingsChecks = adminHandler
		v2deps.AdminAIProviders = adminHandler
		adminHandler.ChatGPT = chatGPT
	}
	if chatGPT != nil {
		v2deps.ChatGPT = chatGPT
	}
	if watchTogetherHandler != nil {
		v2deps.WatchTogetherSuggestions = watchTogetherHandler
		v2deps.WatchTogetherSuggestionDelete = watchTogetherHandler
		v2deps.WatchTogetherSuggestionCreate = watchTogetherHandler
		v2deps.WatchTogetherSuggestionPromote = watchTogetherHandler
		v2deps.WatchTogetherClose = watchTogetherHandler
		v2deps.WatchTogetherRoomRead = watchTogetherHandler
		v2deps.WatchTogetherPolicy = watchTogetherHandler
		v2deps.WatchTogetherJoin = watchTogetherHandler
		v2deps.WatchTogetherSelection = watchTogetherHandler
		v2deps.WatchTogetherSourceFallback = watchTogetherHandler
		v2deps.WatchTogetherStage = watchTogetherHandler
		v2deps.WatchTogetherStart = watchTogetherHandler
		v2deps.WatchTogetherStop = watchTogetherHandler
		v2deps.WatchTogetherSelectionMode = watchTogetherHandler
		if watchTogetherHandler.MemberState != nil && watchTogetherHandler.MemberStateCatalog != nil {
			v2deps.WatchTogetherMemberState = watchTogetherHandler
		}
		if watchTogetherHandler.MemberState != nil && watchTogetherHandler.Details != nil {
			v2deps.WatchTogetherPicker = watchTogetherHandler
		}
		v2deps.WatchTogetherCapability = watchTogetherHandler
		v2deps.WatchTogetherCreate = watchTogetherHandler
		v2deps.PartyGuestAuth = apimw.NewPartyGuestAuth(watchTogetherHandler.Service)
		v2deps.WatchPartyGuestPlayback = partyGuestPlayback
		if deps.RedisClient != nil && detailSvc != nil && deps.BrandingService != nil {
			guests := &handlers.WatchPartyGuestHandler{
				Room: watchTogetherHandler, Playback: partyGuestPlayback, Tickets: watchtogether.NewGuestSocketCredentialStore(deps.RedisClient),
				Details: detailSvc, Scopes: viewerResolver, ServerName: deps.BrandingService.ServerName,
			}
			v2deps.WatchTogetherGuests, v2deps.WatchPartyGuest = guests, guests
		}
		if deps.RedisClient != nil && sessionRepo != nil && userRepo != nil {
			v2deps.WatchTogetherSocket = handlers.NewWatchTogetherSocketV2(watchTogetherHandler, watchtogether.NewRoomSocketCredentialStore(deps.RedisClient), sessionRepo, userRepo, viewerResolver, actingAdmin)
			playbackHandler.WatchTogetherAvailable = true
		}
	}
	// Viewer pages, tunes and subscribed sockets share one lineup cache.
	// Tunes and sockets verify it against the writer pool on every read.
	var tvProjector *tv.Projector
	if deps.DB != nil {
		tvProjector = tv.NewProjector(tv.NewRepository(deps.DB))
	}
	if deps.EventsHub != nil {
		events := handlers.NewEventsHandler(deps.EventsHub, adminJobsHandler, deps.TaskManager, deps.ScanRegistry, deps.LibraryScanQueue, historyImportSvc)
		events.SetNotificationsSystem(deps.Notifications)
		if tvProjector != nil {
			events.SetTVLineups(tvProjector)
		}
		v2deps.EventsCapability = events
		if sessionRepo != nil && userRepo != nil {
			var socketKeys handlers.SocketAPIKeys
			if apiKeyRepo != nil {
				socketKeys = apiKeyRepo
			}
			v2deps.EventsSocket = handlers.NewEventsSocketV2(events, evt.NewSocketTicketStore(deps.RedisClient, evt.SocketAudienceEvents), sessionRepo, userRepo, viewerResolver, actingAdmin, socketKeys)
		}
	}
	if issueSvc != nil {
		v2deps.Issues = issueSvc
	}
	if deps.IssueTrackers != nil {
		v2deps.IssueTrackers = deps.IssueTrackers
	}
	if deps.Notifications != nil {
		inbox := handlers.NewNotificationsHandler(deps.Notifications, deps.EventsHub)
		inbox.SetApplePushDisplayTokenIssuer(jwtService)
		v2deps.NotificationInbox = inbox
		v2deps.NotificationDestinations = inbox
		if deps.Notifications.PluginDestinations != nil {
			v2deps.NotificationPluginDestinations = deps.Notifications.PluginDestinations
		}
		v2deps.NotificationDestinationTests = inbox
		v2deps.NotificationDestinationCreate = inbox
		v2deps.OrderedAndroidPush = inbox
		v2deps.AndroidPushRetirement = deps.Notifications.PushDevices
		v2deps.AndroidPushReset = deps.Notifications.PushDevices
		v2deps.OrderedApplePush = handlers.NewOrderedApplePushV2(deps.Notifications.PushDevices, jwtService, sessionRepo, userRepo, viewerResolver, actingAdmin)
		v2deps.ApplePushRetirement = deps.Notifications.PushDevices
		v2deps.ApplePushReset = deps.Notifications.PushDevices
		v2deps.AdminNotificationPush = deps.Notifications
		v2deps.AdminNotificationDiscord = deps.Notifications
		v2deps.NotificationChannels = deps.Notifications
		v2deps.NotificationDiscordManagement = newDiscordNotificationsHandler(deps)
		v2deps.NotificationEmailVerification = deps.Notifications.EmailVerification
		v2deps.NotificationEmailLinks = handlers.NewEmailLinkHandler(deps.Notifications)
		linkHandler := handlers.NewDiscordLinkHandler(deps.Notifications, deps.Notifications.Settings, deps.PublicURL)
		v2deps.NotificationDiscordLinks = linkHandler
		if deps.OnConfigChange != nil {
			deps.OnConfigChange(func(_, updated *config.Config) { linkHandler.SetPublicURL(updated.Server.PublicURL) })
		}
		v2deps.NotificationRelay = handlers.NewAdminApplePushHandler(deps.Notifications, settingsRepo)
	}
	v2deps.AdminAccessGroups = accessGroupHandler
	if deps.ActivityLogRepo != nil {
		v2deps.AdminAccountActivity = deps.ActivityLogRepo
	}
	if settingValuesHandler != nil {
		v2deps.SettingsContract = settingValuesHandler
		v2deps.SettingValues = settingValuesHandler
		v2deps.AdminAccountSettings = settingValuesHandler
	}
	if settingsHandler != nil {
		v2deps.Settings = settingsHandler
	}
	if userPluginSettingsHandler != nil {
		v2deps.PluginSettings = userPluginSettingsHandler
	}
	if deviceHandler != nil {
		v2deps.DeviceSettings = deviceHandler
	}
	if audioPrefHandler != nil {
		v2deps.AudioPreferences = audioPrefHandler
	}
	if libraryPlaybackPrefHandler != nil {
		v2deps.LibraryPlaybackPreferences = libraryPlaybackPrefHandler
	}
	if subtitlePrefHandler != nil {
		v2deps.SubtitlePreferences = subtitlePrefHandler
	}
	v2deps.LibraryMonitoring = deps.LibraryMonitoring
	if libraryHandler != nil {
		v2deps.LibraryAdmin = libraryHandler
		v2deps.UserLibraries = libraryHandler
		if deps.DB != nil {
			v2deps.LibraryJobs = adminjob.NewRepository(deps.DB)
		}
	}
	if adminJobsHandler != nil {
		v2deps.AdminTaskJobs = adminJobsHandler
		// Both sides share one signer so they cannot disagree.
		if signer := newAdminJobArtifactSigner(&deps); signer != nil {
			adminJobsHandler.ArtifactSigner = signer
			v2deps.AdminJobArtifacts = adminJobsHandler
			v2deps.AdminJobArtifactSigner = signer
		}
	}
	if deps.StorageTransition != nil {
		v2deps.AdminStorageTransition = deps.StorageTransition
	}
	if deps.ProfileTransfer != nil {
		deps.ProfileTransfer.SetItemsChanged(importedChanges(deps.Notifications, deps.RecWorker))
		v2deps.ProfileTransfer = deps.ProfileTransfer
	}
	if deps.Backups != nil {
		v2deps.AdminBackups = deps.Backups
		// Presigning destinations hand out storage URLs; the signer covers the
		// ones that cannot, and expires links on the same schedule.
		if deps.Config != nil {
			v2deps.AdminBackupSigner = artworkurl.NewBackupObjectSigner(deps.CurrentConfig().Auth.JWTSecret, adminJobArtifactURLTTL)
		}
	}
	if catalogSeedHandler != nil {
		v2deps.AdminCatalogSources = catalogSeedHandler
		v2deps.AdminCatalogTransfer = catalogSeedHandler
	}
	v2deps.AdminHardwareAcceleration = handlers.NewSystemHandler(deps.TranscodePool, deps.NodeKeys, func() (string, string, string) {
		cfg := deps.CurrentConfig()
		if cfg == nil {
			return "", "", ""
		}
		return cfg.Playback.FFmpegPath, cfg.Playback.HWAccel, cfg.Playback.HWDevice
	})
	v2deps.AdminTelemetryParity = &handlers.StreamTelemetryParityHandler{Registry: deps.StreamTelemetry, ViewCache: deps.StreamTelemetryViewCache, Pool: deps.DB, Redis: deps.RedisClient}
	v2deps.AdminFilesystem = handlers.NewFilesystemHandler()
	if deps.APIUsage != nil {
		v2deps.AdminAPIClients = deps.APIUsage
	}
	if adminHandler != nil {
		v2deps.AdminDashboardInsights = adminHandler
		v2deps.AdminInsights = adminHandler
		v2deps.AdminDashboardStats = adminHandler
		v2deps.AdminDashboardLayout = adminHandler
		v2deps.AdminDashboardLayoutResets = adminHandler
		v2deps.AdminDashboardLayoutSaves = adminHandler
		v2deps.AdminServerStatus = adminHandler
	}
	v2deps.AdminServerRestart = serverControlHandler
	var nodeHandler *handlers.NodeHandler
	if deps.NodeRepo != nil {
		nodeHandler = handlers.NewNodeHandler(deps.NodeRepo, deps.ProxyPool, deps.TranscodePool, deps.NodeRepo, deps.EventBus, deps.RedisClient, deps.NodeKeys)
		// A re-probe stores the node's new inventory through the sweep's own
		// refresh, so the drift and persist rules have one implementation.
		// Without a health checker the node still re-probes and the row
		// catches up on a later sweep.
		if deps.NodeHealthChecker != nil {
			nodeHandler.SetCapabilityRefresher(deps.NodeHealthChecker)
		}
		// An acceleration override change makes this server's cached view of
		// the node wrong the moment it lands; the same invalidation the health
		// sweep uses drops it.
		nodeHandler.SetCapabilityInvalidator(deps.invalidateNodeCapabilities(playbackHandler))
		// A node with no override of its own runs the cluster's acceleration
		// policy, and how many devices that names is what decides how long
		// its re-probe may take.
		nodeHandler.SetClusterPlaybackPolicy(playbackHandler.PlaybackConfig)
		v2deps.AdminNodesRead = nodeHandler
		v2deps.AdminNodeCommands = nodeHandler
		v2deps.AdminNodeDrain = nodeHandler
		v2deps.AdminNodeReload = nodeHandler
		if deps.DB != nil {
			nodeHandler.SetConfigurationStore(nodepool.NewAdminConfigurationStore(deps.DB))
			v2deps.AdminNodeConfiguration = nodeHandler
		}
		nodeHandler.SetNodeKeyRegistry(deps.NodeKeyRegistry)
		if deps.SecretCipher != nil {
			nodeRepo, cipher := deps.NodeRepo, deps.SecretCipher
			nodeHandler.SetNodeKeyIssuance(func(ctx context.Context, id int) (string, error) {
				return nodeRepo.IssueNodeKey(ctx, cipher, id)
			})
			v2deps.AdminNodeKeys = nodeHandler
		}
	}
	// Pairing a Mac issues node keys (the data cipher), checks the address the
	// Mac reports with its key (the key registry), and reads its capabilities
	// through the health checker's refresh.
	var nodePairings *nodepairing.Service
	if nodeHandler != nil && deps.DB != nil && deps.SecretCipher != nil && deps.NodeKeyRegistry != nil && deps.NodeHealthChecker != nil {
		nodePairings = nodepairing.New(nodepairing.Options{
			Store:        nodepool.NewPairingStore(deps.DB, deps.SecretCipher),
			Checker:      nodepool.NewAddressChecker(),
			Keys:         deps.NodeKeyRegistry,
			Capabilities: deps.NodeHealthChecker,
			Nodes:        deps.NodeRepo,
			Changed:      nodeHandler.NodePaired,
			AppContext:   deps.AppContext,
		})
		v2deps.NodePairings = nodePairings
		if deps.AppContext != nil {
			nodePairings.StartSweep(deps.AppContext, deps.WorkQueues)
		}
	}
	var rateLimitHandler *handlers.RateLimitHandler
	if settingsRepo != nil {
		rateLimitHandler = handlers.NewRateLimitHandler(settingsRepo, deps.RateLimitMW, deps.EventBus, restartStatus, deps.RedisBootstrapAvailable)
		v2deps.AdminRateLimits = rateLimitHandler
		v2deps.AdminRateLimitsWrite = rateLimitHandler
		if tvSettings, ok := settingsRepo.(handlers.TVSettingsStore); ok {
			tvSettingsHandler := handlers.NewTVSettingsHandler(tvSettings)
			var liveEvents *tv.Events
			var tvViewerHandler *handlers.TVViewerHandler
			if tvProjector != nil {
				tvSettingsHandler.SetProjector(tvProjector)
				// A typed nil handler must not become a non-nil source.
				var tvTimezones handlers.TVTimezoneSource
				if settingValuesHandler != nil {
					tvTimezones = settingValuesHandler
				}
				// Every TV change is published as a cue through the realtime
				// hub, which relays it to the other servers' connections.
				tvSettingsReader := tv.NewSettingsReader(tvSettings)
				var tvEvents *tv.Events
				if deps.EventsHub != nil {
					tvEvents = tv.NewEvents(deps.EventsHub, tvSettingsReader)
					// The pages of a viewer's lineup are served from a short
					// cache, dropped by every cue: those this server
					// publishes at once, and those of every server through
					// the hub. A router with no application context to end
					// the watch keeps the cache off.
					if deps.AppContext != nil && deps.AppContext.Done() != nil {
						tvEvents.OnPublish(tvProjector.Drop)
						tvEvents.OnSourceUpdated(tvProjector.AdminChannels().Drop)
						tv.WatchLineupCues(deps.AppContext, deps.EventsHub, tvProjector)
						// The cache's budget is tv.lineup_cache_mib, which
						// each server reads every 30 seconds.
						tv.WatchLineupCacheBudget(deps.AppContext, tvSettingsReader, tvProjector, 30*time.Second)
					}
				}
				liveEvents = tvEvents
				tvViewerHandler = handlers.NewTVViewerHandler(tvProjector, tvTimezones)
				tvViewerHandler.SetEvents(tvEvents)
				tvViewerHandler.SetGroupsShown(func(ctx context.Context) (bool, error) {
					settings, err := tvSettingsReader.Settings(ctx)
					return settings.ShowSourceGroups, err
				})
				tvViewerHandler.SetCatalog(detailSvc, episodeRepo)
				tvViewerHandler.SetArtwork(deps.ArtworkResolver)
				if profileHandler != nil {
					profileHandler.SetTVEvents(tvEvents)
				}
				v2deps.TVViewer = tvViewerHandler
				// The On Now rows on Home: their channels as the profile's TV
				// sees them, their places among its Home sections.
				tvHomeRows := &handlers.TVHomeRowsHandler{Store: tv.NewRepository(deps.DB),
					Sources: handlers.TVOnNowSources{Settings: tvSettingsHandler, Projector: tvProjector}}
				if sectionHandler != nil {
					tvHomeRows.Sections = sectionHandler
				}
				if viewerResolver != nil {
					tvHomeRows.Scopes = viewerResolver
				}
				v2deps.TVHomeRows = tvHomeRows
				tv.SetHomeRowsAccess(tvHomeRows.HomeRowsAccess)
				tvMaterializer := tv.NewMaterializer(tv.NewRepository(deps.DB),
					tv.NewCatalogCandidates(catalog.NewBrowseRepository(deps.DB), deps.DB), slog.Default())
				// One starter for every reason a background build is asked
				// for, so the requests fold into one run.
				tvStarter := tvScheduleStarter(deps.AppContext, deps.TaskManager, tvMaterializer, tvSettingsReader, tvEvents)
				tvAdminHandler := handlers.NewTVAdminHandler(deps.DB, tvMaterializer)
				tvAdminHandler.SetEvents(tvEvents)
				tvAdminHandler.SetAdminChannels(tvProjector.AdminChannels())
				tvAdminHandler.SetArtwork(deps.Blobs.Assets, deps.ArtworkResolver)
				tvAdminHandler.SetScheduleStarter(tvStarter.Start)
				v2deps.AdminTV = tvAdminHandler
				// Live TV access: allowances, the explanation (which resolves
				// a profile's scope as its own request would), the counts
				// the settings warn with, and the account and group writes
				// that change who holds which allowances.
				v2deps.AdminTVAccess = tvAdminHandler
				if viewerResolver != nil {
					tvAdminHandler.SetAccessExplainer(tvProjector, func(ctx context.Context, userID int, profileID string) (access.Scope, error) {
						return viewerResolver.Resolve(ctx, access.ResolveInput{UserID: userID, ProfileID: profileID, SkipPINVerification: true})
					})
				}
				tvSettingsHandler.SetAccessRepository(tv.NewRepository(deps.DB))
				if adminHandler != nil {
					adminHandler.TVAccess = tvAdminHandler
				}
				if accessGroupHandler != nil {
					accessGroupHandler.TVAccess = tvAdminHandler
				}
				tvSettingsHandler.SetEvents(tvEvents)
				tvSettingsHandler.SetScheduleStarter(tvStarter.Start)
				tvAppCtx := deps.AppContext
				if tvAppCtx == nil {
					tvAppCtx = context.Background()
				}
				// A channel that plays a synced collection follows its syncs.
				go tv.WatchCollectionSyncs(tvAppCtx, tvMaterializer, tvSettingsReader, tvEvents, tv.CollectionSyncPoll)
				// A scan that changed a library publishes scan_complete with
				// its id. Observing the publish acts on each scan once, on the
				// node that ran it, with or without Redis.
				if observed, ok := deps.EventBus.(interface {
					ObservePublishes(cache.PublishObserver)
				}); ok {
					tvRefresher := tv.NewScheduleRefresher(tvMaterializer, tvSettingsReader, tvEvents, tv.ScheduleRefreshDelay)
					observed.ObservePublishes(func(channel string, event cache.Event) {
						if channel != cache.ChannelCatalog || event.Type != cache.EventScanComplete {
							return
						}
						if libraryID, err := strconv.Atoi(event.Payload); err == nil {
							tvRefresher.LibraryChanged(libraryID)
						}
					})
					go tvRefresher.Run(tvAppCtx)
				}
			}
			v2deps.TV = tvSettingsHandler
			v2deps.AdminTVSettings = tvSettingsHandler
			live := liveTVFor(deps, tv.NewSettingsReader(tvSettings), liveEvents, viewerResolver)
			live.install(&v2deps)
			if live.coordinator != nil {
				r.With(live.coordinator.requireTVPeer).Post("/api/internal/tv/control", live.coordinator.serveControl)
			}
			tvAdmin, _ := v2deps.AdminTV.(*handlers.TVAdminHandler)
			installChannelLogos(live, &v2deps, tvViewerHandler, tvAdmin)
			installProgramImages(live, &v2deps, tvViewerHandler)
			tvSettingsHandler.SetLiveReady(live.ready)
			tvSettingsHandler.SetLiveTurnedOn(live.liveTurnedOn)
			if tvAdmin != nil {
				tvAdmin.SetLiveChannelsTurnedOn(live.editTurnedOn)
				if sources := v2deps.AdminTVSources; sources != nil {
					tvAdmin.SetLiveChannelSwitch(func(ctx context.Context, sourceID string, all bool, channelIDs []string, enabled bool) (int, error) {
						change := livetv.ChannelSwitch{Enabled: enabled, All: all}
						if !all {
							change.ChannelIDs = channelIDs
						}
						switched, err := sources.SwitchSourceChannels(ctx, sourceID, change)
						return switched.Changed, err
					})
				}
			}
			tvSettingsHandler.SetSettingsWritten(live.settingsWritten)
			liveEnder.live.Store(live)
		}
	}
	var emailHandler *handlers.EmailHandler
	if settingsRepo != nil {
		emailHandler = handlers.NewEmailHandler(mail.NewSMTPSender(settingsRepo), deps.EmailBrand)
		v2deps.AdminEmailTests = emailHandler
	}
	if deps.OnAdminHandlers != nil {
		deps.OnAdminHandlers(AdminHandlers{Libraries: libraryHandler, Admin: adminHandler, Email: emailHandler, ActingAdmin: actingAdmin})
	}
	v2deps.AdminResourceSampler = deps.ResourceSampler
	v2deps.AdminCatalogSearch = adminHandler
	v2deps.AdminItemMetadata = adminHandler
	if itemRepo != nil {
		v2deps.CatalogCustomTags = itemRepo
	}
	if orders, ok := deps.MetadataService.(apiv2.AdminEpisodeOrderService); ok {
		v2deps.AdminEpisodeOrders = orders
	}
	if seasons, ok := deps.MetadataService.(apiv2.AdminCustomSeasonsService); ok {
		v2deps.AdminCustomSeasons = seasons
	}
	if detailSvc != nil {
		v2deps.AdminImagePresigner = detailSvc
	}
	if adminHandler != nil {
		v2deps.AdminUnmatchedFiles = adminHandler
	}
	if itemRepo != nil {
		v2deps.AdminCatalogItems = itemRepo
		v2deps.AdminMetadataItems = itemRepo
	}
	// Catalog poster links and request posters share one fetcher, so its
	// download slots and result memory bound both.
	v2deps.RemotePosters = imagecache.NewRemoteFetcher()
	if itemPosters != nil && deps.DB != nil {
		v2deps.ItemPosters = itemPosters
		v2deps.ItemPosterSource = metadata.NewImageCacheJobRepository(deps.DB)
	}
	if adminImageHandler != nil {
		v2deps.AdminCatalogImages = adminImageHandler
	}
	v2deps.AdminCatalogSplit = adminSplitHandler
	if adminMatchHandler != nil {
		v2deps.AdminCatalogMatch = adminMatchHandler
	}
	if adminIntroHandler != nil {
		v2deps.AdminEpisodeMarkers = adminIntroHandler
	}
	if deps.RecWorker != nil {
		v2deps.AdminRecommendations = deps.RecWorker
	}
	if diagnosticsHandler != nil {
		v2deps.AdminDiagnosticDownloads = diagnosticsHandler
		v2deps.AdminDiagnosticReads = diagnosticsHandler
		v2deps.AdminDiagnosticDeletes = diagnosticsHandler
	}
	v2deps.AdminPluginProvisionStatus = deps.PluginProvisionStatus
	if deps.DB != nil {
		if v2deps.AdminPluginProvisionStatus == nil {
			v2deps.AdminPluginProvisionStatus = func(ctx context.Context) ([]plugins.ProvisionStatus, error) {
				return plugins.ListProvisionStatus(ctx, deps.DB)
			}
		}
		pluginRepoStore := plugins.NewRepositoryStore(deps.DB)
		v2deps.AdminPluginCatalogSettings = pluginRepoStore
		v2deps.AdminPluginRepositories = pluginRepoStore
		v2deps.AdminPluginRepositoryCreation = pluginRepoStore
		v2deps.AdminPluginRepositoryUpdates = pluginRepoStore
		v2deps.AdminPluginRepositoryDeletes = pluginRepoStore
	}
	var externalSignInPlugins *handlers.PluginHandler
	if deps.DB != nil && deps.PluginService != nil && deps.PluginUserConfig != nil {
		v2PluginHandler := handlers.NewPluginHandler(
			plugins.NewRepositoryStore(deps.DB),
			plugins.NewInstallationStore(deps.DB),
			plugins.NewRuntimeConfigStore(deps.DB, deps.SecretCipher),
			deps.PluginService,
			deps.PluginUserConfig,
			deps.PluginHTTPProxy,
			metadata.NewChainRepository(deps.DB),
			deps.PluginImageResolver,
			restartStatus,
		)
		v2PluginHandler.SetAuthProvidersChanged(deps.OnAuthProvidersChanged)
		if deps.AuthProviderRecheck != nil {
			v2PluginHandler.SetGroupMappingRelease(deps.AuthProviderRecheck)
			if mappings := deps.AuthProviderRecheck.GroupMappings(); mappings != nil {
				v2deps.AdminAuthGroupMappings = mappings
			}
		}
		v2PluginHandler.SetPluginTasksChanged(deps.OnPluginTasksChanged)
		v2deps.AdminPluginInventory = v2PluginHandler
		v2deps.AdminPluginConfiguration = v2PluginHandler
		v2deps.AdminPluginLifecycle = v2PluginHandler
		v2deps.AdminPluginUploads = v2PluginHandler
		externalSignInPlugins = v2PluginHandler
	}
	if deps.Backups != nil && deps.DB != nil {
		wireBackupRestore(deps, adminHandler, libraryHandler, adminImageHandler, externalSignInPlugins, libraryCollectionHandler, sectionHandler, rateLimitHandler)
	}
	if deps.DB != nil && authService != nil && userRepo != nil {
		identities := auth.NewIdentityService(deps.DB)
		if deps.DirectRevoker != nil {
			identities.SetSessionWithdrawer(deps.DirectRevoker)
		}
		if deps.RecWorker != nil {
			// An unlink can move the account to its provider's fallback
			// access group, as a provider rule can (cmd/silo).
			identities.WithScopeChangedNotifier(deps.RecWorker.NotifyAccountsScopeChanged)
		}
		externalSignIn := handlers.NewExternalSignInHandler(identities, authService, userRepo, externalSignInPlugins)
		externalSignIn.Stores = deps.UserStoreProvider
		v2deps.ExternalSignIn = externalSignIn
	}
	if deps.PluginService != nil {
		v2deps.NetworkAccess = deps.PluginService
	}
	if deps.DirectConnections != nil {
		v2deps.DirectConnections = deps.DirectConnections
	}
	if deps.DirectCoordination != nil {
		v2deps.DirectCoordination = deps.DirectCoordination
	}
	if deps.TaskManager != nil && deps.DB != nil {
		v2deps.AdminTasks = deps.TaskManager
		v2deps.AdminTaskMetrics = metadata.NewRefreshDebtRepository(deps.DB)
		v2deps.AdminTaskHistory = repository.NewPgExecutionRepository(deps.DB)
	}
	if policyHandler != nil {
		v2deps.AdminPolicy = policyHandler
		v2deps.PolicyCapability = policyHandler
	}
	if sectionHandler != nil {
		v2deps.LibrarySections = sectionHandler
		v2deps.AdminSections = sectionHandler
	}
	if libraryCollectionHandler != nil {
		v2deps.LibraryCollections = libraryCollectionHandler
		v2deps.AdminCollections = libraryCollectionHandler
	}
	if libraryCollectionGroupHandler != nil {
		v2deps.AdminCollectionGroups = libraryCollectionGroupHandler
	}
	if itemsHandler != nil {
		v2deps.CatalogAccess = itemsHandler
	}
	if catalogHandler != nil {
		v2deps.CatalogBrowse = catalogHandler
		v2deps.BoxSets = catalogHandler
	}
	if itemCollections != nil {
		v2deps.ItemCollections = itemCollections
	}
	if catalogResourceHandler != nil {
		v2deps.CatalogItems = catalogResourceHandler
	}
	v2deps.WatchCompanionEnabled = deps.watchCompanionEnabled
	if dialogueWired {
		v2deps.WatchCompanion = catalogResourceHandler
		if watchCompanionHandler != nil {
			v2deps.WatchCompanion = watchCompanionHandler
			v2deps.WatchRecaps = watchCompanionHandler
		}
	}
	if shuffleService != nil {
		v2deps.Shuffles = shuffleService
	}
	if itemsHandler != nil {
		v2deps.CatalogTrailers = itemsHandler
	}
	if metadataAIHandler != nil {
		v2deps.MetadataAI = metadataAIHandler
		v2deps.AdminMetadataTranslation = metadataAIHandler
	}
	if peopleHandler != nil {
		v2deps.People = peopleHandler
		v2deps.AdminPeople = peopleHandler
	}
	if literaryWorkHandler != nil {
		v2deps.LiteraryWorks = literaryWorkHandler
		v2deps.AdminLiteraryWorks = literaryWorkHandler.Service
	}
	if calendarRepo != nil {
		calendarPopular := recommendations.NewRepo(deps.DB)
		calendarTrending := sections.NewTrendingSnapshotRepository(deps.DB)
		calendarHandler = handlers.NewCalendarHandler(calendarRepo, detailSvc, calendarPopular, calendarTrending)
		v2deps.Calendar = calendarHandler
	}
	if homeDismissalHandler != nil {
		v2deps.HomeDismissals = homeDismissalHandler
	}
	if sectionHandler != nil {
		v2deps.HomeSections = sectionHandler
	}
	recipeHandler := &handlers.RecipeHandler{}
	if requestSvc != nil {
		recipeHandler.RequestsEnabled = requestSvc.RequestsEnabled
	}
	v2deps.Recipes = recipeHandler
	if personalDataHandler != nil && itemsHandler != nil {
		v2deps.PersonalLists = personalDataHandler
		v2deps.NotInterested = personalDataHandler
		// Allowances live in the shared tables, so they are kept only where
		// the user store is PostgreSQL in the same database.
		if viewerResolver != nil && deps.DB != nil {
			if shared, ok := deps.UserStoreProvider.(interface{ StoresAccountsIn(*pgxpool.Pool) bool }); ok && shared.StoresAccountsIn(deps.DB) {
				smartQuery := &catalog.QueryExecutor{Pool: deps.DB}
				v2deps.TitleAllowances = handlers.NewTitleAllowanceHandler(personalDataHandler, viewerResolver, pgstore.NewTitleAllowances(deps.DB)).
					WithSmartCollections(smartQuery).
					WithCollectionOwners(collectionOwners).
					WithServerCollections(catalog.NewLibraryCollectionRepository(deps.DB)).
					WithSmartMemberRefresher(&catalog.SmartCountRefresher{Pool: deps.DB, Executor: smartQuery})
			}
		}
	}
	if ratingsHandler != nil {
		v2deps.Ratings = ratingsHandler
	}
	if recsHandler != nil {
		v2deps.Recommendations = recsHandler
	}
	if sectionHandler != nil {
		v2deps.ProfileSections = sectionHandler
		v2deps.AdminProfileSections = sectionHandler
	}
	if webhookSyncHandler != nil {
		v2deps.WebhookSync = webhookSyncHandler
		v2deps.WebhookSyncManagement = webhookSyncHandler
		v2deps.WebhookReceiver = webhookSyncHandler
	}
	if onboardingHandler != nil {
		v2deps.Onboarding = onboardingHandler
	}
	if historyImportHandler != nil {
		v2deps.HistoryImports = historyImportHandler
		v2deps.AdminHistoryImports = historyImportHandler.Service()
	}
	v2deps.WatchProviders = deps.WatchProviderService
	if requestSvc != nil {
		v2deps.Requests = requestSvc
		v2deps.RequestLifecycle = requestSvc
		v2deps.AdminRequests = requestSvc
		v2deps.AdminRequestUsage = requestSvc
		if personalDataHandler != nil && watchlistTitles != nil {
			v2deps.WatchlistTitles = personalDataHandler
			v2deps.WatchlistRequests = requestSvc
			// Titles watch provider sync adds are requested like ones added
			// by hand.
			if watchSync, ok := deps.WatchProviderService.(interface {
				SetWatchlistTitles(watchsync.WatchlistTitles)
			}); ok {
				watchSync.SetWatchlistTitles(watchlistTitles.WatchSync(watchlistSyncRequests{requests: requestSvc}))
			}
		}
	}
	if collectionHandler != nil {
		v2deps.PersonalCollections = collectionHandler
	}
	if userImportHandler != nil {
		v2deps.CollectionImports = userImportHandler
	}
	if downloadHandler != nil {
		direct := func(path string, handler http.HandlerFunc) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				observeNative(deps.StreamTelemetry, r.Method, path, handler)(w, r)
			})
		}
		v2deps.DirectDownloads = &apiv2.DirectDownloadHandlers{
			Original: direct("/api/v2/direct-download", downloadHandler.HandleDirectDownload),
			Proxy:    direct("/api/v2/direct-download-proxy", downloadHandler.HandleDirectDownloadViaProxy),
		}
		if downloadSvc != nil && jwtService != nil {
			v2deps.DirectDownloadLinks = downloadHandler
		}
	}

	if subtitleSearchHandler != nil {
		v2deps.SubtitleProviders = subtitleSearchHandler
		v2deps.SubtitleReads = subtitleSearchHandler
		v2deps.ViewerSubtitleDelete = subtitleSearchHandler
		v2deps.SubtitleDownloads = subtitleSearchHandler
		v2deps.SubtitleUploads = subtitleSearchHandler
		v2deps.SubtitleSync = subtitleSearchHandler
	}
	if subtitleAIHandler != nil {
		v2deps.AdminSubtitleJobs = subtitleJobs
		v2deps.AdminSubtitleJobControl = aiService
		v2deps.SubtitleAIReads = subtitleAIHandler
		v2deps.SubtitleAI = subtitleAIHandler

		v2deps.SubtitleAICancel = subtitleAIHandler
		v2deps.SubtitleAICreate = subtitleAIHandler
	}
	if deps.PluginHTTPProxy != nil {
		v2deps.AuthProviderIconPublic = deps.PluginHTTPProxy.PublicGETRoute
	}
	pluginRouteAccess := newPluginAccessResolver(jwtService, sessionRepo, authService, apiKeyRepo, userRepo, viewerResolver, actingAdmin)
	// Assets keep their JWT-only access: API keys never reached them. Their
	// callers keep only authenticated and admin, so they never renew the
	// launch cookie.
	pluginAssetAccess := newPluginAccessResolver(jwtService, sessionRepo, nil, nil, nil, viewerResolver, actingAdmin)
	pluginAssetAccess.noRenewal = true
	v2deps.PluginContent = plugins.NewContentHandler(deps.PluginHTTPProxy, func(r *http.Request) plugins.ContentAccess {
		resolved := pluginRouteAccess.resolve(r)
		return plugins.ContentAccess{
			Authenticated: resolved.authenticated, Admin: resolved.admin, UserID: resolved.userID, ProfileID: resolved.profileID,
			RenewedCookie: renewedPluginCookie(r, resolved, plugins.ContentPrefix),
		}
	}, func(r *http.Request) plugins.ContentAccess {
		resolved := pluginAssetAccess.resolve(r)
		return plugins.ContentAccess{Authenticated: resolved.authenticated, Admin: resolved.admin}
	})
	if deps.BrandingService != nil {
		v2deps.AdminBrandingAssets = handlers.NewBrandingHandler(deps.BrandingService)
	}
	if deps.v2Wiring != nil {
		deps.v2Wiring(v2deps)
	}
	v2deps.ObserveRoutes = deps.v2RouteSnapshot
	r.Handle("/api/v2/*", apiv2.NewHandler(v2deps))

	// The retired /api/v1 namespace: the operational probes stay at their
	// paths, and everything else answers the retirement tombstone.
	r.Get("/api/v1/health", healthHandler.ServeHTTP)
	r.Get("/api/v1/ready", readyHandler.ServeHTTP)
	r.Handle("/api/v1", v1Tombstone)
	r.Handle("/api/v1/*", v1Tombstone)
	// Integrations keep calling the retired URLs that carry a credential in
	// the path. Naming the segment lets the request and activity logs redact
	// it (activitylog.RedactSecretPathParams), as they did for the live routes.
	r.Handle("/api/v1/autoscan/webhooks/{token}", v1Tombstone)
	r.Handle("/api/v1/plex-sync/webhooks/{secret}", v1Tombstone)
	r.Handle("/api/v1/webhook-sync/webhooks/{secret}", v1Tombstone)
	r.Handle("/api/v1/invitations/{token}", v1Tombstone)
	r.Handle("/api/v1/invitations/{token}/*", v1Tombstone)

	// Transcode nodes call these with their own key, never with a user
	// credential, so they sit outside every auth group and the user-facing
	// rate limits. Any API replica serves any node: nothing a later request
	// depends on stays in this process.
	if deps.NodeKeyRegistry != nil && deps.NodeRepo != nil && settingsRepo != nil {
		nodeControlOptions := nodecontrol.Options{
			Nodes:      deps.NodeRepo,
			Identities: deps.NodeKeyRegistry,
			Settings:   nodeConfigSettings(settingsRepo),
			Redis:      deps.RedisClient,
			Telemetry:  streamtelemetry.NodeSnapshotStore(deps.StreamTelemetry),
			Events:     deps.EventBus,
			Deny:       deps.streamDeny(),
			StreamEnds: deps.StreamEnds,
			// Main cancels the app context before it shuts the listener
			// down, which cuts source byte streams instead of waiting on them.
			Lifetime: deps.AppContext,
			StreamSecret: func() string {
				if cfg := deps.CurrentConfig(); cfg != nil {
					return cfg.Auth.JWTSecret
				}
				return ""
			},
		}
		deps.wireNodeStreamTokens(&nodeControlOptions)
		if deps.DB != nil {
			nodeControlOptions.Logs = opslog.NewConsumer(deps.DB, deps.LogStreamHub)
		}
		// One store answers resolve and revoke-recipes. Without Redis it holds
		// nothing and revokes nothing.
		nodeRecipes := noderecipe.NewStore(deps.RedisClient, 0)
		nodeControlOptions.Recipes, nodeControlOptions.Revocations = nodeRecipes, nodeRecipes
		if deps.SessionMgr != nil {
			nodeControlOptions.Transcodes = deps.SessionMgr
		}
		deps.wireNodeSources(&nodeControlOptions)
		nodeControlOptions.Proxy = deps.proxyControlOptions()
		if downloadSvc != nil {
			nodeControlOptions.Proxy.Transfers = &proxyDownloadTransfers{tokens: deps.downloadTokenVerifier(), transfers: downloadSvc}
		}
		if nodePairings != nil {
			nodeControlOptions.Pairing = nodePairings
		}
		if nodeHandler != nil {
			// A node's declaration goes through the admin node service, so
			// every API server and proxy follows it as it follows an
			// administrator's edit.
			nodeControlOptions.Registrar = nodeHandler
		}
		nodeControl := nodecontrol.NewServer(nodeControlOptions)
		// RequireNode says which node is calling, not which kind: a proxy that
		// has been issued a key passes it like a transcode node. So every
		// route under self/ sits in one of the groups below and never beside
		// them: both kinds, transcode nodes only, or proxies only.
		r.Route("/api/internal/nodes/self", func(r chi.Router) {
			r.Use(nodecontrol.RequireNode(deps.NodeKeyRegistry))
			// Both kinds: a node's declaration, its configuration, its
			// reports and its logs.
			r.Group(func(r chi.Router) {
				// A changed registration makes every API server reload its node
				// pools, so it has a much smaller budget of its own.
				r.With(nodeControl.LimitNodeRegistration).Put("/registration", nodeControl.HandleRegistration)
				r.Group(func(r chi.Router) {
					r.Use(nodeControl.LimitNode)
					r.Get("/config", nodeControl.HandleConfig)
					r.Post("/report", nodeControl.HandleReport)
					r.Post("/logs", nodeControl.HandleLogs)
				})
			})
			// Transcode nodes only: everything that hands out a recipe, a
			// source or a pairing, or acts on a transcode node's drain. The
			// guard runs before the budgets, so a refused proxy spends none.
			r.Group(func(r chi.Router) {
				r.Use(nodecontrol.RequireNodeType(deps.NodeKeyRegistry, nodepool.NodeTypeTranscode))
				// Resolve is on a viewer's request path (a rebuild after a node
				// restart, or each progressive remux request), and open and
				// renewal sit on a job's start path, so they have their own
				// budget: a burst of rebuilds must not be throttled with the
				// background routes, nor starve them.
				r.Group(func(r chi.Router) {
					r.Use(nodeControl.LimitNodePlayback)
					r.Post("/resolve", nodeControl.HandleResolve)
					r.Post("/sources/open", nodeControl.HandleSourceOpen)
				})
				// An address report can start a check that dials the node and
				// probes its capabilities, so it shares the small registration
				// budget rather than the background one.
				r.With(nodeControl.LimitNodeRegistration).Post("/address", nodeControl.HandleAddress)
				r.Group(func(r chi.Router) {
					r.Use(nodeControl.LimitNode)
					r.Get("/pairing", nodeControl.HandlePairing)
					r.Post("/health-changed", nodeControl.HandleHealthChanged)
					r.Post("/revoke-recipes", nodeControl.HandleRevokeRecipes)
				})
			})
			// Proxies only: what a proxy that holds its key and nothing else
			// asks the core. The guard runs before the budgets, so a refused
			// transcode node spends none. A route whose authority this server
			// was not given (proxy_control.go) answers 501.
			r.Group(func(r chi.Router) {
				r.Use(nodecontrol.RequireNodeType(deps.NodeKeyRegistry, nodepool.NodeTypeProxy))
				// A header-authenticated media request the proxy holds no
				// decision for costs one authorize call, and such a request
				// needs no credential, so anyone who can reach a proxy can
				// spend this budget. It is its own: a flood of junk bearers
				// refuses other header-authenticated requests on that proxy
				// and nothing else.
				r.With(nodeControl.LimitProxyAuthorize).Post("/proxy/authorize", nodeControl.HandleProxyAuthorize)
				// The revocation sync. Its own budget too: nothing a viewer sends,
				// and neither the proxy's reports and logs, may refuse the
				// call that ends authority.
				r.With(nodeControl.LimitProxySync).Post("/proxy/sync", nodeControl.HandleProxySync)
				// On a viewer's request path behind a credential the proxy
				// has already checked: a relay to a transcode node shares
				// the budget of resolve and sources/open. A capped
				// download's next bytes have a budget of their own, so many
				// capped downloads never refuse the relays.
				r.With(nodeControl.LimitNodePlayback).Post("/proxy/relay-permits", nodeControl.HandleProxyRelayPermit)
				r.With(nodeControl.LimitProxyDownloadBudget).Post("/proxy/download-budget", nodeControl.HandleProxyDownloadBudget)
				r.With(nodeControl.LimitProxyDownloadBudget).Post("/proxy/download-transfers", nodeControl.HandleProxyDownloadTransfers)
				r.Group(func(r chi.Router) {
					r.Use(nodeControl.LimitNode)
					r.Post("/proxy/artifact-missing", nodeControl.HandleProxyArtifactMissing)
				})
			})
		})
		// Source bytes for core-access nodes. Each request streams for as
		// long as FFmpeg reads, and a node keeps several open per job, so they
		// sit outside both per-node request budgets; the signature, the grant
		// and the grant's whole life bound them instead. Like every node
		// route they are outside the request and activity logs and response
		// compression (skipNativeMediaCompression). Transcode nodes only.
		r.With(nodecontrol.RequireNode(deps.NodeKeyRegistry), nodecontrol.RequireNodeType(deps.NodeKeyRegistry, nodepool.NodeTypeTranscode)).Get("/api/internal/nodes/sources", nodeControl.HandleSource)
		r.With(nodecontrol.RequireNode(deps.NodeKeyRegistry), nodecontrol.RequireNodeType(deps.NodeKeyRegistry, nodepool.NodeTypeTranscode)).Head("/api/internal/nodes/sources", nodeControl.HandleSource)
	}

	if nodeHandler != nil {
		nodeHandler.StartConfigurationReconciliation(deps.AppContext, deps.WorkQueues)
	}
	// The sweep ends sessions through the handler's fields, so it starts
	// once every route above has finished wiring them.
	playbackHandler.StartLifecycleSweep(deps.AppContext, deps.DB, deps.WorkQueues)
	return r
}

// wireNodeSources gives the node control routes the source grants and the
// catalog that resolve and sources/open check a grant against. Typed nils stay
// out of the interfaces, so a missing piece answers 503 instead of panicking.
func (d Dependencies) wireNodeSources(opts *nodecontrol.Options) {
	if d.SourceGrants != nil {
		opts.Grants = d.SourceGrants
	}
	if d.FileRepo != nil {
		opts.Files = d.FileRepo
	}
	if d.DB != nil {
		opts.Themes = themesongs.NewRepository(d.DB)
	}
}

// overlayOrigins returns the source of connected overlay origins an OAuth
// start may come from, or nil when network access is not wired.
func (d Dependencies) overlayOrigins() func() []string {
	if d.NetworkAccess == nil || d.NetworkAccess.Status == nil {
		return nil
	}
	return d.NetworkAccess.Status.ConnectedOrigins
}

// useBaseMiddleware mounts the middleware chain every native request passes
// through, in order. It is factored out of NewRouter so a test can drive the
// real chain over a real socket: re-declaring the stack in a test would let the
// two drift, and a drifted copy is exactly how a broken writer chain passes its
// own tests (see the §4.4 conformance requirement in the stream-telemetry design).
func useBaseMiddleware(r chi.Router, deps Dependencies) {
	// No response is used as a type it does not declare (see httpstream.NoSniff).
	r.Use(httpstream.NoSniff)

	// Server-generated request ID; never adopts a client-supplied one.
	r.Use(apimw.RequestID)

	// Client IP resolution must run before request logging.
	if deps.ClientIPResolver != nil {
		r.Use(clientip.Middleware(deps.ClientIPResolver))
	}

	// A live TV request forwarded by another API server is recorded under the
	// client and request it is there.
	if deps.liveCore != nil {
		r.Use(adoptLiveHop(deps.liveCore))
	}

	// Ingress token from network access provider plugins: validated and
	// stripped before anything can log or forward it; an unknown token is
	// refused outright. Requests without it stay on the default access path.
	if deps.NetworkAccess != nil {
		r.Use(netaccess.Middleware(deps.NetworkAccess.Registry))
	}

	r.Use(apimw.RequestLogger(deps.NodeID))
	// This Recoverer answers a panic in the recording middleware below. A
	// handler's panic is answered by the one after the activity log.
	r.Use(middleware.Recoverer)
	r.Use(apimw.Metrics)

	// Compress text-like responses (JSON, SVG, subtitles, …), while leaving
	// exact bulk media routes unwrapped so their io.ReaderFrom/sendfile path
	// survives.
	r.Use(httpstream.CompressWithExclusions(skipNativeMediaCompression, skipNativeResponseCompression, nativeCompressibleTypes...))

	// Activity logging (before auth — captures all requests including failed auth).
	if deps.ActivityLogWriter != nil {
		r.Use(activitylog.NewMiddleware(deps.ActivityLogWriter, deps.NodeID, deps.LogStreamHub))
	}
	// Before auth, which names the account whose edits the request records.
	r.Use(profileedits.Middleware(deps.ProfileEditsWaker))

	// A handler's panic becomes its 500 here, inside the request metrics and
	// the activity log, so both record it like any other server error
	// (#3735), an upgrade request included, unless the response has started and
	// can only be broken.
	r.Use(apimw.Recoverer)
}

// nodeConfigSettings reads the server settings a transcode node's
// configuration is built from, as an API server's configuration watcher reads
// them: the staged storage transition belongs to storage recovery, not to
// Config.
func nodeConfigSettings(settings serversettings.SettingsStore) func(context.Context) (map[string]string, error) {
	return func(ctx context.Context) (map[string]string, error) {
		all, err := settings.GetAll(ctx)
		if err != nil {
			return nil, err
		}
		delete(all, config.StorageTransitionTargetKey)
		// A document carries the public stream token keys, from the token
		// service; the stored set, private halves included, never reaches
		// the code that builds one.
		delete(all, config.StreamSigningKeysSettingKey)
		return all, nil
	}
}

// nativeCompressibleTypes adds the subtitle formats the API sends to the
// compressor's defaults, which already hold WebVTT.
var nativeCompressibleTypes = append(httpstream.DefaultCompressibleTypes(), "text/x-ssa", "application/x-subrip")

// skipNativeResponseCompression keeps two kinds of response identity-encoded:
// a v2 response with a strong ETag, so the tag names exactly one
// representation (apiv2.IdentityEncoded), and a subtitle too long for the
// compressor to keep its length (playback.KeepSubtitleLength).
func skipNativeResponseCompression(r *http.Request, h http.Header) bool {
	return apiv2.IdentityEncoded(r, h) || playback.KeepSubtitleLength(r, h)
}

func skipNativeMediaCompression(r *http.Request) bool {
	// The node control routes stay identity-encoded: the configuration
	// response carries a strong ETag that names exactly one representation,
	// and nodes are machine clients on the cluster network.
	if strings.HasPrefix(r.URL.Path, nodecontrol.PathPrefix) {
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(p) < 3 || p[0] != "api" || p[1] != "v2" {
		return false
	}
	switch {
	case len(p) == 8 && p[2] == "catalog" && p[3] == "items" && p[4] != "" && p[5] == "themes" && p[6] != "" && p[7] == "audio":
		return true
	case len(p) == 4 && p[2] == "stream" && p[3] != "":
		return true
	case len(p) == 6 && p[2] == "stream" && p[3] != "" && p[4] == "subtitles" && strings.HasSuffix(strings.ToLower(p[5]), ".sup"):
		return true
	case len(p) >= 6 && p[2] == "tv" && p[3] == "live" && p[4] == "s":
		// Live TV delivery: segments are already compressed video and are
		// sent from disk, which a compressing writer would undo, and a
		// playlist keeps its Content-Length.
		return true
	case len(p) == 7 && p[2] == "playback" && p[3] == "transcode" && p[4] != "" && p[5] == "segment" && p[6] != "":
		return !strings.HasSuffix(strings.ToLower(p[6]), ".vtt")
	case len(p) == 9 && p[2] == "playback" && p[3] == "transcode" && p[4] != "" && p[5] == "st" && p[6] != "" && p[7] == "segment" && p[8] != "":
		return !strings.HasSuffix(strings.ToLower(p[8]), ".vtt")
	case len(p) == 5 && p[2] == "downloads" && p[3] != "" && (p[4] == "file" || p[4] == "file-proxy"):
		return true
	case len(p) == 3 && (p[2] == "direct-download" || p[2] == "direct-download-proxy"):
		return true
	case len(p) == 5 && p[2] == "node-pairings" && p[3] != "" && p[4] == "binary":
		return true
	case len(p) == 7 && p[2] == "ebooks" && p[3] != "" && p[4] == "files" && p[5] != "" && p[6] == "read":
		return true
	default:
		return false
	}
}

// pgSubtitleMediaResolver implements handlers.SubtitleMediaResolver using a direct PG query.
type pgSubtitleMediaResolver struct {
	pool *pgxpool.Pool
}

func (r *pgSubtitleMediaResolver) GetMediaFileWithMetadata(ctx context.Context, fileID int) (*handlers.MediaFileMetadata, error) {
	var meta handlers.MediaFileMetadata
	// Subtitle providers number episodes in the default order (by IMDb ID),
	// so a series shown in another order sends each episode's provider
	// numbers. A multi-episode file sends a range only when the episodes it
	// spans follow its first one in that order (the file's S01E01-E02 can be
	// aired S01E05 and S01E03); otherwise it searches as its first episode.
	err := r.pool.QueryRow(ctx, `
		SELECT
			mf.id,
			mf.file_path,
			COALESCE(mf.file_size, 0),
			COALESCE(mf.file_hash, ''),
			COALESCE(mf.resolution, ''),
			COALESCE(mf.codec_video, ''),
			COALESCE(mf.codec_audio, ''),
			mi.title,
			COALESCE(mi.year, 0),
			COALESCE(mi.imdb_id, ''),
			COALESCE(e.provider_season_number, e.season_number, 0),
			COALESCE(e.provider_episode_number, e.episode_number, 0),
			CASE WHEN mf.multi_episode_end <= mf.multi_episode_start
			       OR e.content_id IS NULL
			     THEN COALESCE(mf.multi_episode_end, 0)
			     WHEN (
			         SELECT count(DISTINCT s.episode) = mf.multi_episode_end - mf.multi_episode_start
			            AND min(s.episode) = COALESCE(e.provider_episode_number, e.episode_number) + 1
			            AND max(s.episode) = COALESCE(e.provider_episode_number, e.episode_number)
			                                 + mf.multi_episode_end - mf.multi_episode_start
			            AND bool_and(s.season = COALESCE(e.provider_season_number, e.season_number))
			         FROM (
			             SELECT COALESCE(c.provider_season_number, c.season_number) AS season,
			                    COALESCE(c.provider_episode_number, c.episode_number) AS episode
			             FROM episodes c
			             WHERE c.content_id IN (
			                 SELECT spanned.content_id FROM (`+catalog.SpannedEpisodesSQL("mf.id = $1")+`) spanned)
			         ) s
			     )
			     THEN COALESCE(e.provider_episode_number, e.episode_number)
			          + mf.multi_episode_end - mf.multi_episode_start
			     ELSE 0 END
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		LEFT JOIN episodes e ON e.content_id = mf.episode_id
		WHERE mf.id = $1
	`, fileID).Scan(
		&meta.FileID,
		&meta.FilePath,
		&meta.FileSize,
		&meta.FileHash,
		&meta.Resolution,
		&meta.VideoCodec,
		&meta.AudioCodec,
		&meta.Title,
		&meta.Year,
		&meta.IMDbID,
		&meta.Season,
		&meta.Episode,
		&meta.EpisodeEnd,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &meta, nil
}

// NewTMDBCollectionFetcher adapts client to a TMDBCollectionFetcher.
// Exported so main.go can construct it for the collection sync scheduler.
func NewTMDBCollectionFetcher(client *tmdb.Client) catalog.TMDBCollectionFetcher {
	return &tmdbCollectionAdapter{client: client}
}

// tmdbCollectionAdapter adapts the tmdb.Client to the catalog.TMDBCollectionFetcher interface.
type tmdbCollectionAdapter struct {
	client *tmdb.Client
}

func (a *tmdbCollectionAdapter) GetCollectionPreset(ctx context.Context, preset, mediaType, timeWindow string, limit int) ([]catalog.TMDBCollectionEntry, error) {
	results, err := a.client.GetCollectionPreset(ctx, preset, mediaType, timeWindow, limit)
	if err != nil {
		return nil, err
	}
	return tmdbCollectionEntries(results), nil
}

func (a *tmdbCollectionAdapter) EnrichExternalIDs(ctx context.Context, entries []catalog.TMDBCollectionEntry) error {
	return enrichTMDBExternalIDs(ctx, a.client, entries)
}

func (a *tmdbCollectionAdapter) FindTMDBIDs(ctx context.Context, itemType string, titles []catalog.TitleWithoutTMDBID) ([]int, error) {
	return findTMDBIDs(ctx, a.client, itemType, titles)
}

// tmdbFranchiseAdapter adapts tmdb.Client to catalog.TMDBCollectionByIDFetcher
// for the `tmdb_collection` sync mode.
type tmdbFranchiseAdapter struct {
	client *tmdb.Client
}

func (a *tmdbFranchiseAdapter) GetCollection(ctx context.Context, id int) ([]catalog.TMDBCollectionEntry, error) {
	collection, err := a.client.GetCollection(ctx, id, "")
	if err != nil {
		return nil, err
	}
	if collection == nil {
		return nil, nil
	}
	entries := make([]catalog.TMDBCollectionEntry, len(collection.Parts))
	for i, p := range collection.Parts {
		mediaType := p.MediaType
		if mediaType == "" {
			mediaType = "movie"
		}
		entries[i] = catalog.TMDBCollectionEntry{
			ID:        p.ID,
			MediaType: mediaType,
			Title:     p.Title,
		}
	}
	return entries, nil
}

func (a *tmdbFranchiseAdapter) EnrichExternalIDs(ctx context.Context, entries []catalog.TMDBCollectionEntry) error {
	return enrichTMDBExternalIDs(ctx, a.client, entries)
}

func (a *tmdbFranchiseAdapter) FindTMDBIDs(ctx context.Context, itemType string, titles []catalog.TitleWithoutTMDBID) ([]int, error) {
	return findTMDBIDs(ctx, a.client, itemType, titles)
}

// tmdbDiscoverAdapter adapts tmdb.Client to catalog.TMDBDiscoverFetcher for
// the `tmdb_discover` sync mode.
type tmdbDiscoverAdapter struct {
	client *tmdb.Client
}

func (a *tmdbDiscoverAdapter) Discover(ctx context.Context, mediaType string, params catalog.TMDBDiscoverParams, limit int) ([]catalog.TMDBCollectionEntry, error) {
	results, err := a.client.Discover(ctx, mediaType, tmdb.DiscoverParams{
		WithGenres:       params.WithGenres,
		WithoutGenres:    params.WithoutGenres,
		SortBy:           params.SortBy,
		VoteCountGte:     params.VoteCountGte,
		VoteAverageGte:   params.VoteAverageGte,
		ReleaseDateGte:   params.ReleaseDateGte,
		ReleaseDateLte:   params.ReleaseDateLte,
		Certifications:   params.Certifications,
		CertificationLte: params.CertificationLte,
		WithRuntimeGte:   params.WithRuntimeGte,
		WithRuntimeLte:   params.WithRuntimeLte,
		OriginalLanguage: params.OriginalLanguage,
		Limit:            limit,
	})
	if err != nil {
		return nil, err
	}
	return tmdbCollectionEntries(results), nil
}

func (a *tmdbDiscoverAdapter) EnrichExternalIDs(ctx context.Context, entries []catalog.TMDBCollectionEntry) error {
	return enrichTMDBExternalIDs(ctx, a.client, entries)
}

func (a *tmdbDiscoverAdapter) FindTMDBIDs(ctx context.Context, itemType string, titles []catalog.TitleWithoutTMDBID) ([]int, error) {
	return findTMDBIDs(ctx, a.client, itemType, titles)
}

// tmdbListAdapter adapts tmdb.Client to catalog.TMDBListFetcher for the
// `tmdb_list` sync mode.
type tmdbListAdapter struct {
	client *tmdb.Client
}

func (a *tmdbListAdapter) GetList(ctx context.Context, id, limit int) ([]catalog.TMDBCollectionEntry, error) {
	results, err := a.client.GetList(ctx, id, limit)
	if err != nil {
		return nil, err
	}
	return tmdbCollectionEntries(results), nil
}

func (a *tmdbListAdapter) EnrichExternalIDs(ctx context.Context, entries []catalog.TMDBCollectionEntry) error {
	return enrichTMDBExternalIDs(ctx, a.client, entries)
}

func (a *tmdbListAdapter) FindTMDBIDs(ctx context.Context, itemType string, titles []catalog.TitleWithoutTMDBID) ([]int, error) {
	return findTMDBIDs(ctx, a.client, itemType, titles)
}

func tmdbCollectionEntries(results []tmdb.CollectionResult) []catalog.TMDBCollectionEntry {
	entries := make([]catalog.TMDBCollectionEntry, len(results))
	for i, r := range results {
		entries[i] = catalog.TMDBCollectionEntry{ID: r.ID, MediaType: r.MediaType, Title: r.Title}
	}
	return entries
}

// tmdbExternalIDLookups bounds the concurrent external-ID lookups of one sync.
// The client's shared rate limit sets the pace; concurrency only keeps the
// round trips from adding up, since an import runs its first sync inside the
// request.
const tmdbExternalIDLookups = 8

// enrichTMDBExternalIDs fills in the IMDb and TVDB IDs of entries, which lets
// the matcher find a local title that lacks a TMDB ID. The matcher asks only
// for the entries their TMDB ID left unmatched.
func enrichTMDBExternalIDs(ctx context.Context, client *tmdb.Client, entries []catalog.TMDBCollectionEntry) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(tmdbExternalIDLookups)
	for i := range entries {
		g.Go(func() error {
			// A failed lookup leaves the entry matchable by TMDB ID alone; only
			// cancellation ends the sync.
			if externalIDs, err := client.GetExternalIDs(gctx, entries[i].MediaType, entries[i].ID); err == nil && externalIDs != nil {
				entries[i].IMDbID = externalIDs.IMDbID
				entries[i].TVDBID = externalIDs.TVDBID
			}
			return gctx.Err()
		})
	}
	return g.Wait()
}

// findTMDBIDs looks up the TMDB ID of each catalog title known only by IMDb or
// TVDB ID, trying the provider that identifies itemType best first. A title
// TMDB does not know, or whose lookup fails, gets 0; only cancellation ends
// the sync.
func findTMDBIDs(ctx context.Context, client *tmdb.Client, itemType string, titles []catalog.TitleWithoutTMDBID) ([]int, error) {
	ids := make([]int, len(titles))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(tmdbExternalIDLookups)
	for i, title := range titles {
		g.Go(func() error {
			lookups := [][2]string{{tmdb.ExternalSourceIMDb, title.IMDbID}, {tmdb.ExternalSourceTVDB, title.TVDBID}}
			if itemType == "series" {
				lookups[0], lookups[1] = lookups[1], lookups[0]
			}
			for _, lookup := range lookups {
				if lookup[1] == "" {
					continue
				}
				results, err := client.FindByExternalIDCached(gctx, lookup[0], lookup[1])
				if err != nil {
					continue
				}
				for _, result := range results {
					if result.MediaType == itemType {
						ids[i] = result.ID
						return nil
					}
				}
			}
			return gctx.Err()
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return ids, nil
}

// adminJobArtifactURLTTL matches the presigned lifetime an S3 deployment hands
// out, so the two backends expire a download link on the same schedule.
const adminJobArtifactURLTTL = 15 * time.Minute

// newAdminJobArtifactSigner returns the signer for the streaming artifact
// route, or nil when the deployment has no use for it. Only a store that cannot
// presign needs the route, so an S3 deployment keeps handing out presigned URLs
// and never mints a capability. A deployment with no operational store has no
// artifacts to serve, and wiring the route there would advertise downloads
// through the job capabilities that can never complete.
func newAdminJobArtifactSigner(deps *Dependencies) *artworkurl.Signer {
	if deps.Config == nil || deps.S3Private != nil || deps.Blobs.Operational == nil {
		return nil
	}
	return artworkurl.NewJobArtifactSigner(deps.CurrentConfig().Auth.JWTSecret, adminJobArtifactURLTTL)
}

// llmConfigFromServer derives the shared AI client config from the server
// config. Used at construction and again on every config reload.
func llmConfigFromServer(cfg *config.Config) llm.Config {
	return llm.Config{
		AuthMode:        cfg.AI.AuthMode,
		ReasoningEffort: cfg.AI.ReasoningEffort,
		ServiceTier:     cfg.AI.ServiceTier,
		ProviderID:      cfg.AI.TextProviderID,
		ASRProviderID:   cfg.AI.SpeechProviderID,
		BaseURL:         cfg.AI.BaseURL,
		APIKey:          cfg.AI.APIKey,
		ChatModel:       cfg.AI.ChatModel,
		ASRBaseURL:      cfg.AI.ASRBaseURL,
		ASRAPIKey:       cfg.AI.ASRAPIKey,
		ASRModel:        cfg.AI.ASRModel,
	}
}

// companionChat is the shared AI client asked with the Watch Companion's own
// text model, when an administrator has set one. A call pinned with
// llm.WithTextConfig keeps the settings it was pinned to.
type companionChat struct {
	*llm.Client
	textConfig func(context.Context) (llm.Config, error)
}

func newCompanionChat(client *llm.Client, settings *chatgpt.Service) companion.Chat {
	if settings == nil {
		return client
	}
	return companionChat{Client: client, textConfig: settings.WatchCompanionTextConfig}
}

// TextConfig bounds the settings read as the shared client does.
func (c companionChat) TextConfig(ctx context.Context) (llm.Config, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.textConfig(ctx)
}

// effectiveSubtitleAIConfig derives the subtitle AI service config from the server config.
func effectiveSubtitleAIConfig(cfg *config.Config) subtitleai.Config {
	return subtitleai.Config{
		Configured:            cfg.AI.BaseURL != "" || cfg.AI.AuthMode == llm.AuthModeChatGPT,
		SpeechConfigured:      cfg.AI.ASRBaseURL != "",
		TranslateEnabled:      cfg.SubtitleAI.Enabled,
		TranscribeEnabled:     cfg.SubtitleAI.TranscribeEnabled,
		ChatModel:             cfg.AI.ChatModel,
		ASRModel:              cfg.AI.ASRModel,
		BatchSize:             cfg.SubtitleAI.BatchSize,
		ContextNeighbors:      cfg.SubtitleAI.ContextNeighbors,
		LiveASRChunkSeconds:   cfg.SubtitleAI.LiveASRChunkSeconds,
		TranscribeQuotaJobs:   cfg.SubtitleAI.TranscribeQuotaJobs,
		TranscribeQuotaPeriod: cfg.SubtitleAI.TranscribeQuotaPeriod,
	}
}

type scopeEntitlementResolver struct {
	resolver apimw.ViewerResolver
}

func (r scopeEntitlementResolver) MaxPlaybackQuality(ctx context.Context, userID int, profileID string) (string, error) {
	scope, err := r.resolveScope(ctx, userID, profileID)
	if err != nil {
		return "", err
	}
	return scope.MaxPlaybackQuality, nil
}

// MaxContentRating implements mediarequests.ContentRatingResolver so request
// discovery honors the profile's parental rating ceiling.
func (r scopeEntitlementResolver) MaxContentRating(ctx context.Context, userID int, profileID string) (string, error) {
	scope, err := r.resolveScope(ctx, userID, profileID)
	if err != nil {
		return "", err
	}
	return scope.MaxContentRating, nil
}

func (r scopeEntitlementResolver) resolveScope(ctx context.Context, userID int, profileID string) (access.Scope, error) {
	return r.resolver.Resolve(ctx, access.ResolveInput{
		UserID:              userID,
		ProfileID:           profileID,
		SkipPINVerification: true,
	})
}

// metadataAIConfigFromServer derives the metadata translation service config
// from the server config. Used at construction and on every config reload.
func metadataAIConfigFromServer(cfg *config.Config) metadatatranslation.Config {
	return metadatatranslation.Config{
		Enabled:    cfg.MetadataAI.Enabled,
		Configured: cfg.AI.BaseURL != "" || cfg.AI.AuthMode == llm.AuthModeChatGPT,
		ChatModel:  cfg.AI.ChatModel,
		OnView:     cfg.MetadataAI.OnView,
	}
}

// v2Dependencies assembles the gates the v2 listener composes onto its
// operations from the same middleware values the v1 groups use, so the two
// surfaces cannot drift in authorization strength.
func v2Dependencies(
	deps Dependencies,
	auth *apimw.AuthMiddleware,
	viewer *apimw.ViewerAccessMiddleware,
	actingAdmin apimw.ActingAdminDecider,
	metadataCuration func(http.Handler) http.Handler,
	metadataCurationLibraries func(http.Handler) http.Handler,
	markerEdit func(http.Handler) http.Handler,
	settings serversettings.SettingsStore,
) apiv2.Dependencies {
	out := apiv2.Dependencies{
		Auth:                   auth,
		ViewerAccess:           viewer,
		ActingAdmin:            actingAdmin,
		PermissionGates:        map[string]func(http.Handler) http.Handler{},
		PermissionLibraryGates: map[string]func(http.Handler) http.Handler{},
		ArtworkStore:           deps.Blobs.Assets,
		ArtworkBackend:         deps.ArtworkBackend,
		ArtworkSigner:          deps.ArtworkSigner,
		ArtworkRepair:          deps.ArtworkRepair,
		PresetAvatars:          deps.presetAvatars,
	}
	if viewer != nil && deps.UserStoreProvider != nil {
		// The same household rule v1 mounts on its profile-optional viewer
		// reads; v2 operations opt in with Operation.HouseholdProfileGate.
		out.HouseholdProfile = apimw.NewHouseholdProfileGate(deps.UserStoreProvider).Require
	}
	if metadataCuration != nil {
		out.PermissionGates[policy.PermissionMetadataCuration] = metadataCuration
	}
	if metadataCurationLibraries != nil {
		out.PermissionLibraryGates[policy.PermissionMetadataCuration] = metadataCurationLibraries
	}
	if markerEdit != nil {
		out.PermissionGates[policy.PermissionMarkerEdit] = markerEdit
	}
	if settings != nil {
		out.DemoSettings = settings
		if deps.DemoMode != nil {
			out.DemoSettings = deps.DemoMode
		}
		out.CatalogSettings = settings
		out.RatingSources = deps.RatingSources
	}
	if deps.RateLimitMW != nil {
		out.RateLimit = deps.RateLimitMW.Handler
		out.BucketRateLimit = deps.RateLimitMW.AuthEndpointHandler
		// A profile set is limited by account: the address a household or
		// a reverse proxy shares only gets the looser budget.
		deps.RateLimitMW.KeyEndpointByAccount("profile_set")
		out.AccountRateLimit = deps.RateLimitMW.AllowEndpointAccount
	}
	if deps.Config != nil {
		out.CursorSecret = []byte(deps.Config.Auth.JWTSecret)
	}
	return out
}

// profileNamesByUser resolves an account's profile names through its user
// store; nil when there is no store provider.
func profileNamesByUser(stores userstore.UserStoreProvider) downloads.ProfileNamesFunc {
	if stores == nil {
		return nil
	}
	return func(ctx context.Context, userID int) (map[string]string, error) {
		store, err := stores.ForUser(ctx, userID)
		if err != nil || store == nil {
			return nil, err
		}
		profiles, err := store.ListProfiles(ctx)
		if err != nil {
			return nil, err
		}
		names := make(map[string]string, len(profiles))
		for _, profile := range profiles {
			if name := strings.TrimSpace(profile.Name); name != "" {
				names[profile.ID] = name
			}
		}
		return names, nil
	}
}

// newPersonalAPIKeyHandler builds the account-scoped API key handler with the
// household check its creation path runs.
func newPersonalAPIKeyHandler(repo *auth.APIKeyRepository, stores userstore.UserStoreProvider, cfg *config.Config) *handlers.APIKeyHandler {
	h := handlers.NewAPIKeyHandler(repo)
	h.Stores = stores
	h.ProfilesOutsidePostgres = profilesOutsidePostgres(cfg)
	return h
}

// profilesOutsidePostgres reports whether household profiles live in the
// per-user SQLite store, where a Postgres transaction can't read them.
func profilesOutsidePostgres(cfg *config.Config) bool {
	return cfg != nil && cfg.UserDB.Backend == "sqlite"
}

func newDiscordNotificationsHandler(deps Dependencies) *handlers.DiscordNotificationsHandler {
	h := handlers.NewDiscordNotificationsHandler(deps.Notifications, deps.PublicURL)
	h.Stores = deps.UserStoreProvider
	return h
}

// tvScheduleStarter is what starts a background build of every scheduled TV
// channel's timeline: when TV channels are turned on, so the guide is not
// empty until the hourly run, and when an admin write left a timeline
// unbuilt. It runs the schedule task, which records the run; a process
// without the task builds the timelines itself. Each channel is built under
// its own lock, so a build that another server starts at the same time does
// no harm. Builds stop with appCtx, the server's lifetime. events, which may
// be nil, is told which channels' guides a build made here changed; the task
// tells of its own.
func tvScheduleStarter(appCtx context.Context, taskManager *taskmanager.TaskManager, materializer *tv.Materializer, settings *tv.SettingsReader, events *tv.Events) *tv.ScheduleStarter {
	if appCtx == nil {
		appCtx = context.Background()
	}
	var startTask func() error
	if taskManager != nil {
		startTask = func() error {
			_, err := taskManager.StartTask(tv.ScheduleTaskKey)
			return err
		}
	}
	return tv.NewScheduleStarter(appCtx, settings.Enabled, startTask, func(ctx context.Context) error {
		changed, err := materializer.MaterializeAllWhile(ctx, settings.Enabled)
		// The channels in changed were written, whatever failed after them.
		events.ScheduleChanged(ctx, changed)
		return err
	})
}

// boxSetSyncStarter starts the box set sync task when a library turns box
// sets on. A run already in progress looks the library up before it ends.
type boxSetSyncStarter struct {
	tasks *taskmanager.TaskManager
}

func (s boxSetSyncStarter) SyncBoxSetsSoon() {
	if _, err := s.tasks.StartTask(tasks.SyncMovieBoxSetsTaskKey); err != nil {
		slog.Debug("box set sync not started", "component", "api", "error", err)
	}
}
