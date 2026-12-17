package proxy

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// The /stream/v3 family is the proxy side of authorized_media_origins_v1. A
// client that negotiated the mode receives absolute proxy URLs carrying no
// playback credential at all, and attaches the same Authorization header it
// sends the API. This node therefore has to answer two questions the token
// routes answered from the URL alone:
//
//   - what to serve: the recipe the API planned for the playback session the
//     URL names;
//   - who is asking: the bearer token is the user's own access token, checked
//     against the live login session on every decision, which keeps
//     revocation immediate here as well as on the API.
//
// Both answers are required. A grant alone would let any authenticated user
// stream any session; a valid login alone says nothing about which session's
// bytes the caller is entitled to. The GrantAuthorizer gives both (see
// backend.go): on a proxy that reads the database, from the shared grant
// store and Postgres (storedGrantAuthorizer).

// grantLogin is what authorized a /stream/v3 request: the login session, and
// the proofs its grant carries. The serve paths the grant routes share with
// the token routes read it from the request context to bind their response
// to the login (see watchOpenStream) and to relay under the grant.
type grantLogin struct {
	userID    int
	sessionID string
	// relayProof and deliveryProof are AuthorizedGrant's.
	relayProof    string
	deliveryProof string
}

type grantLoginKey struct{}

// withGrantLogin returns r carrying the login session and proofs of the
// grant that authorizeGrant accepted.
func withGrantLogin(r *http.Request, grant *AuthorizedGrant) *http.Request {
	login := grantLogin{
		userID: grant.UserID, sessionID: grant.LoginSessionID,
		relayProof: grant.RelayProof, deliveryProof: grant.DeliveryProof,
	}
	return r.WithContext(context.WithValue(r.Context(), grantLoginKey{}, login))
}

// grantLoginFrom returns what authorized the /stream/v3 request ctx belongs
// to, and false on a token route.
func grantLoginFrom(ctx context.Context) (grantLogin, bool) {
	login, ok := ctx.Value(grantLoginKey{}).(grantLogin)
	return login, ok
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

// authorizeGrant resolves a /stream/v3 request to the grant it may serve.
//
// It deliberately accepts only a bearer access token in the Authorization
// header: no ?token= fallback (a query credential is exactly what this mode
// removes) and no sa_ API keys (a machine key is not a viewer, and scope
// enforcement lives on the API). The authorizer decides everything about the
// token and the session; this proxy then holds the recipe to the egress the
// playback plan bound, which only it can check against its own row.
//
// The grant names the login session a serve path binds its response to.
func (s *Server) authorizeGrant(w http.ResponseWriter, r *http.Request) (*AuthorizedGrant, bool) {
	authorizer := s.grantAuthority()
	if authorizer == nil {
		writeGrantError(w, http.StatusServiceUnavailable, "service_unavailable", "This node cannot serve header-authenticated media")
		return nil, false
	}
	sessionID := chi.URLParam(r, "session_id")
	if sessionID == "" {
		writeGrantError(w, http.StatusBadRequest, "bad_request", "Session ID is required")
		return nil, false
	}
	token := grantBearerToken(r)
	if token == "" {
		writeGrantError(w, http.StatusUnauthorized, "unauthorized", "Missing or malformed authorization header")
		return nil, false
	}
	grant, refusal := authorizer.AuthorizeGrant(r.Context(), sessionID, token)
	if refusal != nil || grant == nil {
		if refusal == nil {
			// An authorizer that answers neither has not decided.
			refusal = &GrantRefusal{Status: http.StatusServiceUnavailable, Code: "service_unavailable", Message: "This node cannot serve header-authenticated media"}
		}
		if refusal.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(refusal.RetryAfter))
		}
		writeGrantError(w, refusal.Status, refusal.Code, refusal.Message)
		return nil, false
	}
	card := &grant.Card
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
		return nil, false
	}
	return grant, true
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
	grant, ok := s.authorizeGrant(w, r)
	if !ok {
		return
	}
	r = withGrantLogin(r, grant)
	card := &grant.Card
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
	grant, ok := s.authorizeGrant(w, r)
	if !ok {
		return
	}
	r = withGrantLogin(r, grant)
	card := &grant.Card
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
	grant, ok := s.authorizeGrant(w, r)
	if !ok {
		return
	}
	r = withGrantLogin(r, grant)
	card := &grant.Card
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
	// A proxy without the shared secret mints none: its relay authority
	// names the token the node is handed (PreparedRelay.ForwardToken).
	forwardToken := ""
	if secret := s.sharedSecret(); secret != "" {
		token, err := streamtoken.Sign(*claims, secret, playback.MaxTokenTTL)
		if err != nil {
			slog.WarnContext(r.Context(), "sign node relay stream token failed", "component", "proxy", "error", err, "playback_session_id", claims.SessionID)
		} else {
			forwardToken = token
		}
	}
	s.proxyToTranscodeNode(w, r, claims, path, forwardToken)
}
