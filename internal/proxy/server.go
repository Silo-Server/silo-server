package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/telemetry"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Silo-Server/silo-server/internal/bandwidthprobe"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/logthrottle"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodemetrics"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
)

// proxyRangeHeader is the HTTP Range header the media routes accept.
const proxyRangeHeader = "Range"

// Server is the HTTP handler for proxy mode.
type Server struct {
	probeLimiter *bandwidthprobe.Limiter
	// watcher is the proxy's live configuration, whichever source it has
	// (see RuntimeConfig), and tracker counts its sessions. A nil tracker
	// counts none.
	watcher RuntimeConfig
	tracker SessionTracker
	// nodeRowID resolves this proxy's stable stream_nodes identity. Production
	// uses the config watcher; tests replace it to model sibling proxies.
	nodeRowID  func() (int, bool)
	httpClient *http.Client
	// sharedSecretTokens verifies and signs with auth.jwt_secret. It is what
	// tokens and receipts fall back to; on a proxy without the secret it
	// refuses everything.
	sharedSecretTokens *streamtoken.HMAC
	// tokens verifies the stream tokens in media URLs and receipts signs
	// probe receipts; nil uses sharedSecretTokens. See backend.go.
	tokens   streamtoken.Verifier
	receipts ReceiptSigner
	// ed25519Keys is the key set of the Ed25519 verifier in tokens, nil when
	// tokens is not one; see SetEd25519TokenVerifier.
	ed25519Keys func() streamtoken.KeySet
	// relays, when set, is the authority of every relay to a transcode node,
	// in place of nodeKeys and moves.
	relays RelayAuthority
	// nodeKeys signs this proxy's relays to transcode nodes with each node's
	// own key. Nil refuses every relay rather than fall back to the shared
	// secret.
	nodeKeys nodeauth.Keyring
	// ownNodeKeys answers this proxy's own node key, which its admin routes
	// accept beside the shared secret (see adminAuth). Nil verifies with the
	// shared secret only.
	ownNodeKeys OwnNodeKeys
	// keyRejected reports that the core refuses this proxy's key; health
	// carries it. Nil reports nothing.
	keyRejected func() bool
	// controlStatus reports the proxy's control plane for health and
	// /status; see SetControlStatus. Nil reports nothing.
	controlStatus func() ControlStatus
	// artifactMiss reports a download artifact its origin node no longer
	// has, from the client's download token and its claims. Nil reports none.
	artifactMiss func(ctx context.Context, downloadToken string, claims *streamtoken.Claims) error
	// grantAuthorizer, when set, decides the credential-free /stream/v3
	// routes in place of grants and loginSessions.
	grantAuthorizer GrantAuthorizer
	// grants and loginSessions back the credential-free /stream/v3 routes: the
	// grant says what to serve, the login-session validator says whether the
	// caller may still have it. Both nil in a deployment that predates the
	// mode, which is why those routes answer 503 rather than assuming either.
	grants        proxyGrantLookup
	loginSessions loginSessionValidator
	// openStreams are the media responses this proxy is still writing. A deny
	// or a revoked login session ends them mid-write; nil ends none.
	openStreams *playback.OpenStreams
	// admission, when set, is the check a token route makes before it serves
	// a session, in place of streamDeny.
	admission PlaybackAdmission
	// streamDeny revokes a session's still-valid stream tokens once central
	// stopped, expired, or terminated it. Nil disables the check, which is the
	// pre-marker behavior for a proxy without Redis.
	streamDeny *playback.StreamDeny
	egress     *egressMeter
	clientIP   *clientip.Resolver
	telemetry  *streamtelemetry.Registry
	// moves follows a store-backed transcode that central moved off a node
	// this proxy could not reach. Nil leaves such relays failing.
	moves *transcodeMoveFollower
	// subCache stores complete embedded subtitle extracts under the transcode dir
	// so repeat selections skip the whole-file ffmpeg demux.
	subCache *playback.SubtitleCache
	// Download byte budgets are shared with API instances when Redis is
	// configured. Without it the manager keeps node-local limiters, which
	// follow hot-reloaded settings through Reload.
	downloadBandwidthMu sync.Mutex
	downloadBandwidth   *downloads.BandwidthManager
	downloadServerBPS   int64
	downloadUserBPS     int64

	// capabilityHash is the last computed capability snapshot's hash, published
	// by /health without probing. Nil until the first snapshot or capability
	// request completes.
	capabilityHash atomic.Pointer[string]

	// cachedCapability holds the last complete capability snapshot assembled for
	// the active ffmpeg config and node identity. /hw-capabilities serves it
	// directly instead of re-running ffmpeg smoke probes on every API fetch,
	// while the 15-minute background refresh and operator re-probe rebuild live.
	cachedCapability atomic.Pointer[cachedProxyCapabilitySnapshot]

	// metrics samples host and GPU resources in the background. Nil until
	// StartMetricsSampler runs, which leaves health exactly as it was before.
	metrics *nodemetrics.Sampler

	// capabilityBuildMu serializes capability assemblies with each other, so an
	// operator re-probe cannot run its ffmpeg probes beside the scheduled
	// snapshot's. The probe caches no longer coalesce the two — bumping the
	// invalidation generation is what makes the re-probe honest — so without
	// this they would genuinely run at once.
	capabilityBuildMu sync.Mutex
	// countProbesInFlight overrides the detached-probe count the re-probe route
	// refuses on. Tests set it; production leaves it nil.
	countProbesInFlight func() int

	// networkAccess reports the network access provider plugins running beside
	// this proxy, for the API's health pull. Nil until a plugin host is wired
	// (SetNetworkAccessStatus), which leaves the health field absent — the same
	// as a build that predates it.
	networkAccess NetworkAccessStatusSource
	// networkAccessHost drives the provider instances for the signed
	// network-access routes; nil answers 503 there. See network_access.go.
	networkAccessHost NetworkAccessProviderHost
	// ingressTokens validates the X-Silo-Ingress-Token a provider plugin
	// stamps on requests it proxies to this listener, so the access path is
	// known here too. Nil accepts no tokens (the header is still stripped).
	ingressTokens *netaccess.Registry
}

// SetIngressTokens wires the ingress-token registry the listener validates
// provider-stamped requests against. Call it during construction.
func (s *Server) SetIngressTokens(registry *netaccess.Registry) {
	s.ingressTokens = registry
}

// NetworkAccessStatusSource answers what a proxy reports about its network
// access providers. *netaccess.StatusCache satisfies it.
type NetworkAccessStatusSource interface {
	NodeNetworkAccess() netaccess.NodeNetworkAccess
}

// SetNetworkAccessStatus wires the provider status source /health reports
// from. Call it during construction; nil leaves the field absent.
func (s *Server) SetNetworkAccessStatus(source NetworkAccessStatusSource) {
	s.networkAccess = source
}

// NewServer creates a new proxy server over its configuration and session
// tracker: the config watcher and Redis tracker of a proxy that reads the
// database, or the core-fed ones of a proxy that holds only its key. What
// else it serves from is installed with the setters of backend.go and
// dbbackend.go. A nil tracker counts no sessions.
func NewServer(watcher RuntimeConfig, tracker SessionTracker) *Server {
	watcher, tracker = normalizeDatabaseBackends(watcher, tracker)
	server := &Server{
		watcher:    watcher,
		tracker:    tracker,
		httpClient: transcodeproxy.NodeClient(),
		egress:     newEgressMeter(),
		subCache: playback.NewSubtitleCache(func() string {
			return watcher.Config().Playback.TranscodeDir
		}),
		probeLimiter: bandwidthprobe.NewLimiter(),
	}
	server.sharedSecretTokens = streamtoken.NewHMAC(server.sharedSecret)
	if watcher != nil {
		server.nodeRowID = watcher.NodeRowID
	}
	return server
}

// SetClientIPResolver wires trusted-proxy client IP resolution. It must be
// called during construction, before the server begins handling requests.
func (s *Server) SetClientIPResolver(resolver *clientip.Resolver) {
	s.clientIP = resolver
}

// SetStreamTelemetry wires local stream observation. A nil registry is a
// complete no-op.
func (s *Server) SetStreamTelemetry(registry *streamtelemetry.Registry) {
	s.telemetry = registry
}

// SetOpenStreams installs the registry of media responses in flight, which
// whatever revokes a session cuts: the deny marker store for a playback
// session, and the caller's recheck of login sessions for a /stream/v3
// response. It must be called during construction, before the server begins
// handling requests. A nil registry ends no response early.
func (s *Server) SetOpenStreams(streams *playback.OpenStreams) {
	s.openStreams = streams
}

// watchOpenStream registers the response to r, which serves claims, and
// returns the channel that closes when it is revoked and the release to run
// when it ends. The ids are the two a deny marker can name; a grant route adds
// the login session that authorized the request.
func (s *Server) watchOpenStream(r *http.Request, claims *streamtoken.Claims) (<-chan struct{}, func()) {
	stream := playback.OpenStream{SessionID: claims.SessionID, TransportID: transcodeTransportIDFromClaims(claims)}
	if login, ok := grantLoginFrom(r.Context()); ok {
		stream.UserID, stream.LoginSessionID = login.userID, login.sessionID
	}
	return s.openStreams.Watch(stream)
}

// sessionDenied reports whether the session a request serves is revoked.
// Stream tokens are self-contained and live for MaxTokenTTL, so a session
// central stopped, expired, or terminated would otherwise keep serving from
// here until its tokens expire. Both identities are checked: the playback
// session is what central denies, and the transcode transport can carry a
// different id on a compat session. An error is a check that could not be
// made, which only an admission that prefers refusing to serving returns.
func (s *Server) sessionDenied(ctx context.Context, claims *streamtoken.Claims) (bool, error) {
	admission := s.playbackAdmission()
	if admission == nil || claims == nil {
		return false, nil
	}
	return admission.Check(ctx, claims.SessionID, transcodeTransportIDFromClaims(claims))
}

