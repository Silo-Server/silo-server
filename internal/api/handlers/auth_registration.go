package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/logredact"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	fieldInviteCode     = "invite_code"
	fieldPassword       = "password"
	codePasswordTooLong = "password_too_long"
	codeWeakPassword    = "weak_password"
)

// The seams v1 and v2 share for providers, token refresh, session listing,
// first-run setup, and invited signup. Each returns an *APIError on failure
// so both transports render the same decision.

// ListProviders lists the login providers a client may offer, omitting OAuth
// providers when the OAuth routes are not served and network identity
// providers, which only the v2 discovery offers (DiscoverProviders). v1 GET
// /auth/providers calls it.
func (h *AuthHandler) ListProviders() []auth.LoginProviderInfo {
	providers := h.service.ListProviders()
	out := make([]auth.LoginProviderInfo, 0, len(providers))
	for _, provider := range providers {
		if provider.Mode == auth.ProviderModeOAuth && !h.oauthRoutesAvailable {
			continue
		}
		if provider.Mode == auth.ProviderModeNetwork {
			continue
		}
		out = append(out, provider)
	}
	return out
}

// DiscoverProviders is ListProviders for the v2 discovery (see
// auth.Service.DiscoverProviders): the local provider is left out while the
// server turns local password sign-in off. Leaving out OAuth providers when
// the OAuth routes are not served does not change PasswordLogin.
func (h *AuthHandler) DiscoverProviders(ctx context.Context) (auth.ProviderDiscovery, error) {
	discovery, err := h.service.DiscoverProviders(ctx)
	if err != nil {
		return auth.ProviderDiscovery{}, err
	}
	out := make([]auth.LoginProviderInfo, 0, len(discovery.Providers))
	for _, provider := range discovery.Providers {
		if provider.Mode == auth.ProviderModeOAuth && !h.oauthRoutesAvailable {
			continue
		}
		out = append(out, provider)
	}
	discovery.Providers = out
	return discovery, nil
}

// RefreshedTokensView is a refreshed credential: the token pair without the
// account, which the client already holds.
type RefreshedTokensView struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int
	// AccountCreatedAt is when the account was made; zero for a session
	// another app's key opened, whose answer leaves it out.
	AccountCreatedAt time.Time
}

// Refresh exchanges a refresh token for a new pair. v1 POST /auth/refresh and
// v2 refreshSession both call it. A revoked session is 401 session_revoked.
// A store failure while checking the session (auth.ErrSessionCheckUnavailable)
// is a retryable 503 service_unavailable carrying that cause: the token was
// not judged, so the client must keep it. Any other failure is 401
// invalid_token, as on v1. A provider re-check that could not reach the
// provider under the fail_closed outage policy keeps the v1 answer but
// carries auth.ErrProviderUnavailable, which v2 answers as 503.
func (h *AuthHandler) Refresh(ctx context.Context, refreshToken string) (RefreshedTokensView, error) {
	if refreshToken == "" {
		return RefreshedTokensView{}, &APIError{Status: http.StatusBadRequest, Code: policyErrorBadRequest, Message: "Refresh token is required", Field: "refresh_token"}
	}
	pair, err := h.service.Refresh(ctx, refreshToken)
	if err != nil {
		if errors.Is(err, auth.ErrSessionRevoked) {
			return RefreshedTokensView{}, apiError(http.StatusUnauthorized, "session_revoked", "Session has been revoked")
		}
		if errors.Is(err, auth.ErrSessionCheckUnavailable) {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "refresh could not check the login session; answering 503", "component", "auth", "error", logredact.SanitizeText(err.Error()))
			}
			return RefreshedTokensView{}, &APIError{
				Status:     http.StatusServiceUnavailable,
				Code:       apimw.CodeServiceUnavailable,
				Message:    "The session could not be checked right now; try again shortly",
				RetryAfter: apimw.CredentialCheckRetryAfterSeconds,
				cause:      auth.ErrSessionCheckUnavailable,
			}
		}
		invalid := apiError(http.StatusUnauthorized, "invalid_token", "Invalid or expired refresh token")
		if errors.Is(err, auth.ErrProviderUnavailable) {
			invalid.cause = auth.ErrProviderUnavailable
		}
		return RefreshedTokensView{}, invalid
	}
	view := RefreshedTokensView{AccessToken: pair.AccessToken, RefreshToken: pair.RefreshToken, ExpiresIn: pair.ExpiresIn}
	if pair.User != nil && !pair.GrantedApp {
		view.AccountCreatedAt = pair.User.CreatedAt
	}
	return view, nil
}

