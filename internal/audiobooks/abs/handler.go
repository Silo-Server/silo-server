// Package abs implements the Audiobookshelf-mobile-app compatibility surface.
// It mints self-contained JWTs signed with a per-deployment secret and serves
// the /abs/api/* and /abs/public/* routes, as well as the canonical
// root-level paths real ABS clients build against (e.g. /login, /api/items).
//
// Stage 1 lands the package skeleton: Handler struct, interface stubs for
// silo-side dependencies, and an empty Mount() method. Real route handlers
// are added in subsequent stages (auth, file serving, progress, browse).
package abs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netguard"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
)

// ---------------------------------------------------------------------------
// Dependency interfaces
// ---------------------------------------------------------------------------

// AudiobookLibrary is the narrow library view the ABS handlers expose.
// The production adapter (Stage 7) builds these from media_folders WHERE
// type = 'audiobooks'.
type AudiobookLibrary struct {
	ID   int64
	Name string
	Type string // always "audiobooks" for this surface
	// Folders are the library's folder paths, ABS's library folders.
	Folders []AudiobookLibraryFolder
	// DisplayOrder is the library's 1-based position in the caller's list.
	DisplayOrder int
	// LastScannedAt is when a scan of the library last finished; CreatedAt
	// is when its first book appeared. Either is nil when unknown.
	LastScannedAt *time.Time
	CreatedAt     *time.Time
	// WatcherEnabled reports the library's real-time monitoring switch.
	WatcherEnabled bool
}

// AudiobookLibraryFolder is one folder path of a library
// (media_folder_paths): its row ID, stable across scans, and its path.
type AudiobookLibraryFolder struct {
	ID   int64
	Path string
}

// MediaStore is the slice of silo's catalog the ABS handler reads.
// Real impl: catalog.ItemRepository + scanner.FileRepository wrapped in
// a small adapter struct added in a later stage.
type MediaStore interface {
	GetAudiobookByID(ctx context.Context, contentID string, access catalog.AccessFilter) (*models.MediaItem, error)
	// GetAudiobooksByIDs batch-fetches audiobooks by content_id (people + series
	// hydrated once), keyed by content_id, for list/shelf handlers.
	GetAudiobooksByIDs(ctx context.Context, contentIDs []string, access catalog.AccessFilter) (map[string]*models.MediaItem, error)
	// ListAudiobooks returns a page of audiobooks. When libraryID is non-zero
	// it filters to items in that media_folder; 0 means all audiobook items.
	// q carries the ABS filter and sort, applied in SQL (ItemsQuery{} for
	// none). limit <= 0 returns every match.
	ListAudiobooks(ctx context.Context, libraryID int64, limit, offset int, access catalog.AccessFilter, q ItemsQuery) ([]*models.MediaItem, int, error)
	// StreamAudiobooks lists every match like ListAudiobooks with limit 0,
	// reporting the total to onTotal first and then handing the books to
	// emit in order, a batch at a time.
	StreamAudiobooks(ctx context.Context, libraryID int64, access catalog.AccessFilter, q ItemsQuery, onTotal func(int) error, emit func([]*models.MediaItem) error) error
	// ListAudiobooksCollapsed is ListAudiobooks with each series folded into
	// its first book in the requested order (ABS collapseseries=1); total
	// counts the folded entries.
	ListAudiobooksCollapsed(ctx context.Context, libraryID int64, limit, offset int, access catalog.AccessFilter, q ItemsQuery) ([]CollapsedAudiobook, int, error)
	GetMediaFiles(ctx context.Context, contentID string, access catalog.AccessFilter) ([]*models.MediaFile, error)
	// ListAudiobookLibraries returns media_folder rows with type='audiobooks'.
	ListAudiobookLibraries(ctx context.Context, access catalog.AccessFilter) ([]AudiobookLibrary, error)
	// SearchAudiobooks returns up to limit books in the library whose title
	// contains query, for the ABS /libraries/{id}/search endpoint. Like
	// Audiobookshelf it does not match author or narrator names (those have
	// their own result lists). Hydrates People so the mapper has
	// author/narrator names.
	SearchAudiobooks(ctx context.Context, libraryID int64, query string, limit int, access catalog.AccessFilter) ([]*models.MediaItem, error)
	// LibraryFilterData aggregates the library's filter menu values and
	// counts (ABS libraryFilters.getFilterData), unsorted.
	LibraryFilterData(ctx context.Context, libraryID int64, access catalog.AccessFilter) (FilterData, error)
	// ListLibraryNarrators returns each narrator of the library's books with
	// how many books they read, unsorted.
	ListLibraryNarrators(ctx context.Context, libraryID int64, access catalog.AccessFilter) ([]NarratorSummary, error)
	// LibraryStats aggregates the ABS /libraries/{id}/stats totals and top
	// lists.
	LibraryStats(ctx context.Context, libraryID int64, access catalog.AccessFilter) (LibraryStats, error)
	// LibraryTotals is the library list's include=stats object: the visible
	// books' size, duration, audio file count and number.
	LibraryTotals(ctx context.Context, libraryID int64, access catalog.AccessFilter) (LibraryTotals, error)
	// ListContinueSeriesShelf returns, for up to limit series the profile has
	// finished a book of, started none of and not finished, the next
	// unfinished book, latest listened series first, and the number of such
	// series.
	ListContinueSeriesShelf(ctx context.Context, libraryID int64, userID, profileID string, limit int, access catalog.AccessFilter) ([]ContinueSeriesEntry, int, error)
	// ListRecentSeriesShelf returns up to limit series first added in the
	// last 60 days, newest first, with their books, and how many there are.
	ListRecentSeriesShelf(ctx context.Context, libraryID int64, limit int, access catalog.AccessFilter) ([]RecentSeries, int, error)
	// ListDiscoverShelf returns up to limit random books the profile has not
	// started that are in no series or open a series it has not started, and
	// how many books it drew them from.
	ListDiscoverShelf(ctx context.Context, libraryID int64, userID, profileID string, limit int, access catalog.AccessFilter) ([]*models.MediaItem, int, error)
	// ListNewestAuthorsShelf returns up to limit authors first added in the
	// last 60 days, newest first, and how many there are.
	ListNewestAuthorsShelf(ctx context.Context, libraryID int64, limit int, access catalog.AccessFilter) ([]ShelfAuthor, int, error)
	// ListLibraryAuthors returns one page of distinct audiobook authors (from a
	// precomputed materialized view) plus the total author count. sortBy is one
	// of Audiobookshelf's "name", "lastFirst", "addedAt", "updatedAt" or
	// "numBooks"; any other value lists in the order authors were added.
	// limit<=0 returns all.
	ListLibraryAuthors(ctx context.Context, libraryID int64, limit, offset int, sortBy string, sortDesc bool, access catalog.AccessFilter) ([]AuthorSummary, int, error)
	// ListLibrarySeries returns one page of the library's series, sorted by
	// name, plus the total. limit<=0 returns all. It is ListLibrarySeriesPage
	// without filter for callers that only need names and cover previews.
	ListLibrarySeries(ctx context.Context, libraryID int64, limit, offset int, access catalog.AccessFilter) ([]SeriesSummary, int, error)
	// ListLibrarySeriesPage returns one page of the library's series with
	// Audiobookshelf's series-list filter and sort applied, every visible
	// book ID of each, and the total. A series is listed when the viewer may
	// see one of its books in the library.
	ListLibrarySeriesPage(ctx context.Context, libraryID int64, q SeriesQuery, access catalog.AccessFilter) ([]SeriesSummary, int, error)
	// SearchLibraryAuthors and SearchLibrarySeries return up to limit authors
	// or series in the library whose name contains term, prefix matches first,
	// counting only books the viewer may see. Series carry every visible book
	// ID.
	SearchLibraryAuthors(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]AuthorSummary, error)
	SearchLibrarySeries(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]SeriesSummary, error)
	// SearchLibraryNarrators and SearchLibraryGenres return up to limit
	// narrator names or genres of the library's visible books that contain
	// term, with the number of such books. Genres come most-used first.
	SearchLibraryNarrators(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]NameCount, error)
	SearchLibraryGenres(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]NameCount, error)
	// GetAuthorByID returns the author with the given people.id plus
	// their audiobooks the viewer may see, most recently added first.
	// Returns ErrNotFound when the person authored no such audiobook.
	GetAuthorByID(ctx context.Context, authorID string, access catalog.AccessFilter) (Author, error)
	// GetSeriesByName returns the canonical series (case-insensitive
	// match on audiobook_series.series_name) with its books ordered
	// by series_index ASC (NULLS LAST), title fallback. Returns
	// ErrNotFound when no rows match.
	GetSeriesByName(ctx context.Context, seriesName string, access catalog.AccessFilter) (Series, error)
	// GetMediaFilesForAudiobooks is GetMediaFiles for several books the
	// caller has already authorized, keyed by content ID, in one query.
	GetMediaFilesForAudiobooks(ctx context.Context, contentIDs []string, access catalog.AccessFilter) (map[string][]*models.MediaFile, error)
	// AudiobooksInLibrary returns which of contentIDs are audiobooks in the
	// library that the viewer may see.
	AudiobooksInLibrary(ctx context.Context, libraryID int64, contentIDs []string, access catalog.AccessFilter) (map[string]bool, error)
	// FinishedAudiobooks returns which of contentIDs the profile has
	// finished.
	FinishedAudiobooks(ctx context.Context, userID, profileID string, contentIDs []string) (map[string]bool, error)
	// AudiobookPosterPath returns the stored poster path of an audiobook, or
	// ErrNotFound when no audiobook has contentID.
	AudiobookPosterPath(ctx context.Context, contentID string) (string, error)
	// AuthorPhotoPath returns the stored photo path of a person who authored
	// at least one audiobook, or ErrNotFound for anyone else.
	AuthorPhotoPath(ctx context.Context, authorID string) (string, error)
}

