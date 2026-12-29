package abs

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
)

// APIKeyAuthenticator authenticates a Silo API key presented as an ABS
// bearer. AudioBooth's "API Key" sign-in sends the key as the bearer of
// POST /api/authorize and keeps using it for every request.
type APIKeyAuthenticator interface {
	// AuthenticateAPIKey returns the principal the key acts as: its account,
	// on the account's primary profile, or on no profile when the account has
	// none. It returns ErrAPIKeyRefused when the key is unknown, its account
	// is disabled, or the key is scoped or bound to a profile: no API-key
	// scope admits an Audiobookshelf-compatible route, so scoped keys are
	// refused here as on the Jellyfin-compatible surface.
	AuthenticateAPIKey(ctx context.Context, key string) (Principal, error)
}

// ErrAPIKeyRefused is returned by APIKeyAuthenticator for a key that may not
// sign in here.
var ErrAPIKeyRefused = errors.New("api key refused")

// isAPIKey reports whether a bearer is a Silo API key rather than an ABS JWT.
func isAPIKey(raw string) bool {
	return strings.HasPrefix(raw, "sa_")
}

// apiKeyAuth is bearerAuth for a Silo API key. The key acts as its account's
// primary profile without that profile's PIN, as an account key does on the
// native API, and holds no ABS token row, so the request has no JTI.
func (h *Handler) apiKeyAuth(w http.ResponseWriter, r *http.Request, raw string, next http.Handler) {
	if h.deps.APIKeys == nil {
		unauthorized(w)
		return
	}
	principal, err := h.deps.APIKeys.AuthenticateAPIKey(r.Context(), raw)
	if errors.Is(err, ErrAPIKeyRefused) {
		slog.DebugContext(r.Context(), "abs bearerAuth: api key refused", "component", "audiobooks", "path", r.URL.Path)
		unauthorized(w)
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "abs bearerAuth: api key check failed", "component", "audiobooks", "path", r.URL.Path, "err", err)
		writeABSStatus(w, http.StatusServiceUnavailable)
		return
	}
	ctx := context.WithValue(r.Context(), ctxKey{}, ctxAuth{
		UserID:    principal.UserID,
		ProfileID: principal.ProfileID,
		Token:     raw,
		APIKeyID:  principal.APIKeyID,
	})
	next.ServeHTTP(w, r.WithContext(ctx))
}
