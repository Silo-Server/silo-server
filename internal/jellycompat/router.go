package jellycompat

import (
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/jackc/pgx/v5/pgxpool"
	"gopkg.in/natefinch/lumberjack.v2"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/profileedits"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/themesongs"
)

const sqliteUserStoreBackend = "sqlite"

// NewRouter builds the Jellyfin-compatibility router.
func NewRouter(deps Dependencies) chi.Router {
	declareJellycompatMediaRoutes()
	deps = withDefaults(deps)

	r := chi.NewRouter()
	r.Use(httpstream.NoSniff)
	r.Use(stripSlashesExceptWeb)
	r.Use(apimw.RequestID)
	// This Recoverer answers a panic in the recording middleware below, as the
	// native listener's does. A handler's panic is answered by the innermost one.
	r.Use(middleware.Recoverer)
	r.Use(observeCompatRequest)
	if deps.ClientIPResolver != nil {
		r.Use(clientip.Middleware(deps.ClientIPResolver))
	}
	if deps.IngressTokens != nil {
		r.Use(netaccess.Middleware(deps.IngressTokens))
	}
	// After client IP resolution and ingress-token stripping, before auth, so
	// failed sign-ins are recorded too. Matches the native base middleware.
	if deps.ActivityLogWriter != nil {
		r.Use(activitylog.NewFilteredMiddleware(deps.ActivityLogWriter, deps.NodeID, skipCompatActivityLog))
	}
	r.Use(profileedits.Middleware(deps.ProfileEditsWaker))
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "HEAD"},
		AllowedHeaders: []string{
			"Accept", "Authorization", "Content-Type",
			"X-Emby-Authorization", "X-Emby-Token", "X-Mediabrowser-Token",
		},
		AllowCredentials: false,
		MaxAge:           86400,
	}))
	r.Use(normalizeCompatPathMiddleware)
	r.Use(requestLoggerMiddleware)
	// A handler's panic becomes its 500 here, inside the request metrics, the
	// activity log and the request logger, so each records it as that 500, unless
	// the response has started and can only be broken. chi's
	// Recoverer writes no status for a Connection: Upgrade request, which those
	// recorders then kept as a 200 (#5236); this one writes it for every request.
	// Its log redacts the HLS play session ID, as the request logger does.
	r.Use(apimw.RecovererRedactingPath(redactHLSPlaySessionID))
	// Inside the recoverer, so a panicking handler's held response, or one the
	// image tag rewrite below still buffers, is dropped and answered with the 500.
	r.Use(compatCompressor())
	if debugPath := os.Getenv("JELLYCOMPAT_DEBUG_LOG"); debugPath != "" {
		rotator := &lumberjack.Logger{
			Filename:   debugPath,
			MaxSize:    50, // megabytes
			MaxBackups: 100,
			MaxAge:     30, // days
			Compress:   true,
		}
		uaFilter := os.Getenv("JELLYCOMPAT_DEBUG_USER_AGENT")
		r.Use(newDebugLogMiddleware(rotator, uaFilter))
		logAttrs := []any{"path", debugPath}
		if uaFilter != "" {
			logAttrs = append(logAttrs, "user_agent_filter", uaFilter)
		}
		slog.Info("jellycompat debug logging enabled", logAttrs...)
	}
	r.Use(compatImageProxyTagVariantMiddleware(deps.IDCodec))

	artworkHandler := deps.ArtworkHandler
	if artworkHandler == nil {
		artworkHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	}
	r.Method(http.MethodGet, compatArtworkRoute, artworkHandler)
	r.Method(http.MethodHead, compatArtworkRoute, artworkHandler)

	systemHandler := NewSystemHandler(deps.CurrentConfig)
	authHandler := NewAuthHandler(deps.CurrentConfig, deps.LoginResolver, deps.Authenticator).WithUserStore(deps.UserStoreProvider)
	authHandler.adminDefaults = deps.AdminDefaults
	if deps.AuthService != nil {
		authHandler.passwordSignIn = deps.AuthService
	}
	if reader, ok := deps.SessionMgr.(playbackLimitsReader); ok {
		authHandler.playbackLimits = reader
	}
	nextUpRepo := catalog.NewNextUpRepository(deps.DB, deps.UserStoreProvider)
	var subtitleRepo subtitles.Repository
	if deps.SubtitleRepo != nil {
		subtitleRepo = deps.SubtitleRepo
	} else if deps.DB != nil {
		subtitleRepo = subtitles.NewPgRepository(deps.DB, deps.SecretCipher)
	}
	itemsHandler := NewItemsHandler(deps.ContentService, deps.UserDataService, deps.IDCodec, deps.Config, nextUpRepo, deps.BrowseRepo, deps.PersonRepo, deps.DetailSvc, deps.ItemRepo, deps.EpisodeRepo, deps.SeasonRepo, deps.AccessFilterFn, subtitleRepo)
	shownRatings := newShownRatings(deps.RatingSources)
	itemsHandler.mapper.ratings = shownRatings
	itemsHandler.storeProvider = deps.UserStoreProvider
	itemsHandler.adminDefaults = deps.AdminDefaults
	itemsHandler.MarkerPopulation = deps.MarkerPopulation
	itemsHandler.FileResolver = deps.FileResolver
	itemsHandler.catalogUserState = deps.Config != nil && deps.Config.UserDB.Backend != sqliteUserStoreBackend
	itemsHandler.recommender = deps.Recommender
	if deps.DB != nil {
		itemsHandler.themeSongs = themesongs.NewRepository(deps.DB)
		itemsHandler.collections = catalog.NewLibraryCollectionRepository(deps.DB)
		itemsHandler.collectionPosters = deps.CollectionPosters
		// Smart (live-query) collections derive membership at read time, so the
		// BoxSet children path needs a query executor to resolve them.
		itemsHandler.queryExecutor = &catalog.QueryExecutor{Pool: deps.DB}
		if deps.BrowseRepo != nil && deps.ItemRepo != nil {
			// A BoxSet listed without SortBy follows the order the native API
			// resolves: the viewer's saved sort, then the collection's default,
			// never a sort by a rating the administrator hides.
			itemsHandler.resolver = catalog.NewCatalogResolver(deps.BrowseRepo, deps.ItemRepo).
				WithUserStoreProvider(deps.UserStoreProvider).
				WithRatingSources(deps.RatingSources)
		}
		// Continue Watching (Resume) fast path: serve via the capped native
		// continue-watching fetcher instead of an unbounded progress scan. This is
		// the section subsystem's read-time fetcher only — no hub-section/virtual-
		// library exposure is wired here. The continue-watching path needs only
		// StoreProvider (progress); CollectionRepo/NextUpRepo are deliberately
		// left unset as they serve other section types.
		sf := sections.NewFetcher(deps.DB)
		sf.StoreProvider = deps.UserStoreProvider
		sf.AdminDefaults = deps.AdminDefaults
		itemsHandler.sectionsFetcher = sf
	}
	itemsHandler.libraryArtwork = deps.LibraryArtwork
	itemsHandler.realtimeMonitoring = deps.RealtimeMonitoringEnabled
	autoscanHandler := NewAutoscanHandler(deps.FolderRepo, deps.ScanQueue, deps.IDCodec, itemsHandler)
	autoscanHandler.realtimeMonitoring = deps.RealtimeMonitoringEnabled
	adminAPIKeyAuth := NewAdminAPIKeyAuthenticator(deps.APIKeyValidator, deps.APIKeyUserLoader, deps.UserStoreProvider, deps.Now)
	// Rate limiting mirrors the native API: credential endpoints spend their
	// per-endpoint budget, and authenticated routes, media included, run the
	// generic limiter after auth, as the native authenticated group does.
	// Anonymous artwork, web assets, and public server info stay unlimited
	// like native public artwork and server reads. User avatars spend the
	// per-IP budget: each one reads the session, profile, and blob stores.
	rateLimit := compatRateLimit(deps.RateLimit)
	autoscanVirtualFoldersRegistered := false
	if deps.Authenticator != nil && adminAPIKeyAuth != nil && autoscanHandler != nil {
		r.With(RequireSessionOrAdminAPIKey(deps.Authenticator, adminAPIKeyAuth), rateLimit).
			Get("/Library/VirtualFolders", autoscanHandler.HandleVirtualFolders)
		r.With(adminAPIKeyAuth.RequireAdminAPIKey, rateLimit).
			Post("/Library/Media/Updated", autoscanHandler.HandleMediaUpdated)
		autoscanVirtualFoldersRegistered = true
	}
	userDataHandler := NewUserDataHandler(deps.ContentService, deps.UserDataService, deps.IDCodec, deps.Config)
	userDataHandler.mapper.ratings = shownRatings
	if store, ok := deps.PlaybackStore.(*DurableCompatPlaybackStore); ok && store.pool != nil {
		if manager, ok := deps.SessionMgr.(interface {
			SetCompatActivityReader(playback.SessionActivityReader)
			SetCompatExpiryClaimer(playback.SessionExpiryClaimer)
		}); ok {
			manager.SetCompatActivityReader(store.NativeSessionActivity)
			manager.SetCompatExpiryClaimer(store.ClaimNativeSessionExpiry)
		}
	}
	playbackHandler := NewPlaybackHandler(deps.Config, deps.ContentService, deps.IDCodec, deps.DeviceProfiles, deps.PlaybackStore, deps.SessionMgr, deps.FileResolver, deps.UserStoreProvider)
	playbackHandler.ScopeResolver = deps.PlaybackScopeResolver
	playbackHandler.downloads = deps.Downloads
	playbackHandler.accessFilter = deps.AccessFilterFn
	startupSegmentRetention := playbackHandler.SegmentRetentionSeconds
	playbackHandler.SegmentRetentionSeconds = func() int {
		if cfg := deps.CurrentConfig(); cfg != nil {
			return cfg.Playback.SegmentRetentionSeconds
		}
		return startupSegmentRetention()
	}
	playbackHandler.PlaybackConfig = func() config.PlaybackConfig {
		if cfg := deps.CurrentConfig(); cfg != nil {
			return cfg.Playback
		}
		return config.PlaybackConfig{Routing: config.DefaultPlaybackRoutingPolicy()}
	}
	playbackHandler.NodePlanner = deps.NodePlanner
	playbackHandler.JWTSecret = deps.JWTSecret
	playbackHandler.StreamTokens = deps.StreamTokens
	playbackHandler.NodeKeys = deps.NodeKeys
	playbackHandler.SettingsRepo = deps.SettingsRepo
	if deps.SourceGrants != nil {
		playbackHandler.SourceGrants = deps.SourceGrants
	}
	// Compat transcode reconstruct is driven by the recipe carried in the durable
	// compat playback store (jellycompat_playback_sessions); no separate native
	// recipe table is needed.
	//
	// This shares TranscodeDir with the native api sweep but snapshots only this
	// manager's live set; see the api NewRouter call site for why cross-manager
	// reaping of a >24h idle dir is bounded and safe.
	playback.StartPeriodicOrphanCleanup(deps.AppContext, "jellycompat", playbackHandler.TranscodeDir, playbackHandler.CleanupOrphanedTranscodes, playback.OrphanCleanupInterval)
	cleanupDone := playbackHandler.tm.StartShutdownCleanup(deps.AppContext)
	if deps.RegisterShutdownWork != nil {
		deps.RegisterShutdownWork(cleanupDone)
	}
	if deps.RecWorker != nil {
		playbackHandler.signalsNotifier = deps.RecWorker
	}
	playbackHandler.events = deps.UserStateEvents
	playbackHandler.completionObserver = deps.WatchCompletionObserver
	playbackHandler.ratings = shownRatings
	playbackHandler.RecipeNodeStore = deps.RecipeNodeStore
	playbackHandler.StreamDeny = deps.StreamDeny
	playbackHandler.OpenStreams = deps.OpenStreams
	itemsHandler.themeRouter = compatThemeRouter(deps, playbackHandler)
	itemsHandler.themeFFmpegPath = func() string { return playback.ResolveFFmpegPath(playbackHandler.FFmpegPath) }
	playbackHandler.SessionSyncer = deps.SessionSyncer
	playbackHandler.tm.RestoreReconstructedWatch = deps.RestoreReconstructedWatch
	streamEnds := deps.StreamEnds
	playbackHandler.tm.StreamEndsFn = func() *playback.StreamEndRecorder { return streamEnds }
	playbackHandler.WatchScrobbler = deps.WatchScrobbler
	playbackHandler.StableIdentityResolver = deps.StableIdentityResolver
	playbackHandler.Trickplay = deps.Trickplay
	playbackHandler.PlaySync = deps.SubtitlePlaySync
	if deps.KeptSubtitles != nil {
		playbackHandler.SubtitleCache.SetEmbeddedSource(deps.KeptSubtitles)
	}
	playbackHandler.AudioPreferences = deps.AudioPreferences
	playbackHandler.SubtitlePreferences = deps.SubtitlePreferences
	if subtitleRepo != nil {
		playbackHandler.SubtitleRepo = subtitleRepo
		playbackHandler.SubtitleBlobs = deps.SubtitleBlobs
		// The PostgreSQL repository also stores sidecar timing corrections.
		if timings, ok := subtitleRepo.(subtitles.ExternalTimingLookup); ok {
			playbackHandler.ExternalTimings = timings
		}
	}
	// Last: move requests run on the event bus's goroutine and read the
	// handler's fields.
	subscribeTranscodeMoveRequests(deps, playbackHandler)
	imagesHandler := NewImagesHandler(deps.ContentService, deps.IDCodec, deps.SessionStore, deps.PersonRepo, deps.DetailSvc, deps.ItemRepo, deps.FolderRepo, deps.SeasonRepo, deps.EpisodeRepo, deps.AccessFilterFn, deps.LibraryArtwork, deps.JWTSecret, deps.HTTPClient)
	if deps.DB != nil {
		imagesHandler.extraRepo = catalog.NewExtraRepository(deps.DB)
	}
	imagesHandler.collections = itemsHandler.collections
	imagesHandler.collectionPosters = itemsHandler.collectionPosters
	imagesHandler.keyAuth = adminAPIKeyAuth
	imagesHandler.frontendFS = deps.FrontendFS
	imagesHandler.artworkStore = deps.ArtworkStore
	imagesHandler.streamStored = deps.StreamStoredArtwork
	imagesHandler.artworkRepair = deps.ArtworkRepair
	userAvatars := newCompatUserAvatars(deps.SessionStore, deps.UserStoreProvider, deps.AvatarStore, deps.FrontendFS)
	imagesHandler.userAvatars = userAvatars
	authHandler.avatars = userAvatars
	displayPrefsHandler := NewDisplayPreferencesHandler(deps.UserStoreProvider)
	recsHandler := NewRecommendationsHandler(deps.RecommendationReader, deps.ItemRepo, deps.DetailSvc, deps.UserDataService, deps.IDCodec, deps.Config, deps.AccessFilterFn)
	recsHandler.mapper.ratings = shownRatings

	r.Get("/System/Info/Public", systemHandler.HandlePublicInfo)
	r.Get("/System/Info", systemHandler.HandleInfo)
	r.Get("/System/Ping", systemHandler.HandlePing)
	r.Post("/System/Ping", systemHandler.HandlePing)
	r.Get("/System/Endpoint", systemHandler.HandleEndpoint)
	r.Get("/Branding/Configuration", systemHandler.HandleBrandingConfiguration)
	r.Get("/Branding/Css", systemHandler.HandleBrandingCSS)
	r.Get("/Branding/Css.css", systemHandler.HandleBrandingCSS)
	r.Get("/Users/Public", authHandler.HandlePublicUsers)
	r.With(compatAuthEndpointRateLimit(deps.RateLimit, compatLoginRateLimitBucket)).
		Post(authenticateByNamePath, authHandler.HandleAuthenticateByName)
	registerQuickConnectRoutes(r, deps, authHandler)
	r.Get(compatItemImageRoute, imagesHandler.HandleItemImage)
	r.Get(compatItemImageIndexRoute, imagesHandler.HandleItemImage)
	// Roku clients probe for artwork with HEAD before showing it.
	r.Head(compatItemImageRoute, imagesHandler.HandleItemImage)
	r.Head(compatItemImageIndexRoute, imagesHandler.HandleItemImage)
	// Jellyfin user-avatar images are anonymous: clients fetch them via plain
	// <img> tags that carry no auth, so the route is registered top-level rather
	// than inside the session-auth group.
	userImage := r.With(rateLimit)
	userImage.Get(compatUserImageRoute, imagesHandler.HandleUserImage)
	userImage.Method(http.MethodHead, compatUserImageRoute, http.HandlerFunc(imagesHandler.HandleUserImage))
	// Modern Jellyfin clients fetch the current user's avatar via /UserImage?userId=
	// (the path form above is [Obsolete] upstream). Same anonymous handler.
	userImage.Get(compatUserImageQueryRoute, imagesHandler.HandleUserImage)
	userImage.Method(http.MethodHead, compatUserImageQueryRoute, http.HandlerFunc(imagesHandler.HandleUserImage))
	webHandler := http.StripPrefix("/web", newDynamicCompatWebHandler(deps))
	// Jellyfin redirects HEAD here as well as GET. The Jellyfin Xbox app sends
	// HEAD to the address a person typed and takes the API base from where the
	// redirect ends, so a plain 200 makes it reject the server.
	redirectToWeb := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/web/", http.StatusFound)
	}
	for _, path := range []string{"/", "/web"} {
		r.Get(path, redirectToWeb)
		r.Head(path, redirectToWeb)
	}
	r.Handle(compatWebAssetsRoute, webHandler)

	if deps.Authenticator != nil {
		r.Group(func(r chi.Router) {
			r.Use(RequireSessionOrAPIKeySession(deps.Authenticator, adminAPIKeyAuth))
			r.Use(rateLimit)
			r.Get("/Users/Me", authHandler.HandleCurrentUser)
			r.Get("/Users", authHandler.HandleUsers)
			r.Get("/Users/{id}", authHandler.HandleUserByID)
			r.Get("/UserViews", itemsHandler.HandleViews)
			r.Get("/UserViews/GroupingOptions", itemsHandler.HandleGroupingOptionsStub)
			r.Get("/Users/{userId}/GroupingOptions", itemsHandler.HandleGroupingOptionsStub)
			if !autoscanVirtualFoldersRegistered {
				r.Get("/Library/VirtualFolders", itemsHandler.HandleVirtualFolders)
			}
			r.Get(compatMediaFoldersPath, itemsHandler.HandleMediaFolders)
			r.Get("/Users/{userId}/Views", itemsHandler.HandleViews)
			r.Get("/Items", itemsHandler.HandleItems)
			r.Get("/Users/{id}/Items", itemsHandler.HandleItems)
			r.Get("/Items/Latest", itemsHandler.HandleLatest)
			r.Get("/Items/Filters", itemsHandler.HandleFiltersStub)
			r.Get("/Items/Filters2", itemsHandler.HandleFilters2Stub)
			r.Get("/Items/Counts", itemsHandler.HandleItemCounts)
			r.Get("/Items/Suggestions", itemsHandler.HandleSuggestions)
			r.Get("/Users/{id}/Items/Latest", itemsHandler.HandleLatest)
			r.Get("/Items/{id}/Similar", itemsHandler.HandleSimilar)
			r.Get("/Movies/{id}/Similar", itemsHandler.HandleSimilar)
			r.Get("/Shows/{id}/Similar", itemsHandler.HandleSimilar)
			r.Get("/Items/{id}/ThemeMedia", itemsHandler.HandleThemeMedia)
			r.Get("/Items/{id}/Ancestors", itemsHandler.HandleAncestors)
			r.Get("/Items/{id}/Collections", itemsHandler.HandleItemCollections)
			r.Get("/Items/{id}/ThemeVideos", itemsHandler.HandleThemeSongsStub)
			r.Get("/Items/{id}/ThemeSongs", itemsHandler.HandleThemeSongs)
			r.Get("/Items/{id}/SpecialFeatures", itemsHandler.HandleSpecialFeatures)
			r.Get("/Items/{id}/Intros", itemsHandler.HandleItemStub)
			r.Get("/Items/{id}/LocalTrailers", itemsHandler.HandleLocalTrailers)
			r.Get("/Videos/{id}/AdditionalParts", itemsHandler.HandleItemStub)
			r.Get("/Users/{userId}/Items/{id}/ThemeMedia", itemsHandler.HandleThemeMedia)
			r.Get("/Users/{userId}/Items/{id}/ThemeVideos", itemsHandler.HandleThemeSongsStub)
			r.Get("/Users/{userId}/Items/{id}/ThemeSongs", itemsHandler.HandleThemeSongs)
			r.Get("/Users/{userId}/Items/{id}/SpecialFeatures", itemsHandler.HandleSpecialFeatures)
			r.Get("/Users/{userId}/Items/{id}/Intros", itemsHandler.HandleItemStub)
			r.Get("/Users/{userId}/Items/{id}/LocalTrailers", itemsHandler.HandleLocalTrailers)
			r.Get("/Items/{id}", itemsHandler.HandleItem)
			r.Get("/Items/{id}/Images", itemsHandler.HandleItemImageInfos)
			r.Get("/Users/{userId}/Items/Resume", itemsHandler.HandleResume)
			r.Get("/Users/{userId}/Items/{id}", itemsHandler.HandleItem)
			r.Get("/Studios", itemsHandler.HandleStudios)
			r.Get("/Genres", itemsHandler.HandleGenres)
			r.Get("/Genres/{name}", itemsHandler.HandleGenreByName)
			r.Get("/Shows/{id}/Seasons", itemsHandler.HandleSeasons)
			r.Get("/Shows/{id}/Episodes", itemsHandler.HandleEpisodes)
			r.Get("/Shows/NextUp", itemsHandler.HandleNextUp)
			r.Get("/Shows/Upcoming", itemsHandler.HandleUpcoming)
			r.Get("/MediaSegments/{id}", itemsHandler.HandleMediaSegments)
			r.With(compatMediaCacheControl).Get(compatTrickplayPlaylistRoute, playbackHandler.HandleTrickplayPlaylist)
			r.Get("/Episode/{id}/Timestamps", itemsHandler.HandleItemStub)
			r.Get("/Episode/{id}/IntroTimestamps", itemsHandler.HandleItemStub)
			r.Get("/UserItems/Resume", itemsHandler.HandleResume)
			r.Get("/Search/Hints", itemsHandler.HandleSearchHints)
			r.Get("/UserItems/{itemId}/UserData", userDataHandler.HandleGetUserData)
			r.Post("/UserItems/{itemId}/UserData", userDataHandler.HandleUpdateUserData)
			r.Post("/Users/Configuration", authHandler.HandleUpdateConfiguration)
			r.Post("/Users/{userId}/Configuration", authHandler.HandleUpdateConfiguration)
			r.Get("/Localization/Cultures", authHandler.HandleCultures)
			r.Get("/System/Configuration/{key}", systemHandler.HandleNamedConfiguration)
			// Clients probe group discovery even when SyncPlayAccess is None.
			r.Get("/SyncPlay/List", writeEmptyJSONArray)
			// Silo has no Jellyfin plugins. Infuse lists both while adding a
			// server and fails the add when either request does.
			r.Get("/Plugins", writeEmptyJSONArray)
			r.Get("/Packages", writeEmptyJSONArray)
			r.Post("/UserFavoriteItems/{itemId}", userDataHandler.HandleAddFavorite)
			r.Delete("/UserFavoriteItems/{itemId}", userDataHandler.HandleRemoveFavorite)
			r.Post("/UserPlayedItems/{itemId}", userDataHandler.HandleMarkPlayed)
			r.Delete("/UserPlayedItems/{itemId}", userDataHandler.HandleMarkUnplayed)
			r.Post("/Users/{userId}/FavoriteItems/{itemId}", userDataHandler.HandleAddFavoriteLegacy)
			r.Delete("/Users/{userId}/FavoriteItems/{itemId}", userDataHandler.HandleRemoveFavoriteLegacy)
			r.Post("/Users/{userId}/PlayedItems/{itemId}", userDataHandler.HandleMarkPlayedLegacy)
			r.Delete("/Users/{userId}/PlayedItems/{itemId}", userDataHandler.HandleMarkUnplayedLegacy)
			r.Get("/Users/{userId}/Items/{itemId}/UserData", userDataHandler.HandleGetUserDataLegacy)
			r.Post("/Users/{userId}/Items/{itemId}/UserData", userDataHandler.HandleUpdateUserDataLegacy)
			r.Get("/DisplayPreferences/{displayPreferencesId}", displayPrefsHandler.HandleGetDisplayPreferences)
			r.Post("/DisplayPreferences/{displayPreferencesId}", displayPrefsHandler.HandleUpdateDisplayPreferences)
			if deps.PersonRepo != nil {
				personsHandler := NewPersonsHandler(deps.PersonRepo, deps.ContentService, deps.IDCodec, deps.Config.JellyfinCompat.ServerID, deps.JWTSecret)
				r.Get("/Persons", personsHandler.HandleGetPersons)
				r.Get("/Persons/{name}", personsHandler.HandleGetPerson)
			} else {
				r.Get("/Persons", itemsHandler.HandleItemStub)
			}
			r.Get("/Artists", itemsHandler.HandleItemStub)
			r.Get("/Movies/Recommendations", recsHandler.HandleRecommendations)
			r.Get("/Sessions", playbackHandler.HandleSessions)
			r.Post("/Sessions/Playing/Ping", playbackHandler.HandleSessionPlayingPing)
			r.Post("/Sessions/Capabilities", playbackHandler.HandleCapabilitiesFull)
			r.Post("/Sessions/Capabilities/Full", playbackHandler.HandleCapabilitiesFull)
			r.With(compatMediaCacheControl).Get("/Playback/BitrateTest", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Playback/BitrateTest", playbackHandler.HandleBitrateTest))
			r.Get("/Items/{id}/PlaybackInfo", playbackHandler.HandlePlaybackInfo)
			r.Post("/Items/{id}/PlaybackInfo", playbackHandler.HandlePlaybackInfo)
			r.Get("/Users/{userId}/Items/{id}/PlaybackInfo", playbackHandler.HandlePlaybackInfo)
			r.Post("/Users/{userId}/Items/{id}/PlaybackInfo", playbackHandler.HandlePlaybackInfo)
			r.Post("/Sessions/Playing", playbackHandler.HandleSessionPlaying)
			r.Post("/Sessions/Playing/Progress", playbackHandler.HandleSessionPlayingProgress)
			r.Post("/Sessions/Playing/Stopped", playbackHandler.HandleSessionPlayingStopped)
			r.Delete("/Videos/ActiveEncodings", playbackHandler.HandleDeleteActiveEncodings)
			r.Post("/Sessions/Logout", authHandler.HandleLogout)
			r.Post("/ClientLog/Document", HandleClientLogDocument)
			r.Get("/socket", NewSocketHandlerWithUserData(deps.SessionStore, adminAPIKeyAuth, deps.UserStateEvents, deps.IDCodec))
		})
	}

	// Media requests require a token or a PlaySessionId scoped to the negotiated source.
	r.Group(func(r chi.Router) {
		r.Use(compatMediaCacheControl)
		r.Use(PlaybackSessionAuth(deps.SessionStore, deps.PlaybackStore, adminAPIKeyAuth, deps.SettingsRepo))
		r.Use(rateLimit)
		r.Method(http.MethodHead, "/Items/{id}/Download", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Items/{id}/Download", playbackHandler.HandleDownload))
		r.Get("/Items/{id}/Download", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Items/{id}/Download", playbackHandler.HandleDownload))
		r.Method(http.MethodHead, "/Videos/{id}/stream", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/stream", playbackHandler.HandleVideoStream))
		r.Get("/Audio/{itemId}/stream", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Audio/{itemId}/stream", itemsHandler.HandleThemeAudio))
		r.Head("/Audio/{itemId}/stream", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Audio/{itemId}/stream", itemsHandler.HandleThemeAudio))
		r.Get("/Audio/{itemId}/stream.{container}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Audio/{itemId}/stream.{container}", itemsHandler.HandleThemeAudio))
		r.Head("/Audio/{itemId}/stream.{container}", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Audio/{itemId}/stream.{container}", itemsHandler.HandleThemeAudio))
		r.Get("/Audio/{itemId}/universal", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Audio/{itemId}/universal", itemsHandler.HandleThemeAudio))
		r.Head("/Audio/{itemId}/universal", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Audio/{itemId}/universal", itemsHandler.HandleThemeAudio))
		r.Get("/Videos/{id}/stream", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/stream", playbackHandler.HandleVideoStream))
		r.Method(http.MethodHead, "/Videos/{id}/stream.{container}", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/stream.{container}", playbackHandler.HandleVideoStream))
		r.Get("/Videos/{id}/stream.{container}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/stream.{container}", playbackHandler.HandleVideoStream))
		r.Method(http.MethodHead, "/Videos/{id}/audio-v2/stream", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/audio-v2/stream", playbackHandler.HandleAudioV2VideoStream))
		r.Get("/Videos/{id}/audio-v2/stream", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/audio-v2/stream", playbackHandler.HandleAudioV2VideoStream))
		r.Method(http.MethodHead, "/Videos/{id}/audio-v2/stream.{container}", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/audio-v2/stream.{container}", playbackHandler.HandleAudioV2VideoStream))
		r.Get("/Videos/{id}/audio-v2/stream.{container}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/audio-v2/stream.{container}", playbackHandler.HandleAudioV2VideoStream))
		r.Method(http.MethodHead, "/Videos/{id}/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/master.m3u8", playbackHandler.HandleMasterManifest))
		r.Get("/Videos/{id}/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/master.m3u8", playbackHandler.HandleMasterManifest))
		r.Get("/Videos/{id}/hls/{playlistId}/stream.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/hls/{playlistId}/stream.m3u8", playbackHandler.HandleHLSManifest))
		r.Get("/Videos/{id}/hls/{playlistId}/{segmentId}.{segmentContainer}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/hls/{playlistId}/{segmentId}.{segmentContainer}", playbackHandler.HandleHLSSegment))
		r.Method(http.MethodHead, "/Videos/{id}/audio-v2/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/audio-v2/master.m3u8", playbackHandler.HandleAudioV2MasterManifest))
		r.Get("/Videos/{id}/audio-v2/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/audio-v2/master.m3u8", playbackHandler.HandleAudioV2MasterManifest))
		r.Get("/Videos/{id}/audio-v2/hls/{playlistId}/stream.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/audio-v2/hls/{playlistId}/stream.m3u8", playbackHandler.HandleAudioV2HLSManifest))
		r.Get("/Videos/{id}/audio-v2/hls/{playlistId}/{segmentId}.{segmentContainer}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/audio-v2/hls/{playlistId}/{segmentId}.{segmentContainer}", playbackHandler.HandleAudioV2HLSSegment))
		r.Method(http.MethodHead, "/Videos/{id}/hevc-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/hevc-v1/master.m3u8", playbackHandler.HandleHEVCV1MasterManifest))
		r.Get("/Videos/{id}/hevc-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/hevc-v1/master.m3u8", playbackHandler.HandleHEVCV1MasterManifest))
		r.Get("/Videos/{id}/hevc-v1/hls/{playlistId}/stream.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/hevc-v1/hls/{playlistId}/stream.m3u8", playbackHandler.HandleHEVCV1HLSManifest))
		r.Get("/Videos/{id}/hevc-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/hevc-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", playbackHandler.HandleHEVCV1HLSSegment))
		r.Method(http.MethodHead, "/Videos/{id}/remux-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/remux-v1/master.m3u8", playbackHandler.HandleRemuxV1MasterManifest))
		r.Get("/Videos/{id}/remux-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-v1/master.m3u8", playbackHandler.HandleRemuxV1MasterManifest))
		r.Get("/Videos/{id}/remux-v1/hls/{playlistId}/stream.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-v1/hls/{playlistId}/stream.m3u8", playbackHandler.HandleRemuxV1HLSManifest))
		r.Get("/Videos/{id}/remux-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", playbackHandler.HandleRemuxV1HLSSegment))
		r.Method(http.MethodHead, "/Videos/{id}/remux-ts-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/remux-ts-v1/master.m3u8", playbackHandler.HandleRemuxTSV1MasterManifest))
		r.Get("/Videos/{id}/remux-ts-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-ts-v1/master.m3u8", playbackHandler.HandleRemuxTSV1MasterManifest))
		r.Get("/Videos/{id}/remux-ts-v1/hls/{playlistId}/stream.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-ts-v1/hls/{playlistId}/stream.m3u8", playbackHandler.HandleRemuxTSV1HLSManifest))
		r.Get("/Videos/{id}/remux-ts-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-ts-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", playbackHandler.HandleRemuxTSV1HLSSegment))
		r.Method(http.MethodHead, "/Videos/{id}/remux-dv-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/remux-dv-v1/master.m3u8", playbackHandler.HandleRemuxDVV1MasterManifest))
		r.Get("/Videos/{id}/remux-dv-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-dv-v1/master.m3u8", playbackHandler.HandleRemuxDVV1MasterManifest))
		r.Get("/Videos/{id}/remux-dv-v1/hls/{playlistId}/stream.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-dv-v1/hls/{playlistId}/stream.m3u8", playbackHandler.HandleRemuxDVV1HLSManifest))
		r.Get("/Videos/{id}/remux-dv-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-dv-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", playbackHandler.HandleRemuxDVV1HLSSegment))
		r.Method(http.MethodHead, "/Videos/{id}/remux-hvc1-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodHead, "/Videos/{id}/remux-hvc1-v1/master.m3u8", playbackHandler.HandleRemuxHVC1V1MasterManifest))
		r.Get("/Videos/{id}/remux-hvc1-v1/master.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-hvc1-v1/master.m3u8", playbackHandler.HandleRemuxHVC1V1MasterManifest))
		r.Get("/Videos/{id}/remux-hvc1-v1/hls/{playlistId}/stream.m3u8", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-hvc1-v1/hls/{playlistId}/stream.m3u8", playbackHandler.HandleRemuxHVC1V1HLSManifest))
		r.Get("/Videos/{id}/remux-hvc1-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/remux-hvc1-v1/hls/{playlistId}/{segmentId}.{segmentContainer}", playbackHandler.HandleRemuxHVC1V1HLSSegment))
		r.Get("/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/stream.{routeFormat}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/stream.{routeFormat}", playbackHandler.HandleSubtitleStream))
		// Sheet URLs in a trickplay playlist carry a PlaySessionId, not a token.
		r.Get(compatTrickplaySheetRoute, playbackHandler.HandleTrickplaySheet)
		r.Head(compatTrickplaySheetRoute, playbackHandler.HandleTrickplaySheet)
		r.Get("/Videos/{id}/{routeMediaSourceId}/Attachments/{routeIndex}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{id}/{routeMediaSourceId}/Attachments/{routeIndex}", playbackHandler.HandleAttachment))
		// Jellyfin subtitle routes encode the start position in ticks in this component.
		r.Get("/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/{routeStartPositionTicks}/stream.{routeFormat}", observeCompat(deps.StreamTelemetry, http.MethodGet, "/Videos/{routeItemId}/{routeMediaSourceId}/Subtitles/{routeIndex}/{routeStartPositionTicks}/stream.{routeFormat}", playbackHandler.HandleSubtitleStream))
	})

	r.Method(http.MethodHead, "/System/Info/Public", http.HandlerFunc(systemHandler.HandlePublicInfo))
	r.Method(http.MethodHead, "/System/Ping", http.HandlerFunc(systemHandler.HandlePing))
	r.NotFound(handleCompatNotFound)

	return r
}

