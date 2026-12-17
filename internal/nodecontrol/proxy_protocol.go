package nodecontrol

import "github.com/Silo-Server/silo-server/internal/playback"

// Paths of the routes only a proxy calls: everything a proxy that holds its
// node key and nothing else asks the core. They are POST, signed like every
// node route, and sit behind RequireNodeType for proxies, so a transcode
// node's key is answered 403.
const (
	PathProxyAuthorize       = "/api/internal/nodes/self/proxy/authorize"
	PathProxySync            = "/api/internal/nodes/self/proxy/sync"
	PathProxyRelayPermits    = "/api/internal/nodes/self/proxy/relay-permits"
	PathProxyArtifactMissing = "/api/internal/nodes/self/proxy/artifact-missing"
	PathProxyDownloadBudget  = "/api/internal/nodes/self/proxy/download-budget"
)

// Bounds of the proxy routes' requests. A proxy that has more sends several
// requests; the core refuses anything larger.
const (
	// MaxProxySyncEntries bounds each list of one sync request.
	MaxProxySyncEntries = 2000
	// MaxRelayFailedNodes bounds the nodes one relay permit request says it
	// could not reach.
	MaxRelayFailedNodes = 8
	// MaxDownloadBudgetItems bounds the reservations of one budget request.
	MaxDownloadBudgetItems = 256
)

// ProxyAuthorizeRequest asks whether the viewer who presented AccessToken in
// an Authorization header may play PlaybackSessionID on the calling proxy.
// AccessToken is the viewer's own access token, passed through unread.
type ProxyAuthorizeRequest struct {
	PlaybackSessionID string `json:"playback_session_id"`
	AccessToken       string `json:"access_token"`
}

// ProxyAuthorizeResponse is the core's decision on a ProxyAuthorizeRequest.
// It is the body of a 200 whether the viewer is allowed or refused: a
// viewer's bad credential is the viewer's, never an HTTP 401, which a node
// takes as its own key being rejected.
//
// The whole answer is confidential: the grant names the media file's path.
type ProxyAuthorizeResponse struct {
	// Allow says the viewer may play the session. Refusal is set exactly
	// when it is false, and every other field exactly when it is true.
	Allow   bool               `json:"allow"`
	Refusal *ProxyGrantRefusal `json:"refusal,omitempty"`
	// Grant is the recipe the proxy serves.
	Grant *playback.RecipeCard `json:"grant,omitempty"`
	// UserID and LoginSessionID are the login the access token names. The
	// proxy binds its response to them and lists them in its sync requests.
	UserID         int    `json:"user_id,omitempty"`
	LoginSessionID string `json:"login_session_id,omitempty"`
	// ExpiresAt is when the access token expires, in Unix seconds. The proxy
	// never uses the decision past it.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// CacheMillis is how long the proxy may reuse the decision for the same
	// access token and playback session. 0 is not at all: every request is
	// authorized again. Always sent.
	CacheMillis int `json:"cache_ms"`
	// Digest identifies this version of the grant. The proxy sends it back
	// in sync requests so the core can say when the grant was replaced.
	Digest string `json:"digest,omitempty"`
	// RelayProof is the core's proof that it authorized this proxy to serve
	// the grant. The proxy presents it for a relay permit in place of a
	// stream token. It authorizes nothing a client can use.
	RelayProof string `json:"relay_proof,omitempty"`
	// DeliveryProof is the core's proof that the playback session was
	// assigned to this proxy, which the proxy's delivery reports carry.
	DeliveryProof string `json:"delivery_proof,omitempty"`
}

// ProxyGrantRefusal is how the proxy answers a viewer the core refused: the
// HTTP status, and the error code and message of the API's error body.
type ProxyGrantRefusal struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
	// RetryAfter is the Retry-After the proxy sends, in seconds; absent
	// sends none.
	RetryAfter int `json:"retry_after,omitempty"`
}

// ProxyLogin names one login session of one account.
type ProxyLogin struct {
	UserID         int    `json:"user_id"`
	LoginSessionID string `json:"login_session_id"`
}

// ProxyGrantDigest names one version of a playback session's grant.
type ProxyGrantDigest struct {
	SessionID string `json:"session_id"`
	Digest    string `json:"digest"`
}

// ProxySyncRequest lists the authority the calling proxy is serving under:
// the playback sessions and transports of its open responses and recent
// tokens, the logins of its grant responses, and the grants it has cached.
// Each list holds at most MaxProxySyncEntries. The request changes nothing on
// the core.
type ProxySyncRequest struct {
	Sessions   []string           `json:"sessions,omitempty"`
	Transports []string           `json:"transports,omitempty"`
	Logins     []ProxyLogin       `json:"logins,omitempty"`
	Grants     []ProxyGrantDigest `json:"grants,omitempty"`
}

// ProxySyncResponse names what in a ProxySyncRequest no longer stands: the
// session and transport ids that are denied, the logins that are revoked or
// gone, and the grants whose digest is no longer the session's. Anything it
// does not name still stands.
type ProxySyncResponse struct {
	Denied        []string           `json:"denied,omitempty"`
	RevokedLogins []ProxyLogin       `json:"revoked_logins,omitempty"`
	StaleGrants   []ProxyGrantDigest `json:"stale_grants,omitempty"`
}