// AuthorSummary is an aggregated author entry for /libraries/{id}/authors.
type AuthorSummary struct {
	ID       string
	Name     string
	NumBooks int
	// HasPhoto reports whether the author's people row carries a photo, so
	// list responses can emit a non-null imagePath (the client's cue to
	// fetch /api/authors/{id}/image).
	HasPhoto    bool
	Description string
	AddedAt     time.Time
	UpdatedAt   time.Time
}

// NameCount is a narrator or genre search hit with its number of books.
type NameCount struct {
	Name  string
	Count int
}

// SeriesQuery carries the Audiobookshelf /libraries/{id}/series options the
// store applies in SQL.
type SeriesQuery struct {
	// Sort is one of name, numBooks, addedAt, totalDuration, lastBookAdded,
	// lastBookUpdated or random; any other value lists series in the order
	// they were added.
	Sort string
	Desc bool
	// Filter applies when its kind is one Audiobookshelf's series list
	// honors (genres, tags, authors, narrators, publishers, languages,
	// progress); any other filter is ignored, as there.
	Filter Filter
	// UserID and ProfileID name the viewer whose progress a progress filter
	// reads.
	UserID    string
	ProfileID string
	// Limit is the page size. 0 lists nothing but still counts, which is
	// what Audiobookshelf answers when a client sends no limit.
	Limit  int
	Offset int
}

// SeriesSummary is an aggregated series entry for /libraries/{id}/series.
//
// Books carries up to four cover-preview entries for shelves; BookIDs every
// visible book of the series in series order.
type SeriesSummary struct {
	ID       string
	Name     string
	NumBooks int
	Books    []SeriesBookPreview
	BookIDs  []string
	// AddedAt is when the series' first book was added to the library;
	// UpdatedAt is the latest change to a book's series entry.
	AddedAt   time.Time
	UpdatedAt time.Time
	// TotalDuration is the summed length of the books in seconds, set when
	// the query sorts by totalDuration.
	TotalDuration float64
}

// SeriesBookPreview is a single book id+title pair returned alongside
// each SeriesSummary. The /libraries/{id}/series handler expands these
// into full minified LibraryItem entries (with cover URLs) on the wire.
type SeriesBookPreview struct {
	ContentID string
	Title     string
	UpdatedAt time.Time
}

// Author is the detail-shape author with embedded books list.
type Author struct {
	ID          string
	Name        string
	PosterPath  string // resolved via CoverResolver on emit
	Description string
	AddedAt     time.Time
	UpdatedAt   time.Time
	Books       []*models.MediaItem
}