// ListSessionsPage is the keyset listing v2 listSessions serves: up to limit
// of the caller's live sessions (not expired, not revoked), newest first by
// (created_at DESC, id DESC) and strictly after the key; the bool reports
// whether at least one more follows. The repository applies every filter
// before the limit, so has_more is decided on rows the page could emit.
func (h *AuthHandler) ListSessionsPage(ctx context.Context, userID int, after *auth.SessionKey, limit int) ([]*models.AuthSession, bool, error) {
	sessions, err := h.service.GetSessionsPage(ctx, userID, after, limit+1)
	if err != nil {
		return nil, false, apiError(http.StatusInternalServerError, "internal_error", "An unexpected error occurred")
	}
	if len(sessions) > limit {
		return sessions[:limit], true, nil
	}
	return sessions, false, nil
}

// CurrentLoginSession returns the caller's live login session, or nil when it
// was revoked or expired after the request authenticated: the session list
// then reports no current session instead of failing.
func (h *AuthHandler) CurrentLoginSession(ctx context.Context, userID int, sessionID string) (*models.AuthSession, error) {
	session, err := h.service.CurrentLoginSession(ctx, userID, sessionID)
	if auth.IsSessionNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "An unexpected error occurred")
	}
	return session, nil
}

// ListSessionsPageByID is ListSessionsPage in ascending id order, strictly
// after afterID: the listing a session limited to itself is served.
func (h *AuthHandler) ListSessionsPageByID(ctx context.Context, userID int, afterID string, limit int) ([]*models.AuthSession, bool, error) {
	sessions, err := h.service.GetSessionsPageByID(ctx, userID, afterID, limit+1)
	if err != nil {
		return nil, false, apiError(http.StatusInternalServerError, "internal_error", "An unexpected error occurred")
	}
	if len(sessions) > limit {
		return sessions[:limit], true, nil
	}
	return sessions, false, nil
}

// SessionLimitedToItself reports whether the caller's login session may see
// and end only itself (auth.LimitedToItself); false for an API-key caller.
func (h *AuthHandler) SessionLimitedToItself(ctx context.Context, sessionID string) (bool, error) {
	limited, err := h.service.SessionLimitedToItself(ctx, sessionID)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "An unexpected error occurred")
	}
	return limited, nil
}

// RevokeSession revokes one of the caller's sessions for v2 deleteSession,
// from the login session the request authenticated with (none for an API
// key): a session limited to itself may end only itself.
func (h *AuthHandler) RevokeSession(ctx context.Context, sessionID string, userID int) error {
	return h.RevokeSessionChecked(ctx, sessionID, userID, nil)
}

// RevokeSessionChecked is RevokeSession with auth.Service's further check on
// the caller's own session; v2 deleteSession calls it. The check's error is
// answered as an internal error here, so a caller that refuses through it
// keeps its own answer.
func (h *AuthHandler) RevokeSessionChecked(ctx context.Context, sessionID string, userID int, check func(*models.AuthSession) error) error {
	if sessionID == "" {
		return apiError(http.StatusBadRequest, "bad_request", "Session ID is required")
	}
	callerSessionID := ""
	if claims := apimw.GetClaims(ctx); claims != nil {
		callerSessionID = claims.SessionID
	}
	tied, err := h.service.RevokeSessionCheckedTied(ctx, callerSessionID, sessionID, userID, check)
	if err != nil {
		if auth.IsSessionNotFound(err) {
			return apiError(http.StatusNotFound, "not_found", "Session not found")
		}
		if errors.Is(err, auth.ErrSetupCodeSessionNotAllowed) {
			return apiError(http.StatusForbidden, SetupCodeSessionNotAllowedCode, "This app signed in with a setup code, so it can end only its own session. Sign the app in with your password or sign-in provider, or do it from another device.")
		}
		if errors.Is(err, auth.ErrSessionOutOfReach) {
			return apiError(http.StatusForbidden, "permission_denied", "A sign-in made with a device code, by another app, through demo sign-in or with a setup code can end only its own session.")
		}
		return apiError(http.StatusInternalServerError, "internal_error", "An unexpected error occurred")
	}
	h.sessionEnded(ctx, userID, sessionID)
	h.tiedSessionsEnded(ctx, userID, tied)
	return nil
}

