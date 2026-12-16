package proxy

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/logredact"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// The /stream/v3 family is the proxy side of authorized_media_origins_v1. A
// client that negotiated the mode receives absolute proxy URLs carrying no
// playback credential at all, and attaches the same Authorization header it
// sends the API. This node therefore has to answer two questions the token
// routes answered from the URL alone:
//
//   - what to serve: the API wrote the session's recipe to the shared grant
//     store when it planned the route, keyed by playback session id;
//   - who is asking: the bearer token is the user's own access token, so it is
//     validated against the live login session in Postgres on every request,
//     which keeps revocation immediate here as well as on the API.
//
// Both answers are required. A grant alone would let any authenticated user
// stream any session; a valid login alone says nothing about which session's
// bytes the caller is entitled to.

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

// grantLogin is the login session that authorized a /stream/v3 request. The
// serve paths the grant routes share with the token routes read it from the
// request context to bind their response to it; see watchOpenStream.
type grantLogin struct {
	userID    int
	sessionID string
}

type grantLoginKey struct{}

// withGrantLogin returns r carrying the login session of the access token
// that authorizeGrant accepted.
func withGrantLogin(r *http.Request, claims *auth.Claims) *http.Request {
	login := grantLogin{userID: claims.UserID, sessionID: claims.SessionID}
	return r.WithContext(context.WithValue(r.Context(), grantLoginKey{}, login))
}

// grantErrorResponse mirrors the API's error body so a client sees one error
// shape whichever origin served it.
type grantErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func writeGrantError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(grantErrorResponse{Error: code, Message: message})
}

// authorizeGrant resolves a /stream/v3 request to the recipe it may serve.
//
// It deliberately accepts only a bearer access token in the Authorization
// header: no ?token= fallback (a query credential is exactly what this mode
// removes) and no sa_ API keys (a machine key is not a viewer, and scope
// enforcement lives on the API). The JWT is verified against the watcher's
// CURRENT secret, so a rotated secret invalidates in-flight streams here the
// same way it does on the token routes.
//
// It also returns the access token's claims, which name the login session a
// serve path binds its response to.
func (s *Server) authorizeGrant(w http.ResponseWriter, r *http.Request) (*playback.RecipeCard, *auth.Claims, bool) {
	if s.grants == nil || s.loginSessions == nil {
		writeGrantError(w, http.StatusServiceUnavailable, "service_unavailable", "This node cannot serve header-authenticated media")
		return nil, nil, false
	}
	sessionID := chi.URLParam(r, "session_id")
	if sessionID == "" {
		writeGrantError(w, http.StatusBadRequest, "bad_request", "Session ID is required")
		return nil, nil, false
	}

	cfg := s.watcher.Config()
	secret := ""
	if cfg != nil {
		secret = cfg.Auth.JWTSecret
	}
	token := grantBearerToken(r)
	if token == "" || secret == "" {
		writeGrantError(w, http.StatusUnauthorized, "unauthorized", "Missing or malformed authorization header")
		return nil, nil, false
	}
	claims, err := auth.NewJWTService(secret, 0, 0).ValidateToken(token)
	if err != nil || claims.TokenType != auth.TokenTypeAccess {
		writeGrantError(w, http.StatusUnauthorized, "unauthorized", "Invalid or expired token")
		return nil, nil, false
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
		authority, valid, authErr = s.loginSessions.ActiveSession(r.Context(), claims.SessionID, claims.UserID)
	}()
	go func() {
		defer wg.Done()
		card, ok = s.grants.Get(r.Context(), sessionID)
	}()
	if s.streamDeny != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sessionIDDenied = s.streamDeny.Denied(r.Context(), sessionID)
		}()
	}
	wg.Wait()

	if authErr != nil {
		// The session could not be checked, which says nothing about the
		// credential: a retryable 503, never a 401 that signs the client out.
		if r.Context().Err() == nil {
			slog.WarnContext(r.Context(), "login session check failed", "component", "proxy", "error", logredact.SanitizeText(authErr.Error()), "playback_session_id", sessionID)
		}
		w.Header().Set("Retry-After", strconv.Itoa(auth.SessionCheckRetryAfterSeconds))
		writeGrantError(w, http.StatusServiceUnavailable, "service_unavailable", "Sign-in could not be checked right now; try again shortly")
		return nil, nil, false
	}
	if !valid {
		writeGrantError(w, http.StatusUnauthorized, "unauthorized", "Session is no longer valid")
		return nil, nil, false
	}
	if !ok || card == nil {
		writeGrantError(w, http.StatusNotFound, "playback_session_not_found", "Playback session not found")
		return nil, nil, false
	}
	if card.UserID != claims.UserID {
		writeGrantError(w, http.StatusForbidden, "forbidden", "Session belongs to another user")
		return nil, nil, false
	}
	// A remote-playback handoff plays only its bound profile's sessions.
	if authority.IsRemotePlayback() && card.ProfileID != authority.BoundProfileID {
		writeGrantError(w, http.StatusForbidden, "forbidden", "Session belongs to another profile")
		return nil, nil, false
	}
	// The grant outlives the session it describes, so the deny marker is what
	// stops a stopped, expired, or terminated session from serving here. Keep
	// the JSON error shape the rest of this route family answers with.
	if sessionIDDenied || s.grantIdentityDenied(r.Context(), card, sessionID) {
		writeGrantError(w, http.StatusGone, "playback_session_ended", "Playback session ended")
		return nil, nil, false
	}
	nodeID, nodeIDKnown := s.currentNodeRowID()
	if status := proxyEgressStatusV3(
		card.RoutingWorkload, card.RoutingExecution, card.RoutingEgress,
		card.RoutingEgressNodeID, nodeID, nodeIDKnown,
	); status != 0 {
		if status == http.StatusConflict {
			writeGrantError(w, status, "playback_route_unbound", "Request a new playback plan before serving media")
		} else {
			writeGrantError(w, status, "routing_policy_unsatisfied", "The media request does not match the route bound by the playback plan")
		}
		return nil, nil, false
	}
	return card, claims, true
}