// SeriesID is the ABS ID of the series a book names: the name lowercased,
// LOWER(series_name) in SQL. Series have no table of their own; a series is
// every audiobook_series row whose name matches case-insensitively, so the
// list, the detail, the series filter, and collapseseries all group and look
// up by this key, and lookups also accept the name itself in any case. The
// store reads the key from the database (AudiobookSeriesMembership.Key);
// this Go form is the fallback for an item hydrated without it.
func SeriesID(name string) string {
	return strings.ToLower(name)
}

// Series is the detail-shape series with books ordered by series_index.
type Series struct {
	ID    string // SeriesID of Name
	Name  string // canonical series_name
	Books []*models.MediaItem
	// AddedAt and UpdatedAt are as in SeriesSummary.
	AddedAt   time.Time
	UpdatedAt time.Time
}

// TokenStore persists and validates the ABS JWT JTIs that back the
// revocable-token surface (login, refresh, logout, bearerAuth).
// Real impl: a thin repo over the abs_tokens table added in Stage 2.
type TokenStore interface {
	// IssueTokens persists newly minted tokens for one account only while
	// the credential they were minted from is still live, and returns
	// ErrNotFound, storing nothing, once it is not. A sign-out everywhere
	// that commits after the request checked its credential must not leave
	// tokens the request stores afterwards.
	IssueTokens(ctx context.Context, from TokenSource, tokens ...ABSToken) error
	// GetTokenByJTI looks up a token by its JTI; returns ErrNotFound if absent.
	GetTokenByJTI(ctx context.Context, jti string) (ABSToken, error)
	// RevokeTokenByJTI marks a JTI as revoked (sets revoked_at).
	RevokeTokenByJTI(ctx context.Context, jti string) error
	// RevokeTokensForPrincipal revokes every active access/refresh token for a
	// user profile. Logout uses this to invalidate refresh tokens as well as the
	// presented access token.
	RevokeTokensForPrincipal(ctx context.Context, userID, profileID string) error
	// TouchToken extends last_seen_at for active-session bookkeeping.
	TouchToken(ctx context.Context, jti string) error
}

// ABSToken is the in-memory representation of a persisted JTI row.
type ABSToken struct {
	ID        string
	UserID    string
	ProfileID string
	Type      string
	JTI       string
	ExpiresAt time.Time
	RevokedAt *time.Time
	// ReplacedBy is the JTI of the refresh token a rotation exchanged this
	// one for; empty when it was never rotated.
	ReplacedBy string
	// FamilyID ties every access and rotated refresh token minted from one
	// sign-in together so ending that sign-in revokes the whole family.
	FamilyID string
}

// SignInFamilyStore is an optional extension of TokenStore that tracks
// per-sign-in token families and checks whether a sign-in family or API key
// that opened a playback session is still active.
type SignInFamilyStore interface {
	EndSignInFamily(ctx context.Context, userID, profileID, id string) (ended bool, familyID string, err error)
	RevokeTokenFamilyByJTI(ctx context.Context, userID, profileID, jti string) (familyID string, err error)
	IsSignInFamilyActive(ctx context.Context, userID, profileID, familyID string) (bool, error)
	IsAPIKeyActive(ctx context.Context, keyID int64) (bool, error)
}

// PlaybackSessionCloseStore is an optional extension of ABSPlaybackSessionStore
// that returns the open playback sessions it closed so callers can tear down
// native sessions and local/remote HLS transcodes.
type PlaybackSessionCloseStore interface {
	CloseOpenSessionsForPrincipalReturning(ctx context.Context, userID, profileID string) ([]ABSPlaybackSession, error)
	CloseOpenSessionsForFamilyReturning(ctx context.Context, userID, profileID, familyID string) ([]ABSPlaybackSession, error)
}

// TokenSource is the credential a request mints tokens from, which
// TokenStore.IssueTokens checks is still live.
type TokenSource struct {
	// JTI is the token the request presented.
	JTI string
	// Rotate revokes JTI as the new tokens are stored, so a refresh token
	// is exchanged once, and records the new refresh token among them as
	// its ReplacedBy.
	Rotate bool
	// LoginSessionID is the login session a sign-in's credential check
	// opened.
	LoginSessionID string
}

// Principal is who an ABS sign-in authenticated.
type Principal struct {
	UserID string
	// ProfileID is empty only for an account that has no profiles.
	ProfileID   string
	DisplayName string
	// PINRevision is the profile's PIN revision, read before its PIN was
	// checked. Tokens carry it so a later PIN change ends them (see
	// ProfileVerifier).
	PINRevision int64
	// LoginSessionID is the login session the credential check opened. A
	// sign-out everywhere revokes it, so the sign-in's tokens are stored
	// only while it is live.
	LoginSessionID string
	// APIKeyID is the Silo API key a bearer authenticated with, if any.
	APIKeyID int64
}

// Sign-in refusals for a profile's PIN. "username#profile" names the profile
// and "password#pin" carries its PIN, as on the Jellyfin-compatible listener.
var (
	// ErrProfilePINRequired: the sign-in selects a PIN-protected profile
	// without its PIN, or picks a PIN-protected primary without naming it.
	ErrProfilePINRequired = errors.New("profile PIN required")
	// ErrProfilePINIncorrect: the PIN given does not match the profile's.
	ErrProfilePINIncorrect = errors.New("incorrect profile PIN")
	// ErrProfilePINLocked: the profile is locked after too many incorrect
	// PINs, on any sign-in surface.
	ErrProfilePINLocked = errors.New("profile locked after too many incorrect PINs")
	// ErrTokenProfileUnverified: the token's profile no longer accepts it.
	ErrTokenProfileUnverified = errors.New("token no longer valid for its profile")
)

// ErrOwnerUnavailable: the stored owner of a capability such as a public RSS
// feed no longer exists, is disabled, or has lost its profile.
var ErrOwnerUnavailable = errors.New("owner unavailable")

// ProfileCredentialValidator validates a (username, password) pair against
// silo's auth backend, including the selected profile's PIN.
type ProfileCredentialValidator interface {
	Validate(ctx context.Context, username, password string) (Principal, error)
}

// ProfileVerifier checks that the profile an ABS token names still accepts
// it: the profile exists, and when it has a PIN, pinRevision (nil for a token
// minted before tokens carried one) is its current PIN revision. A token
// naming no profile is accepted only while the account has no profiles.
// Returns ErrTokenProfileUnverified when it does not.
type ProfileVerifier interface {
	VerifyTokenProfile(ctx context.Context, userID, profileID string, pinRevision *int64) error
}

