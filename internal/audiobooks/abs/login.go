package abs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/oklog/ulid/v2"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// ErrNotFound is returned by TokenStore when a JTI is absent.
var ErrNotFound = errors.New("abs token not found")

// handleLogin mints ABS access + refresh JWTs for the caller.
//
// Login always validates body credentials. Public ABS listeners cannot safely
// trust user/profile headers because clients can spoof them directly.
func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	h.handleStandaloneLogin(w, r)
}

// handleStandaloneLogin validates body-credential login. It checks whether
// standalone login is enabled, enforces the per-IP rate limit, decodes the JSON
// body, and calls CredValidator.
func (h *Handler) handleStandaloneLogin(w http.ResponseWriter, r *http.Request) {
	if h.deps.Config == nil {
		http.Error(w, "config not available", http.StatusServiceUnavailable)
		return
	}
	enabled, err := h.deps.Config.StandaloneLoginEnabled(r.Context())
	if err != nil {
		http.Error(w, "config unavailable", http.StatusInternalServerError)
		return
	}
	if !enabled {
		http.Error(w, "standalone login is disabled on this server", http.StatusUnauthorized)
		return
	}
	if h.deps.CredValidator == nil {
		http.Error(w, "standalone login is unavailable in this deployment", http.StatusServiceUnavailable)
		return
	}

	if !h.allowAuthAttempt(w, r) {
		return
	}

	// Real ABS (express body-parser + passport local) accepts BOTH JSON and
	// application/x-www-form-urlencoded credential bodies; different clients
	// send different encodings. Buffer the body once, try JSON, then fall back
	// to form-encoded — a JSON-only parse 400s a form-encoded client, which
	// the app surfaces as a generic "unknown error" on sign-in.
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	var fields struct {
		Username *string `json:"username"`
		Password *string `json:"password"`
	}
	if jsonErr := json.Unmarshal(raw, &fields); jsonErr != nil || fields.Username == nil {
		if vals, formErr := url.ParseQuery(string(raw)); formErr == nil && vals.Has("username") {
			fields.Username, fields.Password = nil, nil
			u := vals.Get("username")
			fields.Username = &u
			if vals.Has("password") {
				p := vals.Get("password")
				fields.Password = &p
			}
		}
	}
	if fields.Username == nil || fields.Password == nil {
		// passport-local fails a request missing either field with 400; an
		// empty one is checked, and refused as a wrong password.
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	body := struct{ Username, Password string }{*fields.Username, *fields.Password}

	principal, err := h.deps.CredValidator.Validate(r.Context(), body.Username, body.Password)
	if err != nil {
		if throttled, ok := errors.AsType[*auth.SignInThrottledError](err); ok {
			// The name has used its sign-in budget, shared with every other
			// sign-in surface.
			w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(throttled.RetryAfter)))
			http.Error(w, "too many failed sign-ins for this name; try again later", http.StatusTooManyRequests)
		} else if errors.Is(err, auth.ErrInvalidCredentials) || errors.Is(err, auth.ErrUserDisabled) {
			// Real ABS answers every failed local sign-in this way. The
			// refusals below have no ABS counterpart and keep a message.
			writeABSStatus(w, http.StatusUnauthorized)
		} else if errors.Is(err, ErrProfilePINRequired) {
			http.Error(w, "this profile has a PIN: sign in as username#profile with password#PIN", http.StatusUnauthorized)
		} else if errors.Is(err, ErrProfilePINIncorrect) {
			http.Error(w, "incorrect profile PIN", http.StatusUnauthorized)
		} else if errors.Is(err, ErrProfilePINLocked) {
			// Fails like a wrong PIN, as on the Jellyfin-compatible listener;
			// only the message names the lockout.
			http.Error(w, "too many incorrect PINs for this profile; try again later", http.StatusUnauthorized)
		} else if errors.Is(err, auth.ErrSecondFactorRequired) {
			// Before ErrLocalLoginDisabled, which it matches too. This client
			// cannot ask for the second step.
			http.Error(w, "this account uses two-step sign-in, which Audiobookshelf apps do not support; listen in Silo instead", http.StatusUnauthorized)
		} else if errors.Is(err, auth.ErrLocalLoginDisabled) {
			// The server turned local passwords off; this beta surface has no
			// external sign-in.
			http.Error(w, "password sign-in is turned off on this server", http.StatusUnauthorized)
		} else if errors.Is(err, auth.ErrNotPermitted) {
			// A network sign-in provider such as Tailscale no longer allows
			// the account's person.
			http.Error(w, "this account is not permitted to sign in to this server", http.StatusUnauthorized)
		} else if errors.Is(err, auth.ErrPasswordChangeRequired) {
			// This client cannot run the change a temporary password requires.
			http.Error(w, "sign in to Silo to replace your temporary password", http.StatusUnauthorized)
		} else if errors.Is(err, passwordhash.ErrBusy) {
			w.Header().Set("Retry-After", strconv.Itoa(passwordhash.RetryAfterSeconds))
			http.Error(w, "the server is busy; try again in a moment", http.StatusServiceUnavailable)
		} else {
			slog.ErrorContext(r.Context(), "abs login: cred validator failed", "component", "audiobooks", "username", body.Username, "err", err)
			http.Error(w, "login service unavailable", http.StatusServiceUnavailable)
		}
		return
	}

	// If the validator didn't return a displayName, derive it from the username
	// (the profile portion after '#', or the whole username).
	if principal.DisplayName == "" {
		principal.DisplayName = body.Username
		if i := strings.LastIndexByte(principal.DisplayName, '#'); i >= 0 && i < len(principal.DisplayName)-1 {
			principal.DisplayName = principal.DisplayName[i+1:]
		}
	}

	slog.DebugContext(r.Context(), "abs standalone login: validator OK", "component", "audiobooks",
		"username", body.Username, "user_id", principal.UserID, "profile_id", principal.ProfileID)
	h.completeLogin(w, r, principal)
}

