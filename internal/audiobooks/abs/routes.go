package abs

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// The API's prefixes: Audiobookshelf's, and Silo's older alias of it.
const (
	apiPrefix    = "/api"
	absAPIPrefix = "/abs/api"
)

// apiPrefixes are the prefixes every authenticated route is served under.
var apiPrefixes = []string{absAPIPrefix, apiPrefix}

// Mount registers the ABS-compatible routes on parent, behind the access log:
// Audiobookshelf's paths at the server root, and the same routes under
// Silo's older /abs prefix (/abs/api/*, /abs/socket.io).
func (h *Handler) Mount(parent chi.Router) {
	declareABSMediaRoutes()
	// Unmatched requests answer as Express does on Audiobookshelf
	// (not_found.go).
	parent.NotFound(h.handleNotFound)
	parent.MethodNotAllowed(h.methodNotAllowed(parent))
	parent.Group(func(r chi.Router) {
		r.Use(h.accessLog)
		h.mountRoutes(r)
	})
}

func (h *Handler) mountRoutes(r chi.Router) {
	h.mountSignInRoutes(r)
	h.mountPublicRoutes(r)

	// Admin routes: accounts, every account's sessions, API keys, server
	// stats and auth settings. Each handler checks the caller's standing,
	// and the writes are audited (admin_audit.go).
	r.Group(func(r chi.Router) {
		r.Use(h.bearerAuth, h.auditAdminWrites)
		for _, prefix := range apiPrefixes {
			h.mountAccountAdminRoutes(r, prefix)
		}
		// Silo's earlier alias of the settings read, kept.
		r.Get(absPathPrefix+"/auth-settings", h.handleAuthSettings)
	})

	// The signed-in user's routes.
	r.Group(func(r chi.Router) {
		r.Use(h.bearerAuth)
		for _, prefix := range apiPrefixes {
			h.mountPlaybackRoutes(r, prefix)
			h.mountProgressRoutes(r, prefix)
			h.mountCollectionRoutes(r, prefix)
			h.mountUserRoutes(r, prefix)
			h.mountBrowseRoutes(r, prefix)
			h.mountCatalogEditRoutes(r, prefix)
		}
	})

	// Admin routes: libraries, tags and genres, server settings, backups,
	// notifications and email, on Silo's services (SetAdmin). The writes are
	// audited.
	r.Group(func(r chi.Router) {
		r.Use(h.bearerAuth, h.auditAdminWrites)
		for _, prefix := range apiPrefixes {
			h.mountAdminRoutes(r, prefix)
		}
	})

	// Socket.io realtime endpoint.
	if h.deps.SocketIO != nil {
		r.Mount("/socket.io", h.deps.SocketIO.Handler())
		r.Mount(absPathPrefix+"/socket.io", h.deps.SocketIO.Handler())
	}
}

// mountSignInRoutes registers discovery, sign-in and OpenID routes, which
// need no bearer.
func (h *Handler) mountSignInRoutes(r chi.Router) {
	// Audiobookshelf serves discovery at the server root (no /api prefix):
	// clients call `${addr}/ping`, `${addr}/login`. The listener is a
	// dedicated one, so the root routes don't collide with Silo's web app.
	// Real ABS has no GET /init; POST /init creates the root user on a new
	// server, which Silo never is.
	for _, prefix := range []string{"", absAPIPrefix} {
		r.Get(prefix+"/ping", h.handleABSPing)
		r.Get(prefix+"/healthcheck", h.handleABSHealthcheck)
		r.Get(prefix+"/status", h.handleABSStatus)
	}
	r.Post("/init", h.handleABSInit)
	// Discovery also answers under /api and /abs, for network probes and
	// clients that pin either prefix.
	for _, prefix := range []string{absPathPrefix, apiPrefix} {
		r.Get(prefix+"/ping", h.handleABSPing)
		r.Get(prefix+"/healthcheck", h.handleABSHealthcheck)
	}

	// Real ABS serves /login at the root, but some clients POST /api/login or
	// /abs/api/login; a client posting to a prefix that 404s shows a generic
	// "unknown error".
	for _, prefix := range []string{"", apiPrefix, absAPIPrefix} {
		r.Post(prefix+"/login", h.handleLogin)
		r.Post(prefix+"/auth/refresh", h.handleRefresh)
	}
	// Logout needs no bearer, so a client whose access token expired can
	// still sign out (login.go).
	r.Post("/logout", h.handleLogout)
	r.Post(apiPrefix+"/logout", h.handleLogout)
	r.Post(absAPIPrefix+"/logout", h.handleLogout)
	r.Post(absAPIPrefix+"/auth/logout", h.handleLogout) // legacy path

	// OpenID sign-in, which this listener does not offer: the routes answer
	// as Audiobookshelf does with OpenID off (auth_settings_handler.go).
	r.Get("/auth/openid", h.handleOpenIDOff)
	r.Get("/auth/openid/callback", h.handleOpenIDOff)
	r.Get("/auth/openid/mobile-redirect", h.handleOpenIDMobileRedirect)
	r.With(h.bearerAuth).Get("/auth/openid/config", h.handleOpenIDConfig)
}