// writeStreamDenied answers a denied session: 410 with no media bytes. The
// session is over; a client that retries keeps hitting this wall until its
// tokens expire.
func writeStreamDenied(w http.ResponseWriter) {
	http.Error(w, "playback session ended", http.StatusGone)
}

// sealedHandler is what Handler hands out: the finished router behind an
// unexported field and a ServeHTTP method, nothing else, so no assertion or
// type switch recovers a registration surface from it, and the route
// inventory refuses the reflect calls that could (MethodByName, Method,
// NumMethod, NewAt, UnsafePointer, UnsafeAddr, Pointer) and any import of
// unsafe in this package: short of unsafe, nothing gets the router back (see
// docs/architecture/api-contract.md). Do not embed http.Handler here:
// embedding exports the field and promotes its methods.
type sealedHandler struct {
	h http.Handler
}

func (h sealedHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.h.ServeHTTP(w, r) }

// Handler returns the proxy listener as a sealed http.Handler. The route
// inventory generator requires exactly this shape: seal the unexported
// constructor and nothing else. A test that needs to walk the tree calls
// router directly.
func (s *Server) Handler() http.Handler {
	return sealedHandler{h: s.router()}
}

// router is the proxy listener's registration surface. The route inventory
// generator walks this method; every registration must be reachable from it.
func (s *Server) router() chi.Router {
	declareProxyMediaRoutes()
	r := chi.NewRouter()
	if s.clientIP != nil {
		r.Use(clientip.Middleware(s.clientIP))
	}
	if s.ingressTokens != nil {
		r.Use(netaccess.Middleware(s.ingressTokens))
	}
	// hls.js uses XHR for manifest/segment fetches which are subject to
	// CORS when the proxy runs on a different origin than the web app.
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "HEAD", "OPTIONS"},
		AllowedHeaders: []string{
			"Accept", "Authorization", "Content-Type", proxyRangeHeader,
			"X-Silo-Device-Name", "X-Silo-Device-Platform", "X-Silo-Client-Family", "X-Profile-Token",
			"X-Silo-Device-Id", "X-Silo-Client", "X-Silo-Client-Version", "X-Profile-Id", "X-Silo-Client-Build", "X-Silo-Client-Channel",
			"If-Match", "If-Modified-Since", "If-None-Match", "If-Range", "If-Unmodified-Since",
		},
		// direct_stream_resume_v1 has the client re-request a byte range with
		// If-Range against the entity tag it stored. Cross-origin JavaScript
		// can only read a response header that is explicitly exposed, so
		// without these the client can send the conditional request headers
		// above but never learn the values to put in them — the resume
		// contract silently degrades to a full restart on a proxy that is on a
		// different origin than the web app, which is the normal deployment.
		ExposedHeaders: []string{
			"Accept-Ranges", "Content-Encoding", "Content-Length", "Content-Range",
			"ETag", "Last-Modified", "Retry-After",
		},
		MaxAge: 86400,
	}))
	r.Get("/api/v1/health", s.handleHealth)
	// Unauthenticated, matching the main server's dedicated metrics listener: a
	// scrape target that needs a credential is a scrape target that goes
	// unmonitored, and the exposure is host resource counters, not media.
	r.Method(http.MethodGet, "/metrics", promhttp.Handler())
	r.Group(func(r chi.Router) {
		// Streaming and download bytes count toward the node's measured egress.
		// The compressor sits inside the meter, so an encoded subtitle counts
		// its wire bytes.
		r.Use(s.meterEgress)
		r.Use(httpstream.CompressWithExclusions(skipProxyMediaCompression, playback.KeepSubtitleLength, proxyCompressibleTypes...))
		r.Get("/stream/bandwidth-probe/{token}", observeProxy(s.telemetry, http.MethodGet, "/stream/bandwidth-probe/{token}", s.handleBandwidthProbe))
		r.Head("/stream/direct/{token}", observeProxy(s.telemetry, http.MethodHead, "/stream/direct/{token}", s.handleDirectPlay))
		r.Get("/stream/direct/{token}", observeProxy(s.telemetry, http.MethodGet, "/stream/direct/{token}", s.handleDirectPlay))
		r.Head("/stream/remux/{token}", observeProxy(s.telemetry, http.MethodHead, "/stream/remux/{token}", s.handleRemux))
		r.Get("/stream/remux/{token}", observeProxy(s.telemetry, http.MethodGet, "/stream/remux/{token}", s.handleRemux))
		r.Head("/stream/remux/audio-v2/{token}", observeProxy(s.telemetry, http.MethodHead, "/stream/remux/audio-v2/{token}", s.handleAudioV2Remux))
		r.Get("/stream/remux/audio-v2/{token}", observeProxy(s.telemetry, http.MethodGet, "/stream/remux/audio-v2/{token}", s.handleAudioV2Remux))
		r.Head("/stream/transcode/{token}/master.m3u8", observeProxy(s.telemetry, http.MethodHead, "/stream/transcode/{token}/master.m3u8", s.handleTranscodeManifest))
		r.Get("/stream/transcode/{token}/master.m3u8", observeProxy(s.telemetry, http.MethodGet, "/stream/transcode/{token}/master.m3u8", s.handleTranscodeManifest))
		r.Get("/stream/transcode/{token}/segment/{name}", observeProxy(s.telemetry, http.MethodGet, "/stream/transcode/{token}/segment/{name}", s.handleTranscodeSegment))
		// Credential-free grant routes (authorized_media_origins_v1). Same media
		// bytes as the token routes above, addressed by session id and
		// authorized by the caller's own Authorization header.
		r.Head("/stream/v3/{session_id}", observeProxy(s.telemetry, http.MethodHead, "/stream/v3/{session_id}", s.handleGrantIdentity))
		r.Get("/stream/v3/{session_id}", observeProxy(s.telemetry, http.MethodGet, "/stream/v3/{session_id}", s.handleGrantIdentity))
		r.Head("/stream/v3/{session_id}/master.m3u8", observeProxy(s.telemetry, http.MethodHead, "/stream/v3/{session_id}/master.m3u8", s.handleGrantTranscodeManifest))
		r.Get("/stream/v3/{session_id}/master.m3u8", observeProxy(s.telemetry, http.MethodGet, "/stream/v3/{session_id}/master.m3u8", s.handleGrantTranscodeManifest))
		r.Get("/stream/v3/{session_id}/segment/{name}", observeProxy(s.telemetry, http.MethodGet, "/stream/v3/{session_id}/segment/{name}", s.handleGrantTranscodeSegment))
		r.Get("/stream/subtitles/{token}/{track}/fonts", observeProxy(s.telemetry, http.MethodGet, "/stream/subtitles/{token}/{track}/fonts", s.handleSubtitleFonts))
		r.Get("/stream/subtitles/{token}/{track}", observeProxy(s.telemetry, http.MethodGet, "/stream/subtitles/{token}/{track}", s.handleSubtitle))
		r.Head("/stream/theme/{token}", observeProxy(s.telemetry, http.MethodHead, "/stream/theme/{token}", s.handleThemeAudio))
		r.Get("/stream/theme/{token}", observeProxy(s.telemetry, http.MethodGet, "/stream/theme/{token}", s.handleThemeAudio))
		r.Head("/downloads/file/{token}", observeProxy(s.telemetry, http.MethodHead, "/downloads/file/{token}", s.handleDownloadFile))
		r.Get("/downloads/file/{token}", observeProxy(s.telemetry, http.MethodGet, "/downloads/file/{token}", s.handleDownloadFile))
	})

	// Admin routes — callers must sign each request (nodeauth).
	r.Group(func(r chi.Router) {
		r.Use(s.requireBearer)
		r.Use(httpstream.CompressExcept(nil))
		r.Get("/hw-capabilities", s.handleHWCapabilities)
		r.Post("/admin/force-reload", s.handleForceReload)
		r.Post("/admin/reload-config", s.handleReloadConfig)
		r.Post("/admin/reprobe-capabilities", s.handleReprobeCapabilities)
		r.Get("/status", s.handleStatus)
		// Network access providers running beside this proxy; the API fans its
		// admin status/connect/disconnect out to these with signed requests.
		r.Get("/network-access/status", s.handleNetworkAccessStatus)
		r.Get("/network-access/{provider}/status", s.handleNetworkAccessProviderStatus)
		r.Post("/network-access/{provider}/connect", s.handleNetworkAccessConnect)
		r.Post("/network-access/{provider}/disconnect", s.handleNetworkAccessDisconnect)
	})
	return r
}

// proxyCompressibleTypes adds ASS, the one subtitle format the proxy sends
// that the compressor's defaults lack.
var proxyCompressibleTypes = append(httpstream.DefaultCompressibleTypes(), "text/x-ssa")

// skipProxyMediaCompression leaves every media route unwrapped, so its bytes
// keep io.ReaderFrom through the egress meter, except the text ones: a
// subtitle track other than PGS, its font bundle, and a WebVTT segment
// relayed from a transcode node. A relayed playlist encodes itself
// (playback.WriteHLSManifest).
func skipProxyMediaCompression(r *http.Request) bool {
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(p) < 4 || p[0] != "stream" {
		return true
	}
	last := strings.ToLower(p[len(p)-1])
	switch p[1] {
	case "subtitles":
		return strings.HasSuffix(last, ".sup")
	case "transcode", "v3":
		return len(p) != 5 || p[3] != "segment" || !strings.HasSuffix(last, ".vtt")
	default:
		return true
	}
}