// completeLogin mints ABS access + refresh JWTs for the validated user and
// writes the login response.
func (h *Handler) completeLogin(w http.ResponseWriter, r *http.Request, principal Principal) {
	userID, profileID, displayName := principal.UserID, principal.ProfileID, principal.DisplayName
	var pinRevision *int64
	if profileID != "" {
		pinRevision = &principal.PINRevision
	}
	if h.deps.Config == nil {
		http.Error(w, "config not available", http.StatusServiceUnavailable)
		return
	}
	if h.deps.TokenStore == nil {
		http.Error(w, "token store not available", http.StatusServiceUnavailable)
		return
	}

	secret, err := h.deps.Config.JWTSecret(r.Context())
	if err != nil {
		http.Error(w, "jwt secret unavailable", http.StatusInternalServerError)
		return
	}

	accessTTL, refreshTTL := h.tokenTTLs(r.Context())
	accessJTI := ulid.Make().String()
	refreshJTI := ulid.Make().String()

	access, err := IssueAccessToken(secret, userID, profileID, pinRevision, accessJTI, accessTTL)
	if err != nil {
		http.Error(w, "mint access token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	refresh, err := IssueRefreshToken(secret, userID, profileID, pinRevision, refreshJTI, refreshTTL)
	if err != nil {
		http.Error(w, "mint refresh token: "+err.Error(), http.StatusInternalServerError)
		return
	}

	now := time.Now()
	// Both tokens are stored together, and only while the login session the
	// credential check opened is live: a sign-out everywhere since then
	// refuses the sign-in.
	if err := h.deps.TokenStore.IssueTokens(r.Context(), TokenSource{LoginSessionID: principal.LoginSessionID}, ABSToken{
		ID:        accessJTI,
		UserID:    userID,
		ProfileID: profileID,
		Type:      "access",
		JTI:       accessJTI,
		ExpiresAt: now.Add(accessTTL),
	}, ABSToken{
		ID:        refreshJTI,
		UserID:    userID,
		ProfileID: profileID,
		Type:      "refresh",
		JTI:       refreshJTI,
		ExpiresAt: now.Add(refreshTTL),
	}); err != nil {
		if errors.Is(err, ErrNotFound) {
			http.Error(w, "signed out while signing in; sign in again", http.StatusUnauthorized)
			return
		}
		http.Error(w, "persist tokens: "+err.Error(), http.StatusInternalServerError)
		return
	}

	slog.DebugContext(r.Context(), "abs completeLogin: tokens persisted", "component", "audiobooks",
		"user_id", userID, "access_jti", accessJTI, "refresh_jti", refreshJTI)

	// Real ABS delivers the refresh token in the body when the client opts in
	// with exactly "x-return-tokens: true", otherwise as an HttpOnly
	// refresh_token cookie (Auth.js handleLoginSuccess).
	returnRefreshInBody := r.Header.Get("x-return-tokens") == "true"
	if !returnRefreshInBody {
		setRefreshCookie(w, r, refresh, refreshTTL)
	}

	writeJSON(w, http.StatusOK, h.loginEnvelope(r.Context(), ctxAuth{UserID: userID, ProfileID: profileID}, displayName,
		&loginTokens{access: access, refresh: refresh, refreshInBody: returnRefreshInBody}))
}

// handleABSPing — GET /ping. Real ABS answers {"success": true}; the ABS
// apps validate a server address by reading response.success.
func (h *Handler) handleABSPing(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// handleABSHealthcheck — GET /healthcheck. Real ABS answers 200 "OK".
func (h *Handler) handleABSHealthcheck(w http.ResponseWriter, _ *http.Request) {
	writeABSStatus(w, http.StatusOK)
}

// handleABSInit — POST /init. Real ABS creates the root user on a server that
// has none and answers 500 once it has one, as a Silo server always does.
func (h *Handler) handleABSInit(w http.ResponseWriter, _ *http.Request) {
	writeABSStatus(w, http.StatusInternalServerError)
}

// handleABSStatus — GET /status. Mobile clients call this on every
// connection to confirm the server is an ABS install and to learn which
// auth methods to render on the login form. Mirrors real ABS Server.js
// /status for an initialized server with local sign-in only; authFormData
// carries the (sanitized, so never null) login message.
func (h *Handler) handleABSStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"app":           "audiobookshelf",
		"serverVersion": ServerVersion,
		"isInit":        true,
		"language":      "en-us",
		"authMethods":   []string{authMethodLocal},
		"authFormData":  map[string]any{"authLoginCustomMessage": ""},
	})
}

