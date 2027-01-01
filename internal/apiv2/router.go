package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/literaryworks"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/metadata/translation"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/ratingsources"
	"github.com/Silo-Server/silo-server/internal/recommendations"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/subtitlefont"
	"github.com/Silo-Server/silo-server/internal/usercollections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Prefix is the path every v2 operation lives under. Operations register with
// their full path because the API listener hands the subtree over with a
// wildcard Handle, not a Mount, so the inner router sees the whole URL.
const Prefix = "/api/v2"

// DelegationPattern is the API listener's registration that hands the v2
// subtree to this package.
const DelegationPattern = Prefix + "/*"

// APIMajor is the contract major this package serves.
const APIMajor = 2

// MaxJSONBodyBytes is the default structured request-body cap, enforced
// before the body is decoded. An operation may lower it; raising it needs an
// explicit limit, rationale and boundary tests in that operation's contract
// ledger (docs/architecture/api-contract.md, "HTTP representation").
const MaxJSONBodyBytes int64 = 1 << 20

// BodyReadTimeout is the structured-body read deadline. It mirrors the
// server's 30 s ReadTimeout baseline rather than Huma's 5 s default.
// Ratified on #135, 2026-09-02.
const BodyReadTimeout = 30 * time.Second

func init() {
	// Response slices and maps are never null on the wire; builders
	// initialize them (see Collection) and the schema says so.
	huma.DefaultArrayNullable = false
	installErrorAdapter()
}

