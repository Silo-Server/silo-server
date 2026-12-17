package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// What a proxy serves from is behind the interfaces in this file, so the
// serving code does not know where an answer comes from. A proxy that reads
// the database gets them from the adapters in dbbackend.go, which wrap the
// objects it was always given (the configuration watcher, the Redis session
// tracker, the shared secret, the grant store, the deny markers, the node key
// registry). A proxy that holds only its node key gets them from the core,
// over the signed self/proxy routes (internal/nodecontrol).
//
// Every setter here must be called during construction, before the server
// handles requests, and takes a real value: a nil pointer inside an interface
// is not nil, and is called.

// RuntimeConfig is the proxy's live configuration and its own row's id.
// *nodeconfig.Watcher (from the database) and *nodeconfig.Remote (from the
// core) implement it.
type RuntimeConfig interface {
	// Config is the current configuration. Callers read it per request, so a
	// reload applies without a restart.
	Config() *config.Config
	// NodeRowID is this proxy's stream_nodes id, false while it is unknown.
	NodeRowID() (int, bool)
	// ForceReload rereads the configuration now.
	ForceReload(ctx context.Context) error
}

// SessionTracker counts the sessions this proxy serves and records the
// playback it delivers. *nodesessions.Tracker implements it, writing to Redis
// or, built with nodesessions.NewReportingTracker, keeping the records for
// the proxy's reports to the core.
type SessionTracker interface {
	// Hold counts info's session until the returned release runs.
	Hold(ctx context.Context, info nodesessions.SessionInfo) func(context.Context)
	// HoldLingering is Hold for a session played through many short requests:
	// the release says whether the request delivered media, and the session
	// stays counted for a while after one that did.
	HoldLingering(ctx context.Context, info nodesessions.SessionInfo) func(ctx context.Context, delivered bool)
	// Touch counts info's session by recent activity, for HLS.
	Touch(ctx context.Context, info nodesessions.SessionInfo)
	// RecordDelivery notes media bytes sent for a playback session; segment
	// is the media segment, httpstream.WholeStream or httpstream.NotMedia.
	RecordDelivery(sessionID string, segment int)
	ActiveCount() int
	NodeURL() string
	NodeName() string
}

// ReceiptSigner signs the connection receipt a bandwidth probe answers with.
type ReceiptSigner interface {
	SignReceipt(claims streamtoken.Claims, ttl time.Duration) (string, error)
}

// GrantAuthorizer decides a /stream/v3 request: whether the viewer whose
// access token it carries may play the playback session it names, and from
// which recipe. The server has already required a session id and a bearer
// token in the Authorization header; everything else is the authorizer's:
// the token's validity, the live login session, the session's ownership and
// profile, and its deny markers. The server then checks the recipe's egress
// and endpoint against this proxy itself.
//
// Exactly one of the two results is set.
type GrantAuthorizer interface {
	AuthorizeGrant(ctx context.Context, playbackSessionID, accessToken string) (*AuthorizedGrant, *GrantRefusal)
}

// AuthorizedGrant is an allowed /stream/v3 request.
type AuthorizedGrant struct {
	// Card is the recipe to serve.
	Card playback.RecipeCard
	// UserID and LoginSessionID are the login the access token names. The
	// response is bound to them, so revoking that login ends it (see
	// watchOpenStream).
	LoginSessionID string
	UserID         int
	// Digest identifies this version of the grant, for an authorizer that
	// caches grants and reconciles them with the core. Empty from one that
	// does not.
	Digest string
	// RelayProof is the core's proof that this proxy was authorized to serve
	// the grant, which a RelayAuthority presents in place of a stream token
	// when the recipe runs on a transcode node. Empty from an authorizer
	// whose relays need none.
	RelayProof string
	// DeliveryProof is the core's proof that the playback session was
	// assigned to this proxy, for the session's delivery reports. Empty when
	// the reports need none.
	DeliveryProof string
}

// GrantRefusal is a refused /stream/v3 request, answered in the API's error
// shape with Status, Code as its error and Message.
type GrantRefusal struct {
	Status        int
	Code, Message string
	// RetryAfter is the Retry-After of a refusal worth retrying, in seconds;
	// 0 sends none.
	RetryAfter int
}

// PlaybackAdmission says whether a playback session's media may still be
// served, before a token route serves it.
type PlaybackAdmission interface {
	// Check reports whether playbackSessionID, or the transport transportID
	// when that differs, is denied: stopped, expired or terminated on the
	// core. Either id can be empty; transportID is the session id again for
	// a session without a transport of its own. An error means the answer
	// could not be had, and the request is answered 503 without media. An
	// implementation that would rather serve than refuse on a failed lookup
	// returns false and no error.
	Check(ctx context.Context, playbackSessionID, transportID string) (denied bool, err error)
}