// handleABSAuthorize — POST /api/authorize, real ABS MiscController.authorize:
// the login payload for the bearer's user, without tokens. Clients call it on
// launch to resume a saved sign-in, and AudioBooth to validate an API key.
func (h *Handler) handleABSAuthorize(w http.ResponseWriter, r *http.Request) {
	a, ok := absAuthFrom(r)
	if !ok || a.UserID == "" {
		unauthorized(w)
		return
	}
	writeJSON(w, http.StatusOK, h.loginEnvelope(r.Context(), a, "", nil))
}

// allowAuthAttempt applies real ABS's authentication rate limit, shared by
// /login, /auth/refresh, and /api/me/password, per client address. Over the
// limit it answers 429 with ABS's JSON body and returns false.
func (h *Handler) allowAuthAttempt(w http.ResponseWriter, r *http.Request) bool {
	if h.deps.LoginLimiter.allowRequest(r) {
		return true
	}
	w.Header().Set("Retry-After", "60")
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many authentication requests"})
	return false
}

// setRefreshCookie writes the ABS refresh_token cookie exactly as real ABS
// does when a client did not opt into body-token delivery. HttpOnly + Lax,
// Secure only when the client reached the server over HTTPS, so plain-HTTP
// LAN deployments still receive it.
func setRefreshCookie(w http.ResponseWriter, r *http.Request, refresh string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     "refresh_token",
		Value:    refresh,
		Path:     "/",
		HttpOnly: true,
		Secure:   refreshCookieSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(ttl / time.Second),
	})
}

// refreshCookieSecure reports whether the client reached the server over
// HTTPS. A TLS-terminating proxy leaves r.TLS nil, so the scheme comes from
// clientip.RequestScheme: X-Forwarded-Proto counts only from a trusted proxy,
// and without clientip.Middleware only the connection's own TLS state does.
// Ambiguous proxy metadata (an empty scheme) falls back to the connection's
// TLS state, so a TLS connection always gets a Secure cookie.
// Login and logout share it so the deleting Set-Cookie carries the same Secure
// flag as the cookie it replaces; browsers refuse to let a non-Secure cookie
// overwrite a Secure one.
func refreshCookieSecure(r *http.Request) bool {
	switch clientip.RequestScheme(r) {
	case schemeHTTPS:
		return true
	case "":
		return r.TLS != nil
	default:
		return false
	}
}