// AccessResolver resolves the ABS-authenticated user/profile into the same
// effective catalog access filter used by silo's native API.
type AccessResolver interface {
	ResolveABSAccess(ctx context.Context, userID, profileID string) (catalog.AccessFilter, error)
	// ResolveABSOwnerAccess resolves the owner of a stored capability, such
	// as a public feed, from its account and profile as they are now. It
	// returns ErrOwnerUnavailable when the owner's account is missing or
	// disabled or its profile is gone. actingAdmin reports whether the owner
	// may use server admin powers, by the built-in acting-admin rule: the
	// account holds the admin role and the owner is its primary profile, or
	// the account has no profiles. Any other profile on an admin account is a
	// household member. An operator's custom policy override of the native
	// admin gate is not consulted.
	ResolveABSOwnerAccess(ctx context.Context, userID, profileID string) (filter catalog.AccessFilter, actingAdmin bool, err error)
}

// SocketIOServer exposes the Socket.io HTTP handler. The concrete
// implementation lives in internal/audiobooks/abssocket. Keeping the
// interface here avoids a circular import: handler.go uses it, abssocket
// imports abs for the handler's socket methods, and the wiring is done by
// the caller (service.go) that imports both packages.
type SocketIOServer interface {
	Handler() http.Handler
}

// Recommender powers /items/{id}/similar. nil → route returns an empty list.
type Recommender interface {
	Similar(ctx context.Context, contentID string, limit int) ([]string, error)
}

// Downloads applies Silo's download rules to ABS downloads: the server's Allow
// downloads setting, the account's download permission, and the policy engine.
// The /download route is served through ServeDirect, so the download bandwidth
// limits apply there too; RSS feeds only check their owner with
// CheckDownloadAllowed, and their files are served without those limits.
// *downloads.Service satisfies it, as it does jellycompat.DownloadServer.
type Downloads interface {
	// CheckDownloadAllowed returns nil when the account may download now.
	CheckDownloadAllowed(ctx context.Context, userID int) error
	ServeDirect(ctx context.Context, w http.ResponseWriter, r *http.Request, userID, fileID int, format string, filter catalog.AccessFilter) error
}

// ---------------------------------------------------------------------------
// Config provider
// ---------------------------------------------------------------------------

// ConfigProvider supplies runtime config values the ABS handler needs.
// Keeps the handler decoupled from any particular settings-store shape.
type ConfigProvider interface {
	// JWTSecret returns the HMAC-SHA256 signing secret for ABS JWTs.
	JWTSecret(ctx context.Context) ([]byte, error)
	// AccessTTL / RefreshTTL are the default token lifetimes; zero means
	// "use built-in default (24 h / 30 d)".
	AccessTTL(ctx context.Context) (time.Duration, error)
	RefreshTTL(ctx context.Context) (time.Duration, error)
	// StandaloneLoginEnabled reports whether body-creds login is permitted
	// (i.e., operator has not disabled it in settings).
	StandaloneLoginEnabled(ctx context.Context) (bool, error)
}

// ---------------------------------------------------------------------------
// Dependencies + Handler
// ---------------------------------------------------------------------------

// Dependencies bundles everything the Handler needs at construction time.
type Dependencies struct {
	MediaStore    MediaStore
	TokenStore    TokenStore
	CredValidator ProfileCredentialValidator
	// ProfileVerifier rechecks a token's profile on every authenticated
	// request and on refresh. BuildABSHandler sets it with CredValidator;
	// nil skips the check.
	ProfileVerifier ProfileVerifier
	AccessResolver  AccessResolver
	// AccountResolver reads the account and profile an ABS principal acts
	// as, for the user object. Optional; without it, or when it fails, the
	// user object names the principal by its login display name or user ID
	// and reports the least-privileged account type.
	AccountResolver func(ctx context.Context, userID, profileID string) (Account, error)
	// APIKeys authenticates Silo API keys presented as ABS bearers. Nil
	// refuses them.
	APIKeys APIKeyAuthenticator
	// LibraryWatcher reports whether Silo scans libraries when their files
	// change (the server-wide scanner.realtime_monitoring setting), for the
	// serverSettings scannerDisableWatcher flag. Nil reports it off.
	LibraryWatcher func(ctx context.Context) bool
	Config         ConfigProvider
	// Publisher sends Socket.IO events (socket_events.go). May be nil.
	Publisher SocketPublisher
	// UserStateEvents announces progress changes to Silo's own clients and
	// the Jellyfin-compatible sockets (user_state_events.go). May be nil.
	UserStateEvents UserStateEvents
	// Audit records the admin routes' writes in Silo's audit log
	// (admin_audit.go). Its zero value records none.
	Audit        AuditLog
	Recommender  Recommender   // may be nil
	LoginLimiter *LoginLimiter // may be nil — one is created if absent
	// InstallID returns the current plugin install ID for building
	// host-proxy-routable URLs. Defaults to "silo.audiobooks" when nil.
	InstallID func() string
	// ProgressStore provides access to user_watch_progress for ABS
	// progress endpoints. May be nil; handlers degrade gracefully.
	ProgressStore ProgressStore
	// PlaybackSessionStore persists abs_playback_sessions rows
	// (migration 143) for /session/{sid}/sync and /session/{sid}/close.
	// May be nil; handlers degrade gracefully.
	PlaybackSessionStore ABSPlaybackSessionStore
	// BookmarkStore persists ABS bookmark rows (migration 148) for the
	// POST/PATCH/DELETE /me/item/{itemId}/bookmark endpoints. May be
	// nil; handlers respond 503 when unset.
	BookmarkStore BookmarkStore
	// CollectionStore persists ABS user-collection rows (migrations 149 + 150).
	// May be nil; handlers respond 503 when unset.
	CollectionStore CollectionStore
	// PlaylistStore persists ABS playlist rows (migrations 151 + 152).
	// May be nil; handlers respond 503 when unset.
	PlaylistStore PlaylistStore
	// SmartCollectionStore persists user_personal_collections rows with
	// collection_type='smart' (migration 156 unified the old
	// abs_smart_collections table into the canonical store).
	// May be nil; handlers respond 503 when unset.
	SmartCollectionStore SmartCollectionStore
	// RSSFeedStore persists abs_rss_feeds rows (migration 155).
	// May be nil; handlers respond 503 when unset.
	RSSFeedStore RSSFeedStore
	// Admin backs the admin routes (users, every user's sessions, API keys,
	// server stats). May be nil; those routes answer 503 when unset.
	Admin AdminStore
	// ShareStore persists media item shares and their listener sessions.
	// May be nil; the share routes then find no share.
	ShareStore ShareStore
	// ShareAttempts limits public share lookups per client address. Nil
	// uses a process-local limiter.
	ShareAttempts *ratelimit.AttemptLimiter
	// FeedAttempts limits unauthenticated public RSS feed lookups per client
	// address. Nil uses a process-local limiter.
	FeedAttempts *ratelimit.AttemptLimiter
	// EreaderDeviceStore persists the e-reader devices users save. May be
	// nil; users then have none.
	EreaderDeviceStore EreaderDeviceStore
	// MetadataSearcher looks books up with Silo's metadata providers for the
	// /api/search routes. May be nil; searches then find nothing.
	MetadataSearcher MetadataSearcher
	// SocketIO is the Socket.io server mounted at /abs/socket.io/. May be nil;
	// the route is only registered when a non-nil value is supplied.
	SocketIO SocketIOServer
	// NativeSessions mirrors ABS playback into Silo's native playback session
	// manager so shared live-session views, limits, and stale-session cleanup
	// see Audiobookshelf-compatible clients. May be nil; ABS playback still
	// functions, but admin live-session visibility is unavailable.
	NativeSessions PlaybackSessionManager
	// NativeSessionSyncer flushes native session-manager state into the shared
	// admin live-session table after ABS play/sync/close events.
	NativeSessionSyncer PlaybackSessionSyncer
	// DemoSettings and AccountIsAdmin decide sign-out in demo mode
	// (demoRestricted); a nil DemoSettings means demo mode cannot be on.
	DemoSettings   DemoSettingsReader
	AccountIsAdmin func(ctx context.Context, userID string) (bool, error)
	// CoverResolver translates a raw silo poster path (e.g.
	// "local/audiobooks/.../original.webp") into a fully-qualified URL
	// the ABS client can fetch. Optional; when nil, /api/items/{id}/cover
	// 404s rather than redirecting to an unreachable relative path.
	CoverResolver func(ctx context.Context, path, variant string) string
	// CoverFetcher reads cover bytes for server-side jpeg/png transcoding
	// (handling local signed artwork URLs directly from the blob store and
	// applying netguard to remote URLs). When nil, serveTranscodedCover uses
	// its own netguard HTTP client for public http(s) URLs only.
	CoverFetcher func(ctx context.Context, target string) ([]byte, error)
	// CatalogEditor saves the catalog edits of the item, author and series
	// routes. Nil answers those writes with 500.
	CatalogEditor CatalogEditor
}

