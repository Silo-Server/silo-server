package abs

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Account is the Silo account and profile an ABS principal acts as, as the
// ABS user object reports them. Several profiles share one account, and each
// profile signs in as its own ABS user with the account's user ID.
type Account struct {
	// Username is the profile's name, or the account's username for a
	// principal with no profile.
	Username string
	// Email is the account's email address; empty when it has none.
	Email string
	// Owner marks the server Owner's account.
	Owner bool
	// ActingAdmin reports server admin powers: an admin account acting
	// through its primary profile, or through no profile when it has none.
	// Any other profile on an admin account is a household member.
	ActingAdmin bool
	// CreatedAt is when the profile, or the account for a principal with no
	// profile, was created.
	CreatedAt time.Time
	// LastSeen is the last use of any of the principal's ABS sign-ins; nil
	// when it has none.
	LastSeen *time.Time
}

// absUserType maps an account onto ABS's user types: the server Owner acting
// as an admin is ABS's single root user, any other acting admin an admin,
// and everyone else, household members of an admin account included, a user.
func absUserType(acct Account) string {
	switch {
	case acct.ActingAdmin && acct.Owner:
		return absTypeRoot
	case acct.ActingAdmin:
		return absTypeAdmin
	default:
		return absTypeUser
	}
}

// absPermissions is the user object's permissions block, in real ABS's key
// order (User.getDefaultPermissionsForUserType).
type absPermissions struct {
	Download                  bool `json:"download"`
	Update                    bool `json:"update"`
	Delete                    bool `json:"delete"`
	Upload                    bool `json:"upload"`
	CreateEreader             bool `json:"createEreader"`
	AccessAllLibraries        bool `json:"accessAllLibraries"`
	AccessAllTags             bool `json:"accessAllTags"`
	AccessExplicitContent     bool `json:"accessExplicitContent"`
	SelectedTagsNotAccessible bool `json:"selectedTagsNotAccessible"`
}

// userScope is the catalog view a user object describes. known is false when
// the principal's access could not be resolved; the object then reports the
// least access.
type userScope struct {
	access catalog.AccessFilter
	known  bool
	// libraries are the audiobook libraries the principal may open; nil when
	// they could not be listed.
	libraries []AudiobookLibrary
}

// resolveUserScope resolves the principal's access and the audiobook
// libraries it opens. Failures are logged and leave the scope unknown or the
// library list empty, so an outage never widens what the object reports and
// never blocks sign-in.
func (h *Handler) resolveUserScope(ctx context.Context, a ctxAuth) userScope {
	return h.resolveUserScopeWithLibs(ctx, a, nil, false)
}

func (h *Handler) resolveUserScopeWithLibs(ctx context.Context, a ctxAuth, preloaded []AudiobookLibrary, havePreloaded bool) userScope {
	access, err := h.accessFilterForAuth(ctx, a)
	if err != nil {
		slog.WarnContext(ctx, "abs user object: access unavailable", "component", "audiobooks",
			"user_id", a.UserID, "profile_id", a.ProfileID, "err", err)
		return userScope{}
	}
	var libs []AudiobookLibrary
	if havePreloaded {
		libs = filterAudiobookLibraries(preloaded, access)
	} else {
		libs, err = h.deps.MediaStore.ListAudiobookLibraries(ctx, access)
		if err != nil {
			slog.WarnContext(ctx, "abs user object: library metadata unavailable", "component", "audiobooks",
				"user_id", a.UserID, "profile_id", a.ProfileID, "err", err)
			// Drop any partial listing so an unknown scope never widens the result.
			libs = nil
		}
	}
	return userScope{access: access, known: true, libraries: libs}
}

// filterAudiobookLibraries filters an unrestricted list of enabled audiobook
// libraries by access.AllowedLibraryIDs and access.DisabledLibraryIDs.
func filterAudiobookLibraries(all []AudiobookLibrary, access catalog.AccessFilter) []AudiobookLibrary {
	out := make([]AudiobookLibrary, 0, len(all))
	for _, lib := range all {
		id := int(lib.ID)
		if access.AllowedLibraryIDs != nil && !slices.Contains(access.AllowedLibraryIDs, id) {
			continue
		}
		if len(access.DisabledLibraryIDs) > 0 && slices.Contains(access.DisabledLibraryIDs, id) {
			continue
		}
		out = append(out, lib)
	}
	return out
}

// defaultLibraryID is real ABS's userDefaultLibraryId: the first library the
// user may open, or nil when there is none.
func (s userScope) defaultLibraryID() any {
	if len(s.libraries) == 0 {
		return nil
	}
	return audiobookLibraryID(s.libraries[0])
}

// allLibraries reports whether the principal's access names no library list.
func (s userScope) allLibraries() bool {
	return s.known && s.access.AllowedLibraryIDs == nil
}