const schemeHTTPS = "https"

// refreshGracePeriod is how long a rotated refresh token keeps answering
// with the token that replaced it, as real ABS TokenManager's
// RefreshTokenGracePeriod (10 minutes by default). Two refreshes racing from
// one client, or a retry whose first response was lost, then both keep the
// client signed in instead of the second one signing it out. The old token
// mints no further refresh token: it hands back the current one with a new
// access token, and only within the window, so it cannot be replayed
// indefinitely, and a sign-out (which revokes the current token) ends it too.
const refreshGracePeriod = 10 * time.Minute

// msgInvalidRefreshToken is real ABS's refusal of a refresh token it does
// not accept.
const msgInvalidRefreshToken = "Invalid refresh token"

// maxRefreshChain bounds the walk from a rotated refresh token to the
// current one when the client has rotated again within the grace period.
const maxRefreshChain = 8

// handleRefresh — POST /auth/refresh, as real ABS Auth.js: the refresh token
// comes from the refresh_token cookie, or from the x-refresh-token header,
// which takes precedence and asks for the new refresh token in the body. The
// answer is the full login payload with user.accessToken and
// user.refreshToken (null without the header); the new refresh token is also
// set as the cookie. Refusals are 401 {"error": ...} with ABS's messages.
//
// The presented token is exchanged once: rotation revokes it and stores the
// new pair (TokenStore.IssueTokens), and within refreshGracePeriod a second
// use answers with the token it was exchanged for.
func (h *Handler) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if !h.allowAuthAttempt(w, r) {
		return
	}
	refreshTok, refreshInBody := "", false
	if c, err := r.Cookie("refresh_token"); err == nil {
		refreshTok = strings.TrimSpace(c.Value)
	}
	if hdr := strings.TrimSpace(r.Header.Get("x-refresh-token")); hdr != "" {
		refreshTok, refreshInBody = hdr, true
	}
	if refreshTok == "" {
		refreshError(w, "No refresh token provided")
		return
	}
	if h.deps.Config == nil || h.deps.TokenStore == nil {
		http.Error(w, "auth not configured", http.StatusServiceUnavailable)
		return
	}
	secret, err := h.deps.Config.JWTSecret(r.Context())
	if err != nil {
		http.Error(w, "config unavailable", http.StatusInternalServerError)
		return
	}
	claims, err := ParseToken(secret, refreshTok)
	if err != nil {
		slog.DebugContext(r.Context(), "abs refresh: parse failed", "component", "audiobooks", "err", err)
		if errors.Is(err, jwt.ErrTokenExpired) {
			refreshError(w, "Refresh token expired")
		} else {
			refreshError(w, msgInvalidRefreshToken)
		}
		return
	}
	if claims.Type != tokenTypeRefresh {
		refreshError(w, "Invalid token type")
		return
	}
	// A PIN set or changed since sign-in ends the refresh token too, so the
	// client has to sign in again with the PIN.
	if !h.verifyTokenProfile(w, r, claims, func(w http.ResponseWriter) { refreshError(w, msgInvalidRefreshToken) }) {
		return
	}

	grant, msg, err := h.exchangeRefreshToken(r.Context(), secret, claims)
	if err != nil {
		slog.ErrorContext(r.Context(), "abs refresh failed", "component", "audiobooks", "user", claims.UserID, "jti", claims.JTI, "err", err)
		http.Error(w, "token rotation failed", http.StatusInternalServerError)
		return
	}
	if msg != "" {
		slog.DebugContext(r.Context(), "abs refresh refused", "component", "audiobooks", "jti", claims.JTI, "reason", msg)
		refreshError(w, msg)
		return
	}

	setRefreshCookie(w, r, grant.refresh, grant.refreshTTL)
	writeJSON(w, http.StatusOK, h.loginEnvelope(r.Context(), ctxAuth{UserID: claims.UserID, ProfileID: claims.ProfileID}, "",
		&loginTokens{access: grant.access, refresh: grant.refresh, refreshInBody: refreshInBody}))
}

