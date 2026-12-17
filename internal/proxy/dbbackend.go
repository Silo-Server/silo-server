package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// The adapters in this file are how a proxy that reads the database answers
// the interfaces of backend.go, from the objects it has always been given.
// Each setter keeps the object it is handed, and the server builds the
// adapter over it per request, so the setters may be called in any order and
// one of backend.go's setters, called at any point, takes over the seam.

// normalizeDatabaseBackends turns the nil pointers a database-mode caller may
// pass NewServer into nil interfaces, which the server's nil checks see.
func normalizeDatabaseBackends(runtime RuntimeConfig, tracker SessionTracker) (RuntimeConfig, SessionTracker) {
	if watcher, ok := runtime.(*nodeconfig.Watcher); ok && watcher == nil {
		runtime = nil
	}
	if remote, ok := runtime.(*nodeconfig.Remote); ok && remote == nil {
		runtime = nil
	}
	if redisTracker, ok := tracker.(*nodesessions.Tracker); ok && redisTracker == nil {
		tracker = nil
	}
	return runtime, tracker
}

// proxyGrantLookup reads the recipe central authorized for a session. It fails
// closed: a miss is a 404, never a guess.
type proxyGrantLookup interface {
	Get(ctx context.Context, sessionID string) (*playback.RecipeCard, bool)
}

// loginSessionValidator reports whether a login session is still active
// (not revoked, not expired) and its authority. Implemented by
// *auth.SessionRepository.
type loginSessionValidator interface {
	ActiveSession(ctx context.Context, sessionID string, userID int) (auth.SessionAuthority, bool, error)
}

// SetMediaGrantAuthority wires the two dependencies the credential-free
// /stream/v3 routes need: the store central writes a session's recipe to, and
// the live login-session validator this proxy re-checks every request against.
// It must be called during construction, before the server begins handling
// requests. Either argument may be nil, which leaves those routes unavailable
// (503) while the token routes keep working unchanged.
func (s *Server) SetMediaGrantAuthority(grants proxyGrantLookup, sessions loginSessionValidator) {
	s.grants = grants
	s.loginSessions = sessions
}

// SetStreamDeny installs the session-deny marker store this proxy consults
// before serving media for a session. It must be called during construction,
// before the server begins handling requests. A nil store disables the check.
func (s *Server) SetStreamDeny(deny *playback.StreamDeny) {
	s.streamDeny = deny
}

// SetNodeKeys installs the keyring that signs relays to transcode nodes. It
// must be called during construction, before the server handles requests.
func (s *Server) SetNodeKeys(keys nodeauth.Keyring) {
	s.nodeKeys = keys
}

type remoteArtifactMissReporter interface {
	ReportRemoteArtifactMissing(ctx context.Context, artifactID, originNodeURL, originArtifactID string) error
}

// SetRemoteArtifactMissReporter wires the authoritative database transition
// used when an origin returns 404 after the API's proxy preflight. It must be
// called during construction, before the server begins handling requests.
func (s *Server) SetRemoteArtifactMissReporter(reporter remoteArtifactMissReporter) {
	if reporter == nil {
		s.artifactMiss = nil
		return
	}
	s.artifactMiss = func(ctx context.Context, _ string, claims *streamtoken.Claims) error {
		return reporter.ReportRemoteArtifactMissing(ctx, claims.DownloadArtifactRowID, claims.TranscodeNode, claims.DownloadArtifactID)
	}
}

// SetDownloadBandwidth wires the shared cluster budget before serving requests.
func (s *Server) SetDownloadBandwidth(pool *pgxpool.Pool, client *redis.Client) {
	var serverBPS, userBPS int64
	if cfg := s.watcher.Config(); cfg != nil {
		serverBPS, userBPS = cfg.Download.ServerBandwidthBPS, cfg.Download.UserBandwidthBPS
	}
	s.downloadBandwidthMu.Lock()
	defer s.downloadBandwidthMu.Unlock()
	s.downloadBandwidth = downloads.NewBandwidthManager(serverBPS, userBPS)
	s.downloadServerBPS, s.downloadUserBPS = serverBPS, userBPS
	s.downloadBandwidth.SetSharedBudget(client, downloads.BandwidthRates(pool))
}