// Route patterns shared by the router and skipCompatActivityLog.
const (
	compatArtworkRoute        = "/api/v2/artwork/*"
	compatItemImageRoute      = "/Items/{id}/Images/{imageType}"
	compatItemImageIndexRoute = "/Items/{id}/Images/{imageType}/{index}"
	compatUserImageRoute      = "/Users/{id}/Images/Primary"
	compatUserImageQueryRoute = "/UserImage"
	compatWebAssetsRoute      = "/web/*"
)

// skipCompatActivityLog leaves out routes that a single page view or playback
// fetches many times over: artwork, the bundled jellyfin-web assets, trickplay
// sheets, and HLS variant playlists and segments. The PlaybackInfo and master playlist requests
// that start playback are still recorded, as native stream starts are.
func skipCompatActivityLog(pattern string) bool {
	switch pattern {
	case compatItemImageRoute, compatItemImageIndexRoute, compatUserImageRoute,
		compatUserImageQueryRoute, compatArtworkRoute, compatWebAssetsRoute,
		compatTrickplaySheetRoute, compatTrickplayPlaylistRoute:
		return true
	}
	// A request the router refused on an HLS path, such as a HEAD, arrives here
	// as the path the client sent, which carries the play session ID. Matching
	// the path shape skips it along with the HLS route patterns.
	return redactHLSPlaySessionID(pattern) != pattern
}