// refreshGrant is the token pair a refresh answers with.
type refreshGrant struct {
	access, refresh string
	refreshTTL      time.Duration
}

// exchangeRefreshToken trades a verified refresh token for a new pair. A
// live token is rotated; a token rotated within refreshGracePeriod answers
// with its current successor. msg is ABS's refusal message when the token is
// refused; err is a failure to check or store.
func (h *Handler) exchangeRefreshToken(ctx context.Context, secret []byte, claims *Claims) (refreshGrant, string, error) {
	row, msg, err := h.refreshTokenRow(ctx, claims, claims.JTI)
	if err != nil || msg != "" {
		return refreshGrant{}, msg, err
	}
	if row.RevokedAt == nil {
		if !row.ExpiresAt.IsZero() && time.Now().After(row.ExpiresAt) {
			return refreshGrant{}, "Refresh token expired", nil
		}
		grant, err := h.rotateRefreshToken(ctx, secret, claims)
		if !errors.Is(err, ErrNotFound) {
			return grant, "", err
		}
		// A concurrent refresh rotated it first, or a sign-out revoked it:
		// read it again to tell which.
		if row, msg, err = h.refreshTokenRow(ctx, claims, claims.JTI); err != nil || msg != "" {
			return refreshGrant{}, msg, err
		}
	}
	current, err := h.currentRefreshToken(ctx, claims, row)
	if err != nil || current.JTI == "" {
		return refreshGrant{}, msgInvalidRefreshToken, err
	}
	return h.reissueRefreshToken(ctx, secret, claims, current)
}

// refreshTokenRow reads the stored row of a refresh token of claims'
// principal. msg is msgInvalidRefreshToken when there is no such row.
func (h *Handler) refreshTokenRow(ctx context.Context, claims *Claims, jti string) (ABSToken, string, error) {
	row, err := h.deps.TokenStore.GetTokenByJTI(ctx, jti)
	if errors.Is(err, ErrNotFound) {
		return ABSToken{}, msgInvalidRefreshToken, nil
	}
	if err != nil {
		return ABSToken{}, "", err
	}
	if (row.UserID != "" && row.UserID != claims.UserID) ||
		(row.ProfileID != "" && row.ProfileID != claims.ProfileID) ||
		(row.Type != "" && row.Type != tokenTypeRefresh) {
		return ABSToken{}, msgInvalidRefreshToken, nil
	}
	return row, "", nil
}

// rotateRefreshToken mints a new pair for claims' principal and stores it,
// revoking the presented token in the same step. ErrNotFound means the
// presented token was revoked first.
func (h *Handler) rotateRefreshToken(ctx context.Context, secret []byte, claims *Claims) (refreshGrant, error) {
	accessTTL, refreshTTL := h.tokenTTLs(ctx)
	accessJTI, refreshJTI := ulid.Make().String(), ulid.Make().String()
	access, err := IssueAccessToken(secret, claims.UserID, claims.ProfileID, claims.PINRevision, accessJTI, accessTTL)
	if err != nil {
		return refreshGrant{}, err
	}
	refresh, err := IssueRefreshToken(secret, claims.UserID, claims.ProfileID, claims.PINRevision, refreshJTI, refreshTTL)
	if err != nil {
		return refreshGrant{}, err
	}
	now := time.Now()
	if err := h.deps.TokenStore.IssueTokens(ctx, TokenSource{JTI: claims.JTI, Rotate: true}, ABSToken{
		ID: accessJTI, UserID: claims.UserID, ProfileID: claims.ProfileID,
		Type: tokenTypeAccess, JTI: accessJTI, ExpiresAt: now.Add(accessTTL),
	}, ABSToken{
		ID: refreshJTI, UserID: claims.UserID, ProfileID: claims.ProfileID,
		Type: tokenTypeRefresh, JTI: refreshJTI, ExpiresAt: now.Add(refreshTTL),
	}); err != nil {
		return refreshGrant{}, err
	}
	return refreshGrant{access: access, refresh: refresh, refreshTTL: refreshTTL}, nil
}