// Handler wires the /abs/api/* and canonical ABS-client paths.
type Handler struct {
	deps Dependencies
	// telemetry is the local observation-only stream registry, shared with the
	// native API process. Must be set before Mount: Mount is what registers the
	// wrapped handlers, so a later call would have no effect.
	telemetry *streamtelemetry.Registry
	// downloads is the router's download service, built after this handler.
	// Nil refuses every download.
	downloads Downloads
	// hls holds this server's transcodes of HLS sessions; nil until
	// EnableHLS, and every session then plays directly.
	hls *hlsStreams
	// admin holds the services behind the admin routes (SetAdmin).
	admin AdminServices
	// accounts changes login accounts for the user routes; built by the
	// router after this handler (SetAccountManager).
	accounts AccountManager
	// actingAdminPolicy is the operator's acting-admin policy
	// (SetActingAdminPolicy); nil applies the built-in rule alone.
	actingAdminPolicy ActingAdminPolicy
	// shareAttempts limits public share slug lookups (shares_handler.go).
	shareAttempts *ratelimit.AttemptLimiter
	// feedAttempts limits public RSS feed slug lookups (rss_handler.go).
	feedAttempts *ratelimit.AttemptLimiter
	// ownLoginLimiter is true when New constructed LoginLimiter itself and
	// Close should stop its janitor goroutine.
	ownLoginLimiter bool
	coverClient     *http.Client
	coverSem        chan struct{}
	coverFlight     singleflight.Group
	coverCache      *coverTranscodeCache
	closeOnce       sync.Once
	closeCh         chan struct{}
	batchSem        chan struct{}
	batchWG         sync.WaitGroup
}

// SetStreamTelemetry wires local stream observation. A nil registry is a
// complete no-op. Call before Mount.
func (h *Handler) SetStreamTelemetry(registry *streamtelemetry.Registry) {
	h.telemetry = registry
}

// SetDownloads wires the download service. Call before serving requests.
func (h *Handler) SetDownloads(d Downloads) {
	h.downloads = d
}