// compatCompressor encodes the shared compressor's default media types except
// WebVTT and SVG. Infuse drops a subtitle sent without Content-Length (#4486),
// and the compressor sends an encoded body over 8 MiB without one. Stored SVG
// artwork carries its storage object's strong ETag, which an encoded body would
// share with the identity one.
func compatCompressor() func(http.Handler) http.Handler {
	types := slices.DeleteFunc(httpstream.DefaultCompressibleTypes(), func(t string) bool {
		return t == "text/vtt" || t == "image/svg+xml"
	})
	return httpstream.CompressExcept(skipCompatMediaCompression, types...)
}

func skipCompatMediaCompression(r *http.Request) bool {
	const (
		videosSegment = "Videos"
		hlsManifest   = "stream.m3u8"
	)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case len(p) == 3 && p[0] == compatThemeAudio && p[1] != "" && (p[2] == compatThemeStream || strings.HasPrefix(p[2], "stream.") || p[2] == compatThemeUniversal):
		return true
	case len(p) == 3 && p[0] == videosSegment && p[1] != "" && (p[2] == "stream" || strings.HasPrefix(p[2], "stream.")):
		return p[2] == "stream" || len(strings.TrimPrefix(p[2], "stream.")) > 0
	case len(p) == 4 && p[0] == videosSegment && p[1] != "" && p[2] == compatAudioV2PathSegment && (p[3] == "stream" || strings.HasPrefix(p[3], "stream.")):
		return p[3] == "stream" || len(strings.TrimPrefix(p[3], "stream.")) > 0
	case len(p) == 5 && p[0] == videosSegment && p[1] != "" && p[2] == compatHLSPathSegment && p[3] != "" && p[4] != "":
		return p[4] != hlsManifest && strings.Contains(p[4], ".")
	case len(p) == 6 && p[0] == videosSegment && p[1] != "" &&
		(p[2] == compatAudioV2PathSegment || p[2] == compatRemuxV1PathSegment || p[2] == compatRemuxTSV1PathSegment || p[2] == compatRemuxDVV1PathSegment || p[2] == compatRemuxHVC1V1PathSegment) &&
		p[3] == compatHLSPathSegment && p[4] != "" && p[5] != "":
		return p[5] != hlsManifest && strings.Contains(p[5], ".")
	case len(p) == 3 && p[0] == "Items" && p[1] != "" && p[2] == "Download":
		return true
	case len(p) == 5 && p[0] == videosSegment && p[1] != "" && p[2] == "Trickplay" && strings.HasSuffix(p[4], ".jpg"):
		return true
	case p[0] == "web":
		// Jellyfin Web is anonymous and outside the rate limit, and its
		// bundles run to megabytes: encoding them per request would let
		// anyone spend the server's CPU and hold an encoded copy per
		// connection.
		return true
	default:
		return false
	}
}