// currentRefreshToken follows a rotated refresh token to the live token that
// replaced it. It returns a zero token when row was revoked by a sign-out
// rather than rotated, was rotated more than refreshGracePeriod ago, or its
// successors end in a revoked or expired token.
func (h *Handler) currentRefreshToken(ctx context.Context, claims *Claims, row ABSToken) (ABSToken, error) {
	if row.RevokedAt == nil || row.ReplacedBy == "" || time.Since(*row.RevokedAt) > refreshGracePeriod {
		return ABSToken{}, nil
	}
	next := row.ReplacedBy
	for range maxRefreshChain {
		tok, msg, err := h.refreshTokenRow(ctx, claims, next)
		if err != nil || msg != "" {
			return ABSToken{}, err
		}
		if tok.RevokedAt == nil {
			if !tok.ExpiresAt.IsZero() && time.Now().After(tok.ExpiresAt) {
				return ABSToken{}, nil
			}
			return tok, nil
		}
		if tok.ReplacedBy == "" {
			return ABSToken{}, nil
		}
		next = tok.ReplacedBy
	}
	return ABSToken{}, nil
}

// reissueRefreshToken answers a refresh within the grace period: a new access
// token, and the current refresh token re-signed with its own JTI and expiry,
// so it is the same credential and no new refresh token comes to exist. The
// access token is stored only while current is still live, so a sign-out
// racing this refresh wins.
func (h *Handler) reissueRefreshToken(ctx context.Context, secret []byte, claims *Claims, current ABSToken) (refreshGrant, string, error) {
	accessTTL, refreshTTL := h.tokenTTLs(ctx)
	if !current.ExpiresAt.IsZero() {
		refreshTTL = time.Until(current.ExpiresAt)
	}
	accessJTI := ulid.Make().String()
	access, err := IssueAccessToken(secret, claims.UserID, claims.ProfileID, claims.PINRevision, accessJTI, accessTTL)
	if err != nil {
		return refreshGrant{}, "", err
	}
	refresh, err := IssueRefreshToken(secret, claims.UserID, claims.ProfileID, claims.PINRevision, current.JTI, refreshTTL)
	if err != nil {
		return refreshGrant{}, "", err
	}
	err = h.deps.TokenStore.IssueTokens(ctx, TokenSource{JTI: current.JTI}, ABSToken{
		ID: accessJTI, UserID: claims.UserID, ProfileID: claims.ProfileID,
		Type: tokenTypeAccess, JTI: accessJTI, ExpiresAt: time.Now().Add(accessTTL),
	})
	if errors.Is(err, ErrNotFound) {
		return refreshGrant{}, msgInvalidRefreshToken, nil
	}
	if err != nil {
		return refreshGrant{}, "", err
	}
	return refreshGrant{access: access, refresh: refresh, refreshTTL: refreshTTL}, "", nil
}

// tokenTTLs returns the configured access and refresh token lifetimes, with
// Audiobookshelf's defaults (1 h / 30 d) for unset or unreadable values.
func (h *Handler) tokenTTLs(ctx context.Context) (access, refresh time.Duration) {
	access, err := h.deps.Config.AccessTTL(ctx)
	if err != nil || access == 0 {
		access = time.Hour
	}
	refresh, err = h.deps.Config.RefreshTTL(ctx)
	if err != nil || refresh == 0 {
		refresh = 30 * 24 * time.Hour
	}
	return access, refresh
}

// refreshError answers a refused refresh as real ABS does: 401 with
// {"error": msg}.
func refreshError(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": msg})
}

// handleLogout — POST /logout (and /api/logout, /abs/api/logout, /abs/api/auth/logout)
//
// Mounted OUTSIDE the bearerAuth group, so sign-out needs only a token that
// parses, not an authenticated request. ParseToken rejects an expired token,
// so a client whose access token has expired revokes nothing here; the
// response is the same 200 either way.
//
// Real ABS returns HTTP 200 with { redirect_url } (null for local auth), NOT
// an empty 204 — a strict client decodes the body and would fail on 204. It
// also clears the refresh_token cookie. Token/session revocation is
// best-effort: a failure there must not turn logout into an error the client
// can't recover from.
func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	h.revokeLogoutPrincipal(r)

	// Clear the refresh_token cookie set at login (MaxAge<0 deletes it).
	http.SetCookie(w, &http.Cookie{
		Name:     "refresh_token",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   refreshCookieSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})

	// redirect_url is null for local auth (only OpenID logout returns a URL).
	writeJSON(w, http.StatusOK, map[string]any{"redirect_url": nil})
}