// hmacReceiptSigner signs probe receipts with the shared secret, as stream
// tokens are signed.
type hmacReceiptSigner struct {
	tokens *streamtoken.HMAC
}

func (h hmacReceiptSigner) SignReceipt(claims streamtoken.Claims, ttl time.Duration) (string, error) {
	return h.tokens.Sign(claims, ttl)
}

// playbackAdmission is the admission check of the token routes: the one
// SetPlaybackAdmission installed, else the deny markers, else nil for none.
func (s *Server) playbackAdmission() PlaybackAdmission {
	if s.admission != nil {
		return s.admission
	}
	if s.streamDeny != nil {
		return denyMarkerAdmission{s.streamDeny}
	}
	return nil
}

// denyMarkerAdmission answers from the deny markers central writes on stop,
// expiry and terminate. Both identities are checked: the playback session is
// what central denies, and the transcode transport can carry a different id
// on a compat session. A marker that cannot be read is not a denial
// (playback.StreamDeny.Denied), so it never returns an error.
type denyMarkerAdmission struct {
	deny *playback.StreamDeny
}

func (a denyMarkerAdmission) Check(ctx context.Context, playbackSessionID, transportID string) (bool, error) {
	if playbackSessionID != "" && a.deny.Denied(ctx, playbackSessionID) {
		return true, nil
	}
	return transportID != "" && transportID != playbackSessionID && a.deny.Denied(ctx, transportID), nil
}

// grantAuthority is the authorizer of the /stream/v3 routes: the one
// SetGrantAuthorizer installed, else the grant store and login sessions of
// SetMediaGrantAuthority, else nil, which answers those routes 503.
func (s *Server) grantAuthority() GrantAuthorizer {
	if s.grantAuthorizer != nil {
		return s.grantAuthorizer
	}
	if s.grants == nil || s.loginSessions == nil {
		return nil
	}
	return storedGrantAuthorizer{secret: s.sharedSecret, grants: s.grants, loginSessions: s.loginSessions, deny: s.streamDeny}
}

// storedGrantAuthorizer authorizes a /stream/v3 request on the proxy itself.
// The API wrote the session's recipe to the shared grant store when it
// planned the route, keyed by playback session id, and the bearer token is
// the user's own access token, validated against the live login session in
// Postgres on every request, which keeps revocation immediate here as well
// as on the API.
//
// The JWT is verified against the configuration's CURRENT secret, so a
// rotated secret invalidates in-flight streams here the same way it does on
// the token routes.
type storedGrantAuthorizer struct {
	secret        func() string
	grants        proxyGrantLookup
	loginSessions loginSessionValidator
	// deny is nil on a proxy without the markers, which then denies nothing.
	deny *playback.StreamDeny
}

func refuseGrant(status int, code, message string) *GrantRefusal {
	return &GrantRefusal{Status: status, Code: code, Message: message}
}