// librariesAccessible lists the libraries a restricted principal may open;
// empty when it may open them all, as in real ABS.
func (s userScope) librariesAccessible() []string {
	out := []string{}
	if s.allLibraries() {
		return out
	}
	for _, lib := range s.libraries {
		out = append(out, audiobookLibraryID(lib))
	}
	return out
}

// account reads the principal's account through the AccountResolver. Without
// one, or when it fails, the account is a plain user named name (or the user
// ID).
func (h *Handler) account(ctx context.Context, a ctxAuth, name string) Account {
	if name == "" {
		name = a.UserID
	}
	if h.deps.AccountResolver != nil {
		acct, err := h.deps.AccountResolver(ctx, a.UserID, a.ProfileID)
		if err == nil {
			if acct.Username == "" {
				acct.Username = name
			}
			return acct
		}
		slog.WarnContext(ctx, "abs user object: account unavailable", "component", "audiobooks",
			"user_id", a.UserID, "profile_id", a.ProfileID, "err", err)
	}
	return Account{Username: name}
}

// absUser is real ABS's user object (User.toOldJSONForBrowser), in its key
// order.
type absUser struct {
	ID                              string           `json:"id"`
	Username                        string           `json:"username"`
	Email                           *string          `json:"email"`
	Type                            string           `json:"type"`
	Token                           string           `json:"token"`
	MediaProgress                   []map[string]any `json:"mediaProgress"`
	SeriesHideFromContinueListening []string         `json:"seriesHideFromContinueListening"`
	Bookmarks                       []absBookmark    `json:"bookmarks"`
	IsActive                        bool             `json:"isActive"`
	IsLocked                        bool             `json:"isLocked"`
	LastSeen                        *int64           `json:"lastSeen"`
	CreatedAt                       int64            `json:"createdAt"`
	Permissions                     absPermissions   `json:"permissions"`
	LibrariesAccessible             []string         `json:"librariesAccessible"`
	ItemTagsSelected                []string         `json:"itemTagsSelected"`
	HasOpenIDLink                   bool             `json:"hasOpenIDLink"`
}

// absLoginUser is the user object of /login and /auth/refresh, which also
// carries the client's tokens. RefreshToken is null when the refresh token
// travels in the refresh_token cookie instead.
type absLoginUser struct {
	absUser
	AccessToken  string  `json:"accessToken"`
	RefreshToken *string `json:"refreshToken"`
}

// userObject builds the ABS user object shared by /login, /auth/refresh,
// /api/authorize and /api/me. name is the display name to fall back on when
// the account cannot be read.
//
// Values Silo has no counterpart for keep ABS's defaults: no tag
// restrictions, no hidden series, never locked or OpenID-linked. Token is
// real ABS's never-expiring legacy credential; Silo issues none, and sends
// the empty token real ABS sends for a hidden root token. Clients then keep
// no legacy fallback, and the official app never mistakes it for its stored
// access token, which would force a re-login.
func (h *Handler) userObject(ctx context.Context, a ctxAuth, name string, scope userScope) absUser {
	acct := h.account(ctx, a, name)
	if acct.ActingAdmin {
		if allowed, err := h.allowedByAdminPolicy(ctx, a); err != nil || !allowed {
			acct.ActingAdmin = false
		}
	}
	var progress []map[string]any
	if scope.known {
		progress = h.userMediaProgress(ctx, a, scope.access)
	}
	if progress == nil {
		progress = []map[string]any{}
	}
	user := absUser{
		ID:                              a.UserID,
		Username:                        acct.Username,
		Type:                            absUserType(acct),
		MediaProgress:                   progress,
		SeriesHideFromContinueListening: h.seriesHiddenFromContinue(ctx, a),
		Bookmarks:                       h.userBookmarks(ctx, a, scope),
		IsActive:                        true,
		Permissions:                     h.userPermissions(ctx, a, acct, scope),
		LibrariesAccessible:             scope.librariesAccessible(),
		ItemTagsSelected:                []string{},
	}
	// An account created through the Audiobookshelf user routes without an
	// email holds a reserved .invalid placeholder (RFC 2606), which is no
	// address: report none, as the user routes do.
	if acct.Email != "" && !strings.HasSuffix(strings.ToLower(acct.Email), ".invalid") {
		user.Email = &acct.Email
	}
	if acct.LastSeen != nil {
		lastSeen := acct.LastSeen.UnixMilli()
		user.LastSeen = &lastSeen
	}
	if !acct.CreatedAt.IsZero() {
		user.CreatedAt = acct.CreatedAt.UnixMilli()
	}
	return user
}