// Dependencies is the runtime wiring the v2 listener composes onto
// operations. Every field is optional: a missing gate never removes a route,
// it makes the operations behind that gate fail closed with a typed problem.
type Dependencies struct {
	ThemeSongs        ThemeSongService
	ObserveThemeAudio func(string, http.Handler) http.Handler
	// ObserveDownloadDelivery wraps the managed-download file and subtitle
	// routes, given method and full path pattern, so their bytes count as
	// viewer transfer egress like the v1 routes they mirror.
	ObserveDownloadDelivery func(method, pattern string, handler http.Handler) http.Handler
	// ObserveBandwidthProbe wraps the bandwidth probe so its bytes count as
	// viewer transfer egress, like the Jellyfin-compat bitrate test.
	ObserveBandwidthProbe func(http.Handler) http.Handler
	// ObserveRoutes receives detached method/path values after this actual router
	// is fully registered. It cannot mutate or recover the sealed router.
	ObserveRoutes func([]streamtelemetry.WalkedRoute)

	DirectDownloads                 *DirectDownloadHandlers
	DirectDownloadLinks             DirectDownloadLinkService
	ViewerSubtitleDelete            ViewerSubtitleDeleteService
	OrderedApplePush                OrderedApplePushService
	ApplePushRetirement             ApplePushRetirementService
	ApplePushReset                  ApplePushResetService
	NotificationEmailVerification   NotificationEmailVerificationService
	AdminAutoscanSourceDeletes      AdminAutoscanSourceDeleteService
	AdminAutoscanSourceWrites       AdminAutoscanSourceWriteService
	WatchTogetherSocket             WatchTogetherSocketService
	WatchTogetherCreate             WatchTogetherCreateService
	AdminAutoscanEvents             AdminAutoscanEventsService
	AdminAutoscanScans              AdminAutoscanScansService
	WatchTogetherSuggestionPromote  WatchTogetherSuggestionPromoteService
	WatchTogetherSuggestionCreate   WatchTogetherSuggestionCreateService
	AdminAutoscanConnectionDeletes  AdminAutoscanConnectionDeleteService
	AdminAutoscanConnectionUpdate   AdminAutoscanConnectionUpdateService
	AdminAutoscanConnectionCreation AdminAutoscanConnectionCreationService
	AdminAutoscanRewrites           AdminAutoscanRewritesService
	AdminAutoscanAvailableSources   AdminAutoscanAvailableSourcesService
	AdminAuditLogs                  AdminAuditLogsService
	ExternalSignIn                  ExternalSignInService
	AdminOperationalLogs            AdminOperationalLogsService
	AdminJellyfinCompatSettings     AdminJellyfinCompatSettingsService
	OrderedAndroidPush              OrderedAndroidPushService
	AndroidPushRetirement           AndroidPushRetirementService
	AndroidPushReset                AndroidPushResetService
	WatchTogetherSuggestionDelete   WatchTogetherSuggestionDeleteService
	WatchTogetherClose              WatchTogetherCloseService
	WatchTogetherRoomRead           WatchTogetherRoomReadService
	WatchTogetherPolicy             WatchTogetherPolicyService
	WatchTogetherJoin               WatchTogetherJoinService
	WatchTogetherSelection          WatchTogetherSelectionService
	WatchTogetherSourceFallback     WatchTogetherSourceFallbackService
	WatchTogetherStage              WatchTogetherStageService
	WatchTogetherStart              WatchTogetherStartService
	WatchTogetherStop               WatchTogetherStopService
	WatchTogetherSelectionMode      WatchTogetherSelectionModeService
	WatchTogetherMemberState        WatchTogetherMemberStateService
	WatchTogetherPicker             WatchTogetherPickerService
	WatchTogetherCapability         WatchTogetherCapabilityService
	WatchTogetherSuggestions        WatchTogetherSuggestionService
	AdminDashboardStats             AdminDashboardStatsService
	AdminHardwareAcceleration       AdminHardwareAccelerationService
	AdminDashboardLayout            AdminDashboardLayoutService
	AdminDashboardLayoutResets      AdminDashboardLayoutResetService
	AdminDashboardLayoutSaves       AdminDashboardLayoutSaveService
	ScanControls                    ScanControlService
	AuthProviderIconPublic          AuthProviderIconPublic
	AdminPlaybackSessions           AdminPlaybackSessionService
	// AdminSessionEgress serves per-session viewer egress for the admin
	// sessions list. Wired only when stream telemetry is enabled.
	AdminSessionEgress AdminSessionEgressService
	// PlaybackLifecycleEvents reports that this server announces session.*
	// lifecycle events on the admin sessions channel.
	PlaybackLifecycleEvents          bool
	AdminDownloadPreparations        AdminDownloadPreparationService
	AdminDownloadPreparationControls AdminDownloadPreparationControlService
	AdminDownloadStorage             AdminDownloadStorageService
	AdminDownloadDevices             AdminDownloadDeviceService
	// DownloadPrepareAgain prepares a finished download's expired file again.
	DownloadPrepareAgain DownloadPrepareAgainService
	AdminNodeSessions    AdminNodeSessionService
	// AdminMediaTransfers is set only while stream telemetry, which feeds the
	// record, is enabled.
	AdminMediaTransfers       AdminMediaTransferService
	AdminPlaybackCommands     AdminPlaybackCommandService
	AdminPlaybackTerminate    AdminPlaybackTerminateService
	AdminAutoscanConnections  AdminAutoscanConnectionsService
	AdminAutoscanInspection   AdminAutoscanInspectionService
	AdminAutoscanSources      AdminAutoscanSourcesService
	AutoscanDelivery          AutoscanDeliveryService
	Onboarding                OnboardingService
	DownloadCreation          DownloadCreationService
	AdminJellyfinCompatStatus AdminJellyfinCompatStatusService
	AdminSettingRead          AdminSettingReadService
	// ProfileMetadataLanguages lists the metadata languages profiles chose, as
	// stored.
	ProfileMetadataLanguages       func(context.Context) ([]string, error)
	AdminJellyfinCompatWeb         AdminJellyfinCompatWebService
	AdminRateLimitsWrite           AdminRateLimitWriteService
	AdminRateLimits                AdminRateLimitReadService
	DownloadSubscriptionMutations  DownloadSubscriptionMutationService
	DownloadSubscriptionSync       DownloadSubscriptionSyncService
	DiagnosticsChunks              DiagnosticsChunksService
	DiagnosticsIngress             DiagnosticsIngressService
	EventsSocket                   EventsSocketService
	AdminLogsSocket                AdminLogsSocketService
	PlaybackControlSocket          PlaybackControlSocketService
	EventsCapability               EventsCapabilityService
	NetworkAccess                  NetworkAccessService
	DirectConnections              DirectConnectionsService
	DirectCoordination             DirectCoordinationService
	ServerIdentity                 ServerIdentityService
	ServerConnections              ServerConnections
	NotificationDestinationCreate  NotificationDestinationCreateService
	AdminUnmatchedFiles            AdminUnmatchedFilesService
	AdminCatalogItems              AdminCatalogItemsService
	AdminMetadataItems             AdminMetadataItemsService
	AdminCatalogImages             AdminCatalogImagesService
	AdminCatalogMatch              AdminCatalogMatchService
	AdminCatalogSplit              AdminCatalogSplitService
	AdminMarkerContributions       AdminMarkerContributionsService
	AdminMarkerProviders           AdminMarkerProvidersService
	AdminMarkerHistory             AdminMarkerHistoryService
	AdminEpisodeMarkers            AdminEpisodeMarkersService
	DownloadSubscriptions          DownloadSubscriptionService
	DownloadManifests              DownloadManifestService
	DownloadDelivery               DownloadDeliveryService
	Downloads                      DownloadRegistryService
	DownloadProxyDelivery          func() bool
	WebhookReceiver                WebhookReceiverService
	SubtitleAIReads                SubtitleAIReadService
	NotificationDiscordLinks       NotificationDiscordLinkService
	NotificationEmailLinks         NotificationEmailLinkService
	NotificationDestinationTests   NotificationDestinationTestService
	AdminDevices                   AdminDeviceService
	UserLibraries                  UserLibraryService
	EbookAnnotations               EbookAnnotationService
	AdminNotificationDiscord       AdminNotificationDiscordService
	NotificationDestinations       NotificationDestinationService
	NotificationPluginDestinations NotificationPluginDestinationService
	// Issues is reported issues (internal/issues).
	Issues IssueService
	// IssueTrackers manages issue tracker connections (internal/issues).
	IssueTrackers            IssueTrackerService
	EbookFiles               EbookFileService
	EbookConfig              EbookConfigService
	EbookProgress            EbookProgressService
	AdminItemMetadata        AdminItemMetadataService
	CatalogCustomTags        CatalogCustomTagService
	AdminEpisodeOrders       AdminEpisodeOrderService
	AdminCustomSeasons       AdminCustomSeasonsService
	AdminImagePresigner      AdminImagePresigner
	AdminMetadataTranslation AdminMetadataTranslationService
	AdminPeople              AdminPeopleService
	AdminDiagnosticDownloads AdminDiagnosticDownloadService
	AdminJobArtifacts        AdminJobArtifactService
	AdminJobArtifactSigner   *artworkurl.Signer
	AdminBackups             AdminBackupService
	// AdminBackupSigner signs backup object links for destinations that
	// cannot presign.
	AdminBackupSigner *artworkurl.Signer
	// ProfileTransfer exports and imports the acting profile's own data.
	ProfileTransfer        ProfileTransferService
	AdminDiagnosticReads   AdminDiagnosticReadsService
	AdminDashboardInsights AdminDashboardInsightsService
	AdminInsights          AdminInsightsService
	AdminAPIClients        AdminAPIClientsService
	AdminNodesRead         AdminNodesReadService
	// NodePairings adds Macs as transcode nodes; nil answers 503 and the
	// node capabilities report mac_pairing false.
	NodePairings                  NodePairingService
	AdminNodeCommands             AdminNodeCommandsService
	AdminNodeDrain                AdminNodeDrainService
	AdminNodeReload               AdminNodeReloadService
	AdminNodeKeys                 AdminNodeKeysService
	AdminNodeConfiguration        AdminNodeConfigurationService
	AdminServerStatus             AdminServerStatusService
	AdminServerRestart            AdminServerRestartService
	AdminBrandingAssets           AdminBrandingAssetService
	AdminEmailTests               AdminEmailTestService
	AdminSourceWebhookLifecycle   AdminAutoscanWebhookLifecycleService
	AdminAutoscanSettingsUpdates  AdminAutoscanSettingsUpdateService
	AdminDiagnosticDeletes        AdminDiagnosticDeleteService
	AdminAutoscanConnectionTests  AdminAutoscanConnectionTestService
	AdminPluginRepositoryCreation AdminPluginRepositoryCreationService
	AdminPluginRepositoryUpdates  AdminPluginRepositoryUpdateService
	AdminPluginRepositoryDeletes  AdminPluginRepositoryDeleteService
	AdminPluginInventory          AdminPluginInventoryService
	AdminPluginProvisionStatus    func(context.Context) ([]plugins.ProvisionStatus, error)
	AdminPluginConfiguration      AdminPluginConfigurationService
	AdminAuthGroupMappings        AdminAuthGroupMappingService
	AdminPluginLifecycle          AdminPluginLifecycleService
	AdminPluginUploads            AdminPluginUploadService
	AdminTelemetryParity          AdminTelemetryParityService
	AdminPluginRepositories       AdminPluginRepositoriesService
	AdminPluginCatalogSettings    AdminPluginCatalogSettingsService
	AdminRecommendations          AdminRecommendationsService
	AdminLiteraryWorks            AdminLiteraryWorkService
	NotificationChannels          NotificationChannelService
	NotificationDiscordManagement NotificationDiscordManagementService
	NotificationRelay             NotificationRelayService
	AdminNotificationPush         AdminNotificationPushService
	NotificationInbox             NotificationInboxService
	CompatConnectInfo             CompatConnectInfoService
	AdminCatalogTransfer          AdminCatalogTransferService
	AdminCatalogSearch            AdminCatalogSearchService
	AdminSettingsChecks           AdminSettingsCheckService
	ChatGPT                       ChatGPTService
	AdminAIProviders              AdminAIProviderService
	AdminSettingsInspection       AdminSettingsInspectionService
	AdminResourceSampler          AdminResourceSampler
	AdminTaskJobs                 AdminTaskJobsService
	AdminStorageTransition        AdminStorageTransitionService
	AdminCatalogSources           AdminCatalogSourcesService
	AdminFilesystem               AdminFilesystemService
	AdminTaskMetrics              AdminTaskMetricsService
	AdminSubtitleJobs             AdminSubtitleJobReader
	AdminSubtitleJobControl       AdminSubtitleJobControl
	AdminTasks                    AdminTaskService
	AdminTaskHistory              AdminTaskHistoryService
	Devices                       DeviceLoginService
	Sessions                      SessionService
	// SecondFactors is nil on a server that cannot offer two-step sign-in.
	SecondFactors SecondFactorService
	// SecondFactorResets turns another account's two-step sign-in off; nil
	// with SecondFactors.
	SecondFactorResets SecondFactorResetService
	// AppSignIns is the server's own sign-in page for apps; nil when the
	// server cannot offer two-step sign-in or OAuth handshakes.
	AppSignIns AppSignInService
	// PluginLaunch mints the plugin access cookie token (*handlers.AuthHandler).
	PluginLaunch    PluginLaunchService
	OAuth           OAuthService
	BucketRateLimit func(string) func(http.Handler) http.Handler
	// AccountRateLimit spends an account's share of a rate-limit budget
	// that is keyed by account (ratelimit.Middleware.AllowEndpointAccount):
	// the handler calls it once it knows whose request it is. Nil leaves
	// such an operation limited by address only.
	AccountRateLimit      func(ctx context.Context, bucket string, accountID int) ratelimit.AllowResult
	Markers               MarkerService
	AdminSections         AdminSectionService
	AdminPolicy           AdminPolicyService
	AdminCollections      AdminCollectionService
	AdminCollectionGroups AdminCollectionGroupService
	WebhookSync           WebhookSyncService
	WebhookSyncManagement WebhookSyncManagementService
	SubtitleProviders     SubtitleProviderStatusService
	SubtitleAI            SubtitleAIStatusService
	SubtitleReads         SubtitleReadService
	SubtitleDownloads     SubtitleDownloadService
	SubtitleUploads       SubtitleUploadService
	SubtitleSync          SubtitleSyncAPI
	AdminSettingsWrite    AdminSettingsWriteService
	AdminSignInRisk       AdminSignInRiskService
	PluginContent         PluginContentService
	SubtitleAICancel      SubtitleAICancelService
	SubtitleAICreate      SubtitleAICreateService
	Playback              PlaybackService
	PlaybackRemote        RemotePlaybackService
	PlaybackMedia         *PlaybackMediaHandlers
	// SubtitleFonts is the installed font collection subtitle clients may read;
	// nil serves none.
	SubtitleFonts *subtitlefont.CJK
	// Auth is the bearer/API-key gate shared with the v1 router.
	Auth *apimw.AuthMiddleware
	// ViewerAccess resolves the declared profile into a viewer scope.
	ViewerAccess *apimw.ViewerAccessMiddleware
	// HouseholdProfile refuses a request without X-Profile-Id when the
	// account has a PIN-protected or access-restricted profile
	// (apimw.HouseholdProfileGate). Operations declaring
	// HouseholdProfileGate run it after viewer access and fail closed when
	// it is not wired.
	HouseholdProfile func(http.Handler) http.Handler
	// ActingAdmin decides admin-through-primary-profile. The acting_admin
	// class gate enforces it, and operations outside that class that widen
	// what an admin sees read it through apimw.ActingAdmin.
	ActingAdmin apimw.ActingAdminDecider
	// PermissionGates maps a permission name (policy.Permission* constants)
	// to the gate that enforces it.
	PermissionGates map[string]func(http.Handler) http.Handler
	// PermissionLibraryGates maps a permission name to the gate an operation
	// with Operation.LibraryScoped runs instead: it judges the caller with no
	// target item and records the libraries the handler must hold to.
	PermissionLibraryGates map[string]func(http.Handler) http.Handler
	// DemoSettings reads the demo.enabled setting; nil means demo mode is
	// never on.
	DemoSettings apimw.DemoSettingsReader
	// CatalogSettings reads the server settings catalog reads consult per
	// request (catalog.scope_versions_to_library); nil means every default.
	CatalogSettings CatalogSettingsReader
	// RatingSources decides which external ratings cards and title pages
	// show; nil shows IMDb and TMDB only.
	RatingSources *ratingsources.Policy
	// RateLimit is the generic authenticated-route limiter.
	RateLimit func(http.Handler) http.Handler
	// CursorSecret keys pagination cursors. It must be shared by every replica
	// (the JWT secret is); empty means a per-process random key.
	CursorSecret []byte

	// The services the pilot operations call. Each is the same value the
	// corresponding v1 handler calls, so the two surfaces read and write one
	// store. A nil service makes its operations answer 503
	// dependency_unavailable rather than disappear.

	// Accounts answers setup status and the current account
	// (*handlers.AuthHandler).
	Accounts AccountService
	// Progress lists watch progress (*handlers.ProgressHandler).
	Progress          ProgressService
	ProgressBootstrap ProgressBootstrapService
	// History lists and removes watch history
	// (*handlers.PersonalDataHandler).
	History        HistoryService
	Wrapped        WrappedService
	DeviceSettings DeviceSettingsService
	// Watch answers watch detail and marks items watched
	// (*handlers.ItemsHandler).
	Watch WatchService
	// Trickplay reads published seek-bar previews (*trickplay.Reader).
	Trickplay TrickplayService
	// AdminTrickplay reports and regenerates seek-bar previews
	// (*trickplay.Admin).
	AdminTrickplay AdminTrickplayService
	// Profiles applies profile updates (*handlers.ProfileHandler).
	Profiles ProfileService
	// Libraries answers which library identifiers exist
	// (*catalog.FolderRepository); updateProfile validates an allowlist
	// against it so an unknown id is a 422 rather than a foreign-key 500.
	Libraries LibraryService
	// AdminUsers lists accounts for administrators (*handlers.AdminHandler).
	AdminUsers           AdminUserService
	AdminAccounts        AdminAccountService
	AdminLoginSessions   AdminLoginSessionService
	AdminAccountActivity AdminAccountActivityService
	AdminAccountSettings AdminAccountSettingsService
	AdminAccessGroups    AdminAccessGroupService
	// AdminPlaybackHistory pages the finalized playback log for administrators (*handlers.AdminHandler).
	AdminPlaybackHistory AdminPlaybackHistoryService
	// AdminAccountDevices lists one account's devices (*handlers.AdminHandler).
	AdminAccountDevices AdminAccountDeviceService
	// AdminWatchSummary totals one account's finalized plays (*handlers.AdminHandler).
	AdminWatchSummary AdminWatchSummaryService
	// AdminAccountDownloads reads one account's managed downloads and series
	// monitors (*downloads.Service).
	AdminAccountDownloads AdminAccountDownloadService
	// AdminRequestUsage reports one account's request quota use
	// (*requests.Service).
	AdminRequestUsage AdminRequestUsageService
	// SettingsContract answers the settings capability document
	// (*handlers.SettingValuesHandler).
	SettingsContract SettingsContractService
	// Settings answers overlay defaults and device-scoped settings
	// (*handlers.SettingsHandler).
	Settings SettingsService
	// PluginSettings answers per-installation user plugin settings
	// (*handlers.PluginHandler).
	PluginSettings PluginSettingsService
	// SettingValues answers the explicit and effective setting values of the
	// settings contract (*handlers.SettingValuesHandler).
	SettingValues SettingValuesService
	// AudioPreferences reads and writes per-series audio preferences
	// (*handlers.AudioPrefHandler).
	AudioPreferences AudioPreferenceService
	// LibraryPlaybackPreferences reads and writes per-library playback
	// preferences (*handlers.LibraryPlaybackPrefHandler).
	LibraryPlaybackPreferences LibraryPlaybackPreferenceService
	// SubtitlePreferences reads and writes per-series subtitle preferences
	// (*handlers.SubtitlePrefHandler).
	SubtitlePreferences SubtitlePreferenceService
	// LibraryAdmin manages libraries for administrators
	// (*handlers.LibraryHandler).
	LibraryAdmin LibraryAdminService
	LibraryJobs  LibraryJobService
	// LibraryMonitoring reads real-time library monitoring status
	// (*librarymonitor.StatusReader).
	LibraryMonitoring LibraryMonitoringService
	// LibrarySections answers a library's sections to viewers
	// (*handlers.SectionHandler).
	LibrarySections LibrarySectionService
	// LibraryCollections answers a library's collections to viewers
	// (*handlers.LibraryCollectionHandler).
	LibraryCollections LibraryCollectionService
	// Calendar answers the airing calendar (*handlers.CalendarHandler).
	Calendar CalendarService
	// HomeDismissals records and clears home-card dismissals
	// (*handlers.HomeDismissalHandler).
	HomeDismissals HomeDismissalService
	// HomeSections answers the home page to viewers
	// (*handlers.SectionHandler).
	HomeSections HomeSectionService
	// UserStateMarker identifies the local event stream position and the
	// viewer's access before a Home read (*handlers.EventsHandler).
	UserStateMarker func(ctx context.Context, userID int, profileID string) string
	// Recipes answers the section recipe gallery (*handlers.RecipeHandler).
	Recipes RecipeService
	// SeasonalThemes is the holiday catalog listSeasonalThemes serves; nil
	// serves recipes.SeasonalThemes. Contract fixtures pass their own so the
	// committed bodies name no real list hosts.
	SeasonalThemes []recipes.SeasonalTheme
	// PersonalLists reads and edits a profile's favorites
	// (*handlers.PersonalDataHandler).
	PersonalLists PersonalListService
	// NotInterested reads and edits a profile's Not interested marks
	// (*handlers.PersonalDataHandler).
	NotInterested NotInterestedService
	// TitleAllowances keeps the movies, series and collections a household's
	// primary profile allowed limited profiles above their maturity limits
	// (*handlers.TitleAllowanceHandler).
	TitleAllowances TitleAllowanceService
	// WatchlistTitles keeps a profile's watchlist entries for titles the
	// library doesn't have (*handlers.PersonalDataHandler).
	WatchlistTitles WatchlistTitleService
	// TV reports the TV channels capability and gates the /tv operations
	// (*handlers.TVSettingsHandler).
	TV TVCapabilityService
	// AdminTVSettings serves the server's TV settings
	// (*handlers.TVSettingsHandler).
	AdminTVSettings AdminTVSettingsService
	// AdminTVAccess serves Live TV allowances and the access explanation
	// (*handlers.TVAdminHandler).
	AdminTVAccess AdminTVAccessService
	// TVViewer serves one profile's projection of the TV channels: its
	// collections, channels, guide and programs (*handlers.TVViewerHandler).
	TVViewer TVViewerService
	// TVHomeRows serves the On Now rows on Home, the administrator's and each
	// profile's (*handlers.TVHomeRowsHandler).
	TVHomeRows TVHomeRowsService
	// TVLive holds one profile's live TV sessions. Nil in a build without the
	// live core; every live session route then answers 501.
	TVLive TVLiveService
	// ForwardTVLive delivers a request on the live TV owner. False and
	// no error means this process owns it and the local handler runs.
	ForwardTVLive func(http.ResponseWriter, *http.Request) (bool, error)
	// AdminTVSources, AdminTVGuide and AdminTVStreams are the admin side of
	// live channels, each nil when its part of the live core was not built.
	AdminTVSources livetv.SourceAdmin
	AdminTVGuide   livetv.GuideAdmin
	AdminTVStreams livetv.StreamAdmin
	// AdminTVLiveHistory reads the live history for the admin insights; nil
	// when the live core's history part was not built.
	AdminTVLiveHistory livetv.LiveHistoryReader
	// TVLiveBufferDefault is the administrator's default of the
	// tv.live_buffer_seconds setting, in seconds.
	TVLiveBufferDefault func(context.Context) int
	// AdminTVPerformance reads how live channels play and sets where their
	// viewers start; nil answers 501.
	AdminTVPerformance AdminTVPerformanceService
	// AdminTVJobs keeps the refresh jobs the source and guide parts start.
	AdminTVJobs livetv.Jobs
	// TVLiveDelivery gives the handler of the live delivery paths
	// (livetv.DeliveryPrefix), or nil while no delivery part is in the build.
	// It is asked on each request.
	TVLiveDelivery func() http.Handler
	// TVLiveFetch checks a request on those paths before it is served here
	// or sent to the server that holds the channel. An error is a grant this
	// installation did not issue; a wait is for a session that has spent its
	// budget of requests. Only the viewer-facing server returns the verified
	// session ID. Nil checks nothing.
	TVLiveFetch func(*http.Request) (viewerSessionID string, wait time.Duration, err error)
	// ObserveTVLiveSegment measures segment bytes sent to the viewer, whether
	// this server holds the channel or forwards the request to its owner.
	ObserveTVLiveSegment func(http.Handler) http.Handler
	// ObserveTVLiveStream is that for the stream of a direct session.
	ObserveTVLiveStream func(http.Handler) http.Handler
	// TVChannelLogos gives the service of the logos live sources name, or
	// nil while the live core's logo part is not in the build. It is asked
	// on each request.
	TVChannelLogos func() TVChannelLogoService
	// TVProgramImages gives the service of the images guides name for
	// their programs, or nil while the live core's guide part is not in the
	// build. It is asked on each request.
	TVProgramImages func() TVChannelLogoService
	// AdminTV authors the server's TV lineup: channels, schedule rules,
	// collections and collection grants (*handlers.TVAdminHandler).
	AdminTV AdminTVService
	// WatchlistRequests gates the watchlist title operations and applies
	// watchlist requests (*requests.Service).
	WatchlistRequests WatchlistRequestService
	// Ratings reads and edits a profile's ratings (*handlers.RatingsHandler).
	Ratings RatingService
	// Recommendations answers the profile-scoped recommendation reads
	// (*handlers.RecommendationsHandler).
	Recommendations RecommendationService
	// ProfileSections reads and writes a profile's home-row overrides
	// (*handlers.SectionHandler).
	ProfileSections ProfileSectionService
	// AdminProfileSections reads and writes any account's profile page
	// layouts for an administrator (*handlers.SectionHandler).
	AdminProfileSections AdminProfileSectionService
	// Requests serves media requests and the discovery surface
	// (*requests.Service).
	AdminSubtitleInspection AdminSubtitleInspectionService
	AdminRequests           handlers.RequestService
	Requests                MediaRequestService
	RequestLifecycle        RequestLifecycleService
	WatchProviders          WatchProviderService
	HistoryImports          HistoryImportService
	AdminHistoryImports     AdminHistoryImportService
	AdminSubtitleList       AdminSubtitleListService
	AdminSubtitleMetadata   AdminSubtitleMetadataService
	AdminSubtitleBytes      AdminSubtitleBytesService
	AdminSubtitleDelete     AdminSubtitleDeleteService
	AdminAPIKeys            AdminAPIKeyService
	PersonalAPIKeys         PersonalAPIKeyService
	// AppKeys stores app keys; nil reports the capability not_configured.
	AppKeys AppKeyService
	// AdminAppKeys lists and revokes another account's app keys; nil leaves
	// those operations not configured and the account capability app_keys
	// false.
	AdminAppKeys AdminAppKeyService
	// ProfileSet applies and reads profile sets; nil reports the capability
	// not_configured.
	ProfileSet ProfileSetService
	// ProfileSetEdits lists and clears the edits made on this server to an
	// account's profiles from a set; nil leaves those admin operations not
	// configured and the account capability profile_set_edits false.
	ProfileSetEdits  ProfileSetEditsService
	PolicyCapability PolicyCapabilityService
	Branding         BrandingService
	OverlayImages    OverlayImageService
	CustomOverlays   CustomOverlayService
	ArtworkStore     blobstore.Store
	ArtworkBackend   string
	ArtworkSigner    *artworkurl.Signer
	ArtworkRepair    ArtworkRepairService
	// PresetAvatars signs and reads the bundled profile pictures.
	PresetAvatars *profileavatar.PresetImages
	// ItemPosters mints and checks the admin poster URLs (admin session rows,
	// listAdminCatalogItems) that getItemPoster serves.
	ItemPosters                        *artworkurl.ItemPosters
	ItemPosterSource                   ItemPosterSource
	RemotePosters                      RemotePosterFetcher
	AdminInviteCodes                   AdminInviteCodeService
	Invitations                        InvitationService
	PasswordResets                     PasswordResetService
	SignInLinks                        SignInLinkService
	AdminSubtitleProviderConfiguration AdminSubtitleProviderConfigurationService
	// PersonalCollections manages a profile's own collections and groups
	// (*handlers.CollectionHandler).
	PersonalCollections PersonalCollectionService
	// CollectionImports creates synced collections from external lists and
	// searches MDBList (*handlers.UserCollectionImportHandler).
	CollectionImports CollectionImportService
	// ScheduleZone reports the time zone cron collection schedules run in on
	// this node; nil reads the process's local zone. Fixtures pin it.
	ScheduleZone func() CollectionScheduleTimeZone
	// CatalogAccess resolves a viewer's access filter (*handlers.ItemsHandler);
	// every catalog read needs it alongside its own seam.
	CatalogAccess CatalogAccessService
	// CatalogBrowse pages and facets the catalog (*handlers.CatalogHandler).
	CatalogBrowse CatalogBrowseService
	// CatalogItems answers item, season, and episode reads
	// (*handlers.CatalogResourceHandler).
	CatalogItems CatalogItemService
	// WatchCompanion answers the Watch Companion's reads
	// (*handlers.CatalogResourceHandler); nil when the server cannot serve it.
	WatchCompanion WatchCompanionService
	// WatchRecaps answers the Watch Companion's recaps
	// (*handlers.WatchCompanionHandler); nil while recaps are not wired.
	WatchRecaps WatchRecapService
	// UnderstoryEnabled reads the live understory.enabled setting;
	// nil reads as off.
	UnderstoryEnabled func() bool
	// CatalogTrailers answers the trailer capability and refresh action
	// (*handlers.ItemsHandler).
	CatalogTrailers CatalogTrailerService
	// Shuffles starts and advances shuffles (*shuffle.Service).
	Shuffles ShuffleAPI
	// MetadataAI answers the metadata AI capability and the on-view
	// translation action (*handlers.MetadataAIHandler).
	MetadataAI MetadataAIService
	// People answers person search, detail, and refresh
	// (*handlers.PeopleHandler).
	People PeopleService
	// LiteraryWorks answers literary works (*handlers.LiteraryWorkHandler).
	LiteraryWorks LiteraryWorkService
	// BoxSets answers box set search and detail (*handlers.CatalogHandler).
	BoxSets BoxSetService
	// ItemCollections answers a title page's "Also in" row
	// (*handlers.ItemCollections).
	ItemCollections ItemCollectionService

	// bodyReadTimeout overrides BodyReadTimeout; tests use it to exercise the
	// 408 boundary without waiting for the production deadline.
	bodyReadTimeout time.Duration
	// uploadPartReadTimeout overrides the backup upload part's read
	// deadline, for the same reason.
	uploadPartReadTimeout time.Duration
	// Now is the server's clock for an operation that reports it; time.Now
	// when nil. Tests fix it.
	Now func() time.Time

	// testRegister registers probe operations; tests only.
	testRegister func(*Registry)
	// probeSchemas lets testRegister run against the shared base schemas,
	// adding only the probes' own types, for tests that neither inspect nor
	// mutate the schema map. Building every base schema again costs about
	// 200 ms per handler.
	probeSchemas bool
}