// revokeLogoutPrincipal best-effort revokes every active token for the bearer's
// principal and closes its open playback sessions. All failures are logged and
// swallowed — the caller always responds 200.
func (h *Handler) revokeLogoutPrincipal(r *http.Request) {
	raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if raw == "" {
		raw = r.URL.Query().Get("token")
	}
	if raw == "" || h.deps.TokenStore == nil || h.deps.Config == nil {
		return
	}
	// A revocation can wait for a refresh in progress, so it outlives a
	// client that hangs up after sending its logout.
	revokeCtx, cancelRevoke := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancelRevoke()
	secret, err := h.deps.Config.JWTSecret(revokeCtx)
	if err != nil {
		slog.DebugContext(r.Context(), "abs logout: jwt secret fetch failed", "component", "audiobooks", "err", err)
		return
	}
	claims, err := ParseToken(secret, raw)
	if err != nil || claims.JTI == "" {
		slog.DebugContext(r.Context(), "abs logout: parse failed", "component", "audiobooks", "err", err)
		return
	}
	if restricted, err := h.demoRestricted(revokeCtx, claims.UserID); err != nil || restricted {
		h.revokeOwnSignIn(revokeCtx, claims, presentedRefreshJTI(r, secret, claims))
		return
	}
	if err := h.deps.TokenStore.RevokeTokensForPrincipal(revokeCtx, claims.UserID, claims.ProfileID); err != nil {
		slog.WarnContext(r.Context(), "abs logout: revoke principal tokens failed", "component", "audiobooks", "jti", claims.JTI, "user", claims.UserID, "err", err)
		return
	}
	if h.deps.PlaybackSessionStore != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
		defer cancel()
		if cstore, ok := h.deps.PlaybackSessionStore.(PlaybackSessionCloseStore); ok {
			closed, err := cstore.CloseOpenSessionsForPrincipalReturning(closeCtx, claims.UserID, claims.ProfileID)
			if err != nil {
				slog.WarnContext(closeCtx, "abs logout: close sessions failed", "component", "audiobooks", "user", claims.UserID, "profile", claims.ProfileID, "err", err)
			} else if len(closed) > 0 {
				h.teardownClosedSessions(closeCtx, closed, "abs_logout")
			}
		} else if err := h.deps.PlaybackSessionStore.CloseOpenSessionsForPrincipal(closeCtx, claims.UserID, claims.ProfileID); err != nil {
			slog.WarnContext(closeCtx, "abs logout: close sessions failed", "component", "audiobooks", "user", claims.UserID, "profile", claims.ProfileID, "err", err)
		}
	}
	slog.DebugContext(r.Context(), "abs logout: revoked principal tokens", "component", "audiobooks", "jti", claims.JTI, "user", claims.UserID)
}

// revokeOwnSignIn signs out a demo visitor. Demo visitors share one account
// and profile: end only the caller's own sign-in family (including rotated
// successors and access tokens issued from that sign-in) and close any
// playback sessions opened by that family. refreshJTI is the refresh token
// the logout carried, or "".
//
// Both tokens are revoked before any session is closed: closing can be slow
// enough to use up ctx's time limit.
func (h *Handler) revokeOwnSignIn(ctx context.Context, claims *Claims, refreshJTI string) {
	var families []string
	for _, jti := range []string{claims.JTI, refreshJTI} {
		if jti == "" {
			continue
		}
		if fstore, ok := h.deps.TokenStore.(SignInFamilyStore); ok {
			familyID, err := fstore.RevokeTokenFamilyByJTI(ctx, claims.UserID, claims.ProfileID, jti)
			if err != nil {
				slog.WarnContext(ctx, "abs logout: revoke token family failed", "component", "audiobooks", "jti", jti, "err", err)
				continue
			}
			if familyID != "" && !slices.Contains(families, familyID) {
				families = append(families, familyID)
			}
			continue
		}
		if err := h.deps.TokenStore.RevokeTokenByJTI(ctx, jti); err != nil {
			slog.WarnContext(ctx, "abs logout: revoke token failed", "component", "audiobooks", "jti", jti, "err", err)
		}
	}
	for _, familyID := range families {
		h.closeAndTeardownFamilySessions(ctx, claims.UserID, claims.ProfileID, familyID, "abs_demo_logout")
	}
}

