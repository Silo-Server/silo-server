package middleware

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// StreamReferenceParam is the query parameter that carries a playback plan's
// signed stream reference on the native delivery routes.
const StreamReferenceParam = "st"

// StreamReference returns the signed stream reference a delivery request
// carries: the {st} path segment of the path-reference HLS routes, where the
// playlist's relative segment URIs inherit it, or else the st query parameter.
func StreamReference(r *http.Request) string {
	if reference := chi.URLParam(r, StreamReferenceParam); reference != "" {
		return reference
	}
	return r.URL.Query().Get(StreamReferenceParam)
}

// CodePlaybackSessionEnded refuses a stream reference whose playback session
// was stopped or has expired, with the 410 the delivery handlers give a
// stopped session.
const CodePlaybackSessionEnded = "playback_session_ended"

// StreamReferenceVerifier checks a stream reference's signature and expiry
// and returns its claims. The router supplies it, so this package holds no
// signing secret.
type StreamReferenceVerifier func(reference string) (*streamtoken.Claims, error)

// StreamReferenceAttempt is the playback attempt a reference names: the
// account and profile that own it, the login session that started it (empty
// when an API key did), and whether it is still live (not stopped and not
// expired).
type StreamReferenceAttempt struct {
	UserID         int
	ProfileID      string
	LoginSessionID string
	Live           bool
}

// StreamReferenceSession looks up the playback attempt for a session ID. A
// missing attempt is a zero attempt with no error; an error means the attempt
// could not be checked.
type StreamReferenceSession func(ctx context.Context, sessionID string) (StreamReferenceAttempt, error)

// GuestStreamHost is the host whose account a Watch Party guest's stream runs
// under.
type GuestStreamHost struct {
	UserID    int
	ProfileID string
}

// SetPartyGuestStreams supplies the check that a session is a Watch Party
// guest's stream that may still run. Without it such streams are refused.
func (am *AuthMiddleware) SetPartyGuestStreams(authorize func(ctx context.Context, sessionID string) (host GuestStreamHost, ok bool, err error)) {
	am.partyGuestStreams = authorize
}

// LoginSessionID returns the login session of the request's access token, or
// "" for an API key or any other credential. A playback attempt records it so
// the plan URL's stream reference ends when that session does.
func LoginSessionID(ctx context.Context) string {
	if claims := GetClaims(ctx); claims != nil && claims.TokenType == auth.TokenTypeAccess {
		return claims.SessionID
	}
	return ""
}

// SetStreamReferenceVerifier enables RequireStreamReferenceAuth. Without both
// functions the native delivery routes accept only the account credential.
func (am *AuthMiddleware) SetStreamReferenceVerifier(verify StreamReferenceVerifier, session StreamReferenceSession) {
	am.streamReference, am.streamReferenceSession = verify, session
}