// SkipMediaCompression reports whether an ABS media route must retain the
// server's original ResponseWriter for sendfile and optional interface support.
func SkipMediaCompression(r *http.Request) bool {
	const (
		apiSegment       = "api"
		absSegment       = "abs"
		backupsSegment   = "backups"
		downloadSegment  = "download"
		fileSegment      = "file"
		itemsSegment     = "items"
		librariesSegment = "libraries"
		publicSegment    = "public"
		sessionSegment   = "session"
		hlsSegment       = "hls"
		shareSegment     = "share"
	)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case len(p) == 5 && p[0] == apiSegment && p[1] == itemsSegment && p[2] != "" && p[3] == fileSegment && p[4] != "":
		return true
	case len(p) == 6 && p[0] == apiSegment && p[1] == itemsSegment && p[2] != "" && p[3] == fileSegment && p[4] != "" && p[5] == downloadSegment:
		return true
	case len(p) == 6 && p[0] == absSegment && p[1] == apiSegment && p[2] == itemsSegment && p[3] != "" && p[4] == fileSegment && p[5] != "":
		return true
	case len(p) == 7 && p[0] == absSegment && p[1] == apiSegment && p[2] == itemsSegment && p[3] != "" && p[4] == fileSegment && p[5] != "" && p[6] == downloadSegment:
		return true
	case len(p) == 4 && p[0] == apiSegment && p[1] == itemsSegment && p[2] != "" && p[3] == downloadSegment:
		return true
	case len(p) == 5 && p[0] == absSegment && p[1] == apiSegment && p[2] == itemsSegment && p[3] != "" && p[4] == downloadSegment:
		return true
	case len(p) == 4 && p[0] == apiSegment && (p[1] == librariesSegment || p[1] == backupsSegment) && p[2] != "" && p[3] == downloadSegment:
		return true
	case len(p) == 5 && p[0] == absSegment && p[1] == apiSegment && (p[2] == librariesSegment || p[2] == backupsSegment) && p[3] != "" && p[4] == downloadSegment:
		return true
	case len(p) == 5 && p[0] == publicSegment && p[1] == sessionSegment && p[2] != "" && p[3] == "track" && p[4] != "":
		return true
	case len(p) == 6 && p[0] == absSegment && p[1] == publicSegment && p[2] == sessionSegment && p[3] != "" && p[4] == "track" && p[5] != "":
		return true
	case len(p) == 4 && p[0] == "feed" && p[1] != "" && p[2] == fileSegment && p[3] != "":
		return true
	case len(p) == 5 && p[0] == "feed" && p[1] != "" && p[2] == "item" && p[3] != "":
		return true
	case len(p) == 5 && p[0] == publicSegment && p[1] == shareSegment && p[3] == "track":
		return true
	case len(p) == 6 && p[0] == absSegment && p[1] == publicSegment && p[2] == shareSegment && p[4] == "track":
		return true
	case len(p) == 4 && p[0] == publicSegment && p[1] == shareSegment && p[3] == downloadSegment:
		return true
	case len(p) == 5 && p[0] == absSegment && p[1] == publicSegment && p[2] == shareSegment && p[4] == downloadSegment:
		return true
	case len(p) == 3 && p[0] == hlsSegment && p[1] != "" && strings.HasSuffix(p[2], ".ts"):
		return true
	case len(p) == 4 && p[0] == absSegment && p[1] == hlsSegment && p[2] != "" && strings.HasSuffix(p[3], ".ts"):
		return true
	default:
		return false
	}
}

// ShareAttemptPolicy and FeedAttemptPolicy are the rate-limit policies for
// unauthenticated public share and RSS feed slug lookups.
var (
	ShareAttemptPolicy = shareAttemptPolicy
	FeedAttemptPolicy  = ratelimit.AttemptPolicy{MaxAttempts: 60, Window: 10 * time.Minute}
)

// New constructs an ABS Handler. Sensible defaults are applied for optional
// fields (LoginLimiter, InstallID).
//
// MediaStore is required: many handlers (libraries, items, me, play) deref
// it unconditionally on the request hot path, and a nil store would panic
// the first time a real request hits them. Fail fast at construction so
// misconfigured deployments break at startup rather than silently passing
// /login and crashing on the next request.
func New(deps Dependencies) *Handler {
	if deps.MediaStore == nil {
		panic("abs.New: MediaStore is required")
	}
	ownLoginLimiter := false
	if deps.LoginLimiter == nil {
		deps.LoginLimiter = NewLoginLimiter()
		ownLoginLimiter = true
	}
	if deps.InstallID == nil {
		deps.InstallID = func() string { return "silo.audiobooks" }
	}
	shareAttempts := deps.ShareAttempts
	if shareAttempts == nil {
		shareAttempts = ratelimit.NewMemoryAttemptLimiter(ShareAttemptPolicy)
	}
	feedAttempts := deps.FeedAttempts
	if feedAttempts == nil {
		feedAttempts = ratelimit.NewMemoryAttemptLimiter(FeedAttemptPolicy)
	}
	return &Handler{
		deps:            deps,
		shareAttempts:   shareAttempts,
		feedAttempts:    feedAttempts,
		ownLoginLimiter: ownLoginLimiter,
		coverClient:     netguard.NewClient(coverFetchTimeout),
		coverSem:        make(chan struct{}, coverTranscodeConcurrency),
		coverCache:      newCoverTranscodeCache(),
		closeCh:         make(chan struct{}),
		batchSem:        make(chan struct{}, 2),
	}
}

// batchContext returns a context bounded by timeout that is also canceled when
// the handler closes.
func (h *Handler) batchContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if h.closeCh == nil {
		return ctx, cancel
	}
	stop := make(chan struct{})
	go func() {
		select {
		case <-h.closeCh:
			cancel()
		case <-stop:
		case <-ctx.Done():
		}
	}()
	return ctx, func() {
		close(stop)
		cancel()
	}
}

// Close stops background resources owned by the handler: the Socket.IO server,
// any self-constructed LoginLimiter, and in-flight background batch operations.
// Safe to call multiple times.
func (h *Handler) Close() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		if h.closeCh != nil {
			close(h.closeCh)
		}
		if closer, ok := h.deps.SocketIO.(interface{ Close() }); ok {
			closer.Close()
		}
		if h.ownLoginLimiter && h.deps.LoginLimiter != nil {
			h.deps.LoginLimiter.Stop()
		}
		h.batchWG.Wait()
	})
}

// SetSocketServer mounts srv at the Socket.IO paths and publishes the
// handler's events through it. The server is built after the handler, whose
// socket methods it calls, so it is set here rather than in Dependencies.
// Must precede Mount.
func (h *Handler) SetSocketServer(srv interface {
	SocketIOServer
	SocketPublisher
}) {
	h.deps.SocketIO = srv
	h.deps.Publisher = srv
}

// ---------------------------------------------------------------------------
// Auth context helpers (used by bearerAuth middleware + handlers)
// ---------------------------------------------------------------------------

// ctxKey is the unexported ABS auth context key.
type ctxKey struct{}

// ctxAuth carries the decoded ABS JWT claims for the lifetime of a request.
type ctxAuth struct {
	UserID    string
	ProfileID string
	// PINRevision is the token's pin_rev claim; nil when it has none.
	PINRevision *int64
	JTI         string
	// FamilyID is the sign-in family persisted on the access token's row.
	FamilyID string
	Token    string // raw bearer token
	// APIKeyID is the Silo API key the request signed in with; 0 for an
	// ABS token.
	APIKeyID int64
}