// sealedHandler is what NewHandler hands out: the finished router behind an
// unexported field and a ServeHTTP method, nothing else, so no assertion or
// type switch recovers a registration surface from it (see
// docs/architecture/api-contract.md, "Legacy native route inventory"). Do not
// embed http.Handler here: embedding exports the field and promotes its
// methods.
type sealedHandler struct {
	h http.Handler
}

func (s sealedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.h.ServeHTTP(w, r) }

// NewHandler builds the v2 listener. It returns a sealed http.Handler, never
// the chi surface; the route inventory checks this shape.
func NewHandler(deps Dependencies) http.Handler {
	return sealedHandler{h: newChiRouter(deps)}
}

// newChiRouter is the v2 listener's registration surface. The route inventory
// walks this function: the router is handed to the Huma adapter exactly once,
// and every operation registered through the Registry is described by
// contracts/api/v2/openapi.json rather than by an inventory row.
func newChiRouter(deps Dependencies) chi.Router {
	r := chi.NewRouter()
	r.Use(requestID)
	r.Use(observe)
	// SameOrigin operations are known once registration below finishes,
	// before the router serves a request.
	var sameOrigin func(string) bool
	r.Use(crossOrigin(func(path string) bool { return sameOrigin(path) }))
	r.Use(dropDelegationPattern)
	r.Use(joinPreconditionFields)
	r.Use(rejectMalformedDeviceHeader)
	r.Use(withRequest)
	if deps.ActingAdmin != nil {
		r.Use(apimw.ProvideActingAdmin(deps.ActingAdmin))
	}
	r.NotFound(notFound)

	newConfig := runtimeHumaConfig
	fromSnapshot := true
	switch {
	case deps.testRegister != nil && deps.probeSchemas:
		newConfig = probeHumaConfig
	case deps.testRegister != nil:
		// Test callbacks register extra routes and may inspect or mutate the
		// schema map, so build them against a fresh uncached Huma registry and
		// keep runtimeSchemaRegistry strictly read-only.
		newConfig = humaConfig
		fromSnapshot = false
	}
	api := humachi.New(r, newConfig())
	var routeSnapshot []streamtelemetry.WalkedRoute
	if deps.ObserveRoutes != nil {
		api = huma.NewAPI(newConfig(), &routeSnapshotAdapter{Adapter: api.Adapter(), routes: &routeSnapshot})
	}
	api.UseMiddleware(bufferStructuredResponse, observeOperation, defaultHeaders, deprecationHeaders, classGate(deps), observeIdentity, normalizeAccept, encodingGuard, mediaTypeGuard, queryGuard)

	reg := &Registry{api: api, deps: deps, fromSnapshot: fromSnapshot}
	registerAll(reg)
	if deps.testRegister != nil {
		deps.testRegister(reg)
	}
	sameOrigin = reg.sameOriginPath
	// After registration: the 405 answer names the methods the registry
	// declared for the matched path, which is only known once every operation
	// is in.
	r.MethodNotAllowed(reg.methodNotAllowed)
	if deps.ObserveRoutes != nil {
		deps.ObserveRoutes(routeSnapshot)
	}
	if fromSnapshot {
		releaseDocs(api.OpenAPI())
	}

	return r
}