// handleHWCapabilities advertises what this proxy's ffmpeg can actually do, in
// the same shape and at the same path as a transcode node.
//
// A proxy executes recipes too: /stream/remux runs ffmpeg to convert audio or
// strip a Dolby Vision RPU. Without this endpoint the API has no way to tell
// whether the proxy it just picked can run the transformations a plan froze, so
// a pool whose proxies carry a different ffmpeg build (a rolling upgrade, a
// custom image) would fail at stream time rather than at selection time.
//
// The report is deliberately hardware-free. A proxy relays bytes and runs
// identity/remux recipes; it never executes a hardware transcode, and nothing
// on the API side reads a proxy's acceleration fields. Probing them anyway cost
// every proxy a full GPU smoke-encode matrix every 15 minutes to produce an
// answer no planner consults.
func (s *Server) handleHWCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Context().Err() != nil {
		http.Error(w, "capability probe unavailable", http.StatusServiceUnavailable)
		return
	}
	if snap := s.cachedCapability.Load(); snap != nil && snap.key == s.currentCapabilityKey() {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(snap.info); err != nil {
			slog.WarnContext(r.Context(), "encode proxy capabilities", "component", "proxy", "error", err)
		}
		return
	}
	info, err := s.buildCapabilitySnapshot(r.Context())
	if errors.Is(err, errCapabilitySnapshotSuperseded) {
		// The configuration or identity changed mid-build; describe the new one.
		info, err = s.buildCapabilitySnapshot(r.Context())
	}
	if err != nil {
		// An incomplete probe would hash differently from the same ffmpeg probed
		// successfully, so serving it would announce a capability change that did
		// not happen.
		slog.WarnContext(r.Context(), "proxy capability probe incomplete", "component", "proxy", "error", err)
		http.Error(w, "capability probe unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(info); err != nil {
		slog.WarnContext(r.Context(), "encode proxy capabilities", "component", "proxy", "error", err)
	}
}

// buildCapabilitySnapshot assembles this proxy's capability report and its
// identity hash. It is the single assembly used by both the capability endpoint
// and the background snapshot, so the hash a health response advertises always
// describes the payload the endpoint would serve.
//
// An error means the probe did not finish — a caller that gave up, or an ffmpeg
// slower than the probe deadline — not that the proxy lost a capability. The
// caller must keep the previous hash rather than publish the partial report,
// exactly as a transcode node does.
func (s *Server) buildCapabilitySnapshot(ctx context.Context) (playback.HWAccelInfo, error) {
	s.capabilityBuildMu.Lock()
	defer s.capabilityBuildMu.Unlock()
	key := s.currentCapabilityKey()
	info, err := s.buildCapabilitySnapshotLocked(ctx)
	if err != nil {
		return playback.HWAccelInfo{}, err
	}
	// A built report is as authoritative as a scheduled snapshot, so health
	// starts advertising its hash immediately rather than at the next tick.
	if !s.storeCapabilitySnapshotLocked(key, info) {
		return playback.HWAccelInfo{}, errCapabilitySnapshotSuperseded
	}
	return info, nil
}

// errCapabilitySnapshotSuperseded reports a build whose configuration or
// identity changed before it could be stored.
var errCapabilitySnapshotSuperseded = errors.New("capability snapshot superseded by a configuration change")

// buildCapabilitySnapshotLocked is buildCapabilitySnapshot's body. Callers must
// hold capabilityBuildMu; the re-probe takes it itself so its cache
// invalidation and its rebuild are one step no other builder can interleave
// with.
func (s *Server) buildCapabilitySnapshotLocked(ctx context.Context) (playback.HWAccelInfo, error) {
	ffmpegPath := ""
	if cfg := s.watcher.Config(); cfg != nil {
		ffmpegPath = cfg.Playback.FFmpegPath
	}
	// Hardware acceleration is not probed here, and the report says so rather
	// than leaving the fields unset by accident. A proxy relays streams and runs
	// identity/remux recipes on ffmpeg; it never executes a hardware transcode,
	// and the only fields planning reads off this report are Transformations and
	// TransportFeatures. So there is no hardware inventory to report and nothing
	// a GPU smoke-encode matrix could tell the planner.
	//
	// The consequence worth stating: the hash now tracks only what this proxy
	// can *do*. A reboot, a renumbered render node, or a card appearing on the
	// host no longer moves it, so the API refetches a proxy's report exactly
	// when its ffmpeg's abilities changed. Nothing derived from the host may
	// enter this report, the advertised budget below included — see
	// playback.RegistryCapabilityEndpointTimeout.
	info := playback.HWAccelInfo{
		Resolved: playback.HWAccelNone,
		Source:   "local",
	}
	// One deadline over the registry probe, matching the transcode node: it has
	// its own internal per-command bounds, but only a shared budget keeps the
	// whole rebuild inside the window a caller was told to allow, and only a
	// deadline the builder owns bounds the background snapshot, whose context
	// lives as long as the process. It is the registry-only budget — the same
	// formula the transcode node uses, with no hardware in it — and the same one
	// advertised below, so a caller's allowance and this deadline cannot drift.
	ctx, cancel := context.WithTimeout(ctx, playback.RegistryCapabilityEndpointTimeout())
	defer cancel()
	// A registry probe that ran out of budget is refused rather than published:
	// it marks transformations unavailable, which is byte-identical to an ffmpeg
	// that genuinely cannot run them, so hashing it would announce a change that
	// did not happen and drop this proxy out of remux eligibility.
	registry, err := playback.ProbeTransformationRegistryWithToneMapV3Result(ctx, ffmpegPath, nil)
	if err != nil {
		return playback.HWAccelInfo{}, err
	}
	info.Transformations = registry.Advertised()
	info.TransportFeatures = []string{playback.TransportFeatureProgressiveRemuxRelayV1, playback.TransportFeatureThemeAudioEgressV1, playback.TransportFeatureRemuxRangeRefusalV1}
	// A probe token is bound to this node and a probe receipt names it, so a
	// proxy that has not learned its node ID would refuse the one and send none
	// of the other: it advertises neither, and the API measures through a
	// sibling instead.
	if id, known := s.currentNodeRowID(); known && id > 0 {
		info.TransportFeatures = append(info.TransportFeatures, playback.TransportFeatureBandwidthProbeV1, playback.TransportFeatureConnectionReceiptV1)
	}
	// The core mints an Ed25519 token only for a proxy that says it verifies
	// one, and an HS256 token for every other. So a proxy says so exactly
	// while its Ed25519 verifier is installed and could accept a token: one
	// that still verifies with the shared secret must not, and one that has
	// no shared secret must, or its tokens come in a format it refuses.
	if s.VerifiesEd25519Tokens() {
		info.TransportFeatures = append(info.TransportFeatures, playback.TransportFeatureStreamTokenEd25519V1)
	}
	// Advertised before the hash is taken, because it is part of what the hash
	// covers: a build that needs longer reaches the sweep rather than sitting
	// behind an unchanged identity.
	info.ProbeRequestTimeoutMillis = playback.RegistryCapabilityRequestTimeout().Milliseconds()
	info.CapabilityHash = playback.ComputeCapabilityHash(info)
	return info, nil
}

// capabilitySnapshotInterval is how often the proxy recomputes its capability
// snapshot. It exists to notice the ffmpeg underneath a long-running proxy
// changing — a swapped binary, a rolling image upgrade — without waiting for a
// restart. The transformation registry re-execs ffmpeg every time, which is the
// other reason a snapshot that did not finish must not be published.
const capabilitySnapshotInterval = 15 * time.Minute

// StartCapabilitySnapshots keeps the capability hash published by /health
// current, in the background, until ctx is canceled.
func (s *Server) StartCapabilitySnapshots(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	go func() {
		s.refreshCapabilitySnapshot(ctx)
		ticker := time.NewTicker(capabilitySnapshotInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.refreshCapabilitySnapshot(ctx)
			}
		}
	}()
}

// RefreshCapabilitySnapshot rebuilds the capability snapshot now, when what
// it would say no longer matches the one health advertises: after the keys
// a proxy verifies Ed25519 tokens with arrived or went away, the core must
// refetch the report before the next scheduled snapshot, because it mints
// tokens in the format the stored report names. It does nothing while the
// stored snapshot is current.
func (s *Server) RefreshCapabilitySnapshot(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	if snap := s.cachedCapability.Load(); snap != nil && snap.key == s.currentCapabilityKey() {
		return
	}
	s.refreshCapabilitySnapshot(ctx)
}

func (s *Server) refreshCapabilitySnapshot(ctx context.Context) {
	previous := s.storedCapabilityHash()
	info, err := s.buildCapabilitySnapshot(ctx)
	if err != nil {
		// Keep the previous hash: a failed probe is not evidence this proxy's
		// ffmpeg changed, and republishing a degraded one would make the API
		// refetch a report that lost nothing.
		slog.WarnContext(ctx, "proxy capability snapshot incomplete", "component", "proxy", "error", err)
		return
	}
	if previous != "" && previous != info.CapabilityHash {
		slog.InfoContext(ctx, "proxy capabilities changed", "component", "proxy",
			"previous_hash", previous, "hash", info.CapabilityHash, "resolved", info.Resolved)
	}
}

type proxyCapabilityKey struct {
	ffmpegPath   string
	nodeRowID    int
	nodeRowKnown bool
	// ed25519Tokens is whether the report advertises
	// stream_token_ed25519_v1, which a rotation of nothing but the keys can
	// change.
	ed25519Tokens bool
}

type cachedProxyCapabilitySnapshot struct {
	key  proxyCapabilityKey
	info playback.HWAccelInfo
}

func (s *Server) currentCapabilityKey() proxyCapabilityKey {
	key := proxyCapabilityKey{}
	if s.watcher != nil {
		if cfg := s.watcher.Config(); cfg != nil {
			key.ffmpegPath = cfg.Playback.FFmpegPath
		}
	}
	key.nodeRowID, key.nodeRowKnown = s.currentNodeRowID()
	key.ed25519Tokens = s.VerifiesEd25519Tokens()
	return key
}

// storeCapabilitySnapshotLocked caches info as the report for key, the
// configuration and identity read before the build, and publishes its hash.
// The caller holds capabilityBuildMu, so a scheduled refresh cannot overwrite a
// re-probe that finished after it. Nothing is published unless key is still
// current: a build that read configuration changing underneath it describes
// neither the old key nor the new one.
func (s *Server) storeCapabilitySnapshotLocked(key proxyCapabilityKey, info playback.HWAccelInfo) bool {
	if key != s.currentCapabilityKey() {
		// Health keeps the previous hash: the next build describes the new
		// key, and advertising this one would move the hash twice.
		s.cachedCapability.Store(nil)
		return false
	}
	s.storeCapabilityHash(info.CapabilityHash)
	s.cachedCapability.Store(&cachedProxyCapabilitySnapshot{key: key, info: info})
	return true
}