// userPermissions reports Silo's policy as ABS permissions. download is the
// account's download permission, which the /download route enforces either
// way. Editing metadata is an admin power, and so is upload, which ABS
// checks before setting a cover or an author image: Silo stores those as
// artwork, while its upload route, which would add media files, refuses
// everyone. delete is an admin power too, as in ABS, where clients read it
// before deleting a collection or a listening session; the routes that would
// delete books, files or authors refuse everyone, since Silo never removes
// media from a library (docs/non-goals.md). Explicit content
// is open only to a profile without a content-rating or advisory-age limit.
func (h *Handler) userPermissions(ctx context.Context, a ctxAuth, acct Account, scope userScope) absPermissions {
	return absPermissions{
		Download:                  h.mayDownload(ctx, a.UserID),
		Update:                    acct.ActingAdmin,
		Delete:                    acct.ActingAdmin,
		Upload:                    acct.ActingAdmin,
		CreateEreader:             acct.ActingAdmin,
		AccessAllLibraries:        scope.allLibraries(),
		AccessAllTags:             true,
		AccessExplicitContent:     scope.known && !scope.access.RatingActive(),
		SelectedTagsNotAccessible: false,
	}
}

// userBookmarks returns the principal's bookmarks in ABS wire shape, oldest
// first as real ABS appends them, dropping bookmarks whose book is outside
// scope. A failed read or unknown scope yields an empty list: the user object
// also answers sign-in.
func (h *Handler) userBookmarks(ctx context.Context, a ctxAuth, scope userScope) []absBookmark {
	if !scope.known {
		return []absBookmark{}
	}
	out, err := h.accessibleBookmarks(ctx, a, scope.access)
	if err != nil {
		slog.WarnContext(ctx, "abs user object: bookmarks unavailable", "component", "audiobooks",
			"user_id", a.UserID, "profile_id", a.ProfileID, "err", err)
		return []absBookmark{}
	}
	return out
}

// accessibleBookmarks returns the principal's bookmarks for books visible
// under access.
func (h *Handler) accessibleBookmarks(ctx context.Context, a ctxAuth, access catalog.AccessFilter) ([]absBookmark, error) {
	out := []absBookmark{}
	if h.deps.BookmarkStore == nil {
		return out, nil
	}
	rows, err := h.deps.BookmarkStore.ListForUser(ctx, a.UserID, a.ProfileID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(rows))
	ids := make([]string, 0, len(rows))
	for _, b := range rows {
		if _, dup := seen[b.LibraryItemID]; !dup {
			seen[b.LibraryItemID] = struct{}{}
			ids = append(ids, b.LibraryItemID)
		}
	}
	byID, err := h.deps.MediaStore.GetAudiobooksByIDs(ctx, ids, access)
	if err != nil {
		return nil, err
	}
	for _, b := range rows {
		if byID[b.LibraryItemID] == nil {
			continue
		}
		out = append(out, bookmarkToABS(b))
	}
	return out, nil
}

// loginTokens are the credentials a sign-in or refresh hands the client in
// the user object. refreshInBody is the client's opt-in to receive the
// refresh token in the body (x-return-tokens on /login, x-refresh-token on
// /auth/refresh); without it user.refreshToken is null and the token travels
// in the refresh_token cookie.
type loginTokens struct {
	access        string
	refresh       string
	refreshInBody bool
}

// loginEnvelope builds real ABS's login payload (Auth.getUserLoginResponsePayload),
// shared by /login, /auth/refresh and /api/authorize. tokens is nil for
// /api/authorize, whose user object carries no tokens.
//
// Fresh authentication has an explicit principal without bearer middleware
// context, so every scope read uses a, never the request context's auth.
func (h *Handler) loginEnvelope(ctx context.Context, a ctxAuth, displayName string, tokens *loginTokens) map[string]any {
	scope := h.resolveUserScope(ctx, a)
	var user any
	if tokens == nil {
		user = h.userObject(ctx, a, displayName, scope)
	} else {
		login := absLoginUser{absUser: h.userObject(ctx, a, displayName, scope), AccessToken: tokens.access}
		if tokens.refreshInBody {
			login.RefreshToken = &tokens.refresh
		}
		user = login
	}
	return map[string]any{
		"user":                 user,
		"userDefaultLibraryId": scope.defaultLibraryID(),
		"serverSettings":       h.serverSettings(ctx),
		"ereaderDevices":       h.userEreaderDevices(ctx, a),
		"Source":               ServerSourceTag,
	}
}

// authMethodLocal is ABS's username-and-password sign-in, the only one the
// Silo listener offers.
const authMethodLocal = "local"