// RelayTarget is one relay to a transcode node: what is relayed and the
// authority the client presented for it.
type RelayTarget struct {
	// TransportID is the transcode transport a stream relay reads; ArtifactID
	// the prepared download artifact an artifact relay reads. One is set.
	TransportID string
	ArtifactID  string
	// PlaybackSessionID is the playback session of a stream relay.
	PlaybackSessionID string
	// StreamToken is the token the node is handed to rebuild a lost session
	// from: the client's own on a token route, one this proxy minted on a
	// grant route, or "" when this proxy can mint none. On a token route it
	// is also the client's authority for the relay.
	StreamToken string
	// TokenNode is the node the token or grant names.
	TokenNode string
	// RelayProof is AuthorizedGrant.RelayProof on a grant route.
	RelayProof string
	// StoreBacked says the transport is rebuilt from the shared recipe store
	// and not from its token, so it can move to another node while its URLs
	// stay valid. Only such a transport is followed (RelayAuthority.Moved).
	StoreBacked bool
	// FailedNodes are the nodes this request already could not reach.
	FailedNodes []string
}

// PreparedRelay is where to send one relay and how to sign it.
type PreparedRelay struct {
	// NodeURL is the transcode node to relay to.
	NodeURL string
	// ForwardToken replaces RelayTarget.StreamToken as the token handed to
	// the node, when set.
	ForwardToken string
	// Keys signs every request of this relay to NodeURL, the segment
	// acknowledgement that follows it included. It belongs to this relay:
	// an authority that signs with a credential scoped to one node must not
	// share one mutable keyring between relays. Nil signs nothing.
	Keys nodeauth.Keyring
}

// RelayAuthority says which transcode node a relay goes to and gives the
// credential that signs it.
type RelayAuthority interface {
	// Prepare returns the relay for target. An error answers the client 502,
	// or the status of a *RelayError.
	Prepare(ctx context.Context, target RelayTarget) (PreparedRelay, error)
	// Moved returns the relay to the node a store-backed transport runs on
	// now that deadNode did not answer, asking for it to be moved off
	// deadNode and target.FailedNodes if need be. ok is false when it runs
	// nowhere else in time.
	Moved(ctx context.Context, target RelayTarget, deadNode string) (relay PreparedRelay, ok bool)
}

// RelayError is the error a RelayAuthority returns from Prepare to answer
// the client with a status of its own: 410 for a session that has ended, 503
// with RetryAfter while the authority cannot be asked. A 401 is never passed
// on, because a player reads it as its own sign-in failing.
type RelayError struct {
	Status int
	// RetryAfter is the Retry-After to send, in seconds; 0 sends none.
	RetryAfter int
	Err        error
}

func (e *RelayError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("relay refused with status %d: %v", e.Status, e.Err)
	}
	return fmt.Sprintf("relay refused with status %d", e.Status)
}

func (e *RelayError) Unwrap() error { return e.Err }

// SetTokenVerifier replaces the verifier of the stream tokens in this proxy's
// media URLs. Without it they are checked against the shared secret of the
// configuration.
func (s *Server) SetTokenVerifier(verifier streamtoken.Verifier) {
	s.tokens = verifier
	s.ed25519Keys = nil
}

// SetEd25519TokenVerifier installs the verifier of a proxy that works from
// its node key (streamtoken.NewProxyVerifier) in place of every other, and
// keys, the key set that verifier reads. While keys returns at least one key
// and the proxy knows its row, its capability report advertises
// stream_token_ed25519_v1, which is what makes the core mint its tokens in
// that format. Nothing else advertises the feature, so a proxy cannot say it
// verifies Ed25519 tokens without the verifier that does. A nil verifier or
// keys installs nothing.
func (s *Server) SetEd25519TokenVerifier(verifier *streamtoken.ProxyVerifier, keys func() streamtoken.KeySet) {
	if verifier == nil || keys == nil {
		return
	}
	s.tokens = verifier
	s.ed25519Keys = keys
}

// VerifiesEd25519Tokens reports whether this proxy could accept an Ed25519
// stream token now: the verifier is installed, the core has published at
// least one key, and the proxy knows the row a token must name.
func (s *Server) VerifiesEd25519Tokens() bool {
	if s == nil || s.ed25519Keys == nil {
		return false
	}
	if id, known := s.currentNodeRowID(); !known || id <= 0 {
		return false
	}
	return len(s.ed25519Keys()) > 0
}