// RequireStreamReferenceAuth authenticates the native playback delivery
// routes for a receiver that holds only the plan URL and cannot send headers,
// such as a Google Cast device.
//
// A request with an account credential (Authorization header or `token`
// query parameter), or without `st` (StreamReference), runs RequireAuth
// unchanged. Otherwise
// the reference authorizes the request when it verifies, names a playback
// session rather than a download or theme song, names the session in the
// path, and that session's playback attempt is still live, owned by the
// reference's account and profile, and was started by a login session that
// is still active. The request then runs as that account with its current
// role, and X-Profile-Id is rewritten to the reference's profile, so the
// viewer access that runs next re-resolves that profile's limits and skips
// only the PIN proof the plan already required. The handlers then apply the
// session-deny marker and ownership checks they apply to every request.
//
// A Watch Party guest's attempt has no login session; the party decides
// whether it may still run (SetPartyGuestStreams).
//
// A reference therefore ends when its playback session stops or expires, even
// where no session-deny marker store is configured, and when the login
// session that started it signs out or is revoked (disabling the account
// revokes it). An attempt with no login session, started with an API key or
// before attempts recorded one, falls back to RequireAuth. Plans that
// negotiated header-authenticated media carry no reference.
func (am *AuthMiddleware) RequireStreamReferenceAuth(next http.Handler) http.Handler {
	standard := am.RequireAuth(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := StreamReference(r)
		if _, credential := extractBearerToken(r); credential || (raw == "" && !r.URL.Query().Has(StreamReferenceParam)) || am.streamReference == nil || am.streamReferenceSession == nil || am.sessionValidator == nil {
			standard.ServeHTTP(w, r)
			return
		}
		reference, err := am.streamReference(raw)
		if err != nil || !reference.AuthorizesPlaybackMedia() {
			writeUnauthorized(w, "Invalid or expired stream reference", ReasonInvalidCredential)
			return
		}
		if reference.SessionID != chi.URLParam(r, "session_id") {
			writeForbidden(w, "The stream reference does not authorize this session")
			return
		}
		attempt, err := am.streamReferenceSession(r.Context(), reference.SessionID)
		if err != nil {
			writeCredentialCheckUnavailable(w, r, err)
			return
		}
		if !attempt.Live {
			writePlaybackSessionEnded(w)
			return
		}
		if attempt.UserID != reference.UserID || attempt.ProfileID != reference.ProfileID {
			writeForbidden(w, "The stream reference does not authorize this session")
			return
		}
		if _, guest := playback.PartyGuestID(attempt.ProfileID); guest {
			am.servePartyGuestStream(w, r, reference, next)
			return
		}
		if attempt.LoginSessionID == "" {
			// Not bound to a login session: the account credential is required.
			standard.ServeHTTP(w, r)
			return
		}
		authority, active, err := am.sessionValidator.ActiveSession(r.Context(), attempt.LoginSessionID, reference.UserID)
		if err != nil {
			writeCredentialCheckUnavailable(w, r, err)
			return
		}
		if !active {
			writeUnauthorized(w, "The login session that started this playback has ended", ReasonSessionInvalid)
			return
		}
		// SessionID stays empty: these claims stand for one playback session's
		// media, never for the login session itself.
		claims := &auth.Claims{
			UserID:    reference.UserID,
			Role:      authority.Role,
			ProfileID: reference.ProfileID,
			TokenType: auth.TokenTypeStreamReference,
		}
		if lc := activitylog.GetLogContext(r.Context()); lc != nil {
			uid := claims.UserID
			lc.UserID = &uid
			lc.SessionID = attempt.LoginSessionID
		}
		r = r.Clone(SetClaims(r.Context(), claims))
		if reference.ProfileID != "" {
			r.Header.Set("X-Profile-Id", reference.ProfileID)
		} else {
			r.Header.Del("X-Profile-Id")
		}
		r.Header.Del("X-Profile-Token")
		next.ServeHTTP(w, r)
	})
}

// servePartyGuestStream serves a Watch Party guest's stream reference while the
// party lets the stream run. The request runs as the guest under the host's
// account, with a plain user's role whatever the host's is; the host's profile
// decides the access (RequireMediaViewerAccess).
func (am *AuthMiddleware) servePartyGuestStream(w http.ResponseWriter, r *http.Request, reference *streamtoken.Claims, next http.Handler) {
	if am.partyGuestStreams == nil {
		writePlaybackSessionEnded(w)
		return
	}
	host, ok, err := am.partyGuestStreams(r.Context(), reference.SessionID)
	if err != nil {
		writeCredentialCheckUnavailable(w, r, err)
		return
	}
	if !ok || host.UserID != reference.UserID {
		writePlaybackSessionEnded(w)
		return
	}
	claims := &auth.Claims{
		UserID:    host.UserID,
		Role:      models.RoleUser,
		ProfileID: reference.ProfileID,
		TokenType: auth.TokenTypeStreamReference,
	}
	if lc := activitylog.GetLogContext(r.Context()); lc != nil {
		uid := claims.UserID
		lc.UserID = &uid
	}
	ctx := context.WithValue(SetClaims(r.Context(), claims), partyGuestHostProfileKey{}, host.ProfileID)
	r = r.Clone(ctx)
	r.Header.Set("X-Profile-Id", reference.ProfileID)
	r.Header.Del("X-Profile-Token")
	next.ServeHTTP(w, r)
}

func writePlaybackSessionEnded(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGone)
	if err := json.NewEncoder(w).Encode(errorResponse{Error: CodePlaybackSessionEnded, Message: "The playback session has ended"}); err != nil {
		slog.Debug("failed to write the ended playback session answer", "component", "api", "error", err)
	}
}

// partyGuestHostProfileKey carries the host profile whose access a Watch Party
// guest's stream reference runs under.
type partyGuestHostProfileKey struct{}