// storedCapabilityHash returns the last published capability hash, or empty
// when none has been computed yet.
func (s *Server) storedCapabilityHash() string {
	if hash := s.capabilityHash.Load(); hash != nil {
		return *hash
	}
	return ""
}

func (s *Server) storeCapabilityHash(hash string) {
	s.capabilityHash.Store(&hash)
}

type healthResponse struct {
	Status     string `json:"status"`
	ActiveJobs int    `json:"active_jobs"`
	EgressKbps int    `json:"egress_kbps"`
	// CapabilitiesHash identifies this proxy's last computed capability
	// snapshot. It is read from the stored snapshot only — health must stay a
	// cheap liveness answer, so it never triggers a probe — and is empty until
	// the first background snapshot completes.
	CapabilitiesHash string `json:"capabilities_hash,omitempty"`
	// System and GPU are this proxy's last resource sample, read from the
	// published snapshot for the same reason as the hash above. A proxy runs
	// ffmpeg too (remux, Dolby Vision RPU strip), so it reports GPU usage on the
	// same code path a transcode node does.
	//
	// This route takes no credential, so the sample is path-free: disk entries
	// carry their role and their fill, never where they are mounted. See
	// nodemetrics.Snapshot.RedactPaths.
	System      *nodemetrics.SystemStats         `json:"system,omitempty"`
	GPU         []nodemetrics.GPUStats           `json:"gpu,omitempty"`
	Attribution *nodemetrics.ResourceAttribution `json:"attribution,omitempty"`
	SampledAt   time.Time                        `json:"sampled_at,omitzero"`
	// Build identifies the binary this proxy runs; see transcodenode.HealthResponse.
	Build buildinfo.Info `json:"build"`
	// NetworkAccess is the last status of each network access provider plugin
	// running beside this proxy, keyed by provider slug. The API stores it on
	// the node row and hands overlay clients the matching origin. Absent when no
	// provider runs here; carries no auth URL or error text, since this route
	// takes no credential.
	NetworkAccess netaccess.NodeNetworkAccess `json:"network_access,omitempty"`
	// NodeKeyAuth says this proxy verifies admin requests signed with its own
	// node key: it can read its key and knows which row is its own
	// (adminAuth.verifiesOwnKey). The API issues a running proxy a key only
	// when it says so, and treats a proxy that holds a key and does not as
	// unhealthy.
	NodeKeyAuth bool `json:"node_key_auth,omitempty"`
	// KeyRejected says the core refused this proxy's key on the proxy's own
	// signed calls; see transcodenode.HealthResponse.
	KeyRejected bool `json:"key_rejected,omitempty"`
	// Control is the proxy's control plane, a value of SILO_PROXY_CONTROL:
	// "database", "shadow" while it also runs the key-based control plane
	// beside its database, or "core" when it works from its node key alone.
	// Absent from a proxy that predates the modes, which is a database
	// proxy. See SetControlStatus.
	//
	// There is deliberately no node_control_version here, although a "core"
	// proxy speaks the node control protocol: that field is how the macOS
	// installer and the health sweep tell a transcode node from anything
	// else that answers on a port (nodeinstall.waitNodeReady,
	// nodepool health), so a proxy that carried it would pass for one.
	Control string `json:"control,omitempty"`
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	activeJobs := 0
	if s.tracker != nil {
		activeJobs = s.tracker.ActiveCount()
	}
	snapshot := s.metrics.Snapshot().RedactPaths()
	var networkAccess netaccess.NodeNetworkAccess
	if s.networkAccess != nil {
		networkAccess = s.networkAccess.NodeNetworkAccess()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(healthResponse{
		Status:           "ok",
		ActiveJobs:       activeJobs,
		EgressKbps:       s.egress.RateKbps(),
		CapabilitiesHash: s.storedCapabilityHash(),
		System:           snapshot.System,
		GPU:              snapshot.GPU,
		Attribution:      snapshot.Attribution,
		SampledAt:        snapshot.SampledAt,
		Build:            buildinfo.Current(),
		NetworkAccess:    networkAccess,
		NodeKeyAuth:      s.adminAuth().verifiesOwnKey(),
		KeyRejected:      s.keyRejected != nil && s.keyRejected(),
		Control:          s.currentControlStatus().Control,
	})
}

// StartMetricsSampler begins background resource sampling until ctx is
// canceled, and publishes the readings on /health, /status and /metrics.
//
// A proxy's only working directory is the subtitle/remux scratch under the
// configured transcode dir, so that is the mount it samples; media roots belong
// to the API host, which is the process that knows what the library is.
func (s *Server) StartMetricsSampler(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	// Read per sample, not captured here: playback.transcode_dir is
	// hot-reloadable, and a proxy that snapshotted it at startup would go on
	// measuring a volume nothing writes to.
	scratchDir := func() string {
		if s.watcher == nil {
			return ""
		}
		cfg := s.watcher.Config()
		if cfg == nil {
			return ""
		}
		return cfg.Playback.TranscodeDir
	}
	s.metrics = nodemetrics.NewSampler(nodemetrics.Options{
		ScratchDir:       scratchDir,
		DeviceSessions:   playback.HWDeviceLoadSnapshot,
		DeviceIdentities: playback.SamplerDeviceIdentities,
	})
	s.metrics.Start(ctx)
}

// requireBearer admits only API servers to the admin endpoints: it checks the
// request's node signature (see nodeauth and adminAuth). The name predates
// signing and is kept because the route inventory classifies by it.
func (s *Server) requireBearer(next http.Handler) http.Handler {
	next = telemetry.TrustedHTTPHandler("worker", next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.adminAuth().VerifyAdmin(r) != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// verifyToken extracts and validates the stream token from the URL.
func (s *Server) verifyToken(w http.ResponseWriter, r *http.Request) *streamtoken.Claims {
	claims, err := s.tokenVerifier().Verify(chi.URLParam(r, "token"))
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil
	}
	return claims
}

func (s *Server) verifyPlaybackToken(w http.ResponseWriter, r *http.Request) *streamtoken.Claims {
	claims := s.verifyToken(w, r)
	if claims == nil {
		return nil
	}
	nodeID, nodeIDKnown := s.currentNodeRowID()
	if status := proxyEgressStatusV3(
		claims.RoutingWorkload, claims.RoutingExecution, claims.RoutingEgress,
		claims.RoutingEgressNodeID, nodeID, nodeIDKnown,
	); status != 0 {
		writeProxyRouteStatusV3(w, status)
		return nil
	}
	denied, err := s.sessionDenied(r.Context(), claims)
	if err != nil {
		if r.Context().Err() == nil {
			slog.WarnContext(r.Context(), "playback session could not be checked", "component", "proxy",
				"error", logredact.SanitizeText(err.Error()), "playback_session_id", claims.SessionID)
		}
		writeAdmissionUnavailable(w)
		return nil
	}
	if denied {
		writeStreamDenied(w)
		return nil
	}
	return claims
}

// proxyEgressStatusV3 enforces the media origin frozen into a routed playback
// artifact. An entirely empty tuple predates node routing and remains usable
// until its bounded token/grant lifetime expires; a partial tuple is an
// uncommitted route and must not fail open on any proxy media endpoint.
func proxyEgressStatusV3(
	workload, execution, egress string,
	egressNodeID, currentNodeID int,
	currentNodeIDKnown bool,
) int {
	workload = strings.TrimSpace(workload)
	execution = strings.TrimSpace(execution)
	egress = strings.TrimSpace(egress)
	if workload == "" && execution == "" && egress == "" && egressNodeID == 0 {
		return 0
	}
	if workload == "" || execution == "" || egress == "" || egressNodeID < 0 {
		return http.StatusConflict
	}
	if egress != string(noderouting.EgressProxy) {
		return http.StatusServiceUnavailable
	}
	if egressNodeID == 0 {
		return http.StatusConflict
	}
	if !currentNodeIDKnown || currentNodeID <= 0 || egressNodeID != currentNodeID {
		return http.StatusServiceUnavailable
	}
	return 0
}

// verifyProxyBoundToken verifies a download or bandwidth-probe token and the
// proxy it is bound to. A token bound to another proxy is refused with 403,
// and a bound token reaching a proxy that cannot name itself with 503, as
// routed playback refuses an egress it cannot confirm. A token with no binding
// comes from a server that predates it and is accepted until it expires.
func (s *Server) verifyProxyBoundToken(w http.ResponseWriter, r *http.Request) *streamtoken.Claims {
	claims := s.verifyToken(w, r)
	if claims == nil || claims.ProxyNodeID == 0 {
		return claims
	}
	nodeID, known := s.currentNodeRowID()
	if !known || nodeID <= 0 {
		warnBoundTokenRefused(r, http.StatusServiceUnavailable, claims.ProxyNodeID, 0)
		http.Error(w, "proxy identity unavailable", http.StatusServiceUnavailable)
		return nil
	}
	if claims.ProxyNodeID != nodeID {
		warnBoundTokenRefused(r, http.StatusForbidden, claims.ProxyNodeID, nodeID)
		http.Error(w, "token issued for another proxy", http.StatusForbidden)
		return nil
	}
	return claims
}

// boundTokenRefusalLog spaces the warnings about refused bound tokens. The API
// stops redirecting to a proxy that refuses its preflight, so a refusal that
// repeats means a misconfigured proxy is pushing its traffic onto the API.
var boundTokenRefusalLog = logthrottle.New[[3]int](time.Minute)

// warnBoundTokenRefused logs a download or probe token refused for naming
// another proxy (403) or reaching a proxy that cannot name itself (503).
func warnBoundTokenRefused(r *http.Request, status, boundNodeID, nodeID int) {
	if !boundTokenRefusalLog.Allow([3]int{status, boundNodeID, nodeID}) {
		return
	}
	if status == http.StatusServiceUnavailable {
		slog.WarnContext(r.Context(), "refused a token bound to a proxy: this proxy has not learned its node ID",
			"component", "proxy", "status", status, "token_node_id", boundNodeID)
		return
	}
	slog.WarnContext(r.Context(), "refused a token issued for another proxy",
		"component", "proxy", "status", status, "token_node_id", boundNodeID, "node_id", nodeID)
}

func (s *Server) currentNodeRowID() (int, bool) {
	if s == nil || s.nodeRowID == nil {
		return 0, false
	}
	return s.nodeRowID()
}

type proxyPlaybackEndpointV3 uint8

const (
	proxyPlaybackEndpointDirectV3 proxyPlaybackEndpointV3 = iota
	proxyPlaybackEndpointRemuxV3
	proxyPlaybackEndpointTranscodeV3
	proxyPlaybackEndpointIdentityV3
	proxyPlaybackEndpointAuxiliaryV3
)

// proxyPlaybackEndpointStatusV3 binds a valid proxy artifact to the serving
// recipe family. A signed direct-play token is not authority to start remux or
// transcode work merely because every endpoint shares the same signing key.
func proxyPlaybackEndpointStatusV3(claims *streamtoken.Claims, endpoint proxyPlaybackEndpointV3) int {
	if claims == nil {
		return http.StatusServiceUnavailable
	}
	direct := claims.RoutingWorkload == string(noderouting.WorkloadDirectPlay) &&
		claims.RoutingExecution == string(noderouting.ExecutionNone) &&
		claims.RoutingEgress == string(noderouting.EgressProxy) &&
		claims.PlayMethod == string(playback.PlayDirect)
	remuxExecution := claims.RoutingExecution == string(noderouting.ExecutionProxy) ||
		claims.RoutingExecution == string(noderouting.ExecutionTranscode)
	remux := claims.RoutingWorkload == string(noderouting.WorkloadRemux) &&
		remuxExecution &&
		claims.RoutingEgress == string(noderouting.EgressProxy) &&
		proxyRemuxPlayMethodV3(claims.PlayMethod)
	transcode := (claims.RoutingWorkload == string(noderouting.WorkloadRemux) ||
		claims.RoutingWorkload == string(noderouting.WorkloadVideoTranscode)) &&
		claims.RoutingExecution == string(noderouting.ExecutionTranscode) &&
		claims.RoutingEgress == string(noderouting.EgressProxy) &&
		proxyTranscodePlayMethodV3(claims.PlayMethod)

	// Tokens from the released pre-routing server have no tuple. They retain
	// only their original method authority during the bounded token lifetime.
	legacy := claims.RoutingWorkload == "" && claims.RoutingExecution == "" &&
		claims.RoutingEgress == "" && claims.RoutingEgressNodeID == 0
	if legacy {
		direct = claims.PlayMethod == string(playback.PlayDirect)
		remux = proxyRemuxPlayMethodV3(claims.PlayMethod)
		transcode = proxyTranscodePlayMethodV3(claims.PlayMethod)
	}

	allowed := false
	switch endpoint {
	case proxyPlaybackEndpointDirectV3:
		allowed = direct
	case proxyPlaybackEndpointRemuxV3:
		allowed = remux
	case proxyPlaybackEndpointTranscodeV3:
		allowed = transcode
	case proxyPlaybackEndpointIdentityV3:
		allowed = direct || remux
	case proxyPlaybackEndpointAuxiliaryV3:
		allowed = direct || remux || transcode
	}
	if !allowed {
		return http.StatusServiceUnavailable
	}
	return 0
}

func proxyRemuxPlayMethodV3(method string) bool {
	return method == string(playback.PlayRemux) || method == streamtoken.PlayMethodAudioDownmixRemux
}

func proxyTranscodePlayMethodV3(method string) bool {
	switch method {
	case "", string(playback.PlayTranscode), streamtoken.PlayMethodToneMapTranscode,
		streamtoken.PlayMethodAudioDownmixTranscode, streamtoken.PlayMethodCopyFMP4Transcode,
		streamtoken.PlayMethodSubtitleRenditionsTranscode, streamtoken.PlayMethodSubtitleRenditionsCopyFMP4:
		return true
	default:
		return false
	}
}

func requireProxyPlaybackEndpointV3(w http.ResponseWriter, claims *streamtoken.Claims, endpoint proxyPlaybackEndpointV3) bool {
	status := proxyPlaybackEndpointStatusV3(claims, endpoint)
	if status != 0 {
		writeProxyRouteStatusV3(w, status)
		return false
	}
	return true
}

func writeProxyRouteStatusV3(w http.ResponseWriter, status int) {
	switch status {
	case http.StatusConflict:
		http.Error(w, "playback route unbound", status)
	default:
		http.Error(w, "routing policy unsatisfied", status)
	}
}

func (s *Server) handleDirectPlay(w http.ResponseWriter, r *http.Request) {
	claims := s.verifyPlaybackToken(w, r)
	if claims == nil || !requireProxyPlaybackEndpointV3(w, claims, proxyPlaybackEndpointDirectV3) {
		return
	}
	s.serveDirectPlayClaims(w, r, claims)
}

// serveDirectPlayClaims serves a direct-play session from an already-authorized
// recipe. The token routes reach it with claims they verified; the grant routes
// reach it with the same claims projected from a grant they authorized against
// the caller's login session — the serving behavior must not differ.
func (s *Server) serveDirectPlayClaims(w http.ResponseWriter, r *http.Request, claims *streamtoken.Claims) {
	// Attach here rather than at the call sites so both the token routes and the
	// grant routes attribute their bytes to the viewer.
	attachStream(r.Context(), claims)
	noteDelivery(r, claims, httpstream.WholeStream)
	info := sessionInfo(r.Context(), s.tracker, claims, "direct_play")
	// Lets the web player, on another origin, read which protocol this
	// connection speaks, so it does not send parallel ranges over HTTP/2 or
	// HTTP/3, which put them on one connection.
	w.Header().Set("Timing-Allow-Origin", "*")
	// A striping player plays one file through many short range requests, so
	// the session stays counted between them: the last request to end lingers
	// when it delivered media. A HEAD, a refusal or an unsatisfiable range
	// delivered none, so it adds no linger and ends none that is running.
	release := s.tracker.HoldLingering(r.Context(), info)
	defer func() { release(context.WithoutCancel(r.Context()), deliveredMedia(r)) }()

	// Serve through the same path the integrated server uses rather than a bare
	// http.ServeFile: direct_stream_resume_v1 requires the strong ETag that
	// ServeDirectPlay sets before ServeContent (ServeFile sets none, so
	// If-Range never validates and a resumed range silently restarts at 200),
	// and it carries the rolling write deadline and stream metrics with it.
	//
	// One request can ask for the rest of the file, and the entry check above
	// never sees it again, so a revocation reaches the response itself.
	revoked, releaseRevoked := s.watchOpenStream(r, claims)
	defer releaseRevoked()
	_ = playback.ServeDirectPlayWithOptions(w, r, claims.MediaPath, playback.DirectPlayOptions{Abort: revoked})
}

func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	claims := s.verifyProxyBoundToken(w, r)
	if claims == nil {
		return
	}
	remoteArtifact := claims.DownloadArtifactID != "" && strings.TrimSpace(claims.TranscodeNode) != ""
	attestedRemote := claims.PlayMethod == streamtoken.PlayMethodToneMapDownload
	if (claims.PlayMethod != streamtoken.PlayMethodDownload && !attestedRemote) ||
		(strings.TrimSpace(claims.MediaPath) == "" && !remoteArtifact) ||
		(attestedRemote && (!remoteArtifact || claims.DownloadArtifactSize <= 0 || strings.TrimSpace(claims.DownloadExecutionFingerprint) == "")) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !remoteArtifact {
		attachTransfer(r.Context(), claims)
	}

	// HEAD is a capability/path preflight, not an active transfer. Counting it
	// would briefly consume job capacity and could make a health report retire
	// the API's reservation before the client starts its GET.
	if s.tracker != nil && r.Method != http.MethodHead {
		info := sessionInfo(r.Context(), s.tracker, claims, "download")
		release := s.tracker.Hold(r.Context(), info)
		defer release(context.WithoutCancel(r.Context()))
	}
	if remoteArtifact {
		s.relayDownloadArtifact(w, r, claims, chi.URLParam(r, "token"))
		return
	}

	f, err := fspath.Open(claims.MediaPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()
	stat, err := f.Stat()
	if err != nil {
		http.Error(w, "download unavailable", http.StatusInternalServerError)
		return
	}

	// The API names the download for the caller; an older API sends no name.
	filename := filepath.Base(strings.TrimSpace(claims.DownloadFilename))
	if filename == "" || filename == "." {
		filename = fspath.Display(filepath.Base(claims.MediaPath))
	}
	if disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filename}); disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	w.Header().Set("Content-Type", playback.MimeFromExtension(claims.MediaPath))
	reader := io.ReadSeeker(f)
	if bandwidth := s.downloadBandwidthManager(); bandwidth != nil {
		reader = bandwidth.ThrottledReader(r.Context(), f, claims.UserID)
	}
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), reader)
}