// mountPublicRoutes registers the routes a capability authorizes instead of
// a bearer: covers, a play session's tracks, feeds and shares.
func (h *Handler) mountPublicRoutes(r chi.Router) {
	// Real ABS serves covers without auth (getDoesServerImagesRequireToken
	// returns false for this version).
	for _, prefix := range apiPrefixes {
		r.Get(prefix+"/items/{id}/cover", h.handleItemCover)
		r.Get(prefix+"/authors/{id}/image", h.handleAuthorImage)
	}

	// A play session's audio: the apps call these without a bearer, the
	// session id is the capability. contentUrl is root-relative, so a client
	// whose server address ends in /abs reaches the /abs mount.
	for _, prefix := range []string{"", absPathPrefix} {
		track := prefix + "/public/session/{sid}/track/{idx}"
		r.Get(track, observeABS(h.telemetry, http.MethodGet, track, h.handlePublicTrack))
		r.Head(track, observeABS(h.telemetry, http.MethodHead, track, h.handlePublicTrack))
		// Transcoded (HLS) playback, as Audiobookshelf's HlsRouter.
		hlsPath := prefix + "/hls/{sid}/{file}"
		r.Get(hlsPath, observeABS(h.telemetry, http.MethodGet, hlsPath, h.handleHLSFile))
		r.Head(hlsPath, observeABS(h.telemetry, http.MethodHead, hlsPath, h.handleHLSFile))
	}

	// RSS feeds: the slug is the capability.
	r.Get("/feed/{slug}.xml", h.handlePublicFeed)
	r.Get("/feed/{slug}", h.handlePublicFeed)
	r.Get("/feed/{slug}/cover*", h.handlePublicFeedCover)
	r.Get("/feed/{slug}/item/{episodeId}/*", observeABS(h.telemetry, http.MethodGet, "/feed/{slug}/item/{episodeId}/*", h.handlePublicFeedFile))
	r.Head("/feed/{slug}/item/{episodeId}/*", observeABS(h.telemetry, http.MethodHead, "/feed/{slug}/item/{episodeId}/*", h.handlePublicFeedFile))
	// Silo's earlier episode URL, kept for feeds podcast apps already hold.
	r.Get("/feed/{slug}/file/{ino}", observeABS(h.telemetry, http.MethodGet, "/feed/{slug}/file/{ino}", h.handlePublicFeedFile))
	r.Head("/feed/{slug}/file/{ino}", observeABS(h.telemetry, http.MethodHead, "/feed/{slug}/file/{ino}", h.handlePublicFeedFile))

	// Media item shares: the slug and the share session cookie are the
	// capability.
	for _, prefix := range []string{"", absPathPrefix} {
		r.Get(prefix+"/public/share/{slug}", h.handlePublicShare)
		shareTrack := prefix + "/public/share/{slug}/track/{index}"
		r.Get(shareTrack, observeABS(h.telemetry, http.MethodGet, shareTrack, h.handlePublicShareTrack))
		r.Head(shareTrack, observeABS(h.telemetry, http.MethodHead, shareTrack, h.handlePublicShareTrack))
		r.Get(prefix+"/public/share/{slug}/cover", h.handlePublicShareCover)
		shareDownload := prefix + "/public/share/{slug}/download"
		r.Get(shareDownload, observeABS(h.telemetry, http.MethodGet, shareDownload, h.handlePublicShareDownload))
		r.Head(shareDownload, observeABS(h.telemetry, http.MethodHead, shareDownload, h.handlePublicShareDownload))
		r.Patch(prefix+"/public/share/{slug}/progress", h.handlePublicShareProgress)
	}
}