// humaConfig is the framework configuration the contract ratifies. Nothing
// here is a Huma default accepted implicitly; each choice is locked by a test
// in router_test.go. AllowAdditionalPropertiesByDefault and
// FieldsOptionalByDefault must remain unset while runtimeSchemaRegistry wraps
// this config, because Huma only forwards those options to its own unexported
// mapRegistry type.
func humaConfig() huma.Config {
	return huma.Config{
		OpenAPI: &huma.OpenAPI{
			OpenAPI: "3.1.0",
			Info:    &huma.Info{Title: "Silo API", Version: fmt.Sprintf("%d", APIMajor)},
			Components: &huma.Components{
				Schemas: huma.NewMapRegistry("#/components/schemas/", nativeSchemaName),
				SecuritySchemes: map[string]*huma.SecurityScheme{
					securitySchemeBearer: {
						Type:        "http",
						Scheme:      "bearer",
						Description: bearerAuthDescription,
					},
				},
			},
			// The document lists only the request media types the listener
			// accepts; GenerateOpenAPI builds the canonical contract document
			// from humaConfig, while newChiRouter uses runtimeHumaConfig with
			// fromSnapshot so request validation agrees without repeating
			// base-only documentation passes.
			OnAddOperation: []huma.AddOpFunc{documentAcceptedRequestMediaTypes},
		},
		// Built-in spec, docs and schema routes are disabled: Silo serves the
		// committed artifact (getOpenAPIDocument) and bundled viewer itself.
		OpenAPIPath: "",
		DocsPath:    "",
		SchemasPath: "",
		// The "json" alias is what Huma's marshaller resolves the
		// application/problem+json suffix to; normalizeAccept keeps a bare
		// `Accept: json` from selecting it.
		Formats:       map[string]huma.Format{mediaTypeJSON: huma.DefaultJSONFormat, "json": huma.DefaultJSONFormat},
		DefaultFormat: mediaTypeJSON,
		// An unacceptable Accept is 406, never a silent fallback.
		NoFormatFallback: true,
		// An undeclared query parameter is a validation failure.
		RejectUnknownQueryParameters: true,
		// The schema-link transformer is absent: no $schema member, no links.
		Transformers: []huma.Transformer{problemTransformer},
	}
}

// documentAcceptedRequestMediaTypes drops every request media type the
// framework documented that mediaTypeGuard would answer with 415. Huma
// documents a RawBody member as application/octet-stream even when the
// operation also declares a structured Body (updateProfile reads the raw
// document only for its omitted-versus-null rule), and the listener accepts
// application/json and, on an operation declaring a multipart form,
// multipart/form-data alone. A multipart body is always required: the form
// is the whole request, and an absent one is the 415 the guard documents. It runs after Huma has built the request body and
// before the operation reaches the document, so the schema Huma derived for
// validation is untouched.
func documentAcceptedRequestMediaTypes(oapi *huma.OpenAPI, op *huma.Operation) {
	if op.RequestBody == nil {
		return
	}
	for mediaType := range op.RequestBody.Content {
		if !requestMediaTypeOK(mediaType) {
			delete(op.RequestBody.Content, mediaType)
		}
	}
	if media := op.RequestBody.Content[mediaTypeMultipart]; media != nil {
		op.RequestBody.Required = true
		nameMultipartForm(oapi, op, media)
	}
}

// nameMultipartForm moves the form schema Huma derived for a multipart
// operation into components under the form type's name and leaves a
// reference in its place, as every other request schema is named. The
// framework's own "file required" check reads the inline schema, so the
// operation checks the part itself.
func nameMultipartForm(oapi *huma.OpenAPI, op *huma.Operation, media *huma.MediaType) {
	name, _ := op.Metadata[metaFormSchema].(string)
	if name == "" || media.Schema == nil || media.Schema.Ref != "" {
		return
	}
	if reg, ok := oapi.Components.Schemas.(interface{ claimBaseFormSchema(string) bool }); ok {
		if reg.claimBaseFormSchema(name) {
			media.Schema = &huma.Schema{Ref: schemaRefPrefix + name}
			return
		}
	}
	schemas := oapi.Components.Schemas.Map()
	if prev, taken := schemas[name]; taken && prev != media.Schema {
		panic(fmt.Sprintf("apiv2: %s: form schema name %q is already registered", op.OperationID, name))
	}
	media.Schema.AdditionalProperties = false
	schemas[name] = media.Schema
	media.Schema = &huma.Schema{Ref: "#/components/schemas/" + name}
}

// requestID exposes the canonical request ID. Under the API listener,
// apimw.RequestID has already stored a server-generated one in the context;
// it is reused verbatim so the request log, activity log and the problem
// `instance` all name the same request. Standalone (tests), one is minted
// with the same generator. A client-supplied X-Request-Id is never adopted
// anywhere in either chain.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := chimw.GetReqID(r.Context())
		if id == "" {
			id = apimw.NewRequestID()
			r = r.WithContext(context.WithValue(r.Context(), chimw.RequestIDKey, id))
		}
		// Set through the map to keep the contract's spelling (X-Request-ID);
		// Header.Set would canonicalize it.
		w.Header()[RequestIDHeader] = []string{id}
		next.ServeHTTP(w, r)
	})
}

// joinPreconditionFields folds repeated If-Match and If-None-Match header
// lines into one comma-separated value (RFC 9110 5.3: a recipient may combine
// list-based fields in order). Huma binds a header input from Header.Get,
// which returns the first line only, so without this a second line would be
// silently dropped and the precondition evaluated against half the list.
func joinPreconditionFields(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, field := range []string{ifMatchField, ifNoneMatchField} {
			vs, present := r.Header[textproto.CanonicalMIMEHeaderKey(field)]
			if !present {
				continue
			}
			joined := strings.Join(vs, ", ")
			if strings.TrimSpace(joined) == "" {
				// Huma binds a header to a string, where a present but
				// empty field is indistinguishable from an absent one. The
				// RFC #-list rule makes the empty field an empty list that
				// matches nothing (412), not a missing precondition (428),
				// so it is rewritten to a spelling the parser sees as empty.
				joined = emptyETagList
			}
			r.Header.Set(field, joined)
		}
		next.ServeHTTP(w, r)
	})
}