// RequestCredential names the sign-in a request on this listener
// authenticated with: the JTI of its ABS access token, or the id of its Silo
// API key. ok is false outside an authenticated request. Stores that must
// re-check the caller's sign-in where they write (key minting) read it.
func RequestCredential(ctx context.Context) (jti string, apiKeyID int64, ok bool) {
	a, ok := ctx.Value(ctxKey{}).(ctxAuth)
	if !ok || (a.JTI == "" && a.APIKeyID == 0) {
		return "", 0, false
	}
	return a.JTI, a.APIKeyID, true
}

// absAuthFrom extracts ABS auth from the request context. Returns (zero, false)
// when bearerAuth middleware hasn't run (unauthenticated routes).
func absAuthFrom(r *http.Request) (ctxAuth, bool) {
	a, ok := r.Context().Value(ctxKey{}).(ctxAuth)
	return a, ok
}

func (h *Handler) accessFilterForAuth(ctx context.Context, a ctxAuth) (catalog.AccessFilter, error) {
	if h.deps.AccessResolver != nil {
		return h.deps.AccessResolver.ResolveABSAccess(ctx, a.UserID, a.ProfileID)
	}
	filter := catalog.AccessFilter{ProfileID: a.ProfileID}
	if uid, err := strconv.Atoi(a.UserID); err == nil {
		filter.UserID = uid
	}
	return filter, nil
}

// sessionOwnerAccess is a playback session owner's access for the routes the
// session id alone authorizes (/public/session tracks and HLS). It fails
// closed as feeds and shares do: once the account is disabled or deleted, or
// the profile is gone, the session serves nothing, though it stays open until
// it is closed or goes idle.
func (h *Handler) sessionOwnerAccess(ctx context.Context, userID, profileID string) (catalog.AccessFilter, error) {
	if h.deps.AccessResolver == nil {
		return h.accessFilterForAuth(ctx, ctxAuth{UserID: userID, ProfileID: profileID})
	}
	access, _, err := h.deps.AccessResolver.ResolveABSOwnerAccess(ctx, userID, profileID)
	return access, err
}

// sessionPlaybackOwnerAccess resolves the playback session owner's current
// access and additionally checks that the sign-in family or API key that
// opened the playback session has not been revoked or deleted since.
func (h *Handler) sessionPlaybackOwnerAccess(ctx context.Context, sess ABSPlaybackSession) (catalog.AccessFilter, error) {
	access, err := h.sessionOwnerAccess(ctx, sess.UserID, sess.ProfileID)
	if err != nil {
		return catalog.AccessFilter{}, err
	}
	if err := h.verifySessionCredentialActive(ctx, sess); err != nil {
		return catalog.AccessFilter{}, err
	}
	return access, nil
}

func (h *Handler) verifySessionCredentialActive(ctx context.Context, sess ABSPlaybackSession) error {
	store, ok := h.deps.TokenStore.(SignInFamilyStore)
	if !ok {
		return nil
	}
	var (
		active bool
		err    error
	)
	switch {
	case sess.SignInFamilyID != "":
		active, err = store.IsSignInFamilyActive(ctx, sess.UserID, sess.ProfileID, sess.SignInFamilyID)
	case sess.APIKeyID > 0:
		active, err = store.IsAPIKeyActive(ctx, sess.APIKeyID)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	if !active {
		return ErrOwnerUnavailable
	}
	return nil
}

func (h *Handler) accessFilterFromRequest(r *http.Request) (catalog.AccessFilter, bool, error) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		return catalog.AccessFilter{}, false, nil
	}
	filter, err := h.accessFilterForAuth(r.Context(), a)
	return filter, true, err
}

// requireAccess resolves the caller's access filter for a handler that reads
// catalog data. When resolution fails it logs, writes 403, and returns false;
// the caller must stop before any read or write, because an empty filter means
// "no restriction" and would widen the response past the profile's scope.
func (h *Handler) requireAccess(w http.ResponseWriter, r *http.Request, a ctxAuth) (catalog.AccessFilter, bool) {
	access, err := h.accessFilterForAuth(r.Context(), a)
	if err != nil {
		slog.WarnContext(r.Context(), "abs resolve access failed", "component", "audiobooks", "user", a.UserID, "profile", a.ProfileID, "path", r.URL.Path, "err", err)
		writeABSStatus(w, http.StatusForbidden)
		return catalog.AccessFilter{}, false
	}
	return access, true
}

func emptyAccessFilter() catalog.AccessFilter {
	return catalog.AccessFilter{}
}

func sameABSPrincipal(a ctxAuth, userID, profileID string) bool {
	return a.UserID == userID && a.ProfileID == profileID
}