// mountAccountAdminRoutes registers the account, session, API key, stats and
// auth-settings routes under prefix.
func (h *Handler) mountAccountAdminRoutes(r chi.Router, prefix string) {
	r.Get(prefix+"/users", h.handleListUsers)
	r.Post(prefix+"/users", h.handleCreateUser)
	r.Get(prefix+"/users/online", h.handleOnlineUsers)
	r.Get(prefix+"/users/{id}", h.handleGetUser)
	r.Patch(prefix+"/users/{id}", h.handleUpdateUser)
	r.Delete(prefix+"/users/{id}", h.handleDeleteUser)
	r.Patch(prefix+"/users/{id}/openid-unlink", h.handleUnlinkOpenID)
	r.Get(prefix+"/users/{id}/listening-sessions", h.handleUserListeningSessions)
	r.Get(prefix+"/users/{id}/listening-stats", h.handleUserListeningStats)
	r.Patch(prefix+"/me/password", h.handleChangePassword)
	r.Get(prefix+"/me/bookmarks", h.handleMyBookmarks)
	r.Get(prefix+"/me/bookmarks/{libraryItemId}", h.handleMyItemBookmarks)
	r.Get(prefix+"/sessions", h.handleListSessions)
	r.Get(prefix+"/sessions/open", h.handleOpenSessions)
	r.Delete(prefix+"/sessions/{id}", h.handleDeleteSession)
	r.Post(prefix+"/sessions/batch/delete", h.handleBatchDeleteSessions)
	r.Get(prefix+"/api-keys", h.handleListAPIKeys)
	r.Post(prefix+"/api-keys", h.handleCreateAPIKey)
	r.Patch(prefix+"/api-keys/{id}", h.handleUpdateAPIKey)
	r.Delete(prefix+"/api-keys/{id}", h.handleDeleteAPIKey)
	r.Get(prefix+"/stats/server", h.handleServerStats)
	r.Get(prefix+"/stats/year/{year}", h.handleServerYearStats)
	r.Get(prefix+"/auth-settings", h.handleAuthSettings)
	r.Patch(prefix+"/auth-settings", h.handleUpdateAuthSettings)
}

// mountPlaybackRoutes registers starting a play, the audio files and the
// book download under prefix.
func (h *Handler) mountPlaybackRoutes(r chi.Router, prefix string) {
	r.Post(prefix+"/items/{libraryItemId}/play", h.handlePlayStart)
	r.Post(prefix+"/items/{libraryItemId}/play/{episodeId}", h.handlePlayEpisode)
	// One audio file; Content-Disposition is set on /download. HEAD answers
	// as GET without the body, as Express does for ABS.
	for _, path := range []string{prefix + "/items/{libraryItemId}/file/{ino}", prefix + "/items/{libraryItemId}/file/{ino}/download"} {
		r.Get(path, observeABS(h.telemetry, http.MethodGet, path, h.handleFileStream))
		r.Head(path, observeABS(h.telemetry, http.MethodHead, path, h.handleFileStream))
	}
	// The whole book, zipped.
	itemDownload := prefix + "/items/{id}/download"
	r.Get(itemDownload, observeABS(h.telemetry, http.MethodGet, itemDownload, h.handleItemDownload))
	r.Head(itemDownload, observeABS(h.telemetry, http.MethodHead, itemDownload, h.handleItemDownload))
	r.Post(prefix+"/items/batch/get", h.handleBatchGet)
}

