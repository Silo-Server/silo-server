// Package proxyauth decides a header-authenticated (/stream/v3) media
// request: whether the viewer whose access token a proxy received may play
// the playback session the request names, and from which recipe.
//
// The decision is made in one place for both kinds of proxy. A proxy that
// reads the database decides itself, from the shared grant store, the login
// sessions in Postgres and the deny markers (internal/proxy, mediagrant.go).
// A proxy that holds only its node key asks the core over the signed
// self/proxy/authorize route, and the core decides with Core (core.go) over
// the same stores. Both call Decide, so the two answer every request the
// same way.
package proxyauth

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// GrantLookup reads the recipe the API authorized for a playback session
// (noderecipe.NewProxyGrantStore). A genuine miss is (nil, false, nil); an
// error means the store could not be read, which is retryable and never a
// miss.
type GrantLookup interface {
	Lookup(ctx context.Context, playbackSessionID string) (*playback.RecipeCard, bool, error)
}

// LoginSessions reports whether a login session is still active (not
// revoked, not expired) and its authority. *auth.SessionRepository
// implements it.
type LoginSessions interface {
	ActiveSession(ctx context.Context, sessionID string, userID int) (auth.SessionAuthority, bool, error)
}

// DenyLookup reports whether a playback session or transport id carries a
// deny marker: stopped, expired or terminated. *playback.StreamDeny
// implements it (cached, and failing open on a Redis error, as on every
// other serve path).
type DenyLookup interface {
	Denied(ctx context.Context, id string) bool
}

// Authority is what a decision is made from.
type Authority struct {
	// Secret is the current access-token secret (auth.jwt_secret), read per
	// decision so a rotated secret takes effect at once. Empty refuses
	// every request.
	Secret func() string
	Grants GrantLookup
	Logins LoginSessions
	// Deny is nil where there are no markers, which then denies nothing.
	Deny DenyLookup
}

// Request is one header-authenticated media request.
type Request struct {
	PlaybackSessionID string
	// AccessToken is the bearer from the request's Authorization header.
	AccessToken string
}

// Decision is an allowed request.
type Decision struct {
	Card           *playback.RecipeCard
	UserID         int
	LoginSessionID string
	// TokenExpiresAt is the access token's expiry; zero for a token without
	// one.
	TokenExpiresAt time.Time
}

// Refusal is a refused request, answered in the API's error shape.
type Refusal struct {
	Status        int
	Code, Message string
	// RetryAfter is the Retry-After in seconds; 0 sends none.
	RetryAfter int
}

// Error codes of a refusal, as the API's error body names them.
const (
	CodeUnauthorized       = "unauthorized"
	CodeForbidden          = "forbidden"
	CodeNotFound           = "playback_session_not_found"
	CodeEnded              = "playback_session_ended"
	CodeUnavailable        = "service_unavailable"
	CodeRouteUnbound       = "playback_route_unbound"
	CodeRoutingUnsatisfied = "routing_policy_unsatisfied"
)

// grantLookupRetryAfterSeconds is the Retry-After of a grant store that
// could not be read. Redis recovers fast; a client should not wait long.
const grantLookupRetryAfterSeconds = 1

func refuse(status int, code, message string) *Refusal {
	return &Refusal{Status: status, Code: code, Message: message}
}