// bearerAuth is the authentication middleware for protected ABS routes.
// It reads the bearer token from the Authorization header or ?token= query
// param, validates the JWT or Silo API key, checks the JTI isn't revoked,
// and injects ctxAuth into the request context. Every refusal answers 401
// "Unauthorized", as real ABS's passport JWT strategy does.
func (h *Handler) bearerAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if raw == "" {
			raw = r.URL.Query().Get("token")
		}
		if raw == "" {
			slog.DebugContext(r.Context(), "abs bearerAuth: no token", "component", "audiobooks", "path", r.URL.Path, "remote", r.RemoteAddr)
			unauthorized(w)
			return
		}
		if isAPIKey(raw) {
			h.apiKeyAuth(w, r, raw, next)
			return
		}
		claims, familyID, err := h.checkAccessJWT(r.Context(), raw)
		switch {
		case errors.Is(err, errTokenRefused):
			slog.DebugContext(r.Context(), "abs bearerAuth: token refused", "component", "audiobooks", "err", err, "path", r.URL.Path)
			unauthorized(w)
			return
		case errors.Is(err, errAuthNotConfigured):
			slog.WarnContext(r.Context(), "abs bearerAuth: deps not wired", "component", "audiobooks",
				"have_config", h.deps.Config != nil,
				"have_token_store", h.deps.TokenStore != nil,
				"path", r.URL.Path)
			writeABSStatus(w, http.StatusServiceUnavailable)
			return
		case err != nil:
			slog.ErrorContext(r.Context(), "abs bearerAuth: token verification failed", "component", "audiobooks", "err", err, "path", r.URL.Path)
			writeABSStatus(w, http.StatusServiceUnavailable)
			return
		}
		if !h.verifyTokenProfile(w, r, claims, unauthorized) {
			return
		}
		_ = h.deps.TokenStore.TouchToken(r.Context(), claims.JTI)
		ctx := context.WithValue(r.Context(), ctxKey{}, ctxAuth{
			UserID:      claims.UserID,
			ProfileID:   claims.ProfileID,
			PINRevision: claims.PINRevision,
			JTI:         claims.JTI,
			FamilyID:    familyID,
			Token:       raw,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// errTokenRefused marks a bearer that is not an accepted ABS access token;
// errAuthNotConfigured a handler built without the token store or config.
// errTokenExpired is the refusal of an expired one.
var (
	errTokenRefused      = errors.New("abs access token refused")
	errTokenExpired      = fmt.Errorf("%w: expired", errTokenRefused)
	errAuthNotConfigured = errors.New("abs auth not configured")
)

// checkAccessJWT validates raw as an ABS access JWT, as every authenticated
// route and the Socket.IO auth event accept it: signed with the current
// secret and unexpired, and its persisted row unrevoked, unexpired and naming
// the same principal. A refusal wraps errTokenRefused with its reason; any
// other error means the check could not run. The token's profile is checked
// separately (ProfileVerifier).
func (h *Handler) checkAccessJWT(ctx context.Context, raw string) (*Claims, string, error) {
	if h.deps.Config == nil || h.deps.TokenStore == nil {
		return nil, "", errAuthNotConfigured
	}
	secret, err := h.deps.Config.JWTSecret(ctx)
	if err != nil {
		return nil, "", err
	}
	claims, err := ParseToken(secret, raw)
	if errors.Is(err, jwt.ErrTokenExpired) {
		return nil, "", errTokenExpired
	}
	if err != nil {
		return nil, "", fmt.Errorf("%w: parse: %w", errTokenRefused, err)
	}
	if claims.Type != tokenTypeAccess {
		return nil, "", fmt.Errorf("%w: token type %q", errTokenRefused, claims.Type)
	}
	row, err := h.deps.TokenStore.GetTokenByJTI(ctx, claims.JTI)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, "", fmt.Errorf("%w: jti %s lookup: %w", errTokenRefused, claims.JTI, err)
		}
		return nil, "", fmt.Errorf("jti %s lookup: %w", claims.JTI, err)
	}
	switch {
	case row.RevokedAt != nil:
		return nil, "", fmt.Errorf("%w: jti %s revoked", errTokenRefused, claims.JTI)
	case row.UserID != "" && row.UserID != claims.UserID:
		return nil, "", fmt.Errorf("%w: jti %s user mismatch", errTokenRefused, claims.JTI)
	case row.ProfileID != "" && row.ProfileID != claims.ProfileID:
		return nil, "", fmt.Errorf("%w: jti %s profile mismatch", errTokenRefused, claims.JTI)
	case row.Type != "" && row.Type != tokenTypeAccess:
		return nil, "", fmt.Errorf("%w: persisted token type %q", errTokenRefused, row.Type)
	case !row.ExpiresAt.IsZero() && time.Now().After(row.ExpiresAt):
		return nil, "", errTokenExpired
	}
	return claims, row.FamilyID, nil
}

// unauthorized answers 401 "Unauthorized", real ABS's refusal of a bearer.
func unauthorized(w http.ResponseWriter) { writeABSStatus(w, http.StatusUnauthorized) }

// verifyTokenProfile runs the ProfileVerifier for an access or refresh
// token's claims. On refusal it calls refuse (or writes a 500 when the check
// could not run) and returns false.
func (h *Handler) verifyTokenProfile(w http.ResponseWriter, r *http.Request, claims *Claims, refuse func(http.ResponseWriter)) bool {
	if h.deps.ProfileVerifier == nil {
		return true
	}
	err := h.deps.ProfileVerifier.VerifyTokenProfile(r.Context(), claims.UserID, claims.ProfileID, claims.PINRevision)
	if err == nil {
		return true
	}
	if errors.Is(err, ErrTokenProfileUnverified) {
		slog.DebugContext(r.Context(), "abs token refused for its profile", "component", "audiobooks",
			"jti", claims.JTI, "type", claims.Type, "path", r.URL.Path)
		refuse(w)
		return false
	}
	slog.ErrorContext(r.Context(), "abs token profile check failed", "component", "audiobooks",
		"jti", claims.JTI, "type", claims.Type, "path", r.URL.Path, "err", err)
	writeABSStatus(w, http.StatusInternalServerError)
	return false
}

// ---------------------------------------------------------------------------
// URL helpers
// ---------------------------------------------------------------------------

// absBaseURL returns the server address prefix ABS clients should use to
// resolve response-embedded URLs.
//
//   - Host-proxied (X-Silo-User-Id header present): returns the plugin-content
//     path "<scheme>://<host>/api/v2/plugin-content/plugins/<installID>".
//   - Standalone listener: returns "<scheme>://<host>" — origin only.
//
// Honors X-Forwarded-Proto / X-Forwarded-Host for TLS-terminating proxies.
func (h *Handler) absBaseURL(r *http.Request) string {
	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	if r.Header.Get("X-Silo-User-Id") != "" {
		return scheme + "://" + host + "/api/v2/plugin-content/plugins/" + h.deps.InstallID()
	}
	return scheme + "://" + host
}

// ---------------------------------------------------------------------------
// Shared response helpers (used by handlers across multiple stages)
// ---------------------------------------------------------------------------

// writeJSON serialises v as JSON and writes it with the given HTTP status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// readPagedQuery extracts `limit` and `page` from query params. Real ABS
// treats limit=0 as "return all" (not "return zero rows") — we surface that
// intent and let callers short-circuit pagination.
func readPagedQuery(r *http.Request, defaultLimit int) (limit, page int) {
	limit = defaultLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			limit = n
		}
	}
	if v := r.URL.Query().Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			page = n
		}
	}
	return limit, page
}

// pagedEnvelope builds the standard ABS pagination response shape. All eight
// fields are always emitted (no omitempty) because ABS clients branch on
// their presence (sortBy, filterBy, minified).
func pagedEnvelope(results any, total, limit, page int, sortBy string, sortDesc bool, filterBy string, minified bool, include string) map[string]any {
	return map[string]any{
		"results":  results,
		"total":    total,
		"limit":    limit,
		"page":     page,
		"sortBy":   sortBy,
		"sortDesc": sortDesc,
		"filterBy": filterBy,
		"minified": minified,
		"include":  include,
	}
}