// mountProgressRoutes registers progress, play sessions and bookmarks under
// prefix.
func (h *Handler) mountProgressRoutes(r chi.Router, prefix string) {
	r.Get(prefix+"/me/progress", h.handleGetMyProgress)
	r.Get(prefix+"/me/progress/{libraryItemId}", h.handleGetItemProgress)
	// AudioBooth and Audiobookshelf use PATCH; POST is Silo's earlier alias.
	r.Post(prefix+"/me/progress/{libraryItemId}", h.handleSetItemProgress)
	r.Patch(prefix+"/me/progress/{libraryItemId}", h.handleSetItemProgress)
	r.Delete(prefix+"/me/progress/{libraryItemId}", h.handleDeleteItemProgress)
	r.Patch(prefix+"/me/progress/batch/update", h.handleBatchUpdateProgress)
	// Podcast episode progress: a book has no episodes, so both answer 404.
	r.Get(prefix+"/me/progress/{libraryItemId}/{episodeId}", h.handleGetEpisodeProgress)
	r.Patch(prefix+"/me/progress/{libraryItemId}/{episodeId}", h.handleSetEpisodeProgress)
	r.Get(prefix+"/me/progress/{itemId}/remove-from-continue-listening", h.handleRemoveFromContinueListening)
	r.Get(prefix+"/me/progress/{itemId}/readd-to-continue-listening", h.handleReaddToContinueListening)
	r.Get(prefix+"/me/series/{id}/remove-from-continue-listening", h.handleRemoveSeriesFromContinueListening)
	r.Get(prefix+"/me/series/{id}/readd-to-continue-listening", h.handleReaddSeriesToContinueListening)

	r.Get(prefix+"/session/{sid}", h.handleGetSession)
	r.Post(prefix+"/session/{sid}/sync", h.handleSessionSync)
	// Silo's own heartbeat alias of the sync.
	r.Patch(prefix+"/session/{sid}", h.handleSessionSync)
	r.Post(prefix+"/session/{sid}/close", h.handleSessionClose)
	// Sessions a client recorded offline.
	r.Post(prefix+"/session/local", h.handleSyncLocalSession)
	r.Post(prefix+"/session/local-all", h.handleSyncLocalSessions)

	// POST and PATCH both upsert; DELETE is idempotent.
	r.Post(prefix+"/me/item/{itemId}/bookmark", h.handleUpsertBookmark("bookmark_created"))
	r.Patch(prefix+"/me/item/{itemId}/bookmark", h.handleUpsertBookmark("bookmark_updated"))
	r.Delete(prefix+"/me/item/{itemId}/bookmark/{time}", h.handleDeleteBookmark)
}