// SetReceiptSigner replaces the signer of bandwidth probe receipts. Without
// it they are signed with the shared secret of the configuration.
func (s *Server) SetReceiptSigner(signer ReceiptSigner) {
	s.receipts = signer
}

// SetGrantAuthorizer installs the authority of the /stream/v3 routes. It
// replaces the one SetMediaGrantAuthority builds from the grant store and the
// login sessions.
func (s *Server) SetGrantAuthorizer(authorizer GrantAuthorizer) {
	s.grantAuthorizer = authorizer
}

// SetPlaybackAdmission installs the check a token route makes before it
// serves a playback session. It replaces the deny markers of SetStreamDeny.
func (s *Server) SetPlaybackAdmission(admission PlaybackAdmission) {
	s.admission = admission
}

// SetRelayAuthority installs the authority of this proxy's relays to
// transcode nodes. It replaces the keyring of SetNodeKeys and the follower of
// SetTranscodeMoveFollower.
func (s *Server) SetRelayAuthority(authority RelayAuthority) {
	s.relays = authority
}

// SetDownloadBandwidthManager installs the manager that paces download
// bytes, already given whatever budget it shares with the other servers. The
// server still applies the configuration's caps to it as they change.
func (s *Server) SetDownloadBandwidthManager(manager *downloads.BandwidthManager) {
	var serverBPS, userBPS int64
	if cfg := s.watcher.Config(); cfg != nil {
		serverBPS, userBPS = cfg.Download.ServerBandwidthBPS, cfg.Download.UserBandwidthBPS
	}
	s.downloadBandwidthMu.Lock()
	defer s.downloadBandwidthMu.Unlock()
	s.downloadBandwidth = manager
	s.downloadServerBPS, s.downloadUserBPS = serverBPS, userBPS
	if manager != nil {
		manager.Reload(serverBPS, userBPS)
	}
}

// SetArtifactMissCallback installs what runs when the transcode node a
// download token names no longer has the artifact, or has another one: report
// receives the client's download token as it was presented, which is the
// authority for requeueing the artifact. It replaces the reporter of
// SetRemoteArtifactMissReporter.
func (s *Server) SetArtifactMissCallback(report func(ctx context.Context, downloadToken string) error) {
	if report == nil {
		s.artifactMiss = nil
		return
	}
	s.artifactMiss = func(ctx context.Context, downloadToken string, _ *streamtoken.Claims) error {
		return report(ctx, downloadToken)
	}
}

// tokenVerifier is the verifier of this proxy's stream tokens.
func (s *Server) tokenVerifier() streamtoken.Verifier {
	if s.tokens != nil {
		return s.tokens
	}
	return s.sharedSecretTokens
}

// receiptSigner is the signer of this proxy's probe receipts.
func (s *Server) receiptSigner() ReceiptSigner {
	if s.receipts != nil {
		return s.receipts
	}
	return hmacReceiptSigner{s.sharedSecretTokens}
}

// sharedSecret is auth.jwt_secret, or "" on a proxy that has none.
func (s *Server) sharedSecret() string {
	if s.watcher == nil {
		return ""
	}
	if cfg := s.watcher.Config(); cfg != nil {
		return cfg.Auth.JWTSecret
	}
	return ""
}

// admissionRetryAfterSeconds is the Retry-After of an admission that could
// not be checked.
const admissionRetryAfterSeconds = 1

// writeAdmissionUnavailable answers a token route whose session could not be
// checked: a retryable 503 with no media bytes, never a 410, which a client
// takes as the session being over.
func writeAdmissionUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(admissionRetryAfterSeconds))
	http.Error(w, "playback session could not be checked", http.StatusServiceUnavailable)
}

// writeRelayPrepareError answers a relay its authority would not prepare:
// the status of a *RelayError, or 502 with unavailable as the message.
func writeRelayPrepareError(w http.ResponseWriter, r *http.Request, err error, unavailable string) {
	status, retryAfter := http.StatusBadGateway, 0
	if refusal, ok := errors.AsType[*RelayError](err); ok && refusal.Status >= http.StatusBadRequest && refusal.Status != http.StatusUnauthorized {
		status, retryAfter = refusal.Status, refusal.RetryAfter
	}
	if r.Context().Err() == nil {
		slog.WarnContext(r.Context(), "relay to a transcode node not prepared", "component", "proxy",
			"status", status, "error", logredact.SanitizeText(err.Error()))
	}
	if status == http.StatusGone {
		writeStreamDenied(w)
		return
	}
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	http.Error(w, unavailable, status)
}