// RegistrationInput is a first-run setup or invited signup as the transport
// received it. InviteCode is only read by Signup.
type RegistrationInput struct {
	Username             string
	Email                string
	Password             string
	InviteCode           string
	CreateDefaultProfile bool
	DefaultProfileName   string
	DeviceName           string
	IP                   string
}

// SetupInitialUser creates the first administrator and opens its session.
// v1 POST /auth/setup and v2 setupServer both call it.
func (h *AuthHandler) SetupInitialUser(ctx context.Context, in RegistrationInput) (TokenPairView, error) {
	in.Username = auth.NormalizeUsername(in.Username)
	in.Email = auth.NormalizeEmail(in.Email)
	if in.Username == "" || in.Email == "" || in.Password == "" {
		return TokenPairView{}, apiError(http.StatusBadRequest, "bad_request", "Username, email, and password are required")
	}
	pair, user, err := h.service.SetupInitialUser(ctx, in.Username, in.Email, in.Password, in.CreateDefaultProfile, in.DefaultProfileName, in.DeviceName, in.IP)
	if err != nil {
		if apiErr := passwordPolicyError(err, fieldPassword); apiErr != nil {
			return TokenPairView{}, apiErr
		}
		if errors.Is(err, auth.ErrSetupAlreadyComplete) {
			return TokenPairView{}, apiError(http.StatusUnauthorized, "setup_complete", "Initial setup has already been completed")
		}
		if apiErr := busyError(err); apiErr != nil {
			return TokenPairView{}, apiErr
		}
		return TokenPairView{}, apiError(http.StatusInternalServerError, "internal_error", "An unexpected error occurred")
	}
	return h.tokenPairView(ctx, pair, user), nil
}

// SignupEnabled reports whether public invited signup is on. v1 GET
// /auth/signup and v2 getSignupStatus both call it.
func (h *AuthHandler) SignupEnabled(ctx context.Context) (bool, error) {
	enabled, err := h.service.IsSignupEnabled(ctx)
	if err != nil {
		return false, apiError(http.StatusInternalServerError, "internal_error", "An unexpected error occurred")
	}
	return enabled, nil
}

// Signup creates an account from an invite code and opens its session. v1
// POST /auth/signup and v2 signup both call it. Invite-code failures carry
// Field so v2 can render them at the member.
func (h *AuthHandler) Signup(ctx context.Context, in RegistrationInput) (TokenPairView, error) {
	in.Username = auth.NormalizeUsername(in.Username)
	in.Email = auth.NormalizeEmail(in.Email)
	if in.Username == "" || in.Email == "" || in.Password == "" || in.InviteCode == "" {
		return TokenPairView{}, apiError(http.StatusBadRequest, "bad_request", "Username, email, password, and invite code are required")
	}
	pair, user, err := h.service.Signup(ctx, in.Username, in.Email, in.Password, in.InviteCode, in.CreateDefaultProfile, in.DefaultProfileName, in.DeviceName, in.IP)
	if err != nil {
		if apiErr := passwordPolicyError(err, fieldPassword); apiErr != nil {
			return TokenPairView{}, apiErr
		}
		switch {
		case errors.Is(err, auth.ErrSignupDisabled):
			return TokenPairView{}, apiError(http.StatusForbidden, "signup_disabled", "Public signups are not currently enabled")
		case errors.Is(err, auth.ErrInviteCodeNotFound):
			return TokenPairView{}, &APIError{Status: http.StatusBadRequest, Code: "invalid_code", Message: "Invalid invite code", Field: fieldInviteCode}
		case errors.Is(err, auth.ErrInviteCodeExhausted):
			return TokenPairView{}, &APIError{Status: http.StatusBadRequest, Code: "code_exhausted", Message: "This invite code has reached its maximum uses", Field: fieldInviteCode}
		case errors.Is(err, auth.ErrInviteCodeDisabled):
			return TokenPairView{}, &APIError{Status: http.StatusBadRequest, Code: "code_disabled", Message: "This invite code is no longer active", Field: fieldInviteCode}
		case auth.IsDuplicate(err):
			return TokenPairView{}, apiError(http.StatusBadRequest, "duplicate", "Username or email already taken")
		}
		// A busy sign-in after the account was created must not invite a
		// retry, which could only fail as a duplicate.
		if apiErr := busyError(err); apiErr != nil && !errors.Is(err, auth.ErrSignupSessionStart) {
			return TokenPairView{}, apiErr
		}
		if apiErr := externalSignInError(err); apiErr != nil {
			return TokenPairView{}, apiErr
		}
		return TokenPairView{}, apiError(http.StatusInternalServerError, "internal_error", "An unexpected error occurred")
	}
	return h.tokenPairView(ctx, pair, user), nil
}