// mountCollectionRoutes registers collections, playlists and smart
// collections under prefix.
func (h *Handler) mountCollectionRoutes(r chi.Router, prefix string) {
	// Collections are library-wide, as in Audiobookshelf: readers of the
	// library see them; changes need the update permission and are audited.
	audited := r.With(h.auditAdminWrites)
	r.Get(prefix+"/collections", h.handleListCollections)
	r.Get(prefix+"/libraries/{libraryId}/collections", h.handleListLibraryCollections)
	audited.Post(prefix+"/collections", h.handleCreateCollection)
	r.Get(prefix+"/collections/{id}", h.handleGetCollection)
	audited.Patch(prefix+"/collections/{id}", h.handleUpdateCollection)
	audited.Delete(prefix+"/collections/{id}", h.handleDeleteCollection)
	audited.Post(prefix+"/collections/{id}/book", h.handleAddCollectionBook)
	// Silo's earlier path form of the add above, kept as an alias.
	audited.Post(prefix+"/collections/{id}/book/{bookId}", h.handleAddCollectionBook)
	audited.Delete(prefix+"/collections/{id}/book/{bookId}", h.handleRemoveCollectionBook)
	audited.Post(prefix+"/collections/{id}/batch/add", h.handleBatchAddCollectionBooks)
	audited.Post(prefix+"/collections/{id}/batch/remove", h.handleBatchRemoveCollectionBooks)

	// Playlists are per user and library, as in Audiobookshelf.
	r.Get(prefix+"/playlists", h.handleListPlaylists)
	r.Get(prefix+"/libraries/{libraryId}/playlists", h.handleListLibraryPlaylists)
	r.Post(prefix+"/playlists", h.handleCreatePlaylist)
	r.Post(prefix+"/playlists/collection/{collectionId}", h.handleCreatePlaylistFromCollection)
	r.Get(prefix+"/playlists/{id}", h.handleGetPlaylist)
	r.Patch(prefix+"/playlists/{id}", h.handleUpdatePlaylist)
	r.Delete(prefix+"/playlists/{id}", h.handleDeletePlaylist)
	r.Post(prefix+"/playlists/{id}/item", h.handleAddPlaylistItem)
	r.Post(prefix+"/playlists/{id}/batch/add", h.handleBatchAddPlaylistItems)
	r.Post(prefix+"/playlists/{id}/batch/remove", h.handleBatchRemovePlaylistItems)
	r.Delete(prefix+"/playlists/{id}/item/{libraryItemId}", h.handleRemovePlaylistItem)
	r.Delete(prefix+"/playlists/{id}/item/{libraryItemId}/{episodeId}", h.handleRemovePlaylistEpisode)

	// Silo's smart collections.
	r.Get(prefix+"/me/smart-collections", h.handleListSmartCollections)
	r.Post(prefix+"/me/smart-collections", h.handleCreateSmartCollection)
	r.Get(prefix+"/me/smart-collections/{id}", h.handleGetSmartCollection)
	r.Get(prefix+"/me/smart-collections/{id}/items", h.handleSmartCollectionItems)
	r.Patch(prefix+"/me/smart-collections/{id}", h.handleUpdateSmartCollection)
	r.Delete(prefix+"/me/smart-collections/{id}", h.handleDeleteSmartCollection)
}

// mountUserRoutes registers the user's listening history and sign-ins,
// feeds and shares, metadata search, e-reader devices and the podcast routes
// under prefix.
func (h *Handler) mountUserRoutes(r chi.Router, prefix string) {
	r.Get(prefix+"/me/listening-stats", h.handleListeningStats)
	r.Get(prefix+"/me/stats/year/{year}", h.handleYearStats)
	r.Get(prefix+"/me/listening-sessions", h.handleListeningSessions)
	r.Get(prefix+"/me/listening-sessions/{sid}", h.handleListeningSessionDetail)
	r.Get(prefix+"/me/item/listening-sessions/{libraryItemId}", h.handleItemListeningSessions)
	r.Get(prefix+"/me/item/listening-sessions/{libraryItemId}/{episodeId}", h.handleItemListeningSessions)
	r.Get(prefix+"/me/sessions", h.handleMySessions)
	r.Delete(prefix+"/me/sessions/{id}", h.handleDeleteMySession)

	// Feeds and shares; their writes are administrators', audited.
	audited := r.With(h.auditAdminWrites)
	r.Get(prefix+"/feeds", h.handleListRSSFeeds)
	audited.Post(prefix+"/feeds/item/{itemId}/open", h.handleOpenItemFeed)
	audited.Post(prefix+"/feeds/collection/{collectionId}/open", h.handleOpenCollectionFeed)
	audited.Post(prefix+"/feeds/series/{seriesId}/open", h.handleOpenSeriesFeed)
	audited.Post(prefix+"/feeds/{id}/close", h.handleCloseFeed)
	audited.Post(prefix+"/share/mediaitem", h.handleCreateShare)
	audited.Delete(prefix+"/share/mediaitem/{id}", h.handleDeleteShare)

	// Metadata search with Silo's providers.
	r.Get(prefix+"/search/covers", h.handleSearchCovers)
	r.Get(prefix+"/search/books", h.handleSearchBooks)
	r.Get(prefix+"/search/authors", h.handleSearchAuthor)
	r.Get(prefix+"/search/chapters", h.handleSearchChapters)
	r.Get(prefix+"/search/providers", h.handleSearchProviders)
	r.Get(prefix+"/custom-metadata-providers", h.handleListCustomProviders)
	audited.Post(prefix+"/custom-metadata-providers", h.handleCreateCustomProvider)
	audited.Delete(prefix+"/custom-metadata-providers/{id}", h.handleDeleteCustomProvider)

	// Ebooks and e-reader devices.
	r.Get(prefix+"/items/{id}/ebook/{fileid}", observeABS(h.telemetry, http.MethodGet, prefix+"/items/{id}/ebook/{fileid}", h.handleEbookFile))
	r.Patch(prefix+"/items/{id}/ebook/{fileid}/status", h.handleEbookStatus)
	r.Get(prefix+"/me/ereader-devices", h.handleListEreaderDevices)
	r.Post(prefix+"/me/ereader-devices", h.handleUpdateEreaderDevices)
	r.Post(prefix+"/emails/send-ebook-to-device", h.handleSendEbookToDevice)

	// Podcast routes answer as Audiobookshelf does for a server of book
	// libraries (podcasts_handler.go).
	r.Post(prefix+"/podcasts", h.handleCreatePodcast)
	r.Post(prefix+"/podcasts/feed", h.handlePodcastFeed)
	r.Post(prefix+"/podcasts/opml/parse", h.handleParseOPML)
	r.Post(prefix+"/podcasts/opml/create", h.handleCreatePodcastsFromOPML)
	for _, sub := range []string{"checknew", "downloads", "clear-queue", "search-episode"} {
		r.Get(prefix+"/podcasts/{id}/"+sub, h.handlePodcastItemRoute)
	}
	r.Post(prefix+"/podcasts/{id}/download-episodes", h.handlePodcastItemRoute)
	r.Post(prefix+"/podcasts/{id}/match-episodes", h.handlePodcastItemRoute)
	r.Get(prefix+"/podcasts/{id}/episode/{episodeId}", h.handlePodcastItemRoute)
	r.Patch(prefix+"/podcasts/{id}/episode/{episodeId}", h.handlePodcastItemRoute)
	r.Delete(prefix+"/podcasts/{id}/episode/{episodeId}", h.handlePodcastItemRoute)
	r.Get(prefix+"/libraries/{libraryId}/recent-episodes", h.handleRecentEpisodes)
	r.Get(prefix+"/search/podcast", h.handleSearchPodcast)
}