// RelayPermitRequest asks for a credential to relay one transport, or one
// download artifact, from the transcode node that holds it. Exactly one of
// TransportID and ArtifactID is set, and at least one of StreamToken and
// RelayProof: the core never trusts a bare id.
type RelayPermitRequest struct {
	TransportID string `json:"transport_id,omitempty"`
	ArtifactID  string `json:"artifact_id,omitempty"`
	// PlaybackSessionID is the playback session of a transport.
	PlaybackSessionID string `json:"playback_session_id,omitempty"`
	// StreamToken is the stream or download token the client presented, as
	// presented. RelayProof is ProxyAuthorizeResponse.RelayProof, for a
	// request the client made with its access token.
	StreamToken string `json:"stream_token,omitempty"`
	RelayProof  string `json:"relay_proof,omitempty"`
	// TokenNode is the node the token or grant names. It is a hint: the core
	// answers with the node its own records name.
	TokenNode string `json:"token_node,omitempty"`
	// FailedNodes are the nodes the proxy could not reach for this request,
	// at most MaxRelayFailedNodes. A transport that still runs on one of
	// them is moved off it before the core answers.
	FailedNodes []string `json:"failed_nodes,omitempty"`
}

// RelayPermitResponse is a credential for one relay target on one transcode
// node. Permit goes to the node with each request; WrappedKey is the key
// that signs those requests, encrypted to the calling proxy's node key.
type RelayPermitResponse struct {
	NodeID  int    `json:"node_id"`
	NodeURL string `json:"node_url"`
	// Permit and WrappedKey are opaque to this package; internal/nodeauth
	// mints, unwraps and verifies them.
	Permit     string `json:"permit"`
	WrappedKey string `json:"wrapped_key"`
	// ForwardToken is the token the proxy hands the node so it can rebuild
	// a lost session, when the proxy has none of the client's to forward. It
	// authorizes nothing a client can use.
	ForwardToken string `json:"forward_token,omitempty"`
	// ExpiresAt is when the permit expires, in Unix seconds, as the node
	// will judge it. ValidMillis is the same lifetime counted from the
	// core's answer, for a proxy whose clock differs.
	ExpiresAt   int64 `json:"expires_at"`
	ValidMillis int   `json:"valid_ms"`
}

// ArtifactMissingRequest reports that the transcode node a download token
// names no longer has the token's artifact, or has another one. DownloadToken
// is the client's token as presented; the core takes the artifact from it,
// never from the proxy.
type ArtifactMissingRequest struct {
	DownloadToken string `json:"download_token"`
}

// DownloadBudgetItem asks to send Bytes of downloads to UserID.
type DownloadBudgetItem struct {
	UserID int `json:"user_id"`
	Bytes  int `json:"bytes"`
}

// DownloadBudgetGrant is what one DownloadBudgetItem was given: Bytes, at
// most what it asked for, to send after RetryAfterMillis. Bytes 0 is a
// refusal to ask again after RetryAfterMillis.
type DownloadBudgetGrant struct {
	UserID           int `json:"user_id"`
	Bytes            int `json:"bytes"`
	RetryAfterMillis int `json:"retry_after_ms,omitempty"`
}

// DownloadBudgetRequest reserves download bytes from the budgets all servers
// share, for at most MaxDownloadBudgetItems accounts.
type DownloadBudgetRequest struct {
	Requests []DownloadBudgetItem `json:"requests"`
}

// DownloadBudgetResponse answers each item of a DownloadBudgetRequest, in
// order. A grant not spent within ValidMillis of the answer is lost.
type DownloadBudgetResponse struct {
	Grants      []DownloadBudgetGrant `json:"grants"`
	ValidMillis int                   `json:"valid_ms"`
}

// Reasons a proxy route refuses a request, in the body of a 403, 404, 409 or
// 410 (ProxyRefusal). They are about the request, never about the calling
// proxy's key.
const (
	// ProxyRefusalNotFound (404): the core holds nothing for the session,
	// transport or artifact named.
	ProxyRefusalNotFound = "not_found"
	// ProxyRefusalDenied (410): the playback session has ended.
	ProxyRefusalDenied = "denied"
	// ProxyRefusalInvalidToken (403): the token or proof does not verify, or
	// does not describe what the request names.
	ProxyRefusalInvalidToken = "invalid_token"
	// ProxyRefusalWrongProxy (403): the token, proof or session is bound to
	// another proxy.
	ProxyRefusalWrongProxy = "wrong_proxy"
	// ProxyRefusalNodeUnavailable (409): no transcode node that the core
	// can issue a relay permit for runs the transport or holds the artifact.
	ProxyRefusalNodeUnavailable = "node_unavailable"
)

// ProxyRefusal is the JSON body of a refused proxy route request.
type ProxyRefusal struct {
	Reason string `json:"reason"`
}