func (h *AuthHandler) tokenPairView(ctx context.Context, pair *auth.TokenPair, user *models.User) TokenPairView {
	return TokenPairView{
		AccessToken:  pair.AccessToken,
		RefreshToken: pair.RefreshToken,
		ExpiresIn:    pair.ExpiresIn,
		User:         buildUserResponse(user, effectiveAccountPolicy(ctx, user, h.accessGroups), nil, nil),
	}
}

// PluginLaunchTTL is the lifetime of the plugin access cookie.
const PluginLaunchTTL = 5 * time.Minute

// PluginLaunchToken mints the short-lived plugin access token the launch
// cookie carries. v1 POST /auth/plugin-launch and v2 launchPlugin both call
// it; the caller sets the cookie on its own path. A profile the viewer gate
// verified in ctx is bound with its PIN revision, so renewing the cookie
// stops once that PIN changes.
func (h *AuthHandler) PluginLaunchToken(ctx context.Context, claims *auth.Claims, profileID string) (string, error) {
	if claims == nil || claims.SessionID == "" {
		return "", apiError(http.StatusUnauthorized, "unauthorized", "Invalid or missing authentication token")
	}
	profileID = strings.TrimSpace(profileID)
	var pinRevision *int64
	if scope, ok := access.GetScope(ctx); ok && profileID != "" && scope.ProfileID == profileID && scope.ProfileVerified {
		revision := scope.ProfilePINRevision
		pinRevision = &revision
	}
	token, err := h.jwt.GeneratePluginAccessToken(claims.UserID, claims.Role, claims.SessionID, profileID, pinRevision, PluginLaunchTTL)
	if err != nil {
		return "", apiError(http.StatusInternalServerError, "internal_error", "Failed to prepare plugin access")
	}
	return token, nil
}

// PluginAccessCookieName is the cookie the plugin launch issues.
const PluginAccessCookieName = auth.PluginAccessCookieName

// PasswordPolicy reads the server's password policy; a handler without an
// auth service applies the default one. v2 getPasswordPolicy calls it.
func (h *AuthHandler) PasswordPolicy(ctx context.Context) (auth.PasswordPolicy, error) {
	if h.service == nil {
		return auth.DefaultPasswordPolicy(), nil
	}
	return h.service.PasswordPolicy(ctx)
}

// passwordPolicyError is the API error for a password the policy refused,
// reported at field, or nil when err is not such a refusal. The message has
// no full stop, like the handlers' other messages; v2 renders the refusal
// from its cause.
func passwordPolicyError(err error, field string) *APIError {
	message, ok := auth.PasswordRuleMessage(err)
	if !ok {
		return nil
	}
	message = strings.TrimSuffix(message, ".")
	code := codeWeakPassword
	if errors.Is(err, auth.ErrPasswordTooLong) {
		code = codePasswordTooLong
	}
	return (&APIError{Status: http.StatusBadRequest, Code: code, Message: message, Field: field}).WithCause(err)
}