// Decide decides req. Exactly one result is set. The precedence, which both
// kinds of proxy share, is:
//
//  1. no secret, or a token that is not a valid access token: 401;
//  2. the login session could not be checked: 503 (Retry-After 5), never a
//     401 that would sign the client out;
//  3. the login session is revoked or expired: 401;
//  4. the grant store could not be read: 503 (Retry-After 1);
//  5. no grant for the session: 404;
//  6. the grant belongs to another user, or a remote-playback handoff asks
//     for another profile's session: 403;
//  7. a deny marker names the session, the grant's own session or its
//     transport: 410.
//
// The login check, the grant read and the session's deny lookup run
// concurrently: three round trips on every media request would otherwise
// be paid in series.
func Decide(ctx context.Context, a Authority, req Request) (*Decision, *Refusal) {
	secret := ""
	if a.Secret != nil {
		secret = a.Secret()
	}
	if a.Grants == nil || a.Logins == nil {
		return nil, refuse(http.StatusServiceUnavailable, CodeUnavailable, "This node cannot serve header-authenticated media")
	}
	if secret == "" {
		return nil, refuse(http.StatusUnauthorized, CodeUnauthorized, "Missing or malformed authorization header")
	}
	claims, err := auth.NewJWTService(secret, 0, 0).ValidateToken(req.AccessToken)
	if err != nil || claims.TokenType != auth.TokenTypeAccess {
		return nil, refuse(http.StatusUnauthorized, CodeUnauthorized, "Invalid or expired token")
	}
	sessionID := req.PlaybackSessionID
	var (
		authority       auth.SessionAuthority
		valid           bool
		authErr         error
		card            *playback.RecipeCard
		found           bool
		grantErr        error
		sessionIDDenied bool
		wg              sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		authority, valid, authErr = a.Logins.ActiveSession(ctx, claims.SessionID, claims.UserID)
	}()
	go func() {
		defer wg.Done()
		card, found, grantErr = a.Grants.Lookup(ctx, sessionID)
	}()
	if a.Deny != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sessionIDDenied = a.Deny.Denied(ctx, sessionID)
		}()
	}
	wg.Wait()

	if authErr != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "login session check failed", "component", "proxyauth", "error", logredact.SanitizeText(authErr.Error()), "playback_session_id", sessionID)
		}
		return nil, &Refusal{
			Status: http.StatusServiceUnavailable, Code: CodeUnavailable,
			Message:    "Sign-in could not be checked right now; try again shortly",
			RetryAfter: auth.SessionCheckRetryAfterSeconds,
		}
	}
	if !valid {
		return nil, refuse(http.StatusUnauthorized, CodeUnauthorized, "Session is no longer valid")
	}
	if grantErr != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "proxy grant lookup failed", "component", "proxyauth", "error", logredact.SanitizeText(grantErr.Error()), "playback_session_id", sessionID)
		}
		return nil, &Refusal{
			Status: http.StatusServiceUnavailable, Code: CodeUnavailable,
			Message:    "Playback session could not be checked right now; try again shortly",
			RetryAfter: grantLookupRetryAfterSeconds,
		}
	}
	if !found || card == nil {
		return nil, refuse(http.StatusNotFound, CodeNotFound, "Playback session not found")
	}
	if card.UserID != claims.UserID {
		return nil, refuse(http.StatusForbidden, CodeForbidden, "Session belongs to another user")
	}
	if authority.IsRemotePlayback() && card.ProfileID != authority.BoundProfileID {
		return nil, refuse(http.StatusForbidden, CodeForbidden, "Session belongs to another profile")
	}
	// The grant outlives the session it describes, so the deny marker is
	// what stops a stopped, expired or terminated session from serving.
	if sessionIDDenied || identityDenied(ctx, a.Deny, card, sessionID) {
		return nil, refuse(http.StatusGone, CodeEnded, "Playback session ended")
	}
	decision := &Decision{Card: card, UserID: claims.UserID, LoginSessionID: claims.SessionID}
	if claims.ExpiresAt != nil {
		decision.TokenExpiresAt = claims.ExpiresAt.Time
	}
	return decision, nil
}

// identityDenied reports whether a deny marker names the grant's own
// playback session or transport, where either differs from the session id
// the request asked for, which Decide has already looked up.
func identityDenied(ctx context.Context, deny DenyLookup, card *playback.RecipeCard, sessionID string) bool {
	if deny == nil {
		return false
	}
	grantSession := card.SessionID
	if grantSession != "" && grantSession != sessionID && deny.Denied(ctx, grantSession) {
		return true
	}
	transport := TransportID(card)
	return transport != "" && transport != sessionID && transport != grantSession && deny.Denied(ctx, transport)
}

// TransportID is the transport a grant's media runs under: its transcode
// transport, or its playback session for a recipe without one. Deny markers
// and revocation lists name either id.
func TransportID(card *playback.RecipeCard) string {
	if card == nil {
		return ""
	}
	if card.TranscodeTransportID != "" {
		return card.TranscodeTransportID
	}
	return card.SessionID
}