// dropDelegationPattern removes the API listener's wildcard pattern from the
// chi route context so the request logger and activity log see the operation
// path, not "/api/v2/*" joined with it.
func dropDelegationPattern(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rctx := chi.RouteContext(r.Context()); rctx != nil {
			if n := len(rctx.RoutePatterns); n > 0 && rctx.RoutePatterns[n-1] == DelegationPattern {
				rctx.RoutePatterns = rctx.RoutePatterns[:n-1]
			}
		}
		next.ServeHTTP(w, r)
	})
}

// bufferResponse holds the response until the operation has finished, then
// writes it in one go. That is what makes three contract rules hold:
//
//   - a panic anywhere, including Huma's own marshal failure after the status
//     would already have been sent, becomes the internal_error problem with no
//     detail leakage;
//   - the operation's own status and body are written even once the request
//     context is canceled, because net/http cancels it for a client that only
//     half-closed as well as one that left; writing nothing would reach a
//     reading client as net/http's empty 200;
//   - a problem — including the 408 for a body-read timeout, which net/http
//     also reports as a canceled context — is still delivered.
//
// Structured responses are bounded JSON documents, so buffering them is
// cheap; raw media and streams are not served through Huma.
// bufferStructuredResponse confines buffering and JSON panic recovery to Huma
// operations. Raw registrations preserve the original streaming writer.
func bufferStructuredResponse(ctx huma.Context, next func(huma.Context)) {
	r, w := humachi.Unwrap(ctx)
	bufferResponse(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next(humachi.NewContext(ctx.Operation(), r, w))
	})).ServeHTTP(w, r)
}

func bufferResponse(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bw := &bufferedWriter{w: w, retirement: make(http.Header)}
		r = r.WithContext(context.WithValue(r.Context(), retirementHeadersKey{}, bw.retirement))
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
					panic(rec)
				}
				logHandlerPanic(r, rec)
				bw.discard()
				writeProblem(bw, r, NewProblem(TypeInternalError, "An unexpected error occurred."))
			}
			bw.flush()
		}()
		next.ServeHTTP(bw, r)
	})
}

type bufferedWriter struct {
	w          http.ResponseWriter
	status     int
	body       bytes.Buffer
	flushed    bool
	retirement http.Header
}

func (b *bufferedWriter) Header() http.Header { return b.w.Header() }

func (b *bufferedWriter) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

// Unwrap lets huma.SetReadDeadline and http.ResponseController reach the
// connection.
func (b *bufferedWriter) Unwrap() http.ResponseWriter { return b.w }

// discard drops the failed response and restores only the listener's request
// ID and cross-origin headers, so a page on another origin can still read the
// problem, and the operation's declared retirement values, captured before
// downstream middleware can replace them.
func (b *bufferedWriter) discard() {
	b.status = 0
	b.body.Reset()
	h := b.w.Header()
	// Indexed directly, not through Get, so the request ID keeps its exact
	// contract spelling.
	kept := make(http.Header)
	for _, name := range []string{RequestIDHeader, "Access-Control-Allow-Origin", "Access-Control-Expose-Headers"} {
		if values := h[name]; len(values) > 0 {
			kept[name] = values
		}
	}
	clear(h)
	maps.Copy(h, kept)
	maps.Copy(h, b.retirement)
}

// flush writes the buffered response whether or not the request context has
// ended (see bufferResponse). A client that has really gone never reads the
// bounded body, and observe records the request by what was written.
func (b *bufferedWriter) flush() {
	if b.flushed {
		return
	}
	b.flushed = true
	if b.status == 0 {
		b.status = http.StatusOK
	}
	if b.status == http.StatusNotModified || b.status == http.StatusNoContent {
		// No body travels with these statuses, so no representation header
		// describes one; Huma negotiates Content-Type before it knows. A
		// HEAD body is not cleared here: net/http's ResponseWriter discards
		// it on a real connection (after counting it for Content-Length),
		// so the listener leaves that to the server.
		b.w.Header().Del("Content-Type")
		b.body.Reset()
	} else if b.w.Header().Get("Content-Length") == "" {
		// The whole body is known, so it goes out unchunked, and the
		// listener's compressor can leave a body too short to gain identity.
		b.w.Header().Set("Content-Length", strconv.Itoa(b.body.Len()))
	}
	b.w.WriteHeader(b.status)
	_, _ = b.w.Write(b.body.Bytes())
}

func notFound(w http.ResponseWriter, r *http.Request) {
	writeProblem(w, r, NewProblem(TypeNotFound, "No operation is registered at this path."))
}

// methodNotAllowed answers a matched path with an unsupported method. chi does
// not hand the allowed set to a custom handler, so it is recomputed from the
// registry's declared rows: RFC 9110 requires Allow on a 405.
func (reg *Registry) methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	p := NewProblem(TypeMethodNotAllowed, "The method is not supported at this path.")
	methods := reg.AllowedMethods(r.URL.Path)
	if len(methods) == 0 {
		methods = pluginContentAllowedMethods(r.URL.Path)
	}
	if allow := strings.Join(methods, ", "); allow != "" {
		p = p.WithHeader("Allow", allow)
	}
	writeProblem(w, r, p)
}

// The pilot services are narrow slices of the v1 handlers: each method is
// the business logic the v1 handler runs after parsing its request, so v2
// cannot drift from v1 in what it reads or writes. A *handlers.APIError is
// mapped onto the problem type of its status; any other error is 500.

// AccountService is the slice of *handlers.AuthHandler the account and setup
// operations use.
type AccountService interface {
	AccountPasswordCapability(context.Context, *auth.Claims, string) (handlers.AccountPasswordCapabilityView, error)
	AuthorizePasswordChange(context.Context, *auth.Claims, string) error
	ChangePassword(ctx context.Context, claims *auth.Claims, currentPassword, newPassword string, signOutOtherSessions bool) error
	// AddPassword gives the caller's account, which has no password, its
	// first one, for the profile the route checked (addAccountPassword).
	AddPassword(ctx context.Context, claims *auth.Claims, acting auth.ActingProfile, newPassword string) error
	NeedsSetup(ctx context.Context) (bool, error)
	SetupWizardCompleted(ctx context.Context) (bool, error)
	CurrentUser(ctx context.Context, claims *auth.Claims) (handlers.UserView, error)
	OAuthUserView(ctx context.Context, user *models.User) handlers.UserView
}

// ProgressService is the slice of *handlers.ProgressHandler the progress
// operations use.
type ProgressService interface {
	ListProgressPage(ctx context.Context, userID int, profileID string, status string, libraryID int, after *userstore.ProgressKey, limit int) ([]userstore.WatchProgress, bool, error)
	SyncProgress(ctx context.Context, userID int, profileID string, updates []handlers.ProgressSyncUpdate) ([]handlers.ProgressSyncResultView, error)
}

// ProfileService is the slice of *handlers.ProfileHandler the profile
// operations use.
type ProfileService interface {
	ListProfiles(ctx context.Context, userID int) (handlers.ProfileListView, error)
	GetProfile(ctx context.Context, userID int, profileID string) (handlers.ProfileView, error)
	CreateProfile(ctx context.Context, cmd handlers.ProfileCreateCommand) (handlers.ProfileView, error)
	UpdateProfile(ctx context.Context, cmd handlers.ProfileUpdateCommand) (handlers.ProfileView, error)
	DeleteProfile(ctx context.Context, cmd handlers.ProfileDeleteCommand) error
	ListHouseholdSessions(ctx context.Context, q handlers.HouseholdSessionsQuery) ([]handlers.PlaybackSessionView, error)
	VerifyPIN(ctx context.Context, cmd handlers.ProfileVerifyPINCommand) (handlers.ProfileVerification, error)
	UploadAvatar(ctx context.Context, up handlers.ProfileAvatarUpload) (handlers.ProfileView, error)
	DeleteAvatar(ctx context.Context, cmd handlers.ProfileAvatarDeleteCommand) (handlers.ProfileView, error)
}

// ProfileSectionService is the slice of *handlers.SectionHandler the
// profile section-override operations use.
type ProfileSectionService interface {
	ListProfileOverrides(ctx context.Context, q handlers.SectionOverridesQuery) ([]userstore.SectionOverride, error)
	SaveProfileOverrides(ctx context.Context, q handlers.SectionOverridesQuery, listed []string, writes []handlers.SectionOverrideWrite) error
	ResetProfileOverrides(ctx context.Context, q handlers.SectionOverridesQuery) error
	ResolveProfileSectionSettings(ctx context.Context, userID int, profileID, scope string, libraryID *int, filter mediacatalog.AccessFilter) ([]sections.ResolvedSection, error)
	GetProfileSectionBaseline(ctx context.Context, userID int, scope string, libraryID *int) (handlers.ProfileSectionBaseline, error)
}

// LibraryService is the slice of *catalog.FolderRepository updateProfile
// uses to validate a library allowlist before the store sees it.
type LibraryService interface {
	// ExistingIDs returns the subset of ids that name a library.
	ExistingIDs(ctx context.Context, ids []int) ([]int, error)
}

// AdminUserService is the slice of *handlers.AdminHandler listAdminUsers uses.
type AdminUserService interface {
	ListAdminUsersPage(ctx context.Context, afterID, limit int, identity string) ([]handlers.AdminUserView, bool, error)
}

// SettingsContractService is the slice of *handlers.SettingValuesHandler
// getSettingsContractCapabilities uses.
type SettingsContractService interface {
	Capabilities(ctx context.Context) (handlers.SettingsCapabilitiesView, error)
}

// SettingsService is the slice of *handlers.SettingsHandler the overlay and
// subtitle-appearance operations use.
type SettingsService interface {
	OverlayConfig(ctx context.Context) handlers.OverlayConfigView
	EffectiveSubtitleAppearance(ctx context.Context, userID int, profileID string, device handlers.DeviceMetadata) (handlers.EffectiveSubtitleAppearanceView, error)
	SetDeviceSetting(ctx context.Context, cmd handlers.DeviceSettingCommand, value string) error
	DeleteDeviceSetting(ctx context.Context, cmd handlers.DeviceSettingCommand) error
}