func withDefaults(deps Dependencies) Dependencies {
	if deps.Now == nil {
		deps.Now = timeNow
	}
	// Stamp the compat surface's media-type exclusions onto every resolved
	// access filter so all consumers (content service, items/images handlers,
	// recommendations) inherit them without per-call-site guards.
	deps.AccessFilterFn = compatAccessFilterResolver(deps.AccessFilterFn)
	// The playback bitrate cap reads the same scope as the access filter, so
	// one request resolves it once for both (see NewScopeAccessFilter).
	deps.PlaybackScopeResolver = rememberRequestScope(deps.PlaybackScopeResolver)
	if deps.JWTSecret == "" && deps.Config != nil {
		deps.JWTSecret = deps.Config.Auth.JWTSecret
	}
	if deps.TokenGenerator == nil {
		deps.TokenGenerator = uuidNewString
	}
	if deps.SessionStore == nil && deps.Config != nil {
		if deps.DB != nil {
			deps.SessionStore = NewPersistentSessionStore(
				deps.Config.JellyfinCompat.SessionTTL,
				deps.Now,
				NewSessionRepository(deps.DB, deps.SecretCipher),
			)
		} else {
			deps.SessionStore = NewSessionStore(deps.Config.JellyfinCompat.SessionTTL, deps.Now)
		}
	}
	if deps.SessionStore != nil && deps.SessionStore.loginSessions == nil && deps.AuthService != nil {
		deps.SessionStore.WithLoginSessions(deps.AuthService)
	}
	if deps.IDCodec == nil {
		deps.IDCodec = NewResourceIDCodec()
	}
	if deps.MediaSourceOwners != nil {
		deps.IDCodec.SetMediaSourceOwnerLookup(deps.MediaSourceOwners)
	}
	// Align the compat playback session's absolute lifetime with the absolute
	// stream-token TTL (playback.MaxTokenTTL, 24h). This is an ABSOLUTE window
	// from creation, not sliding/idle: the session need not outlive its token
	// while token re-mint is unimplemented, and at 6h long content (audiobooks,
	// movies) and paused-overnight sessions expired mid-playback even though the
	// stream token was still valid. jellyfin_compat.playback_session_ttl
	// defaults to the same 24h and replaces it when an admin sets another value.
	playbackTTL := playback.MaxTokenTTL
	if deps.Config != nil && deps.Config.JellyfinCompat.PlaybackSessionTTL > 0 {
		playbackTTL = deps.Config.JellyfinCompat.PlaybackSessionTTL
	}
	if deps.DeviceProfiles == nil {
		deps.DeviceProfiles = NewDeviceProfileStore(playbackTTL, deps.Now).WithDB(deps.DB)
	}
	if deps.PlaybackStore == nil {
		// Back the compat playback store with Postgres when a pool is available so
		// the PlaySessionId -> upstream-session mapping survives a restart and a
		// Jellyfin client can resume; fall back to in-memory otherwise.
		if deps.DB != nil {
			deps.PlaybackStore = NewDurableCompatPlaybackStore(deps.DB, playbackTTL, deps.Now)
		} else {
			deps.PlaybackStore = NewPlaybackSessionStore(playbackTTL, deps.Now)
		}
	}
	if deps.HTTPClient == nil {
		deps.HTTPClient = newCompatImageClient()
	}

	// Build ContentService from repos if not provided
	if deps.ContentService == nil && deps.BrowseRepo != nil && deps.ItemRepo != nil && deps.DetailSvc != nil {
		svc := newDirectContentService(
			deps.BrowseRepo,
			deps.ItemRepo,
			deps.SeasonRepo,
			deps.EpisodeRepo,
			deps.DetailSvc,
			deps.FolderRepo,
			deps.UserStoreProvider,
			deps.AccessFilterFn,
			deps.CatalogSearchProvider,
		)
		svc.catalogUserState = deps.Config != nil && deps.Config.UserDB.Backend != sqliteUserStoreBackend
		svc.libraryArtwork = deps.LibraryArtwork
		svc.files = itemFilesOf(deps.FileResolver)
		deps.ContentService = svc
	}

	// Build UserDataService from store provider if not provided
	if deps.UserDataService == nil && deps.UserStoreProvider != nil && deps.ItemRepo != nil {
		var signalsNotifier signalsChangedNotifier
		if deps.RecWorker != nil {
			signalsNotifier = deps.RecWorker
		}
		var pool *pgxpool.Pool
		if deps.BrowseRepo != nil {
			pool = deps.BrowseRepo.Pool()
		}
		svc := newDirectUserDataService(
			deps.UserStoreProvider,
			deps.ItemRepo,
			deps.EpisodeRepo,
			deps.ProviderIDRepo,
			deps.DetailSvc,
			catalog.NewContinueWatchingProgressFilter(pool),
			signalsNotifier,
			deps.WatchCompletionObserver,
		)
		svc.events = deps.UserStateEvents
		svc.files = itemFilesOf(deps.FileResolver)
		deps.UserDataService = svc
	}

	// Build LoginResolver from auth service if not provided
	if deps.LoginResolver == nil && deps.AuthService != nil && deps.UserStoreProvider != nil && deps.SessionStore != nil {
		pinAttempts := deps.ProfilePINAttempts
		if pinAttempts == nil {
			pinAttempts = ratelimit.NewMemoryAttemptLimiter(ratelimit.ProfilePINPolicy)
		}
		resolver := NewLoginResolver(deps.AuthService, deps.UserStoreProvider, deps.SessionStore, deps.TokenGenerator, deps.Now).
			WithPINAttempts(pinAttempts)
		if deps.DeviceLogin != nil {
			resolver.WithQuickConnect(deps.DeviceLogin)
		}
		deps.LoginResolver = resolver
	}

	if deps.Authenticator == nil && deps.SessionStore != nil {
		deps.Authenticator = NewAuthenticator(deps.SessionStore, deps.AuthService)
	}
	return deps
}

