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

	PathProxyDownloadTransfers = "/api/internal/nodes/self/proxy/download-transfers"
)

// Bounds of the proxy routes' requests. A proxy that has more sends several
// requests; the core refuses anything larger.
const (
	// MaxProxySyncEntries bounds each list of one sync request.
	MaxProxySyncEntries = 2000
	// MaxRelayFailedNodes bounds the nodes one relay permit request says it
	// could not reach.
	MaxRelayFailedNodes = 8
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
	// reuses the decision for two seconds, never past it.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// RelayProof is the core's proof that it authorized this proxy to serve
	// the grant. The proxy presents it for a relay permit in place of a
	// stream token. It authorizes nothing a client can use.
	RelayProof string `json:"relay_proof,omitempty"`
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

// ProxySyncRequest lists the authority the calling proxy is serving under:
// the playback sessions and transports of its open responses, cached grants
// and recent tokens, and the logins of its grant responses. Each list holds
// at most MaxProxySyncEntries. The request changes nothing on the core.
//
// A cached grant is not listed for itself: it lives at most two seconds
// (corebackend.GrantCacheFor), so a replanned session's next request asks
// for the current grant soon enough, and a revoked one is named by its ids
// or its login.
type ProxySyncRequest struct {
	Sessions   []string     `json:"sessions,omitempty"`
	Transports []string     `json:"transports,omitempty"`
	Logins     []ProxyLogin `json:"logins,omitempty"`
}

// ProxySyncResponse names what in a ProxySyncRequest no longer stands: the
// session and transport ids that are denied, and the logins that are
// revoked or gone. Anything it does not name still stands.
type ProxySyncResponse struct {
	Denied        []string     `json:"denied,omitempty"`
	RevokedLogins []ProxyLogin `json:"revoked_logins,omitempty"`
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

// DownloadBudgetRequest reserves Bytes of downloads for UserID from the
// budgets all servers share.
type DownloadBudgetRequest struct {
	UserID int `json:"user_id"`
	Bytes  int `json:"bytes"`
}

// DownloadBudgetResponse is what a DownloadBudgetRequest was given: Bytes, at
// most what it asked for and at most one lease, to send after
// RetryAfterMillis. The bytes are reserved when the core answers.
type DownloadBudgetResponse struct {
	Bytes            int `json:"bytes"`
	RetryAfterMillis int `json:"retry_after_ms,omitempty"`
}

// DownloadTransferRequest takes, renews or gives back the slot of the
// account's download limits a download must hold while the proxy sends it.
// Exactly one of DownloadToken and TransferID is set.
type DownloadTransferRequest struct {
	// DownloadToken is the client's token as presented. It takes the slot, or
	// renews the one that client already holds for the file.
	DownloadToken string `json:"download_token,omitempty"`
	// TransferID renews a slot this proxy took. The token may have expired.
	TransferID string `json:"transfer_id,omitempty"`
	// Release gives TransferID's slot back instead.
	Release *DownloadTransferRelease `json:"release,omitempty"`
}

// DownloadTransferRelease ends a transfer. Version and Charged are those of
// the last answer about it: the slot stays if anyone renewed it since.
type DownloadTransferRelease struct {
	Version int64 `json:"version"`
	Charged bool  `json:"charged,omitempty"`
	// Sent says the client got some of the file.
	Sent bool `json:"sent,omitempty"`
}

// DownloadTransferResponse is a held slot. The proxy may send for HoldMillis
// from when it asked. An empty TransferID means that nothing limits the
// download.
type DownloadTransferResponse struct {
	TransferID string `json:"transfer_id,omitempty"`
	HoldMillis int    `json:"hold_ms,omitempty"`
	Version    int64  `json:"version,omitempty"`
	Charged    bool   `json:"charged,omitempty"`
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
	// ProxyRefusalConcurrentLimit and ProxyRefusalPeriodLimit (409): the
	// account's download limits have no room for the transfer.
	ProxyRefusalConcurrentLimit = "concurrent_limit"
	ProxyRefusalPeriodLimit     = "period_limit"
)

// ProxyRefusal is the JSON body of a refused proxy route request.
type ProxyRefusal struct {
	Reason string `json:"reason"`
}