// PluginSettingsService is the slice of *handlers.PluginHandler the plugin
// settings operations use.
type PluginSettingsService interface {
	ListUserPluginSettings(ctx context.Context) ([]handlers.PluginUserSettingsView, error)
	GetUserPluginSettings(ctx context.Context, userID, installationID int) (handlers.PluginUserSettingsDetailView, error)
	SetUserPluginSettings(ctx context.Context, userID, installationID int, values map[string]string) error
}

// SettingValuesService is the slice of *handlers.SettingValuesHandler the
// setting value operations use: the request-free core of the v1 values API.
type SettingValuesService interface {
	ContractRevision() int
	GetSettingValue(ctx context.Context, userID int, req handlers.SettingIdentityRequest) (handlers.SettingValueView, error)
	ListSettingValues(ctx context.Context, userID int, keys []string, req handlers.SettingIdentityRequest) ([]handlers.ExplicitSettingValueView, error)
	SetSettingValue(ctx context.Context, userID int, req handlers.SettingIdentityRequest, value json.RawMessage) (handlers.SettingValueView, error)
	DeleteSettingValue(ctx context.Context, userID int, req handlers.SettingIdentityRequest) error
	BatchSettingValues(ctx context.Context, userID int, entries []handlers.UserSettingBatchEntry) ([]handlers.ExplicitSettingValueView, error)
	SetNavigationShortcut(ctx context.Context, userID int, profileID string, item json.RawMessage, present bool) (handlers.SettingValueView, error)
	ResolveEffectiveSettings(ctx context.Context, userID int, q handlers.EffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error)
	ResolveEffectiveSettingContexts(ctx context.Context, userID int, q handlers.EffectiveSettingsQuery, contexts []handlers.EffectiveContextRequest) ([]handlers.EffectiveSettingContextView, error)
}

// AudioPreferenceService is the slice of *handlers.AudioPrefHandler the
// audio preference operations use.
type AudioPreferenceService interface {
	GetAudioPreferenceCanonical(ctx context.Context, userID int, profileID, seriesID string) (userstore.AudioPreference, error)
	SetAudioPreference(ctx context.Context, userID int, pref userstore.AudioPreference) error
	DeleteAudioPreference(ctx context.Context, userID int, profileID, seriesID string) error
}

// SubtitlePreferenceService is the slice of *handlers.SubtitlePrefHandler the
// subtitle preference operations use.
type SubtitlePreferenceService interface {
	GetSubtitlePreferenceCanonical(ctx context.Context, userID int, profileID, seriesID string) (userstore.SubtitlePreference, error)
	SetSubtitlePreferenceCanonical(ctx context.Context, userID int, pref userstore.SubtitlePreference) error
	DeleteSubtitlePreference(ctx context.Context, userID int, profileID, seriesID string) error
}

// LibraryPlaybackPreferenceService is the slice of
// *handlers.LibraryPlaybackPrefHandler the library preference operations use.
type LibraryPlaybackPreferenceService interface {
	ListLibraryPlaybackPreferencesCanonical(ctx context.Context, userID int, profileID string) ([]userstore.LibraryPlaybackPreference, error)
	PatchLibraryPlaybackPreference(ctx context.Context, userID int, profileID string, libraryID int, patch handlers.LibraryPlaybackPrefPatch) error
	DeleteLibraryPlaybackPreference(ctx context.Context, userID int, profileID string, libraryID int) error
}

// LibraryAdminService is the slice of *handlers.LibraryHandler the library
// management operations use. Every method returns the view its v1 handler
// writes and an *handlers.APIError on failure.
type LibraryAdminService interface {
	ListLibraries(ctx context.Context) ([]handlers.LibraryView, error)
	CreateLibrary(ctx context.Context, req handlers.LibraryCreateRequest) (handlers.LibraryView, error)
	UpdateLibrary(ctx context.Context, id, userID int, req handlers.LibraryUpdateRequest) (handlers.LibraryView, error)
	DeleteLibrary(ctx context.Context, id, userID int) (*models.AdminJob, error)
	CheckLibraryMount(ctx context.Context, id int) (handlers.LibraryMountCheckView, error)
	ConfirmEmptyRootCleanup(ctx context.Context, id int) error
	ListMetadataMatchQueues(ctx context.Context) ([]handlers.MetadataMatchQueueStatusView, error)
	LibraryProviderDefaults(ctx context.Context, libraryType string) (map[string][]handlers.ChainLevelEntryView, error)
	ReorderLibraries(ctx context.Context, entries []mediacatalog.FolderReorderEntry) error
	ListLibraryRoots(ctx context.Context, libraryID int, state, search string, limit, offset int) ([]handlers.LibraryRootView, int, error)
	SetRootOverride(ctx context.Context, userID int, req handlers.RootOverrideUpsertRequest) error
	DeleteRootOverride(ctx context.Context, req handlers.RootOverrideDeleteRequest) error
	ListSkippedRoots(ctx context.Context, search string, limit, offset int) ([]handlers.SkippedRootView, int, error)
	ListStaleIDs(ctx context.Context, search string, limit, offset int) ([]handlers.StaleMediaIDView, int, error)
	ListUnlinkedEpisodeFiles(ctx context.Context, search string, limit, offset int) ([]handlers.UnlinkedEpisodeFileView, int, error)
	RematchStaleID(ctx context.Context, contentID string) error
	ListUnmatchedItems(ctx context.Context, search string, ignored bool, limit, offset int) ([]handlers.UnmatchedItemView, int, error)
	SetUnmatchedItemIgnored(ctx context.Context, contentID string, ignored bool) error
	PatchUnmatchedItemsIgnored(ctx context.Context, ignoreIDs, unignoreIDs []string) (handlers.UnmatchedIgnoreBatchResult, error)
	GetMetadataMatchQueue(ctx context.Context, id, limit, offset int) (handlers.MetadataMatchQueueDetailView, error)
	RetryMetadataMatchQueue(ctx context.Context, id int) (handlers.MetadataMatchQueueActionView, error)
	CancelMetadataMatchQueue(ctx context.Context, id int) (handlers.MetadataMatchQueueActionView, error)
	RefreshLibraryMetadata(ctx context.Context, id, userID int, mode adminjob.LibraryRefreshMode) (*models.AdminJob, error)
	UploadLibraryPoster(ctx context.Context, id int, contentType string, data []byte) (handlers.LibraryView, error)
	DeleteLibraryPoster(ctx context.Context, id int) error
	LibraryProviders(ctx context.Context, id int) (map[string][]handlers.ChainLevelEntryView, error)
	SetLibraryProviders(ctx context.Context, id int, levels map[string][]handlers.ProviderChainEntryInput) error
}

// LibrarySectionService is the slice of *handlers.SectionHandler the
// viewer-facing library section reads use.
type LibrarySectionService interface {
	LibraryLayout(ctx context.Context, libraryID int, viewer handlers.SectionViewer) (handlers.SectionLayoutView, error)
	LibrarySections(ctx context.Context, libraryID int, viewer handlers.SectionViewer) (handlers.SectionsView, error)
	LibrarySectionItems(ctx context.Context, libraryID int, sectionID string, viewer handlers.SectionViewer) (handlers.SectionView, error)
}

// LibraryCollectionService is the slice of *handlers.LibraryCollectionHandler
// the viewer-facing library collection reads use.
type LibraryCollectionService interface {
	LibraryCollectionsTab(ctx context.Context, libraryID, userID int, profileID string) (handlers.LibraryCollectionTabView, error)
	LibraryUserCollections(ctx context.Context, libraryID, userID int, profileID string) ([]usercollections.ServerVisibleCollection, error)
}

// CalendarService is the slice of *handlers.CalendarHandler getCalendar uses.
type CalendarService interface {
	Calendar(ctx context.Context, q handlers.CalendarQuery, access mediacatalog.AccessFilter) (handlers.CalendarView, error)
}

// HomeDismissalService is the slice of *handlers.HomeDismissalHandler the
// dismissal operations use.
type HomeDismissalService interface {
	DismissHomeItem(ctx context.Context, cmd handlers.HomeDismissalCommand) error
	UndismissHomeItem(ctx context.Context, userID int, profileID, surface, itemID string) error
}

// HomeSectionService is the slice of *handlers.SectionHandler the
// viewer-facing home reads use.
type HomeSectionService interface {
	HomeLayoutWithItems(ctx context.Context, viewer handlers.SectionViewer, includeItems int) (handlers.HomeLayoutView, error)
	HomeSections(ctx context.Context, viewer handlers.SectionViewer) (handlers.SectionsView, error)
	HomeSectionItems(ctx context.Context, sectionID string, viewer handlers.SectionViewer) (handlers.SectionView, error)
}

// RecipeService is the slice of *handlers.RecipeHandler the section recipe
// gallery reads use.
type RecipeService interface {
	Recipes(ctx context.Context) []handlers.RecipeCategoryView
	RecipeCandidates(ctx context.Context, recipeType string) ([]handlers.Candidate, error)
}

// PersonalListService is the slice of *handlers.PersonalDataHandler the
// favorites and watchlist operations use. Every method acts as the viewer's profile and
// returns an *handlers.APIError on failure.
type PersonalListService interface {
	// ListFavoritesPage answers at most limit entries of the profile's
	// favorites ordered by (added_at DESC, media_item_id DESC) strictly after
	// the key (nil = from the newest), and the cards of the entries the
	// viewer may see, in the same order.
	ListFavoritesPage(ctx context.Context, viewer handlers.PersonalListViewer, after *userstore.ListKey, limit int) ([]userstore.Favorite, []handlers.CollectionItemView, error)
	// GetFavorite answers the entry of an item the viewer may see; found is
	// false when the item is not a favorite.
	GetFavorite(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) (entry userstore.Favorite, found bool, err error)
	AddFavorite(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) error
	RemoveFavorite(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) error
	PatchFavorites(ctx context.Context, viewer handlers.PersonalListViewer, addIDs, removeIDs []string) error
	// ListWatchlistPage answers at most limit entries of the profile's
	// watchlist ordered by (added_at DESC, media_item_id DESC) strictly after
	// the key (nil = from the newest), and the cards of the entries the
	// viewer may see (fully-watched series hidden), in the same order.
	ListWatchlistPage(ctx context.Context, viewer handlers.PersonalListViewer, after *userstore.ListKey, limit int) ([]userstore.WatchlistEntry, []handlers.CollectionItemView, error)
	// GetWatchlistEntry answers the entry of an item the viewer may see;
	// found is false when the item is not on the watchlist.
	GetWatchlistEntry(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) (entry userstore.WatchlistEntry, found bool, err error)
	AddToWatchlist(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) error
	RemoveFromWatchlist(ctx context.Context, viewer handlers.PersonalListViewer, itemID string) error
	PatchWatchlist(ctx context.Context, viewer handlers.PersonalListViewer, addIDs, removeIDs []string) error
	// VisibleItemIDs reports which of the given catalog items the viewer
	// may see, in one query.
	VisibleItemIDs(ctx context.Context, viewer handlers.PersonalListViewer, ids []string) (map[string]bool, error)
	// ResolveCards answers the cards of the given catalog items the viewer
	// may see, in the order given.
	ResolveCards(ctx context.Context, viewer handlers.PersonalListViewer, ids []string) ([]handlers.CollectionItemView, error)
}