func (a storedGrantAuthorizer) AuthorizeGrant(ctx context.Context, sessionID, token string) (*AuthorizedGrant, *GrantRefusal) {
	secret := a.secret()
	if secret == "" {
		return nil, refuseGrant(http.StatusUnauthorized, "unauthorized", "Missing or malformed authorization header")
	}
	claims, err := auth.NewJWTService(secret, 0, 0).ValidateToken(token)
	if err != nil || claims.TokenType != auth.TokenTypeAccess {
		return nil, refuseGrant(http.StatusUnauthorized, "unauthorized", "Invalid or expired token")
	}
	// Overlap login-session check (Postgres), grant read (Redis), and
	// session-id deny lookup (Redis) instead of paying three serial RTTs on
	// every media request, while preserving exact error precedence and
	// immediate revocation.
	var (
		authority       auth.SessionAuthority
		valid           bool
		authErr         error
		card            *playback.RecipeCard
		ok              bool
		sessionIDDenied bool
		wg              sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		authority, valid, authErr = a.loginSessions.ActiveSession(ctx, claims.SessionID, claims.UserID)
	}()
	go func() {
		defer wg.Done()
		card, ok = a.grants.Get(ctx, sessionID)
	}()
	if a.deny != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sessionIDDenied = a.deny.Denied(ctx, sessionID)
		}()
	}
	wg.Wait()

	if authErr != nil {
		// The session could not be checked, which says nothing about the
		// credential: a retryable 503, never a 401 that signs the client out.
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "login session check failed", "component", "proxy", "error", logredact.SanitizeText(authErr.Error()), "playback_session_id", sessionID)
		}
		return nil, &GrantRefusal{
			Status: http.StatusServiceUnavailable, Code: "service_unavailable",
			Message:    "Sign-in could not be checked right now; try again shortly",
			RetryAfter: auth.SessionCheckRetryAfterSeconds,
		}
	}
	if !valid {
		return nil, refuseGrant(http.StatusUnauthorized, "unauthorized", "Session is no longer valid")
	}
	if !ok || card == nil {
		return nil, refuseGrant(http.StatusNotFound, "playback_session_not_found", "Playback session not found")
	}
	if card.UserID != claims.UserID {
		return nil, refuseGrant(http.StatusForbidden, "forbidden", "Session belongs to another user")
	}
	// A remote-playback handoff plays only its bound profile's sessions.
	if authority.IsRemotePlayback() && card.ProfileID != authority.BoundProfileID {
		return nil, refuseGrant(http.StatusForbidden, "forbidden", "Session belongs to another profile")
	}
	// The grant outlives the session it describes, so the deny marker is what
	// stops a stopped, expired, or terminated session from serving here. Keep
	// the JSON error shape the rest of this route family answers with.
	if sessionIDDenied || a.grantIdentityDenied(ctx, card, sessionID) {
		return nil, refuseGrant(http.StatusGone, "playback_session_ended", "Playback session ended")
	}
	return &AuthorizedGrant{Card: *card, LoginSessionID: claims.SessionID, UserID: claims.UserID}, nil
}

// grantIdentityDenied reports whether a deny marker names the grant's own
// playback session or transport, where either differs from the session id
// the request asked for, which AuthorizeGrant has already looked up.
func (a storedGrantAuthorizer) grantIdentityDenied(ctx context.Context, card *playback.RecipeCard, sessionID string) bool {
	if a.deny == nil {
		return false
	}
	grantClaims := card.ToClaims()
	if grantClaims.SessionID != "" && grantClaims.SessionID != sessionID && a.deny.Denied(ctx, grantClaims.SessionID) {
		return true
	}
	transport := transcodeTransportIDFromClaims(&grantClaims)
	return transport != "" && transport != sessionID && transport != grantClaims.SessionID && a.deny.Denied(ctx, transport)
}

// relayAuthority is the authority of this proxy's relays: the one
// SetRelayAuthority installed, else the node key registry and the move
// follower.
func (s *Server) relayAuthority() RelayAuthority {
	if s.relays != nil {
		return s.relays
	}
	return registryRelayAuthority{keys: s.nodeKeys, moves: s.moves}
}

// followsMoves reports whether a relay that cannot reach its node may ask
// where the transport runs now. The registry authority can only with a move
// follower.
func (s *Server) followsMoves() bool {
	return s.relays != nil || s.moves != nil
}

// registryRelayAuthority relays where the token says, or where the shared
// recipe store says a store-backed transport runs now, and signs with the
// node's own key from the registry every proxy with database access loads.
// The token the client presented was verified by this proxy, so it asks
// nobody whether the relay is allowed.
type registryRelayAuthority struct {
	// keys is nil on a proxy that was given no registry, which signs nothing.
	keys nodeauth.Keyring
	// moves is nil on a proxy that follows no moved transport.
	moves *transcodeMoveFollower
}

func (a registryRelayAuthority) Prepare(ctx context.Context, target RelayTarget) (PreparedRelay, error) {
	nodeURL := target.TokenNode
	if target.StoreBacked && a.moves != nil {
		nodeURL = a.moves.current(ctx, target.TransportID, target.TokenNode)
	}
	return PreparedRelay{NodeURL: nodeURL, Keys: a.keys}, nil
}

func (a registryRelayAuthority) Moved(ctx context.Context, target RelayTarget, deadNode string) (PreparedRelay, bool) {
	if !target.StoreBacked || a.moves == nil {
		return PreparedRelay{}, false
	}
	next, ok := a.moves.follow(ctx, target.TransportID, target.TokenNode, deadNode, target.FailedNodes)
	if !ok {
		return PreparedRelay{}, false
	}
	return PreparedRelay{NodeURL: next, Keys: a.keys}, true
}