func (h *Handler) closeAndTeardownFamilySessions(ctx context.Context, userID, profileID, familyID, reason string) {
	if familyID == "" || h.deps.PlaybackSessionStore == nil {
		return
	}
	cstore, ok := h.deps.PlaybackSessionStore.(PlaybackSessionCloseStore)
	if !ok {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	closed, err := cstore.CloseOpenSessionsForFamilyReturning(closeCtx, userID, profileID, familyID)
	if err != nil {
		slog.WarnContext(closeCtx, "abs sign-in end: close family sessions failed", "component", "audiobooks", "user", userID, "profile", profileID, "err", err)
		return
	}
	if len(closed) > 0 {
		h.teardownClosedSessions(closeCtx, closed, reason)
	}
}

// teardownClosedSessions stops local and remote HLS transcodes and finishes
// native playback sessions for open ABS sessions that were closed or deleted.
// Uses a bounded detached context so client disconnects cannot strand workers
// or native session slots.
func (h *Handler) teardownClosedSessions(ctx context.Context, sessions []ABSPlaybackSession, reason string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	finished := false
	for _, s := range sessions {
		if s.ReportOnly {
			continue
		}
		if h.hls != nil {
			h.hls.end(s.ID)
			if s.PlayMethod == PlayMethodTranscode {
				h.hls.stopRemoteSession(cleanupCtx, s)
			}
		}
		if h.deps.NativeSessions != nil {
			err := h.deps.NativeSessions.FinishSession(cleanupCtx, s.ID)
			switch {
			case err == nil:
				finished = true
			case !errors.Is(err, playback.ErrSessionNotFound):
				slog.WarnContext(cleanupCtx, "abs session teardown: finish native session failed", "component", "audiobooks", "session_id", s.ID, "reason", reason, "error", err)
			}
		}
	}
	if finished {
		h.syncNativeSessionsNow(cleanupCtx, reason)
	}
}

// presentedRefreshJTI is the JTI of the refresh token a sign-out carries, in
// the x-refresh-token header or the refresh_token cookie as on
// /auth/refresh, when it verifies as a refresh token of the same account and
// profile as the access token; otherwise "". Possession makes it the
// caller's own, so revoking it needs no record of which access token it was
// issued with.
func presentedRefreshJTI(r *http.Request, secret []byte, access *Claims) string {
	raw := strings.TrimSpace(r.Header.Get("x-refresh-token"))
	if raw == "" {
		if c, err := r.Cookie("refresh_token"); err == nil {
			raw = strings.TrimSpace(c.Value)
		}
	}
	if raw == "" {
		return ""
	}
	refresh, err := ParseToken(secret, raw)
	if err != nil || refresh.Type != tokenTypeRefresh || refresh.UserID != access.UserID || refresh.ProfileID != access.ProfileID {
		return ""
	}
	return refresh.JTI
}

// DemoSettingsReader reads one server setting (demo.enabled).
type DemoSettingsReader interface {
	Get(ctx context.Context, key string) (string, error)
}

// demoRestricted reports whether demo mode is on and userID is not an
// administrator; demo visitors share one account, so its sign-out ends only
// the presented token. A nil AccountIsAdmin counts every account as not an
// administrator. An error means it could not be told; the caller restricts.
func (h *Handler) demoRestricted(ctx context.Context, userID string) (bool, error) {
	if h.deps.DemoSettings == nil {
		return false, nil
	}
	enabled, err := h.deps.DemoSettings.Get(ctx, "demo.enabled")
	if err != nil {
		return true, err
	}
	if enabled != "true" {
		return false, nil
	}
	if h.deps.AccountIsAdmin == nil {
		return true, nil
	}
	admin, err := h.deps.AccountIsAdmin(ctx, userID)
	if err != nil {
		return true, err
	}
	return !admin, nil
}