// RatingService is the slice of *handlers.RatingsHandler the ratings
// operations use.
type RatingService interface {
	// ListRatingsPage answers at most limit of the profile's ratings of items
	// the access filter admits, ordered by (rated_at DESC, media_item_id
	// DESC) strictly after the key (nil = from the most recently rated). The
	// store applies the filter, so fewer than limit rows means no more follow.
	ListRatingsPage(ctx context.Context, userID int, profileID string, access mediacatalog.AccessFilter, after *mediacatalog.RatingKey, limit int) ([]mediacatalog.UserRating, error)
	// GetRating answers the profile's rating of an item the access filter
	// admits; found is false when the profile has not rated it, and an item
	// outside the filter is a 404 error.
	GetRating(ctx context.Context, userID int, profileID, itemID string, access mediacatalog.AccessFilter) (rating mediacatalog.UserRating, found bool, err error)
	// SetRating records a validated score (1 to 10) of an item the access filter
	// admits; an item outside it is a 404 error.
	SetRating(ctx context.Context, userID int, profileID, itemID string, access mediacatalog.AccessFilter, score int) error
	DeleteRating(ctx context.Context, userID int, profileID, itemID string) error
	PatchRatings(ctx context.Context, userID int, profileID string, access mediacatalog.AccessFilter, set []mediacatalog.RatingBatchEntry, removeIDs []string) error
}

// RecommendationService is the slice of *handlers.RecommendationsHandler the
// viewer-facing recommendation reads use. Every method returns the cards
// (or rows of cards) the discover page renders and an *handlers.APIError on
// failure.
type RecommendationService interface {
	BecauseWatchedCards(ctx context.Context, userID int, profileID, itemID string, limit int, filter mediacatalog.AccessFilter) ([]handlers.SectionItemView, error)
	PopularCards(ctx context.Context, userID int, profileID string, days, limit int, filter mediacatalog.AccessFilter) ([]handlers.SectionItemView, error)
	RecentlyAddedCards(ctx context.Context, userID int, profileID string, days, limit int, filter mediacatalog.AccessFilter) ([]handlers.SectionItemView, error)
	ForYouMainCards(ctx context.Context, userID int, profileID string, limit int, filter mediacatalog.AccessFilter) (handlers.DiscoverRowView, error)
	ForYouRowCards(ctx context.Context, userID int, profileID string, limit int, filter mediacatalog.AccessFilter) ([]handlers.DiscoverRowView, error)
	Discover(ctx context.Context, userID int, profileID string, filter mediacatalog.AccessFilter) (handlers.DiscoverView, error)
	Section(ctx context.Context, userID int, profileID, kind, key string, limit int, filter mediacatalog.AccessFilter) (handlers.SectionDetailView, error)
	SimilarCards(ctx context.Context, userID int, profileID, itemID string, limit int, filter mediacatalog.AccessFilter) ([]handlers.SectionItemView, error)
	SimilarUsersCards(ctx context.Context, userID int, profileID string, limit int, filter mediacatalog.AccessFilter) ([]handlers.SectionItemView, error)
	TasteProfile(ctx context.Context, userID int, profileID string, filter mediacatalog.AccessFilter) recommendations.TasteProfileSummary
	TasteSeedItems(ctx context.Context, userID int, profileID string, filter mediacatalog.AccessFilter, limit, offset int) (items []handlers.SectionItemView, candidates int, err error)
	SubmitTasteSeed(ctx context.Context, userID int, profileID string, itemIDs []string, filter mediacatalog.AccessFilter) (int, error)
	WatchTonight(ctx context.Context, userID int, profileID string, filter mediacatalog.AccessFilter, limit int) (handlers.WatchTonightView, error)
	WatchTonightCards(ctx context.Context, userID int, profileID string, filter mediacatalog.AccessFilter, mode string, genres []string, excludeIDs map[string]struct{}, limit int) (handlers.WatchTonightCardsView, error)
}

// MediaRequestService is the slice of *requests.Service (the v1
// handlers.RequestService) the profile-facing request operations use.
type MediaRequestService interface {
	Search(ctx context.Context, viewer mediarequests.Viewer, query string, mediaType mediarequests.MediaType, page int) (*mediarequests.MediaPage, error)
	DiscoverRows(ctx context.Context, viewer mediarequests.Viewer) (*mediarequests.DiscoverLayoutPage, error)
	DiscoverRow(ctx context.Context, viewer mediarequests.Viewer, rowID string, page int) (*mediarequests.DiscoverySection, error)
	GetDetail(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) (*mediarequests.MediaDetail, error)
	CreateRequest(ctx context.Context, viewer mediarequests.Viewer, input mediarequests.CreateRequestInput) (*mediarequests.Request, error)
	ListMine(ctx context.Context, viewer mediarequests.Viewer, filter mediarequests.ListFilter) ([]*mediarequests.Request, error)
	GetRequest(ctx context.Context, viewer mediarequests.Viewer, id string) (*mediarequests.Request, error)
	ListStudios(ctx context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error)
	ListNetworks(ctx context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error)
	ListGenres(ctx context.Context, viewer mediarequests.Viewer) ([]mediarequests.DiscoverBrandCard, error)
	BrowseStudio(ctx context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error)
	BrowseNetwork(ctx context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error)
	BrowseGenre(ctx context.Context, viewer mediarequests.Viewer, slug string, mediaType mediarequests.MediaType, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error)
	Follow(ctx context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) (mediarequests.RequestState, error)
	Unfollow(ctx context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) error
	SeasonRequestState(ctx context.Context, viewer mediarequests.Viewer, title mediarequests.SeasonRequestTitle) (mediarequests.SeasonRequestState, error)
}

// CatalogSettingsReader is the slice of the server settings store catalog
// reads consult.
type CatalogSettingsReader interface {
	Get(ctx context.Context, key string) (string, error)
}

// CatalogAccessService is the slice of *handlers.ItemsHandler every catalog
// read uses to resolve the viewer's access filter.
type CatalogAccessService interface {
	ContextAccessFilter(ctx context.Context, opts handlers.AccessFilterOptions) (mediacatalog.AccessFilter, error)
}

// CatalogBrowseService is the slice of *handlers.CatalogHandler the browse,
// facet, and audiobook-group operations use.
type CatalogBrowseService interface {
	Browse(ctx context.Context, v handlers.ItemViewer, req mediacatalog.CatalogRequest, groupedByWork bool) (handlers.CatalogBrowseView, error)
	Filters(ctx context.Context, v handlers.ItemViewer, req mediacatalog.CatalogRequest, includeTechnical bool) (handlers.CatalogFiltersView, error)
	SearchFacet(ctx context.Context, v handlers.ItemViewer, req mediacatalog.CatalogRequest, facet, q string, limit int) (handlers.CatalogFacetSearchView, error)
	AudiobookGroups(ctx context.Context, v handlers.ItemViewer, query mediacatalog.AudiobookGroupsQuery) (handlers.AudiobookGroupsView, error)
	LetterIndex(ctx context.Context, v handlers.ItemViewer, req mediacatalog.CatalogRequest) (mediacatalog.LetterIndex, error)
}

// CatalogItemService is the slice of *handlers.CatalogResourceHandler the
// item, season, and episode reads use.
type CatalogItemService interface {
	ItemDetail(ctx context.Context, v handlers.ItemViewer, id string) (*mediacatalog.ItemDetail, error)
	ItemVersions(ctx context.Context, v handlers.ItemViewer, id string) ([]mediacatalog.FileVersion, error)
	MangaFiles(ctx context.Context, v handlers.ItemViewer, id string) (*mediacatalog.MangaSeriesFiles, error)
	ItemEpisodes(ctx context.Context, v handlers.ItemViewer, id string) ([]handlers.EpisodeView, error)
	ItemUnavailableEpisodes(ctx context.Context, v handlers.ItemViewer, id string) ([]handlers.EpisodeView, error)
	SeasonRequestTitle(ctx context.Context, v handlers.ItemViewer, id string) (mediarequests.SeasonRequestTitle, error)
	SeriesSeasons(ctx context.Context, v handlers.ItemViewer, id string, includeArtwork bool) ([]handlers.SeasonView, error)
	SeriesSeason(ctx context.Context, v handlers.ItemViewer, id string, num int) (handlers.SeasonView, error)
	SeasonEpisodes(ctx context.Context, v handlers.ItemViewer, id string, num int) ([]handlers.EpisodeView, error)
}

// CatalogTrailerService is the slice of *handlers.ItemsHandler the trailer
// capability and refresh action use.
type CatalogTrailerService interface {
	TrailerRefreshCapability() handlers.TrailerRefreshCapabilityView
	RequestTrailersRefresh(ctx context.Context, userID int, contentID string, resolveAccess func() (mediacatalog.AccessFilter, error)) (handlers.TrailerRefreshView, error)
}

// MetadataAIService is the slice of *handlers.MetadataAIHandler the
// capability and on-view translation use.
type MetadataAIService interface {
	Status(context.Context) handlers.MetadataAIStatusView
	TranslateOnView(ctx context.Context, filter mediacatalog.AccessFilter, contentID, targetLanguage string, requestedBy *int) (*translation.Job, error)
}

// PeopleService is the slice of *handlers.PeopleHandler the people
// operations use.
type PeopleService interface {
	SearchPeopleScoped(ctx context.Context, query string, limit int, mediaScope string, filter mediacatalog.AccessFilter) ([]handlers.PersonView, error)
	Person(ctx context.Context, id int64, queueRefresh bool, filter mediacatalog.AccessFilter) (handlers.PersonView, error)
	RefreshPerson(ctx context.Context, userID int, id int64, filter mediacatalog.AccessFilter) error
}

// LiteraryWorkService is the slice of *handlers.LiteraryWorkHandler the work
// read uses.
type LiteraryWorkService interface {
	Work(ctx context.Context, workID string, filter mediacatalog.AccessFilter) (*literaryworks.DetailResponse, error)
}

// unavailable is the fail-closed answer of an operation whose service is not
// wired, matching the gate rule for a missing gate.
func unavailable(what string) *Problem {
	return NewProblem(TypeDependencyUnavailable, "The "+what+" service is not available on this server.").WithRetryAfter(30)
}