// mountBrowseRoutes registers the user object, libraries, items, authors and
// series under prefix.
func (h *Handler) mountBrowseRoutes(r chi.Router, prefix string) {
	r.Get(prefix+"/me", h.handleMe)
	// Validates the bearer and answers the /me envelope, so a client resumes
	// without signing in again.
	r.Post(prefix+"/authorize", h.handleABSAuthorize)
	r.Get(prefix+"/me/items-in-progress", h.handleItemsInProgress)
	r.Get(prefix+"/libraries", h.handleLibraries)
	r.Get(prefix+"/libraries/{libraryId}", h.handleLibraryDetail)
	r.Get(prefix+"/libraries/{libraryId}/items", h.handleLibraryItems)
	r.Get(prefix+"/libraries/{libraryId}/authors", h.handleLibraryAuthors)
	r.Get(prefix+"/libraries/{libraryId}/series", h.handleLibrarySeries)
	r.Get(prefix+"/libraries/{libraryId}/series/{seriesId}", h.handleLibrarySeriesDetail)
	r.Get(prefix+"/libraries/{libraryId}/search", h.handleLibrarySearch)
	r.Get(prefix+"/libraries/{libraryId}/personalized", h.handlePersonalized)
	r.Get(prefix+"/libraries/{libraryId}/filterdata", h.handleLibraryFilterData)
	r.Get(prefix+"/libraries/{libraryId}/narrators", h.handleLibraryNarrators)
	r.Get(prefix+"/libraries/{libraryId}/stats", h.handleLibraryStats)
	r.Get(prefix+"/libraries/{libraryId}/episode-downloads", h.handleEpisodeDownloads)
	r.Get(prefix+"/items/{id}", h.handleItem)
	// Silo's similar items (empty without a recommender).
	r.Get(prefix+"/items/{id}/similar", h.handleSimilarItems)
	r.Get(prefix+"/authors/{id}", h.handleAuthorDetail)
	r.Get(prefix+"/series/{id}", h.handleSeriesDetail)
}