// grantIdentityDenied reports whether a deny marker names the grant's own
// playback session or transport, where either differs from the session id
// the request asked for, which authorizeGrant has already looked up.
func (s *Server) grantIdentityDenied(ctx context.Context, card *playback.RecipeCard, sessionID string) bool {
	if s.streamDeny == nil {
		return false
	}
	grantClaims := card.ToClaims()
	if grantClaims.SessionID != "" && grantClaims.SessionID != sessionID && s.streamDeny.Denied(ctx, grantClaims.SessionID) {
		return true
	}
	transport := transcodeTransportIDFromClaims(&grantClaims)
	return transport != "" && transport != sessionID && transport != grantClaims.SessionID && s.streamDeny.Denied(ctx, transport)
}

// grantBearerToken extracts the access token from the Authorization header
// only. An sa_ API key is rejected outright rather than passed on to JWT
// validation, so the refusal is a deliberate policy rather than a parse error.
func grantBearerToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return ""
	}
	token := strings.TrimSpace(parts[1])
	if strings.HasPrefix(token, "sa_") {
		return ""
	}
	return token
}

// handleGrantIdentity serves a direct-play or progressive-remux session. It
// runs the same serve paths as the token routes, from claims projected out of
// the grant, so seek handling, range/ETag behavior and session tracking are the
// ones the legacy routes already have.
func (s *Server) handleGrantIdentity(w http.ResponseWriter, r *http.Request) {
	card, login, ok := s.authorizeGrant(w, r)
	if !ok {
		return
	}
	r = withGrantLogin(r, login)
	claims := card.ToClaims()
	if !requireGrantPlaybackEndpointV3(w, &claims, proxyPlaybackEndpointIdentityV3) {
		return
	}
	switch {
	case card.PlayMethod == playback.PlayRemux:
		if refuseRemuxRange(w, r) {
			return
		}
		if remuxRunsOnTranscodeNodeV3(&claims) {
			info := sessionInfo(s.tracker, &claims, "remux")
			release := s.tracker.Hold(r.Context(), info)
			defer release(context.WithoutCancel(r.Context()))
			s.relayGrantToTranscodeNode(w, r, &claims, "/remux/"+transcodeTransportIDFromClaims(&claims), httpstream.WholeStream)
		} else {
			s.serveRemuxClaims(w, r, &claims)
		}
	case card.IsTranscodeRecipe():
		writeGrantError(w, http.StatusBadRequest, "bad_request", "Transcode streams use manifest/segment endpoints")
	default:
		s.serveDirectPlayClaims(w, r, &claims)
	}
}