// absServerSettings is real ABS ServerSettings.toJSONForBrowser for a server
// with local sign-in only, in its key order.
type absServerSettings struct {
	ID                              string   `json:"id"`
	ScannerFindCovers               bool     `json:"scannerFindCovers"`
	ScannerCoverProvider            string   `json:"scannerCoverProvider"`
	ScannerParseSubtitle            bool     `json:"scannerParseSubtitle"`
	ScannerPreferMatchedMetadata    bool     `json:"scannerPreferMatchedMetadata"`
	ScannerDisableWatcher           bool     `json:"scannerDisableWatcher"`
	StoreCoverWithItem              bool     `json:"storeCoverWithItem"`
	StoreMetadataWithItem           bool     `json:"storeMetadataWithItem"`
	MetadataFileFormat              string   `json:"metadataFileFormat"`
	RateLimitLoginRequests          int      `json:"rateLimitLoginRequests"`
	RateLimitLoginWindow            int      `json:"rateLimitLoginWindow"`
	AllowIframe                     bool     `json:"allowIframe"`
	BackupPath                      string   `json:"backupPath"`
	BackupSchedule                  bool     `json:"backupSchedule"`
	BackupsToKeep                   int      `json:"backupsToKeep"`
	MaxBackupSize                   int      `json:"maxBackupSize"`
	LoggerDailyLogsToKeep           int      `json:"loggerDailyLogsToKeep"`
	LoggerScannerLogsToKeep         int      `json:"loggerScannerLogsToKeep"`
	HomeBookshelfView               int      `json:"homeBookshelfView"`
	BookshelfView                   int      `json:"bookshelfView"`
	PodcastEpisodeSchedule          string   `json:"podcastEpisodeSchedule"`
	SortingIgnorePrefix             bool     `json:"sortingIgnorePrefix"`
	SortingPrefixes                 []string `json:"sortingPrefixes"`
	ChromecastEnabled               bool     `json:"chromecastEnabled"`
	DateFormat                      string   `json:"dateFormat"`
	TimeFormat                      string   `json:"timeFormat"`
	Language                        string   `json:"language"`
	AllowedOrigins                  []string `json:"allowedOrigins"`
	LogLevel                        int      `json:"logLevel"`
	Version                         string   `json:"version"`
	BuildNumber                     int      `json:"buildNumber"`
	AuthLoginCustomMessage          *string  `json:"authLoginCustomMessage"`
	AuthActiveAuthMethods           []string `json:"authActiveAuthMethods"`
	AuthOpenIDIssuerURL             *string  `json:"authOpenIDIssuerURL"`
	AuthOpenIDAuthorizationURL      *string  `json:"authOpenIDAuthorizationURL"`
	AuthOpenIDTokenURL              *string  `json:"authOpenIDTokenURL"`
	AuthOpenIDUserInfoURL           *string  `json:"authOpenIDUserInfoURL"`
	AuthOpenIDJwksURL               *string  `json:"authOpenIDJwksURL"`
	AuthOpenIDLogoutURL             *string  `json:"authOpenIDLogoutURL"`
	AuthOpenIDTokenSigningAlgorithm string   `json:"authOpenIDTokenSigningAlgorithm"`
	AuthOpenIDButtonText            string   `json:"authOpenIDButtonText"`
	AuthOpenIDAutoLaunch            bool     `json:"authOpenIDAutoLaunch"`
	AuthOpenIDAutoRegister          bool     `json:"authOpenIDAutoRegister"`
	AuthOpenIDMatchExistingBy       *string  `json:"authOpenIDMatchExistingBy"`
	TimeZone                        string   `json:"timeZone"`
}

// serverSettings returns real ABS's defaults, except where Silo behaves
// differently: scannerDisableWatcher follows Silo's realtime library
// monitoring. sortingIgnorePrefix stays false because titles sort with their
// leading article.
func (h *Handler) serverSettings(ctx context.Context) absServerSettings {
	watching := h.deps.LibraryWatcher != nil && h.deps.LibraryWatcher(ctx)
	return absServerSettings{
		ID:                              "server-settings",
		ScannerCoverProvider:            "google",
		ScannerDisableWatcher:           !watching,
		MetadataFileFormat:              "json",
		RateLimitLoginRequests:          10,
		RateLimitLoginWindow:            10 * 60 * 1000,
		BackupPath:                      "/metadata/backups",
		BackupsToKeep:                   2,
		MaxBackupSize:                   1,
		LoggerDailyLogsToKeep:           7,
		LoggerScannerLogsToKeep:         2,
		HomeBookshelfView:               1,
		BookshelfView:                   1,
		PodcastEpisodeSchedule:          "0 * * * *",
		SortingPrefixes:                 absSortingPrefixes,
		DateFormat:                      "MM/dd/yyyy",
		TimeFormat:                      "HH:mm",
		Language:                        "en-us",
		AllowedOrigins:                  []string{},
		LogLevel:                        2,
		Version:                         ServerVersion,
		BuildNumber:                     1,
		AuthActiveAuthMethods:           []string{authMethodLocal},
		AuthOpenIDTokenSigningAlgorithm: "RS256",
		AuthOpenIDButtonText:            "Login with OpenId",
		TimeZone:                        "UTC",
	}
}