// stripSlashesExceptWeb behaves like chi's middleware.StripSlashes for every
// request, except those targeting the configured Jellyfin-compatible web mount at /web.
// Trailing slashes there are load-bearing: the static handler chain
// (StripPrefix → /web/* → newCompatWebHandler) needs the slash to distinguish
// "/web" (redirect to /web/) from "/web/" (serve index.html). Stripping it
// would collapse "/web/" to "/web" and trigger an infinite 302 loop against
// the /web → /web/ redirect.
func stripSlashesExceptWeb(next http.Handler) http.Handler {
	stripped := middleware.StripSlashes(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/web" || strings.HasPrefix(r.URL.Path, "/web/") {
			next.ServeHTTP(w, r)
			return
		}
		stripped.ServeHTTP(w, r)
	})
}

// registerQuickConnectRoutes serves Jellyfin Quick Connect. The routes spend
// the native device sign-in budgets, keyed by client address: opening a
// request spends device_start, polling and collecting spend device_poll, and
// approving a code spends device_lookup, like the native operations that do
// the same.
func registerQuickConnectRoutes(r chi.Router, deps Dependencies, authHandler *AuthHandler) {
	// Quick Connect is on only when an approved request can also be
	// exchanged for a session.
	var service QuickConnectService
	if _, ok := deps.LoginResolver.(quickConnectLogin); ok {
		service = deps.DeviceLogin
	}
	handler := NewQuickConnectHandler(service)
	limited := func(bucket string, h http.HandlerFunc) http.Handler {
		return compatAuthEndpointRateLimit(deps.RateLimit, bucket)(h)
	}
	r.Get("/QuickConnect/Enabled", handler.HandleEnabled)
	initiate := limited("device_start", handler.HandleInitiate)
	r.Method(http.MethodPost, "/QuickConnect/Initiate", initiate)
	// Jellyfin 10.8 opened requests with GET; later servers keep it.
	r.Method(http.MethodGet, "/QuickConnect/Initiate", initiate)
	r.Method(http.MethodGet, "/QuickConnect/Connect", limited("device_poll", handler.HandleConnect))
	r.Method(http.MethodPost, "/Users/AuthenticateWithQuickConnect", limited("device_poll", authHandler.HandleAuthenticateWithQuickConnect))
	if deps.Authenticator != nil {
		// Only a signed-in session approves, never an API key: an approval
		// gives the device a login session of the account.
		r.With(deps.Authenticator.RequireSession).
			Method(http.MethodPost, "/QuickConnect/Authorize", limited("device_lookup", handler.HandleAuthorize))
	}
}