func (s *Server) handleGrantTranscodeManifest(w http.ResponseWriter, r *http.Request) {
	card, login, ok := s.authorizeGrant(w, r)
	if !ok {
		return
	}
	r = withGrantLogin(r, login)
	if refuseSupersededGrantTransport(w, r, card) {
		return
	}
	claims := card.ToClaims()
	if !requireGrantPlaybackEndpointV3(w, &claims, proxyPlaybackEndpointTranscodeV3) {
		return
	}
	s.touchTranscodeSession(r, &claims)
	s.relayGrantToTranscodeNode(w, r, &claims, "/transcode/"+transcodeTransportIDFromClaims(&claims)+"/master.m3u8", httpstream.NotMedia)
}

func (s *Server) handleGrantTranscodeSegment(w http.ResponseWriter, r *http.Request) {
	card, login, ok := s.authorizeGrant(w, r)
	if !ok {
		return
	}
	r = withGrantLogin(r, login)
	if refuseSupersededGrantTransport(w, r, card) {
		return
	}
	claims := card.ToClaims()
	if !requireGrantPlaybackEndpointV3(w, &claims, proxyPlaybackEndpointTranscodeV3) {
		return
	}
	s.touchTranscodeSession(r, &claims)
	s.relayGrantToTranscodeNode(w, r, &claims, "/transcode/"+transcodeTransportIDFromClaims(&claims)+"/segment/"+chi.URLParam(r, "name"), deliveredSegment(chi.URLParam(r, "name")))
}

// refuseSupersededGrantTransport answers a request from a playlist whose
// transport a replan has replaced. The grant names the current transport; the
// request must not be relayed to it, where an old segment number would
// seek-restart the stream the client is switching to. A grant that names no
// transport (a replan away from HLS) supersedes every marked HLS URL.
func refuseSupersededGrantTransport(w http.ResponseWriter, r *http.Request, card *playback.RecipeCard) bool {
	query := r.URL.Query()
	superseded := playback.TransportSuperseded(card.SessionID, card.TranscodeTransportID, query) ||
		(card.TranscodeTransportID == "" && query.Get(playback.TransportQueryParam) != "")
	if !superseded {
		return false
	}
	w.Header().Set(playback.ErrorHeader, playback.TransportSupersededCode)
	writeGrantError(w, http.StatusNotFound, playback.TransportSupersededCode, playback.TransportSupersededMessage)
	return true
}

func requireGrantPlaybackEndpointV3(w http.ResponseWriter, claims *streamtoken.Claims, endpoint proxyPlaybackEndpointV3) bool {
	if proxyPlaybackEndpointStatusV3(claims, endpoint) == 0 {
		return true
	}
	writeGrantError(
		w, http.StatusServiceUnavailable, "routing_policy_unsatisfied",
		"The media request does not match the route bound by the playback plan",
	)
	return false
}

// relayGrantToTranscodeNode forwards to the transcode node exactly as the token
// routes do, minting the node-facing stream token here from the grant.
//
// That token never reaches the client: it is the node's own reconstruction
// descriptor (it re-verifies it independently and can re-spawn ffmpeg from it
// after its own restart), so the credential the client was promised it would
// never see stays strictly on the proxy→node hop.
func (s *Server) relayGrantToTranscodeNode(w http.ResponseWriter, r *http.Request, claims *streamtoken.Claims, path string, segment int) {
	// The token transcode routes attach in their handlers; this is the only path
	// the two grant transcode handlers take, so attaching once here is the
	// equivalent hook. The proxy→node hop itself stays internal_relay.
	attachStream(r.Context(), claims)
	noteDelivery(r, claims, segment)
	cfg := s.watcher.Config()
	forwardToken := ""
	if cfg != nil && cfg.Auth.JWTSecret != "" {
		token, err := streamtoken.Sign(*claims, cfg.Auth.JWTSecret, playback.MaxTokenTTL)
		if err != nil {
			slog.WarnContext(r.Context(), "sign node relay stream token failed", "component", "proxy", "error", err, "playback_session_id", claims.SessionID)
		} else {
			forwardToken = token
		}
	}
	s.proxyToTranscodeNode(w, r, claims, path, forwardToken)
}
