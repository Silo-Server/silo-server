package abs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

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