// relayDownloadArtifact serves a prepared download from the transcode node
// that holds it. downloadToken is the client's token, as presented: the
// authority a relay or an artifact-miss report is made under.
func (s *Server) relayDownloadArtifact(w http.ResponseWriter, r *http.Request, claims *streamtoken.Claims, downloadToken string) {
	if !downloadprepare.ValidArtifactID(claims.DownloadArtifactID) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	attachTransfer(r.Context(), claims)
	relay, err := s.relayAuthority().Prepare(r.Context(), RelayTarget{
		ArtifactID: claims.DownloadArtifactID, StreamToken: downloadToken, TokenNode: claims.TranscodeNode,
	})
	if err != nil {
		writeRelayPrepareError(w, r, err, "download unavailable")
		return
	}
	if relay.Keys == nil {
		http.Error(w, "download unavailable", http.StatusServiceUnavailable)
		return
	}
	// The zero preparer uses the artifact client with a bounded response-header
	// wait, as the API relay does. s.httpClient waits on headers without a
	// deadline for transcode rebuilds, which an artifact read never needs.
	client := downloadprepare.HTTPPreparer{}
	resp, err := client.Open(r.Context(), relay.NodeURL, relay.Keys, claims.DownloadArtifactID, r.Method, r.Header)
	if err != nil {
		slog.WarnContext(r.Context(), "download artifact relay failed", "component", "proxy", "artifact_id", claims.DownloadArtifactID, "node", relay.NodeURL, "error", err)
		http.Error(w, "download unavailable", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if transcodeproxy.NodeRefusedRelay(resp.StatusCode) {
		transcodeproxy.WarnNodeRefusedRelay(r.Context(), "proxy", relay.NodeURL, resp.StatusCode, relay.Keys)
		http.Error(w, "download unavailable", http.StatusBadGateway)
		return
	}
	if resp.StatusCode == http.StatusNotFound {
		if err := s.reportArtifactMiss(r, downloadToken, claims); err != nil {
			slog.WarnContext(r.Context(), "report missing remote download artifact", "component", "proxy", "artifact_id", claims.DownloadArtifactRowID, "error", err)
		}
		http.NotFound(w, r)
		return
	}
	if !downloadprepare.RelayStatusAllowed(resp.StatusCode) {
		http.Error(w, "download unavailable", http.StatusBadGateway)
		return
	}
	if claims.PlayMethod == streamtoken.PlayMethodToneMapDownload {
		attestation, attestationErr := downloadprepare.ResultFromHeaders(resp.Header)
		if attestationErr != nil || attestation.ExecutionFingerprint != claims.DownloadExecutionFingerprint || attestation.FileSize != claims.DownloadArtifactSize {
			_ = s.reportArtifactMiss(r, downloadToken, claims)
			http.Error(w, "download unavailable", http.StatusBadGateway)
			return
		}
	}
	downloadprepare.CopyResponseHeaders(w.Header(), resp.Header)
	if filename := filepath.Base(strings.TrimSpace(claims.DownloadFilename)); filename != "" && filename != "." {
		if disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filename}); disposition != "" {
			w.Header().Set("Content-Disposition", disposition)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	var reader io.Reader = resp.Body
	if bandwidth := s.downloadBandwidthManager(); bandwidth != nil {
		reader = bandwidth.ThrottledStreamReader(r.Context(), reader, claims.UserID)
	}
	if _, err := io.Copy(w, reader); err != nil && r.Context().Err() == nil {
		slog.WarnContext(r.Context(), "download artifact relay interrupted", "component", "proxy", "artifact_id", claims.DownloadArtifactID, "error", err)
	}
}

// reportArtifactMiss reports that the origin node of a download token no
// longer has the artifact the token names, or has another one. Only a token
// that names the artifact's row can be reported. The report outlives the
// request, with a deadline of its own.
func (s *Server) reportArtifactMiss(r *http.Request, downloadToken string, claims *streamtoken.Claims) error {
	if s.artifactMiss == nil || strings.TrimSpace(claims.DownloadArtifactRowID) == "" {
		return nil
	}
	reportCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	return s.artifactMiss(reportCtx, downloadToken, claims)
}

// downloadBandwidthManager applies hot-reloaded limits to the manager. A
// standalone manager has no other source for them; a shared one also reads
// the settings itself, so the reload only refreshes its cached rates sooner.
func (s *Server) downloadBandwidthManager() *downloads.BandwidthManager {
	s.downloadBandwidthMu.Lock()
	defer s.downloadBandwidthMu.Unlock()
	cfg := s.watcher.Config()
	if s.downloadBandwidth == nil {
		if cfg == nil {
			return nil
		}
		s.downloadBandwidth = downloads.NewBandwidthManager(cfg.Download.ServerBandwidthBPS, cfg.Download.UserBandwidthBPS)
		s.downloadServerBPS, s.downloadUserBPS = cfg.Download.ServerBandwidthBPS, cfg.Download.UserBandwidthBPS
		return s.downloadBandwidth
	}
	if cfg != nil && (cfg.Download.ServerBandwidthBPS != s.downloadServerBPS || cfg.Download.UserBandwidthBPS != s.downloadUserBPS) {
		s.downloadServerBPS, s.downloadUserBPS = cfg.Download.ServerBandwidthBPS, cfg.Download.UserBandwidthBPS
		s.downloadBandwidth.Reload(s.downloadServerBPS, s.downloadUserBPS)
	}
	return s.downloadBandwidth
}

func (s *Server) handleRemux(w http.ResponseWriter, r *http.Request) {
	claims := s.verifyPlaybackToken(w, r)
	if claims == nil || !requireProxyPlaybackEndpointV3(w, claims, proxyPlaybackEndpointRemuxV3) {
		return
	}
	// A boosted recipe must use the versioned route below. Keeping it off the
	// legacy route makes the URL itself part of rolling-upgrade negotiation: a
	// pre-v2 proxy has no matching endpoint and therefore cannot silently run
	// the old quiet downmix after a stale capability probe.
	if claims.PlayMethod == streamtoken.PlayMethodAudioDownmixRemux {
		http.NotFound(w, r)
		return
	}
	if remuxRunsOnTranscodeNodeV3(claims) {
		s.relayProgressiveRemux(w, r, claims, chi.URLParam(r, "token"))
		return
	}
	s.serveRemuxClaims(w, r, claims)
}

func (s *Server) handleAudioV2Remux(w http.ResponseWriter, r *http.Request) {
	claims := s.verifyPlaybackToken(w, r)
	if claims == nil || !requireProxyPlaybackEndpointV3(w, claims, proxyPlaybackEndpointRemuxV3) {
		return
	}
	// The endpoint attests the audio_to_aac v2 execution contract, not merely a
	// second spelling of the legacy route. Reject an ordinary or internally
	// inconsistent token before FFmpeg opens the source.
	if !validAudioV2RemuxClaims(claims) {
		http.NotFound(w, r)
		return
	}
	if remuxRunsOnTranscodeNodeV3(claims) {
		s.relayProgressiveRemux(w, r, claims, chi.URLParam(r, "token"))
		return
	}
	s.serveRemuxClaims(w, r, claims)
}

func remuxRunsOnTranscodeNodeV3(claims *streamtoken.Claims) bool {
	return claims != nil && claims.RoutingExecution == string(noderouting.ExecutionTranscode)
}

// refuseRemuxRange answers a mid-stream range on an opted-in progressive remux
// with 409 before any capacity is held or work is relayed; see
// playback.RefusesRemuxRange.
func refuseRemuxRange(w http.ResponseWriter, r *http.Request) bool {
	if !playback.RefusesRemuxRange(r) {
		return false
	}
	http.Error(w, playback.RemuxRangeRefusedMessage, http.StatusConflict)
	return true
}

func (s *Server) relayProgressiveRemux(w http.ResponseWriter, r *http.Request, claims *streamtoken.Claims, forwardToken string) {
	if refuseRemuxRange(w, r) {
		return
	}
	attachStream(r.Context(), claims)
	noteDelivery(r, claims, httpstream.WholeStream)
	info := sessionInfo(r.Context(), s.tracker, claims, "remux")
	release := s.tracker.Hold(r.Context(), info)
	defer release(context.WithoutCancel(r.Context()))
	s.proxyToTranscodeNode(w, r, claims, "/remux/"+transcodeTransportIDFromClaims(claims), forwardToken)
}

// validAudioV2RemuxClaims proves the complete shape consumed by the proxy's
// fixed AAC remux path. The versioned URL is not a general remux alias.
func validAudioV2RemuxClaims(claims *streamtoken.Claims) bool {
	return claims != nil &&
		claims.PlayMethod == streamtoken.PlayMethodAudioDownmixRemux &&
		claims.TranscodeAudio &&
		playback.IsAudioToAACStereoDownmixV3(claims.SourceAudioChannels, claims.TargetCodecAudio, claims.TargetAudioChannels) &&
		claims.TargetAudioChannels == 2
}

// serveRemuxClaims serves a progressive remux from an already-authorized
// recipe, shared by the token routes and the grant routes for the same reason
// serveDirectPlayClaims is.
func (s *Server) serveRemuxClaims(w http.ResponseWriter, r *http.Request, claims *streamtoken.Claims) {
	if refuseRemuxRange(w, r) {
		return
	}
	// See serveDirectPlayClaims: shared by the token and grant routes.
	attachStream(r.Context(), claims)
	noteDelivery(r, claims, httpstream.WholeStream)
	// A HEAD probe returns before the remux starts, so it is not an active
	// stream and must not count against this proxy's capacity.
	if r.Method != http.MethodHead {
		release := s.tracker.Hold(r.Context(), sessionInfo(r.Context(), s.tracker, claims, "remux"))
		defer release(context.WithoutCancel(r.Context()))
	}

	seekSeconds := 0.0
	if seekStr := r.URL.Query().Get("seek"); seekStr != "" {
		if v, err := strconv.ParseFloat(seekStr, 64); err == nil {
			seekSeconds = v
		}
	}
	// The remux is one response for the rest of the title, and this node
	// holds no session a stop could remove: only a revocation ends it.
	revoked, releaseRevoked := s.watchOpenStream(r, claims)
	defer releaseRevoked()
	// Honor the Dolby Vision mode frozen in the token (empty decodes as the
	// legacy auto behavior for old tokens), mirroring how the integrated
	// server's stream handler serves the same claims.
	_ = playback.ServeRemuxWithOptions(w, r, claims.MediaPath, "mp4", seekSeconds, claims.TranscodeAudio, claims.AudioTrackIndex, claims.DVProfile, playback.RemuxServeOptions{
		DVMode:                    playback.RemuxDVMode(claims.RemuxDVMode),
		FFmpegPath:                s.watcher.Config().Playback.FFmpegPath,
		DropResumeLeadingPictures: claims.RemuxResumeLeadingPictureDrop,
		StreamOriginSeconds:       playback.RemuxStreamOrigin(r.URL.Query()),
		ContentType:               playback.RemuxContentType(claims.AudioOnly),
		AudioOnly:                 claims.AudioOnly,
		SourceAudioChannels:       claims.SourceAudioChannels,
		TargetAudioChannels:       claims.TargetAudioChannels,
		TargetAudioBitrateKbps:    claims.TargetAudioBitrateKbps,
		CopyAudioCodec:            claims.CopyAudioCodec,
		Abort:                     revoked,
	})
}

func (s *Server) handleTranscodeManifest(w http.ResponseWriter, r *http.Request) {
	claims := s.verifyPlaybackToken(w, r)
	if claims == nil || !requireProxyPlaybackEndpointV3(w, claims, proxyPlaybackEndpointTranscodeV3) {
		return
	}
	attachStream(r.Context(), claims)
	noteDelivery(r, claims, httpstream.NotMedia)
	s.touchTranscodeSession(r, claims)
	s.proxyToTranscodeNode(w, r, claims, "/transcode/"+transcodeTransportIDFromClaims(claims)+"/master.m3u8", chi.URLParam(r, "token"))
}

func (s *Server) handleTranscodeSegment(w http.ResponseWriter, r *http.Request) {
	claims := s.verifyPlaybackToken(w, r)
	if claims == nil || !requireProxyPlaybackEndpointV3(w, claims, proxyPlaybackEndpointTranscodeV3) {
		return
	}
	attachStream(r.Context(), claims)
	name := chi.URLParam(r, "name")
	noteDelivery(r, claims, deliveredSegment(name))
	s.touchTranscodeSession(r, claims)
	s.proxyToTranscodeNode(w, r, claims, "/transcode/"+transcodeTransportIDFromClaims(claims)+"/segment/"+name, chi.URLParam(r, "token"))
}

func transcodeTransportIDFromClaims(claims *streamtoken.Claims) string {
	if claims != nil && claims.TranscodeTransportID != "" {
		return claims.TranscodeTransportID
	}
	if claims == nil {
		return ""
	}
	return claims.SessionID
}

// touchTranscodeSession keeps HLS sessions visible in the active stream count.
// Unlike direct play and remux, transcode playback reaches the proxy as many
// short manifest/segment requests, so the session is tracked by recent
// activity instead of request lifetime.
func (s *Server) touchTranscodeSession(r *http.Request, claims *streamtoken.Claims) {
	s.tracker.Touch(r.Context(), sessionInfo(r.Context(), s.tracker, claims, "transcode"))
}

// sessionInfo builds the node-session tracker record for a verified token,
// copying the numeric ownership keys the node-session tracker needs, and the
// delivery proof of the request in ctx (deliveryProof), which a reporting
// tracker sends the core with the session.
func sessionInfo(ctx context.Context, tr SessionTracker, claims *streamtoken.Claims, kind string) nodesessions.SessionInfo {
	startedAt, source := claims.StartedAt()
	if source == streamtoken.StartedAtSourceNone {
		startedAt = time.Now().UTC()
	}
	return nodesessions.SessionInfo{
		SessionID:         claims.SessionID,
		NodeURL:           tr.NodeURL(),
		NodeName:          tr.NodeName(),
		Type:              kind,
		StartedAt:         startedAt.Format(time.RFC3339),
		StartedAtUnixNano: startedAt.UnixNano(),
		StartedAtSource:   string(source),
		AuthUserID:        claims.UserID,
		ProfileID:         claims.ProfileID,
		MediaFileID:       claims.MediaFileID,
		DeliveryProof:     deliveryProof(ctx, claims),
	}
}

// deliveryProof is the core's proof that the playback session of the request
// in ctx, which serves claims, was assigned to this proxy: its grant's on a
// grant route, and on a token route the token's own (its dprf claim, which
// only an Ed25519 playback token carries). "" for an HS256 token, whose
// sessions a database-mode proxy writes itself and the core does not ask to
// prove.
func deliveryProof(ctx context.Context, claims *streamtoken.Claims) string {
	if login, ok := grantLoginFrom(ctx); ok {
		return login.deliveryProof
	}
	if claims != nil {
		return claims.DeliveryProof
	}
	return ""
}

func (s *Server) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	claims := s.verifyPlaybackToken(w, r)
	if claims == nil || !requireProxyPlaybackEndpointV3(w, claims, proxyPlaybackEndpointAuxiliaryV3) {
		return
	}
	attachStream(r.Context(), claims)
	cfg := s.watcher.Config()
	trackParam := chi.URLParam(r, "track")
	trackIndex, requestedFormat, err := playback.ParseSubtitleTrackParam(trackParam)
	if err != nil {
		http.Error(w, "invalid subtitle index", http.StatusBadRequest)
		return
	}

	opts := playback.StreamExtractOpts{
		InputPath:   claims.MediaPath,
		TrackIndex:  trackIndex,
		SourceCodec: "subrip",
		FFmpegPath:  cfg.Playback.FFmpegPath,
	}
	switch requestedFormat {
	case "sup":
		opts.SourceCodec = "hdmv_pgs_subtitle"
		opts.AllowWindow, opts.SeekSeconds, opts.DurationSeconds = playback.PGSWindowRequest(r.URL.Query())
	case "ass":
		opts.SourceCodec = "ass"
	}
	// Preserve whole-track proxy text semantics while streaming the first cues
	// immediately and reusing complete extracts on subsequent requests.
	response := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	if err := s.subCache.ServeExtract(response, r, opts, playback.StreamExtractSubtitle); err != nil {
		playback.LogSubtitleStreamError(r.Context(), err, claims.MediaFileID, trackIndex)
		if r.Context().Err() != nil {
			return
		}
		if response.Status() == 0 && errors.Is(err, playback.ErrSubtitleReadsBusy) {
			w.Header().Set("Retry-After", strconv.Itoa(playback.SubtitleReadsRetryAfter))
			http.Error(w, "server busy", http.StatusServiceUnavailable)
			return
		}
		if response.Status() == 0 {
			http.Error(w, "subtitle extraction failed", http.StatusInternalServerError)
			return
		}
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) handleSubtitleFonts(w http.ResponseWriter, r *http.Request) {
	claims := s.verifyPlaybackToken(w, r)
	if claims == nil || !requireProxyPlaybackEndpointV3(w, claims, proxyPlaybackEndpointAuxiliaryV3) {
		return
	}
	attachStream(r.Context(), claims)
	cfg := s.watcher.Config()
	trackParam := chi.URLParam(r, "track")
	trackIndex, _, err := playback.ParseSubtitleTrackParam(trackParam)
	if err != nil {
		http.Error(w, "invalid subtitle index", http.StatusBadRequest)
		return
	}

	fonts, err := playback.ExtractAttachedSubtitleFonts(r.Context(), claims.MediaPath, cfg.Playback.FFmpegPath, trackIndex, s.subCache)
	if err != nil {
		slog.ErrorContext(r.Context(), "extract subtitle fonts", "component", "proxy", "error", err, "track", trackIndex, "path", claims.MediaPath, "playback_session_id", claims.SessionID)
		http.Error(w, "subtitle font extraction failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(playback.EncodeSubtitleFontBundle(fonts)); err != nil {
		slog.WarnContext(r.Context(), "subtitle font response encode failed", "component", "proxy", "error", err, "playback_session_id", claims.SessionID)
	}
}

var errBuildNodeRequest = errors.New("build transcode node request")

// proxyToTranscodeNode forwards the request to the transcode node specified in
// the claims. forwardToken is the stream token handed to the node out of band
// (never to the client): the client's own token on a token route, a
// proxy-minted one on a grant route.
func (s *Server) proxyToTranscodeNode(w http.ResponseWriter, r *http.Request, claims *streamtoken.Claims, path, forwardToken string) {
	if claims.TranscodeNode == "" {
		http.Error(w, "no transcode node in token", http.StatusBadRequest)
		return
	}

	isSegmentRoute := strings.Contains(path, "/segment/")
	_, segmentParseErr := playback.ParseSegmentNumber(filepath.Base(path))
	isMediaSegment := segmentParseErr == nil
	isPlaylist := !isSegmentRoute && strings.HasSuffix(path, ".m3u8")
	// The node serves the playlist on GET only. A HEAD (a DLNA controller
	// checking the URL) asks it with GET and answers with the node's status
	// and headers, Content-Length included, without its body.
	method := r.Method
	if method == http.MethodHead && strings.HasSuffix(path, "/master.m3u8") {
		method = http.MethodGet
	}
	// An HLS transcode rebuilt from the shared recipe store follows its record
	// when central moved it off the token's node.
	target := RelayTarget{
		TransportID: transcodeTransportIDFromClaims(claims), PlaybackSessionID: claims.SessionID,
		StreamToken: forwardToken, TokenNode: claims.TranscodeNode,
		StoreBacked: strings.HasPrefix(path, "/transcode/") && transcodeRecipeInStore(claims),
	}
	if login, ok := grantLoginFrom(r.Context()); ok {
		target.RelayProof = login.relayProof
	}
	authority := s.relayAuthority()
	prepared, err := authority.Prepare(r.Context(), target)
	if err != nil {
		writeRelayPrepareError(w, r, err, "transcode node unavailable")
		return
	}
	// A revocation ends the call to the node by canceling it, never by
	// closing its body under the copy that reads it (see below).
	relayCtx, cancelRelay := context.WithCancel(r.Context())
	defer cancelRelay()
	// The response is registered before the node is asked, not once the
	// node has answered: a node can take seconds to send its headers (a
	// segment still being encoded), and a relay waiting for them is a
	// response in flight like any other. Registered, its ids and its login
	// are among those a revocation looks for, and the cut ends it here,
	// before a byte of media, instead of finding nothing to cut. Until the
	// client's headers are written the cut only cancels the call; after, it
	// also breaks the write the copy is blocked in.
	revoked, releaseRevoked := s.watchOpenStream(r, claims)
	defer releaseRevoked()
	var body atomic.Pointer[httpstream.RollingDeadlineWriter]
	stopRevoked := playback.OnAbort(revoked, func() {
		if sw := body.Load(); sw != nil {
			_ = sw.Abort()
		}
		cancelRelay()
	})
	// Deferred for the returns before the copy, and for the panic that ends
	// a relay that broke off.
	defer stopRevoked()
	wasRevoked := func() bool {
		select {
		case <-revoked:
			return true
		default:
			return false
		}
	}
	relay := func(prepared PreparedRelay) (*http.Response, string, error) {
		nodeURL := prepared.NodeURL
		targetURL := nodeURL + path
		if rawQuery := r.URL.RawQuery; rawQuery != "" {
			targetURL = fmt.Sprintf("%s?%s", targetURL, rawQuery)
		}
		req, err := http.NewRequestWithContext(relayCtx, method, targetURL, nil)
		if err != nil {
			return nil, targetURL, fmt.Errorf("%w: %w", errBuildNodeRequest, err)
		}
		if isSegmentRoute {
			transcodeproxy.PrepareRequest(req, r)
		} else if isPlaylist {
			req.Header.Set("Accept-Encoding", playback.ManifestRelayAcceptEncoding(r))
		}
		// Forward the verified stream token so the transcode node can self-reconstruct
		// a lost session after its OWN restart: the token carries the full byte-affecting
		// recipe, so the node can re-spawn ffmpeg seeked to the requested segment instead
		// of 404ing (the integrated server already does this from the same token). The
		// node re-verifies the token independently before trusting it. A relay
		// authority that names a token of its own replaces it.
		nodeToken := forwardToken
		if prepared.ForwardToken != "" {
			nodeToken = prepared.ForwardToken
		}
		if nodeToken != "" {
			req.Header.Set("X-Silo-Stream-Token", nodeToken)
		}
		// Signed last, once every header is set: a signer other than the
		// node key's can cover the forwarded token.
		if err := nodeauth.SignTranscode(req, nodeURL, prepared.Keys); err != nil {
			return nil, targetURL, fmt.Errorf("%w: %w", errBuildNodeRequest, err)
		}
		resp, err := transcodeproxy.DoNode(s.httpClient, req, nodeURL, "stream")
		return resp, targetURL, err
	}

	followMoves := target.StoreBacked && s.followsMoves()
	var resp *http.Response
	for hop := 0; ; hop++ {
		nodeURL := prepared.NodeURL
		var targetURL string
		resp, targetURL, err = relay(prepared)
		if err == nil {
			break
		}
		if wasRevoked() {
			// The cut canceled the call: the session, or the login that
			// authorized the request, is over.
			writeStreamDenied(w)
			return
		}
		if transcodeproxy.NodeUnsignable(err) {
			// No key for the node, or no node at the URL any more: the node is
			// unavailable to this proxy. No move is requested: a registry that
			// is empty or stale here could sign for no node at all.
			transcodeproxy.WarnNodeUnsignable(r.Context(), "proxy", nodeURL, err)
			http.Error(w, "transcode node unavailable", http.StatusBadGateway)
			return
		}
		if errors.Is(err, errBuildNodeRequest) {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if followMoves && hop < maxTranscodeMoveHops && r.Context().Err() == nil && nodepool.IsConnectFailure(err) {
			slog.WarnContext(r.Context(), "transcode node unreachable; following the transport to its new node", "component", "proxy",
				"node", logredact.SanitizeURL(nodeURL), "error", logredact.SanitizeText(err.Error()), "playback_session_id", claims.SessionID)
			if next, ok := authority.Moved(r.Context(), target, nodeURL); ok {
				target.FailedNodes = append(target.FailedNodes, nodeURL)
				prepared = next
				continue
			}
		}
		// The forwarded query can carry the player's account token.
		slog.Log(r.Context(), ctxerr.LogLevel(r.Context(), err, slog.LevelError), "proxy to transcode node", "component", "proxy", "error", logredact.SanitizeURLError(err), "url", logredact.SanitizeURL(targetURL), "playback_session_id", claims.SessionID)
		http.Error(w, "transcode node unavailable", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if wasRevoked() {
		writeStreamDenied(w)
		return
	}
	nodeURL := prepared.NodeURL
	if transcodeproxy.NodeRefusedRelay(resp.StatusCode) {
		// The client's token or grant was verified here; the node refused
		// this proxy's signature or the token it forwarded.
		transcodeproxy.WarnNodeRefusedRelay(r.Context(), "proxy", nodeURL, resp.StatusCode, prepared.Keys)
		http.Error(w, "transcode node unavailable", http.StatusBadGateway)
		return
	}

	if isPlaylist && method == http.MethodGet && resp.StatusCode == http.StatusOK {
		// A node answer the client refuses is encoded again, for a HEAD
		// asked as GET too, so its headers state the length a GET gets.
		playlist, recode, err := playback.RecodeRelayedManifest(r, resp)
		if err != nil && wasRevoked() {
			writeStreamDenied(w)
			return
		}
		if err != nil {
			slog.Log(r.Context(), ctxerr.LogLevel(r.Context(), err, slog.LevelError), "read transcode node manifest", "component", "proxy", "error", err, "node", logredact.SanitizeURL(nodeURL), "playback_session_id", claims.SessionID)
			http.Error(w, "transcode node unavailable", http.StatusBadGateway)
			return
		}
		if recode {
			transcodeproxy.CopyResponseHeaders(w.Header(), resp.Header)
			playback.WriteHLSManifest(w, r, playlist)
			return
		}
	}

	generation := resp.Header.Get(transcodeproxy.GenerationHeader)
	if wasRevoked() {
		// Nothing has been written: the client is refused, not cut short.
		writeStreamDenied(w)
		return
	}
	transcodeproxy.CopyResponseHeaders(w.Header(), resp.Header)
	sw := httpstream.NewRollingDeadlineWriter(w)
	sw.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		// A HEAD answer has no body. For a manifest the node was asked with
		// GET, and its body would only be dropped, so neither read nor meter it.
		return
	}
	// A relayed progressive remux is one response for the rest of the title.
	// A revocation breaks both ends of the copy, which then fails like any
	// other relay that ended short. The node's side is canceled rather than
	// closed: the body belongs to the goroutine reading it, and closing it
	// from the cut's goroutine raced its liveness watch. From here the cut
	// breaks the client's write as well; one that ran while the headers
	// were being written found no writer and only canceled the call, so
	// the write is broken for it now.
	body.Store(sw)
	if wasRevoked() {
		_ = sw.Abort()
	}
	_, copyErr := io.Copy(sw, resp.Body)
	stopRevoked()
	if copyErr != nil {
		if r.Context().Err() == nil && errors.Is(copyErr, nodepool.ErrNodeNotAnswering) {
			slog.WarnContext(r.Context(), "transcode node stopped answering during relay body read", "component", "proxy", "error", logredact.SanitizeText(copyErr.Error()), "node", logredact.SanitizeURL(nodeURL), "playback_session_id", claims.SessionID)
		}
		if r.Context().Err() == nil {
			// A clean end would let a chunked client accept the short body as complete.
			panic(http.ErrAbortHandler)
		}
		return
	}
	if isMediaSegment && generation != "" && r.Method == http.MethodGet &&
		sw.CompletedFullResponse(transcodeproxy.FullRepresentationSize(resp)) {
		_ = http.NewResponseController(w).Flush()
		transcodeproxy.AcknowledgeAsync(r.Context(), s.httpClient, nodeURL, path, prepared.Keys, generation, func(ackErr error) {
			slog.WarnContext(context.WithoutCancel(r.Context()), "acknowledge transcode segment completion", "component", "proxy", "error", ackErr, "playback_session_id", claims.SessionID)
		})
	}
}

// handleReloadConfig re-reads this proxy's configuration. A proxy's force
// reload is already config-only — it holds no transcode sessions to tear down —
// so this is the same work under the name the control plane uses on both node
// types, which saves the API branching on node type for its own housekeeping.
func (s *Server) handleReloadConfig(w http.ResponseWriter, r *http.Request) {
	s.handleForceReload(w, r)
}

func (s *Server) handleForceReload(w http.ResponseWriter, r *http.Request) {
	if err := s.watcher.ForceReload(r.Context()); err != nil {
		http.Error(w, "reload failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	slog.InfoContext(r.Context(), "proxy force reload completed", slog.String("component", "proxy"))
	w.WriteHeader(http.StatusNoContent)
}

type statusResponse struct {
	ActiveSessions int                              `json:"active_sessions"`
	System         *nodemetrics.SystemStats         `json:"system,omitempty"`
	GPU            []nodemetrics.GPUStats           `json:"gpu,omitempty"`
	Attribution    *nodemetrics.ResourceAttribution `json:"attribution,omitempty"`
	SampledAt      time.Time                        `json:"sampled_at,omitzero"`
	// Control is health's control, and Shadow or Core the state of that
	// control plane; see SetControlStatus.
	Control string        `json:"control,omitempty"`
	Shadow  *ShadowStatus `json:"shadow,omitempty"`
	Core    *CoreStatus   `json:"core,omitempty"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	// NewServer accepts a nil tracker and handleHealth already tolerates one;
	// this must too, or the same construction that answers /health panics here.
	activeSessions := 0
	if s.tracker != nil {
		activeSessions = s.tracker.ActiveCount()
	}
	snapshot := s.metrics.Snapshot()
	control := s.currentControlStatus()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(statusResponse{
		ActiveSessions: activeSessions,
		System:         snapshot.System,
		GPU:            snapshot.GPU,
		Attribution:    snapshot.Attribution,
		SampledAt:      snapshot.SampledAt,
		Control:        control.Control,
		Shadow:         control.Shadow,
		Core:           control.Core,
	})
}