// serviceProblem renders a service failure. A *handlers.APIError keeps the
// v1 decision (status and message); anything else is an internal error with
// no detail leaked.
func serviceProblem(err error) *Problem {
	if p := freshStepProblem(err); p != nil {
		return p
	}
	var problem *Problem
	if errors.As(err, &problem) {
		return problem
	}
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) {
		if apiErr.Status >= 500 && apiErr.Status != http.StatusServiceUnavailable {
			return NewProblem(TypeInternalError, "An unexpected error occurred.")
		}
		kind := TypeForStatus(apiErr.Status)
		if t, ok := externalSignInProblemTypes[apiErr.Code]; ok && t.Status == apiErr.Status {
			kind = t
		}
		p := NewProblem(kind, apiErr.Message)
		if apiErr.RetryAfter > 0 {
			p = p.WithRetryAfter(apiErr.RetryAfter)
		}
		return p
	}
	if errors.Is(err, passwordhash.ErrBusy) {
		return passwordHashBusyProblem()
	}
	return NewProblem(TypeInternalError, "An unexpected error occurred.")
}

// passwordHashBusyProblem answers a password or PIN the server was too busy
// to hash or check (passwordhash.ErrBusy): a capacity failure, retried after
// the delay, never a wrong password.
func passwordHashBusyProblem() *Problem {
	return NewProblem(TypeDependencyUnavailable, "The server is busy; try again in a moment.").
		WithRetryAfter(passwordhash.RetryAfterSeconds)
}

// externalSignInProblemTypes keeps the external sign-in codes a shared
// handler reports (handlers.APIError.Code) as their own problem types.
var externalSignInProblemTypes = map[string]ProblemType{
	TypeNotPermitted.ID:            TypeNotPermitted,
	TypeLocalLoginDisabled.ID:      TypeLocalLoginDisabled,
	TypeProviderPasswordExpired.ID: TypeProviderPasswordExpired,
	TypeEmailInUse.ID:              TypeEmailInUse,
	TypeIdentityLinkedElsewhere.ID: TypeIdentityLinkedElsewhere,
	TypeProviderAlreadyEnabled.ID:  TypeProviderAlreadyEnabled,
	TypeBreakGlassRequired.ID:      TypeBreakGlassRequired,
	TypeSignInProviderRequired.ID:  TypeSignInProviderRequired,
	TypeLastSignInMethod.ID:        TypeLastSignInMethod,
	TypeProviderUnavailable.ID:     TypeProviderUnavailable,
	TypeAlreadyLinked.ID:           TypeAlreadyLinked,
	TypeNetworkIdentityRequired.ID: TypeNetworkIdentityRequired,
}

// OAuthService is the slice of *auth.OAuthHandler the OAuth operations use:
// the flow starts and callback (raw redirects), code redemption, link
// tickets and provider logout.
type OAuthService interface {
	Complete(ctx context.Context, code, verifier, browser string) (auth.OAuthCompletion, error)
	CallbackURL(prefix string, installID int, mode string) string
	PublicURL(path string, query url.Values) string
	NativeSignInAvailable() bool
	ServeStart(w http.ResponseWriter, r *http.Request, req auth.OAuthStartRequest, bounceURL string, bounceStatus int)
	ServeCallback(w http.ResponseWriter, r *http.Request, prefix string, installID int)
	LinkingAvailable() bool
	IssueLinkTicket(ctx context.Context, userID, installationID int, password string) (auth.OAuthLinkTicket, error)
	OnPublicOrigin(r *http.Request) bool
	StartLink(ctx context.Context, userID int, prefix, ticket, next string) (auth.OAuthStartResult, error)
	CompleteLink(ctx context.Context, userID int, code, verifier string) error
	ProviderLogoutAvailable() bool
	ProviderLogoutURL(ctx context.Context, userID int) (string, error)
	// PostLogoutRedirectURL is the post-logout redirect URI on the public
	// URL; empty when none is configured.
	PostLogoutRedirectURL() string
}

// SessionService is the slice of *handlers.AuthHandler the login-session
// operations use.
type SessionService interface {
	// Login returns *auth.SecondFactorRequiredError for an account with
	// two-step sign-in when the client can complete it, which
	// CompleteSecondFactor does.
	Login(ctx context.Context, in handlers.LoginInput) (handlers.TokenPairView, error)
	CompleteSecondFactor(ctx context.Context, in auth.SecondFactorSignIn) (handlers.TokenPairView, error)
	Logout(ctx context.Context, claims *auth.Claims) error
	EndImpersonation(ctx context.Context, claims *auth.Claims) error
	// DiscoverProviders lists the providers a client may offer and whether
	// any of them takes a password.
	DiscoverProviders(ctx context.Context) (auth.ProviderDiscovery, error)
	Refresh(ctx context.Context, refreshToken string) (handlers.RefreshedTokensView, error)
	ListSessionsPage(ctx context.Context, userID int, after *auth.SessionKey, limit int) ([]*models.AuthSession, bool, error)
	// CurrentLoginSession returns nil, not an error, when the session is no
	// longer live.
	CurrentLoginSession(ctx context.Context, userID int, sessionID string) (*models.AuthSession, error)
	// ListSessionsPageByID and SessionLimitedToItself serve a session that
	// may see and end only itself (auth.LimitedToItself).
	ListSessionsPageByID(ctx context.Context, userID int, afterID string, limit int) ([]*models.AuthSession, bool, error)
	SessionLimitedToItself(ctx context.Context, sessionID string) (bool, error)
	RevokeSession(ctx context.Context, sessionID string, userID int) error
	// RevokeSessionChecked runs check on the session after confirming it is
	// userID's, in the same transaction; check's error leaves it live.
	RevokeSessionChecked(ctx context.Context, sessionID string, userID int, check func(*models.AuthSession) error) error
	SetupInitialUser(ctx context.Context, in handlers.RegistrationInput) (handlers.TokenPairView, error)
	SignupEnabled(ctx context.Context) (bool, error)
	Signup(ctx context.Context, in handlers.RegistrationInput) (handlers.TokenPairView, error)
	// PasswordPolicy is the rule set a new password must meet.
	PasswordPolicy(ctx context.Context) (auth.PasswordPolicy, error)
	// NetworkSignIn signs in the overlay peer of the request through a
	// network identity provider.
	NetworkSignIn(ctx context.Context, in handlers.NetworkSignInInput) (handlers.TokenPairView, error)
	// DemoLogin signs a visitor in to the public demo account. It returns
	// auth.ErrDemoLoginDisabled or auth.ErrDemoLoginNotConfigured when demo
	// sign-in is not available.
	DemoLogin(ctx context.Context, in handlers.DemoLoginInput) (handlers.TokenPairView, error)
}

// SecondFactorResetService is an administrator's reset of an account's
// two-step sign-in, implemented by *handlers.SecondFactorResetHandler.
type SecondFactorResetService interface {
	// ResetAccountSecondFactor answers what became of the email to the
	// person: a handlers.ResetMail value.
	ResetAccountSecondFactor(ctx context.Context, userID int) (delivery string, err error)
}

// SecondFactorService is the slice of *auth.SecondFactors the account's
// two-step sign-in operations use.
type SecondFactorService interface {
	EnrollmentEnabled() bool
	Status(ctx context.Context, claims *auth.Claims) (auth.SecondFactorStatus, error)
	BeginTOTP(ctx context.Context, in auth.SecondFactorChange) (auth.TOTPEnrollment, error)
	ConfirmTOTP(ctx context.Context, claims *auth.Claims, acting auth.ActingProfile, in auth.TOTPConfirmation) (auth.ConfirmedTOTP, error)
	RemoveTOTP(ctx context.Context, in auth.SecondFactorChange) error
	RegenerateRecoveryCodes(ctx context.Context, in auth.SecondFactorChange) ([]string, error)
	// Verify proves the second step in the caller's own session.
	Verify(ctx context.Context, claims *auth.Claims, answer auth.SecondFactorAnswer) (auth.SecondFactorVerification, error)
}

// DeviceLoginService is the slice of *handlers.AuthHandler the device-pairing
// operations use.
type DeviceLoginService interface {
	DeviceLoginConfigured() bool
	StartDeviceLogin(ctx context.Context, input auth.DeviceLoginStartInput) (*auth.DeviceLoginStartResult, error)
	LookupDeviceLogin(ctx context.Context, input auth.DeviceLoginLookupInput) (*auth.DeviceLoginInfo, error)
	PollDeviceLogin(ctx context.Context, deviceCode, bindingSecret string) (*handlers.DeviceLoginPollView, error)
	ApproveDeviceLogin(ctx context.Context, input auth.DeviceLoginLookupInput, userID int, nearby bool) (handlers.DeviceLoginDecision, error)
	ApproveDeviceHandoff(ctx context.Context, input auth.DeviceLoginLookupInput, userID int, profileID string) (handlers.DeviceLoginDecision, error)
	DenyDeviceLogin(ctx context.Context, input auth.DeviceLoginLookupInput, userID int) (handlers.DeviceLoginDecision, error)
	CancelDeviceLogin(ctx context.Context, deviceCode string) (string, error)
	PreapproveDeviceLogin(ctx context.Context, input auth.DevicePreapprovalInput, userID int) (*auth.DevicePreapprovalResult, error)
	// SessionMayManageKeys and ActsAsVerifiedMainProfile are the session
	// and main-profile rules approving in advance applies
	// (requireVerifiedMainProfile).
	SessionMayManageKeys(context.Context, *auth.Claims) error
	ActsAsVerifiedMainProfile(ctx context.Context, userID int, activeProfileID string, verify func(*userstore.Profile) error) (bool, auth.ActingProfile, error)
	ListDevicePreapprovals(ctx context.Context, userID int) ([]auth.DevicePreapproval, error)
	RevokeDevicePreapproval(ctx context.Context, userID int, id string) error
	AdminListDevicePreapprovals(ctx context.Context, userID int) ([]auth.DevicePreapproval, error)
	AdminRevokeDevicePreapproval(ctx context.Context, userID int, id string) error
}

// Record only after the actual adapter has mounted the handler. The observer
// receives detached values, never the adapter, handler or registration surface.
type routeSnapshotAdapter struct {
	huma.Adapter
	routes *[]streamtelemetry.WalkedRoute
}

func (a *routeSnapshotAdapter) Handle(op *huma.Operation, handler func(huma.Context)) {
	a.Adapter.Handle(op, handler)
	*a.routes = append(*a.routes, streamtelemetry.WalkedRoute{Method: op.Method, Pattern: op.Path})
}
