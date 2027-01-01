package handlers

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database/pgfault"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/keptsub"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/mediatrack"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/playback/parttimeline"
	"github.com/Silo-Server/silo-server/internal/playback/remote"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/streamlocation"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/subtitles"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	maxPlaybackV3BodyBytes        = 256 << 10
	maxPlaybackV3EventBodyBytes   = 32 << 10
	replanLeaseDurationV3         = 15 * time.Second
	replanReleaseTimeoutV3        = 3 * time.Second
	v3NodeCapabilityTTL           = 10 * time.Minute
	playbackNodeIntegratedV3      = "integrated"
	subtitleFormatVTTV3           = "vtt"
	subtitleCodecPGSFFmpegV3      = "hdmv_pgs_subtitle"
	subtitleMIMEVTTV3             = "text/vtt"
	subtitleUnavailableReasonV3   = "subtitle_artifact_unavailable"
	subtitleTrackKindV3           = "subtitle"
	transcodeStartFailedReasonV3  = "transcode_start_failed"
	trackUnavailableReasonV3      = "track_unavailable"
	capabilityUnavailableReasonV3 = "transcode_node_capability_unavailable"
	// failureSubtitleTrackChangedV3 is the failure_recovery classification
	// of a subtitle the client switched to on its own.
	failureSubtitleTrackChangedV3 = "subtitle_track_changed"
	// transportStartupReadyV3 is the "outcome" of a transport startup whose
	// first manifest became ready.
	transportStartupReadyV3 = "ready"
	seekRestorationPlayerV3 = "player_position"
	// Failed capability fetches are memoized briefly so an unreachable node
	// costs one timeout per window instead of one per planning request.
	v3NodeCapabilityErrorTTL = 15 * time.Second
	// Capability fetches on the planning path run under a deadline well below
	// the fetch helper's own 10s timeout: planning happens on the start
	// request path, where a slow node must degrade the union, not the user.
	// Full cold-probe budgets are reserved for transport-time validation of the
	// executor already selected.
	v3NodeCapabilityPlanTimeout = 3 * time.Second
	// Older or not-yet-contacted nodes cannot advertise their effective probe
	// matrix. This conservative cold-fetch bound avoids borrowing the central
	// server's unrelated hardware configuration.
	remoteNodeProbeFallbackTimeout = 2 * time.Minute
	// The node-recipe handoff is restart insurance written while the client is
	// blocked on the start response, so a stalled store must lose the insurance
	// rather than the start. Matches the jellycompat handoff's budget.
	nodeRecipeWriteTimeoutV3            = 2 * time.Second
	playbackStartSideEffectsTimeoutV3   = 15 * time.Second
	playbackStartSideEffectsWorkersV3   = 4
	playbackStartSideEffectsQueueSizeV3 = 256
	playbackCapabilityWarmupWorkersV3   = 4
	requestIDLogKeyV3                   = "request_id"
	bandwidthEstimateLogKeyV3           = "bandwidth_estimate_kbps"
	linkDownstreamLogKeyV3              = "link_downstream_kbps"
	playbackLogValueV3                  = "playback"
	playbackRemoteOutcomeFailedV3       = "failed"
	routeCapabilityUnavailableReasonV3  = "route_capability_unavailable"
)

type serverBitrateCapContextKeyV3 struct{}

func withServerBitrateCapV3(ctx context.Context, capKbps int) context.Context {
	return context.WithValue(ctx, serverBitrateCapContextKeyV3{}, capKbps)
}

func serverBitrateCapV3(ctx context.Context) int {
	cap, _ := ctx.Value(serverBitrateCapContextKeyV3{}).(int)
	return cap
}

// requestBitrateCapV3 is the administrator's stream bitrate ceiling for the
// caller's network location, or 0 when none applies. A start persists it with
// the attempt; the connection endpoint reports Auto's budget under it.
func requestBitrateCapV3(ctx context.Context) int {
	scope, ok := access.GetScope(ctx)
	if !ok {
		return 0
	}
	return streamlocation.BitrateCap(ctx, scope.MaxLocalStreamBitrateKbps, scope.MaxRemoteStreamBitrateKbps)
}

var errSubtitleStoreUnavailableV3 = errors.New("subtitle store unavailable")

// terminalSessionExpiredV3 tells a client its attempt's session has ended and
// it should mint a new attempt.
const terminalSessionExpiredV3 = "session_expired"

// terminalReplacementRequiredV3 tells a client that the stored decision it asked
// for replays a route its device may no longer use (the device is now
// direct_only and the decision is served by a proxy), so it should start a new
// attempt. It is retryable, and the existing session is untouched. The message
// is English diagnostic text: clients do not show or translate it.
const terminalReplacementRequiredV3 = "replacement_required"

const terminalReplacementRequiredMessageV3 = "This device now takes its media over a direct connection only, so this playback decision can no longer be used. Start a new playback attempt."

// v3NodeCapabilityKey names one cached node inventory: the node's canonical
// URL and the kind of worker it was fetched from. The kind decides which
// node's key signs the fetch (the proxy's or the transcode node's own), so
// it is part of the key: an inventory read from one kind never answers a
// lookup for the other, even after a URL moves between them.
type v3NodeCapabilityKey struct {
	target nodeauth.Target
	url    string
}

type v3NodeCapabilityCache struct {
	transformations     []playback.TransformationV3
	transportFeatures   []string
	toneMapCapabilities tonemap.ProbeResult
	err                 error
	expiresAt           time.Time
	toneMapRetryAt      time.Time
}

func (entry v3NodeCapabilityCache) toneMapRetryDue(now time.Time) bool {
	return !entry.toneMapRetryAt.IsZero() && !now.Before(entry.toneMapRetryAt)
}

type preparedTransportV3 struct {
	url         string
	nodeURL     string
	transportID string
	// generation is the HLS transport generation the url names
	// (playback.TransportQueryParam); empty for non-HLS transports.
	generation         string
	hwAccel            string
	toneMapMode        tonemap.Mode
	routingWorkload    noderouting.Workload
	routingExecution   noderouting.Execution
	routingExecutorID  int
	routingExecutorURL string
	routingEgress      noderouting.Egress
	routingEgressID    int
	routingEgressURL   string
	// mediaTransport and pathGeneration attribute the committed route's
	// connection readings; see attributeTransportV3.
	mediaTransport     string
	pathGeneration     uint64
	commit             func() *transportErrorV3
	rollback           func()
	rollbackRequired   func() error
	applySession       func() (func() error, error)
	afterDurableCommit func()
	// completeBy is when a replan's shared encoder claim expires, so its plan
	// must be durable before then. Zero when it holds none.
	completeBy time.Time
	// endPreparation frees the context the transport was prepared under, once
	// the replan has been committed or rolled back.
	endPreparation context.CancelFunc
	// sessionRecipe is the transport's recovery card, recorded once the
	// transport commits (recordSessionRecipeV3). Nil when a reused transport
	// has no stored card to carry forward.
	sessionRecipe *playback.RecipeCard
	// keyframePlan is what the executor reported about a copy's keyframe
	// plan (configurePlannedCopyTimelineV3).
	keyframePlan keyframePlanV3
}

// completionContext bounds the durable commit of a replan to its shared
// encoder claim, when it holds one.
func (t *preparedTransportV3) completionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if t == nil || t.completeBy.IsZero() {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, t.completeBy)
}

// keyframePlanV3 is an executor's report on a keyframe-planned copy remux
// (#1466): whether it serves the complete planned playlist, whether that
// playlist starts at a resume's origin, and how long it runs, in seconds.
type keyframePlanV3 struct {
	planned bool
	resume  bool
	seconds float64
}

type preparedTimelineV3 struct {
	seekSeconds            float64
	streamOriginSeconds    float64
	startSegmentNumber     int
	copySeekAnchorResolved bool
}

// playbackStartTimingsV3 collects how long each stage of a start took. Stages
// that run at the same time each report their own duration, so the stages can
// add up to more than the total.
type playbackStartTimingsV3 struct {
	started time.Time
	last    time.Time
	stages  []playbackStartStageV3
}

type playbackStartStageV3 struct {
	name string
	took time.Duration
}

func newPlaybackStartTimingsV3() *playbackStartTimingsV3 {
	now := time.Now()
	return &playbackStartTimingsV3{started: now, last: now}
}

// mark adds the time since the previous stage was recorded to stage.
func (t *playbackStartTimingsV3) mark(stage string) {
	now := time.Now()
	t.add(stage, now.Sub(t.last))
	t.last = now
}

// recordParallel adds took to a stage whose read ran alongside others. Call it
// once they have all finished: the next mark counts from here, not from before
// the wait.
func (t *playbackStartTimingsV3) recordParallel(stage string, took time.Duration) {
	t.add(stage, took)
	t.last = time.Now()
}

func (t *playbackStartTimingsV3) add(stage string, took time.Duration) {
	for i := range t.stages {
		if t.stages[i].name == stage {
			t.stages[i].took += took
			return
		}
	}
	t.stages = append(t.stages, playbackStartStageV3{name: stage, took: took})
}

// timeReadV3 starts timing a read; the function it returns stores the elapsed
// time in took.
func timeReadV3(took *time.Duration) func() {
	started := time.Now()
	return func() { *took = time.Since(started) }
}

func (t *playbackStartTimingsV3) log(ctx context.Context, attemptID string) {
	attrs := []any{
		logComponentKey, playbackLogValueV3,
		requestIDLogKeyV3, chimw.GetReqID(ctx),
		"playback_attempt_id", attemptID,
		"total_ms", time.Since(t.started).Milliseconds(),
	}
	for _, stage := range t.stages {
		attrs = append(attrs, stage.name+"_ms", stage.took.Milliseconds())
	}
	slog.InfoContext(ctx, "protocol v3 start timing", attrs...)
}

type playbackStartSideEffectsV3 struct {
	partyStart     bool
	session        playback.Session
	file           models.MediaFile
	preferenceFile *models.MediaFile
	userID         int
	profileID      string
	state          *playbackStartSideEffectsStateV3
	// legacyAudioTrackIndex is the audio an /api/v1 start played, which the
	// frozen bridge still saves as the series preference; nil on /api/v2.
	legacyAudioTrackIndex *int
}

type playbackStartSideEffectsStateV3 struct {
	// told is whether the watch provider heard of the start, or never will.
	told          bool
	ctx           context.Context
	cancel        context.CancelFunc
	done          chan struct{}
	started       bool
	stopRequested bool
}

// mediaAuthModeV3 is the attempt's negotiated media transport mode: how a
// client-visible media URL authenticates, and therefore which origins may serve
// it. Both bits are resolved once from the attempt's (pinned) feature list and
// threaded down every branch rather than re-derived per URL builder.
type mediaAuthModeV3 struct {
	// headerAuth is header_authenticated_media_v1: no client-visible URL
	// carries a signed playback credential, and the client authenticates every
	// media request with its own access token instead.
	headerAuth bool
	// proxyEgress is authorized_media_origins_v1 negotiated on top of
	// headerAuth: the client also honors credential-free absolute URLs on
	// server-designated proxy origins, so media bytes need not all egress from
	// the API server. Never true without headerAuth — on a legacy attempt the
	// signed proxy URL already carries its own authority.
	proxyEgress bool
	// hlsVariableSubstitution is the hls delivery's
	// hls_variable_substitution_v1 feature on /api/v2: a playlist the server
	// builds or rewrites (the synthetic or keyframe playlist, FFmpeg's real
	// playlist, a relayed node playlist) may carry a credential-sized query
	// once through EXT-X-DEFINE. It changes playlist text only, so it is not
	// part of plan identity.
	hlsVariableSubstitution bool
	// hlsQueryStreamToken puts the stream token of the plan's API-local HLS
	// URL in the ?st= query instead of the path (transcodeManifestURL). It
	// holds for hls_variable_substitution_v1 and for a Cast output
	// (playback.CastSinkV3): a Cast sender reads the token it signs sidecar
	// subtitle URLs with from the plan URL's query. Like the playlist form, it
	// changes the stream URL only, so it is not part of plan identity.
	hlsQueryStreamToken bool
	// progressiveRangeRefusal is the progressive delivery's
	// progressive_range_refusal_v1 feature: a progressive remux URL
	// carries playback.RemuxRangeQueryParam, so the stream refuses a
	// mid-stream range instead of restarting at its origin. It changes the
	// stream URL only, so it is not part of plan identity.
	progressiveRangeRefusal bool
	// hlsTransportMarker is the hls delivery's hls_transport_marker_v1
	// feature: the plan's HLS URL carries playback.TransportQueryParam, so a
	// request from a playlist a replan replaced is refused instead of driving
	// the new transport. It changes the stream URL only, so it is not part of
	// plan identity.
	hlsTransportMarker bool
	// hlsClientCache is the hls delivery's hls_client_cache_v1 feature: a
	// copy remux asks for the complete keyframe playlist whatever the
	// playback.copy_keyframe_playlist setting says.
	hlsClientCache bool
	// wholeTitle starts a copy remux at the source's beginning instead of at
	// the keyframe before the requested position, which the player seeks to.
	// prepareTransportWithPolicyV3 decides it.
	wholeTitle bool
	// freshStart is true only when preparing transport for a brand-new session
	// created during startPlannedPlaybackV3, where no prior proxy grant can
	// exist in ProxyGrantStore.
	freshStart bool
}

// withNativeDeliveryFeaturesV3 adds the request's delivery opt-ins to mode:
// the hls playlist-substitution form, the hls transport marker, and the
// progressive range refusal, and keeps a Cast output's HLS token in the query.
func withNativeDeliveryFeaturesV3(mode mediaAuthModeV3, req playback.StartRequestV3) mediaAuthModeV3 {
	mode.hlsVariableSubstitution = playback.HLSVariableSubstitutionV3(req)
	mode.hlsQueryStreamToken = mode.hlsVariableSubstitution || playback.CastSinkV3(req)
	mode.progressiveRangeRefusal = playback.ProgressiveRangeRefusalV3(req)
	mode.hlsTransportMarker = playback.HLSTransportMarkerV3(req)
	mode.hlsClientCache = playback.HLSClientCacheV3(req)
	return mode
}

// setPlanStreamURLsV3 publishes the prepared transport's URL as the plan's
// stream URL and, when the client may read the file over parallel ranges, the
// URL to read them from as stream.parallel_range_url.
func (h *PlaybackHandler) setPlanStreamURLsV3(ctx context.Context, plan *playback.PlanV3, transport preparedTransportV3, clientFeatures []string, loginBound bool) {
	plan.Stream.URL = transport.url
	plan.Stream.ParallelRangeURL = h.parallelRangeURLV3(ctx, plan.Delivery, transport, clientFeatures, loginBound)
}

// parallelRangeURLV3 is the URL a client that negotiated
// parallel_range_origin_v1 reads an original_http file's ranges from, or empty
// when it reads stream.url as before. The URL always authorizes itself: the
// client uses it exactly as given and adds no account token to it.
//
//   - A proxy node serves the file: the node's own direct-play URL. Its token
//     is in the path, signed for that node, on the address chosen for the
//     client's access path. A node's header-authorized route is not published.
//   - The API serves the file: the same stream on the admin's media origin
//     (server.web_media_url) when one is set and the client came by the default
//     access path, else the stream URL itself, which the client stripes on only
//     when its page loaded over HTTP/1.1. Either carries st, which authorizes
//     each range of an attempt a login session started (loginBound) and no
//     other, so any other attempt gets no URL. A client that reached the
//     server through a network access provider cannot be assumed to reach the
//     media origin.
//
// A client that also negotiated header_authenticated_media_v1 gets none: its
// URLs carry no credential.
func (h *PlaybackHandler) parallelRangeURLV3(ctx context.Context, delivery playback.DeliveryV3, transport preparedTransportV3, clientFeatures []string, loginBound bool) string {
	if delivery != playback.DeliveryOriginalHTTPV3 ||
		!playback.HasFeatureV3(clientFeatures, playback.FeatureParallelRangeOriginV1) ||
		playback.HasFeatureV3(clientFeatures, playback.FeatureHeaderAuthenticatedMediaV3) {
		return ""
	}
	switch transport.routingEgress {
	case noderouting.EgressProxy:
		if node, path, ok := strings.Cut(transport.url, "/stream/direct/"); ok && path != "" &&
			(strings.HasPrefix(node, "https://") || strings.HasPrefix(node, "http://")) {
			return transport.url
		}
	case noderouting.EgressAPI:
		if !loginBound || !strings.HasPrefix(transport.url, "/stream/") {
			return ""
		}
		if _, query, _ := strings.Cut(transport.url, "?"); !hasQueryParamV3(query, "st") {
			return ""
		}
		if h.SettingsRepo != nil && netaccess.PathFromContext(ctx).IsDefault() {
			if origin, _ := h.SettingsRepo.Get(ctx, config.WebMediaURLSettingKey); origin != "" {
				return origin + "/api/v2" + transport.url
			}
		}
		return transport.url
	}
	return ""
}

// hasQueryParamV3 reports whether a raw query names the parameter.
func hasQueryParamV3(rawQuery, name string) bool {
	return strings.HasPrefix(rawQuery, name+"=") || strings.Contains(rawQuery, "&"+name+"=")
}

// headerAuthenticatedMediaV3 resolves the negotiated media transport mode from
// a client's advertised feature set.
//
// The mode is a bounded value threaded from the v3 request decoder down through
// transport preparation and into the session's stream state, the same way local
// egress is. It deliberately carries no credential, and the durable normalized
// request stays the source of truth for the attempt.
func headerAuthenticatedMediaV3(clientFeatures []string) mediaAuthModeV3 {
	headerAuth := playback.HasFeatureV3(clientFeatures, playback.FeatureHeaderAuthenticatedMediaV3)
	return mediaAuthModeV3{
		headerAuth:  headerAuth,
		proxyEgress: headerAuth && playback.HasFeatureV3(clientFeatures, playback.FeatureAuthorizedMediaOriginsV3),
	}
}

// egressRefusesRemuxRangeV3 reports whether the stream's egress refuses a
// mid-stream range on a URL carrying playback.RemuxRangeQueryParam. The API
// always does; a proxy does only when it advertises
// TransportFeatureRemuxRangeRefusalV1, because an older one streams the range
// from the origin. A remux relayed from a transcode node is refused at the
// proxy, so the node's version does not matter.
//
// It reads the snapshot planning just used to pick the proxy, stale or not: the
// parameter only decorates the URL, so it is not worth a synchronous probe
// under the session's lifecycle lock, and a proxy whose snapshot is missing or
// failed keeps the plain stream.
func (h *PlaybackHandler) egressRefusesRemuxRangeV3(ctx context.Context, servedByProxy bool, proxyNode *nodepool.Node) bool {
	if !servedByProxy || proxyNode == nil {
		return true
	}
	capabilities, err := h.lookupRemoteCapabilitiesV3(ctx, nodeauth.TargetProxy, proxyNode.URL, true)
	return err == nil && slices.Contains(capabilities.transportFeatures, playback.TransportFeatureRemuxRangeRefusalV1)
}

// recipeCardStoreV3 is the shared control-plane store central keeps a recipe
// card in for another Silo process, or for itself after a restart
// (*noderecipe.Store). One instance owns one key space; the handler holds three
// of them, and what a stored card authorizes or rebuilds is the field's
// business, not the interface's — see PlaybackHandler.ProxyGrantStore,
// NodeRecipeStore and SessionRecipeStore.
type recipeCardStoreV3 interface {
	// Enabled reports whether the store can actually carry a card. A disabled
	// store accepts Put silently, so a URL that only a stored card can serve
	// must not be published without checking it.
	Enabled() bool
	// Get reads the card currently stored under key. A replan uses it to
	// remember the card it is about to overwrite, so a failed replacement can
	// hand the restored plan its authority back.
	Get(ctx context.Context, key string) (*playback.RecipeCard, bool)
	Put(ctx context.Context, key string, card playback.RecipeCard) error
	Delete(ctx context.Context, key string) error
}

type transportErrorV3 struct {
	reason    string
	message   string
	retryable bool
	cause     error
	// executorIneligible marks a route skipped because its executor
	// definitely cannot run the recipe, so nothing was attempted there.
	// combineTransportErrorsV3 lets an attempted route's verdict win over it.
	executorIneligible bool
	// nodeStartConflict marks a mount refusal from /transcode/start
	// that changing the tone-map mode cannot resolve.
	nodeStartConflict bool
	// attemptPersisted marks a failure raised after the attempt record was
	// saved, when the playback attempt ID can no longer start another route.
	attemptPersisted bool
	// routePreparation marks a failure to prepare the selected route's
	// transport, as opposed to a refusal of the whole playback.
	routePreparation bool
	// dependencyUnavailable marks a failure whose cause is a dependency that
	// is temporarily down. A start answers it with a 503 and no stored decision.
	dependencyUnavailable bool
	// routeRefusal marks the refusal of a route decision that selected nothing
	// (routeRefusalV3), as opposed to a failure to prepare a route it selected.
	routeRefusal bool
}

// routeRefusalV3 is the failure of a route decision that selected nothing. A
// device whose direct state could not be read counts as direct_only, so when
// that leaves the request no legal route, the state store's failure is the
// cause, not the operator's policy or the proxy pool: a temporary dependency
// failure.
func routeRefusalV3(ctx context.Context, outcome noderouting.Outcome) *transportErrorV3 {
	if d := directRequestFromContext(ctx); d != nil && d.unreadable && outcome == noderouting.OutcomePolicyUnsatisfied {
		return &transportErrorV3{
			reason: codeInternalError, message: "The device's connection state is temporarily unavailable.",
			retryable: true, dependencyUnavailable: true, routeRefusal: true,
		}
	}
	return &transportErrorV3{
		reason: string(outcome), message: "No playback route satisfies the configured policy and current node availability.",
		retryable: outcome == noderouting.OutcomeCapacityUnavailable, routeRefusal: true,
	}
}

// dependencyUnavailableErrorV3 is the 503 a playback request answers when the
// state it needs is temporarily unreadable. No decision is stored for it, so the
// same request runs again once the dependency answers, and Retry-After tells
// the client when to ask.
func dependencyUnavailableErrorV3(message string) *PlaybackOperationError {
	err := playbackOperationError(http.StatusServiceUnavailable, "dependency_unavailable", message)
	err.RetryAfter = directconn.RetryAfterSeconds
	return err
}

func subtitleArtifactErrorV3(message string, cause error) *transportErrorV3 {
	return &transportErrorV3{
		reason:    subtitleUnavailableReasonV3,
		message:   message,
		retryable: errors.Is(cause, errSubtitleStoreUnavailableV3),
		cause:     cause,
	}
}

func wrapSubtitleStoreErrorV3(err error) error {
	return fmt.Errorf("%w: %w", errSubtitleStoreUnavailableV3, err)
}

type v3ReplanLock struct {
	gate *semaphore.Weighted
	refs int
}

type v3EventRate struct {
	windowStart time.Time
	count       int
}

type replacementAdmissionCheckerV3 interface {
	CheckReplacementAllowed(context.Context, string, playback.PlayMethod, bool) error
}

type replacementReservationCancellerV3 interface {
	CancelReplacementReservation(string)
}

type replacementDeadlineV3 interface {
	ReplacementDeadline(string) time.Time
}

type replacementStateManagerV3 interface {
	ApplyReplacement(string, playback.SessionReplacement) (playback.SessionReplacementRollback, error)
	RollbackReplacement(string, playback.SessionReplacementRollback) error
}

type sessionReservationReleaserV3 interface {
	ReleaseSession(string)
}

// sessionProxyReservationReleaserV3 gives back only the proxy half of a node
// reservation, for a start that keeps its transcode node but publishes a URL the
// planned proxy does not serve. Optional: a planner without the method simply
// keeps the whole reservation until it ages out. *nodepool.Planner implements it.
type sessionProxyReservationReleaserV3 interface {
	ReleaseSessionProxy(string)
}

func (e *transportErrorV3) Error() string {
	if e.cause != nil {
		return e.reason + ": " + e.cause.Error()
	}
	return e.reason
}

func (h *PlaybackHandler) transformationRegistryV3(ctx context.Context) *playback.TransformationRegistryV3 {
	registry, _ := h.probedTransformationRegistryV3(ctx)
	return registry
}

// probedTransformationRegistryV3 also returns the error of a probe that just
// failed. That probe's registry reports what it couldn't read as unavailable,
// which a later probe may clear.
func (h *PlaybackHandler) probedTransformationRegistryV3(ctx context.Context) (*playback.TransformationRegistryV3, error) {
	h.v3RegistryMu.Lock()
	defer h.v3RegistryMu.Unlock()
	if !h.v3Registry.NeedsRefresh(time.Now()) {
		return h.v3Registry, nil
	}
	probe := playback.ProbeTransformationRegistryWithToneMapV3Result
	if h.v3RegistryProbe != nil {
		probe = h.v3RegistryProbe
	}
	registry, err := probe(context.WithoutCancel(ctx), h.playbackConfig().FFmpegPath, nil)
	if err == nil {
		h.v3Registry = registry
	}
	return registry, err
}

// localToneMapCapabilitiesV3 returns the validated routes and pending checks
// for the current local FFmpeg, backend, and device configuration.
func (h *PlaybackHandler) localToneMapCapabilitiesV3(ctx context.Context) (tonemap.ProbeResult, error) {
	cfg := h.playbackConfig()
	ffmpegPath := playback.ResolveFFmpegPath(cfg.FFmpegPath)
	hwDevice := strings.TrimSpace(cfg.HWDevice)
	resolved := playback.ResolveHWAccelWithFFmpegContext(ctx, cfg.HWAccel, cfg.FFmpegPath, hwDevice)
	if err := ctx.Err(); err != nil {
		return tonemap.ProbeResult{}, err
	}
	probe := tonemap.ProbeAvailable
	if h.v3ToneMapProbe != nil {
		probe = h.v3ToneMapProbe
	}
	result, err := probe(ctx, ffmpegPath, resolved, playback.ToneMapProbeDevice(hwDevice, resolved))
	return result.Clone(), err
}

func (h *PlaybackHandler) localToneMapCapabilitiesForTransportV3(ctx context.Context) (tonemap.ProbeResult, error) {
	probeCtx, cancel := context.WithTimeout(ctx, h.localToneMapProbeTimeoutV3())
	defer cancel()
	return h.localToneMapCapabilitiesV3(probeCtx)
}

func (h *PlaybackHandler) localToneMapProbeTimeoutV3() time.Duration {
	cfg := h.playbackConfig()
	// The whole read, not its tone-map half: localToneMapCapabilitiesV3 resolves
	// the backend first, and on Linux that is a full hardware walk whose cost
	// scales with the configured device set.
	return playback.CapabilityEndpointTimeout(cfg.HWAccel, cfg.HWDevice)
}

// remoteToneMapProbeTimeoutV3 returns how long to allow one capability read of
// a node, from the budget that node last advertised.
//
// The budget is kept apart from the inventory because it describes the node
// rather than its hardware, and the two are invalidated for different reasons.
// An acceleration change makes the inventory wrong and the matrix cold — which
// is exactly when the next read is slowest — while how long that node takes to
// answer has not changed. Storing them together meant an invalidation dropped
// the budget with the inventory and the refresh it triggered fell back to two
// minutes, short of the ~151 seconds a two-device node legitimately asks for,
// so protocol-v3 planning lost its inventory precisely after an invalidation.
func (h *PlaybackHandler) remoteToneMapProbeTimeoutV3(nodeURL string) time.Duration {
	nodeURL = nodepool.NormalizeNodeURL(nodeURL)
	h.v3NodeCapabilitiesMu.Lock()
	budget := h.v3NodeProbeBudgets[nodeURL]
	h.v3NodeCapabilitiesMu.Unlock()
	// Never less than what this node currently describes, whatever was learned
	// from it before.
	//
	// A learned budget is kept across invalidations on purpose — an invalidation
	// is the moment the next read is coldest and slowest, so dropping the budget
	// with the inventory would fall back to a figure short of what the node
	// needs. But a per-node policy edit invalidates through the same path, and
	// widening hw_device_override is precisely a change that makes the learned
	// number too small: the node reloads, walks four devices instead of one, and
	// gets canceled at the one-device deadline. Nothing recovers from that on its
	// own, because a budget is only ever learned from a read that completes.
	if cold := h.coldNodeProbeTimeoutV3(nodeURL); cold > budget {
		return cold
	}
	return budget
}

// coldNodeProbeTimeoutV3 prices one capability read of a node this process has
// not read successfully yet, from that node rather than from a cluster-wide
// guess. Without a pooled record — a planner that cannot look nodes up, or a
// URL that is no longer in the pool — the cluster's own policy is the closest
// description available.
func (h *PlaybackHandler) coldNodeProbeTimeoutV3(nodeURL string) time.Duration {
	cfg := h.playbackConfig()
	var node *nodepool.Node
	if lookup, ok := h.NodePlanner.(transcodeNodeLookupV3); ok {
		if found, ok := lookup.TranscodeNodeByURL(nodeURL); ok {
			node = found
		}
	}
	if node == nil {
		if lookup, ok := h.NodePlanner.(proxyNodeLookupV3); ok {
			if found, ok := lookup.ProxyNodeByURL(nodeURL); ok {
				node = found
			}
		}
	}
	return playback.ColdCapabilityRequestTimeout(
		node.StoredCapabilities(),
		node.EffectiveHWAccel(cfg.HWAccel),
		node.EffectiveHWDevice(cfg.HWDevice),
		remoteNodeProbeFallbackTimeout,
	)
}

// transcodeNodeLookupV3 resolves the pooled record behind a transcode node URL,
// which carries that node's stored capability report and its acceleration
// override. Optional, like the planner itself: without it this path falls back
// to the cluster-wide setting. *nodepool.Planner implements it.
type transcodeNodeLookupV3 interface {
	TranscodeNodeByURL(nodeURL string) (*nodepool.Node, bool)
}

type proxyNodeLookupV3 interface {
	ProxyNodeByURL(nodeURL string) (*nodepool.Node, bool)
}

// rememberNodeProbeBudgetV3 records what a node says its capability read costs.
// Callers must hold v3NodeCapabilitiesMu.
func (h *PlaybackHandler) rememberNodeProbeBudgetLockedV3(nodeURL string, budget time.Duration) {
	if budget <= 0 {
		return
	}
	if h.v3NodeProbeBudgets == nil {
		h.v3NodeProbeBudgets = make(map[string]time.Duration)
	}
	h.v3NodeProbeBudgets[nodeURL] = budget
}

func (h *PlaybackHandler) toneMapPlanningTimeoutV3(localFallbackAllowed bool) time.Duration {
	if localFallbackAllowed {
		return v3NodeCapabilityPlanTimeout
	}
	return remoteNodeProbeFallbackTimeout
}

// remoteTransformationsV3 is the transport-time capability lookup for a
// selected node of kind target. It never trusts memoized failures: those may
// be planning deadlines far shorter than this path's fetch budget, and
// rejecting the already-selected node on a stale planning timeout would fail a
// start the fetch could still validate.
func (h *PlaybackHandler) remoteTransformationsV3(ctx context.Context, target nodeauth.Target, nodeURL string) ([]playback.TransformationV3, error) {
	return h.lookupRemoteTransformationsV3(ctx, target, nodeURL, false)
}

// lookupRemoteTransformationsV3 returns a node's cached or freshly fetched transformation inventory.
func (h *PlaybackHandler) lookupRemoteTransformationsV3(ctx context.Context, target nodeauth.Target, nodeURL string, honorCachedFailure bool) ([]playback.TransformationV3, error) {
	entry, err := h.lookupRemoteCapabilitiesV3(ctx, target, nodeURL, honorCachedFailure)
	if err != nil {
		return nil, err
	}
	return append([]playback.TransformationV3(nil), entry.transformations...), nil
}

// lookupRemoteCapabilitiesV3 fetches and jointly caches a node's transformation
// and tone-map inventory, optionally reusing short-lived fetch failures.
//
// target is the kind of worker the caller holds nodeURL as: a proxy from the
// proxy pool or a route's proxy, a transcode node otherwise. It is never
// derived from the URL, since that is what decides which node's key signs the
// request.
func (h *PlaybackHandler) lookupRemoteCapabilitiesV3(ctx context.Context, target nodeauth.Target, nodeURL string, honorCachedFailure bool) (v3NodeCapabilityCache, error) {
	// Canonical here and in RefreshNodeCapabilitiesV3, which are the two ways
	// into these maps; everything below is reached from one of them and so is
	// already keyed the same way.
	nodeURL = nodepool.NormalizeNodeURL(nodeURL)
	key := v3NodeCapabilityKey{target: target, url: nodeURL}
	now := time.Now()
	h.v3NodeCapabilitiesMu.Lock()
	entry, ok := h.v3NodeCapabilities[key]
	h.v3NodeCapabilitiesMu.Unlock()
	if ok && now.Before(entry.expiresAt) {
		if entry.err == nil {
			return entry, nil
		}
		if honorCachedFailure {
			return v3NodeCapabilityCache{}, entry.err
		}
	}
	if ok && entry.err == nil && honorCachedFailure {
		// A successful inventory is safe for planning after its freshness window:
		// transport-time validation still refreshes before relying on it, while
		// planning can use the stale snapshot and refresh behind the request. This
		// keeps sparse traffic from paying a multi-second node probe every minute.
		h.refreshRemoteCapabilitiesV3(key)
		return entry, nil
	}
	return h.loadRemoteCapabilitiesV3(ctx, key)
}

func (h *PlaybackHandler) loadRemoteCapabilitiesV3(ctx context.Context, key v3NodeCapabilityKey) (v3NodeCapabilityCache, error) {
	if err := ctx.Err(); err != nil {
		return v3NodeCapabilityCache{}, err
	}

	// Coalesce concurrent capability fetches for the same node and invalidation
	// generation so bursts of starts never stampede /hw-capabilities.
	//
	// The shared fetch belongs to no single caller. Each waiter still stops at
	// its own deadline below, but a planning caller's short deadline or a
	// disconnected client must not fail the transport-time callers that joined
	// it, nor land in the failure cache as the node's answer.
	// fetchRemoteCapabilitiesOnceV3 bounds each attempt with the node's own
	// probe budget.
	fetchCtx := context.WithoutCancel(ctx)
	flightKey := fmt.Sprintf("%d|%s|%d", key.target, key.url, h.nodeCapabilityInvalidationsV3(key.url))
	ch := h.v3NodeCapFlight.DoChan(flightKey, func() (result any, err error) {
		// DoChan re-panics on a goroutine of its own, where no recoverer
		// runs; turn a panic into this fetch's error instead.
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("node capability fetch panicked: %v", recovered)
			}
		}()
		// A flight that finished between this caller's cache read and DoChan
		// has already stored a fresh answer; use it instead of probing again.
		h.v3NodeCapabilitiesMu.Lock()
		current, currentOK := h.v3NodeCapabilities[key]
		h.v3NodeCapabilitiesMu.Unlock()
		now := time.Now()
		if currentOK && current.err == nil && now.Before(current.expiresAt) && !current.toneMapRetryDue(now) {
			return current, nil
		}
		return h.fetchRemoteCapabilitiesOnceV3(fetchCtx, key)
	})
	select {
	case <-ctx.Done():
		return v3NodeCapabilityCache{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return v3NodeCapabilityCache{}, res.Err
		}
		val, ok := res.Val.(v3NodeCapabilityCache)
		if !ok {
			return v3NodeCapabilityCache{}, errors.New("unexpected capability cache result type")
		}
		return val, nil
	}
}

func (h *PlaybackHandler) fetchRemoteCapabilitiesOnceV3(ctx context.Context, key v3NodeCapabilityKey) (v3NodeCapabilityCache, error) {
	target := key.target
	nodeURL := key.url

	// An invalidation landing mid-fetch means the report this probe is about to
	// return describes the node as it was, not as it is — and this caller is
	// about to select transformations and a tone-map executor from it. Re-probe
	// rather than plan on it.
	//
	// Bounded at two attempts, and the second result is used even if it is
	// overtaken too. Failing the request instead would be worse than a slightly
	// stale inventory: most hash changes are not "the hardware went away" — a
	// driver update, a new identity field, a raised probe budget all move it —
	// so refusing would reject playback that the report in hand describes
	// perfectly well, and on a single-transcode-node deployment there is nothing
	// to fall back to. A node changing faster than two probes can read it is a
	// different problem, and one this path cannot fix by failing.
	var (
		info        playback.HWAccelInfo
		err         error
		completedAt time.Time
		overtaken   bool
	)
	for attempt := range v3CapabilityFetchAttempts {
		// Snapshot the invalidation count before probing: anything this fetch
		// learns describes the node as it was when the request left.
		invalidations := h.nodeCapabilityInvalidationsV3(nodeURL)
		requestCtx, cancel := context.WithTimeout(ctx, h.remoteToneMapProbeTimeoutV3(nodeURL))
		info, err = fetchRemoteNodeCapabilities(requestCtx, target, nodeURL, h.NodeKeys)
		cancel()
		nodepool.ReportConnectFailure(h.NodePlanner, nodeURL, err)
		completedAt = time.Now()
		overtaken = h.nodeCapabilityInvalidationsV3(nodeURL) != invalidations
		if !overtaken || attempt+1 == v3CapabilityFetchAttempts {
			break
		}
	}

	if err != nil {
		h.v3NodeCapabilitiesMu.Lock()
		if h.v3NodeCapabilities == nil {
			h.v3NodeCapabilities = make(map[v3NodeCapabilityKey]v3NodeCapabilityCache)
		}
		if overtaken {
			h.v3NodeCapabilitiesMu.Unlock()
			return v3NodeCapabilityCache{}, err
		}
		if current, currentOK := h.v3NodeCapabilities[key]; currentOK && current.err == nil && completedAt.Before(current.expiresAt) {
			if current.toneMapRetryDue(completedAt) {
				// Back off the failed retry without extending the report.
				current.toneMapRetryAt = completedAt.Add(v3NodeCapabilityErrorTTL)
				h.v3NodeCapabilities[key] = current
			}
			h.v3NodeCapabilitiesMu.Unlock()
			return current, nil
		}
		h.v3NodeCapabilities[key] = v3NodeCapabilityCache{err: err, expiresAt: completedAt.Add(v3NodeCapabilityErrorTTL)}
		h.v3NodeCapabilitiesMu.Unlock()
		return v3NodeCapabilityCache{}, err
	}
	entry := v3NodeCapabilityCache{
		transformations:     append([]playback.TransformationV3(nil), info.Transformations...),
		transportFeatures:   append([]string(nil), info.TransportFeatures...),
		toneMapCapabilities: info.ToneMapProbe(),
		expiresAt:           completedAt.Add(v3NodeCapabilityTTL),
	}
	if entry.toneMapCapabilities.VulkanTimedOut() {
		// Remux and other validated features keep their normal lifetime.
		entry.toneMapRetryAt = completedAt.Add(v3NodeCapabilityErrorTTL)
	}
	h.v3NodeCapabilitiesMu.Lock()
	// Recorded even when the entry below is discarded as overtaken: what the
	// node says its read costs is true regardless of whether this particular
	// answer is still current.
	h.rememberNodeProbeBudgetLockedV3(nodeURL,
		playback.NormalizeProbeRequestTimeout(info.ProbeRequestTimeoutMillis, remoteNodeProbeFallbackTimeout))
	if overtaken {
		// Still overtaken after the retry. Hand the result to this caller, which
		// has nothing better, but leave the cache empty so the next lookup
		// re-probes instead of serving it for a full TTL to everyone else.
		h.v3NodeCapabilitiesMu.Unlock()
		return entry, nil
	}
	if h.v3NodeCapabilities == nil {
		h.v3NodeCapabilities = make(map[v3NodeCapabilityKey]v3NodeCapabilityCache)
	}
	h.v3NodeCapabilities[key] = entry
	h.v3NodeCapabilitiesMu.Unlock()
	return entry, nil
}

// v3CapabilityFetchAttempts is how many times one lookup will re-probe a node
// whose capabilities changed while it was being read.
const v3CapabilityFetchAttempts = 2

func (h *PlaybackHandler) nodeCapabilityInvalidationsV3(nodeURL string) uint64 {
	h.v3NodeCapabilitiesMu.Lock()
	defer h.v3NodeCapabilitiesMu.Unlock()
	return h.v3NodeCapabilityInvalidations[nodeURL]
}

// RefreshNodeCapabilitiesV3 discards one node's cached capability inventory and
// re-probes it in the background. It exists for the node health sweep, which
// learns from a node's advertised capability hash that its hardware changed
// long before this cache's freshness window would expire — and a cache that
// outlives the hardware it describes plans transcodes onto a GPU that is gone.
//
// The sweep names the node by URL alone, so every inventory cached for that URL
// is dropped, and each one that was cached or being refreshed is re-probed as
// the kind of worker it was fetched from. A URL nothing has asked about has no
// inventory to correct; its first lookup reads it fresh.
func (h *PlaybackHandler) RefreshNodeCapabilitiesV3(nodeURL string) {
	if h == nil || nodeURL == "" {
		return
	}
	// Every map here is keyed by the node's canonical address. This entry point
	// is reached from the admin route with the URL exactly as the row stores it,
	// which may carry a trailing slash the pools have already dropped — and then
	// the entry this deletes is not the entry planning reads, so a node keeps
	// serving the backend it was just moved off until the old key expires.
	nodeURL = nodepool.NormalizeNodeURL(nodeURL)
	var claimed []v3NodeCapabilityKey
	h.v3NodeCapabilitiesMu.Lock()
	if h.v3NodeCapabilityInvalidations == nil {
		h.v3NodeCapabilityInvalidations = make(map[string]uint64)
	}
	// Bumping the count is what makes the delete stick. A refresh already in
	// flight fetched this node before its hardware changed, so it must neither
	// re-install its answer over this delete nor be mistaken for the re-probe
	// this invalidation is owed.
	h.v3NodeCapabilityInvalidations[nodeURL]++
	for _, target := range []nodeauth.Target{nodeauth.TargetTranscode, nodeauth.TargetProxy} {
		key := v3NodeCapabilityKey{target: target, url: nodeURL}
		_, cached := h.v3NodeCapabilities[key]
		_, refreshing := h.v3NodeCapabilityRefresh[key]
		delete(h.v3NodeCapabilities, key)
		// A refresh in flight sees the count move and repeats on its own.
		if cached && !refreshing && h.claimCapabilityRefreshLockedV3(key) {
			claimed = append(claimed, key)
		}
	}
	h.v3NodeCapabilitiesMu.Unlock()
	for _, key := range claimed {
		h.runCapabilityRefreshV3(key)
	}
}

func (h *PlaybackHandler) refreshRemoteCapabilitiesV3(key v3NodeCapabilityKey) {
	if h == nil || key.url == "" {
		return
	}
	h.v3NodeCapabilitiesMu.Lock()
	claimed := h.claimCapabilityRefreshLockedV3(key)
	h.v3NodeCapabilitiesMu.Unlock()
	if claimed {
		h.runCapabilityRefreshV3(key)
	}
}

// claimCapabilityRefreshLockedV3 takes the inventory's single background-refresh
// slot. The caller must hold v3NodeCapabilitiesMu: taking the slot under the
// same lock as the invalidation counter is what guarantees that an invalidation
// either starts a refresh or is seen by the one already running.
func (h *PlaybackHandler) claimCapabilityRefreshLockedV3(key v3NodeCapabilityKey) bool {
	if _, inFlight := h.v3NodeCapabilityRefresh[key]; inFlight {
		return false
	}
	if h.v3NodeCapabilityRefresh == nil {
		h.v3NodeCapabilityRefresh = make(map[v3NodeCapabilityKey]struct{})
	}
	h.v3NodeCapabilityRefresh[key] = struct{}{}
	return true
}

// runCapabilityRefreshV3 probes one inventory in the background until its
// result is current: a probe that an invalidation overtook was discarded, so it
// repeats rather than leave the cache empty until the next viewer pays for a
// probe.
func (h *PlaybackHandler) runCapabilityRefreshV3(key v3NodeCapabilityKey) {
	nodeURL := key.url
	go func() {
		for {
			invalidations := h.nodeCapabilityInvalidationsV3(nodeURL)
			ctx, cancel := context.WithTimeout(context.Background(), h.remoteToneMapProbeTimeoutV3(nodeURL))
			_, err := h.loadRemoteCapabilitiesV3(ctx, key)
			cancel()
			if err != nil {
				slog.Debug("protocol v3 background node capability refresh failed", "component", "api", "node", logredact.SanitizeURL(nodeURL), "error", err)
			}
			h.v3NodeCapabilitiesMu.Lock()
			current := h.v3NodeCapabilityInvalidations[nodeURL] == invalidations
			if current {
				delete(h.v3NodeCapabilityRefresh, key)
			}
			h.v3NodeCapabilitiesMu.Unlock()
			if current {
				return
			}
		}
	}()
}

// StartCapabilityWarmupV3 moves local and pooled-node capability discovery off
// the first viewer's start request. It is best effort: failed probes remain
// retryable through the ordinary lookup path and never prevent API startup.
func (h *PlaybackHandler) StartCapabilityWarmupV3(ctx context.Context) {
	if h == nil || ctx == nil {
		return
	}
	go h.warmPlaybackCapabilitiesV3(ctx)
}

func (h *PlaybackHandler) warmPlaybackCapabilitiesV3(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, remoteNodeProbeFallbackTimeout)
	defer cancel()
	_ = h.transformationRegistryV3(ctx)

	settings := h.plannerSettingsV3(ctx)
	policy := tonemap.NewPolicy(settings.HardwareToneMapEnabled, settings.SoftwareToneMapEnabled)
	if policy != tonemap.PolicyNone {
		if _, err := h.localToneMapCapabilitiesV3(ctx); err != nil {
			slog.DebugContext(ctx, "protocol v3 local capability warmup failed", "component", "api", "error", err)
		}
	}
	// Keep ordinary SDR playback warm independently of the tone-map probe: its
	// smoke graph has different filters and may already be satisfied by cache.
	cfg := h.playbackConfig()
	if err := playback.WarmHardwareEncoder(ctx, cfg.FFmpegPath, cfg.HWAccel, cfg.HWDevice, cfg.TranscodePreset); err != nil {
		slog.DebugContext(ctx, "protocol v3 hardware encoder warmup failed", "component", "api", "error", err)
	}
	var targets []v3NodeCapabilityKey
	if enumerator, ok := h.NodePlanner.(transcodeNodeEnumeratorV3); ok {
		for _, nodeURL := range enumerator.TranscodeNodeURLs() {
			targets = append(targets, v3NodeCapabilityKey{target: nodeauth.TargetTranscode, url: nodeURL})
		}
	}
	if proxyEnumerator, ok := h.NodePlanner.(proxyNodeEnumeratorV3); ok {
		for _, nodeURL := range proxyEnumerator.ProxyNodeURLs() {
			targets = append(targets, v3NodeCapabilityKey{target: nodeauth.TargetProxy, url: nodeURL})
		}
	}
	workerCount := min(playbackCapabilityWarmupWorkersV3, len(targets))
	if workerCount == 0 {
		return
	}
	jobs := make(chan v3NodeCapabilityKey)
	var group sync.WaitGroup
	group.Add(workerCount)
	for range workerCount {
		go func() {
			defer group.Done()
			for job := range jobs {
				if _, err := h.lookupRemoteCapabilitiesV3(ctx, job.target, job.url, false); err != nil {
					slog.DebugContext(ctx, "protocol v3 node capability warmup failed", logComponentKey, "api", "target", job.target, "node", logredact.SanitizeURL(job.url), "error", err)
				}
			}
		}()
	}
	for _, job := range targets {
		select {
		case jobs <- job:
		case <-ctx.Done():
			close(jobs)
			group.Wait()
			return
		}
	}
	close(jobs)
	group.Wait()
}

// remoteToneMapCapabilitiesV3 reads the transcode node's inventory. Planning
// passes no mode and can use a stale report. A transport requires an unexpired
// report but only waits on a Vulkan retry for the specific route it needs.
func (h *PlaybackHandler) remoteToneMapCapabilitiesV3(ctx context.Context, nodeURL string, mode tonemap.Mode, kind tonemap.SourceKind) (tonemap.ProbeResult, error) {
	entry, err := h.lookupRemoteCapabilitiesV3(ctx, nodeauth.TargetTranscode, nodeURL, mode == "")
	if err == nil && entry.toneMapRetryDue(time.Now()) {
		key := v3NodeCapabilityKey{target: nodeauth.TargetTranscode, url: nodepool.NormalizeNodeURL(nodeURL)}
		if entry.toneMapCapabilities.ExecutorPending(mode, kind) {
			entry, err = h.loadRemoteCapabilitiesV3(ctx, key)
		} else {
			h.refreshRemoteCapabilitiesV3(key)
		}
	}
	if err != nil {
		return tonemap.ProbeResult{}, err
	}
	return entry.toneMapCapabilities.Clone(), nil
}

// transcodeNodeEnumeratorV3 exposes the pooled transcode nodes whose
// advertised transformations widen HLS planning; *nodepool.Planner implements
// it.
type transcodeNodeEnumeratorV3 interface {
	TranscodeNodeURLs() []string
}

// transcodeNodeURLsForNewPlanV3 lists the pooled transcode nodes whose
// capabilities a new plan may count. A draining node refuses every new v3
// transport, so it is left out when the planner can tell; it keeps serving the
// transports it already runs.
func transcodeNodeURLsForNewPlanV3(enumerator transcodeNodeEnumeratorV3) []string {
	if newWork, ok := enumerator.(interface{ TranscodeNodeURLsForNewWork() []string }); ok {
		return newWork.TranscodeNodeURLsForNewWork()
	}
	return enumerator.TranscodeNodeURLs()
}

// proxyNodeEnumeratorV3 is the proxy-pool counterpart, letting identity
// planning narrow selection to proxies that can execute the plan's recipe.
type proxyNodeEnumeratorV3 interface {
	ProxyNodeURLs() []string
}

// proxyEgressOriginsAvailableV3 reports whether this deployment can actually
// send an authorized-origins attempt to a proxy. A planner that cannot
// enumerate proxies counts as none: the escalation this gates exists precisely
// for the case where identity work has no executor, and assuming an origin the
// server cannot name would leave the attempt with nowhere to run. An unusable
// grant store counts as none for the same reason — a proxy origin serves only
// from a stored grant, so without one no proxy URL is publishable by this
// process, ever.
//
// The distinction this preserves is between "not right now" and "not ever". A
// configured-but-currently-ineligible proxy (saturated, unhealthy, cannot run
// the recipe) deliberately still suppresses escalation: that attempt gets the
// same retryable capacity_unavailable a legacy attempt gets, and retrying is
// the correct response. Only a deployment that cannot do proxy egress at all —
// no proxies in the pool, or no grant store to authorize one with — escalates
// to HLS.
func (h *PlaybackHandler) proxyEgressOriginsAvailableV3() bool {
	if h == nil || h.NodePlanner == nil {
		return false
	}
	if h.ProxyGrantStore == nil || !h.ProxyGrantStore.Enabled() {
		return false
	}
	enumerator, ok := h.NodePlanner.(proxyNodeEnumeratorV3)
	return ok && len(enumerator.ProxyNodeURLs()) > 0
}

// hlsToneMapCapabilityInventoryV3 separates locally executable tone-map
// capabilities from the union advertised by local and pooled-node executors.
type hlsToneMapCapabilityInventoryV3 struct {
	local                    tonemap.Capabilities
	union                    tonemap.ProbeResult
	localTranscodeFallbackOK bool
}

// localHLSExecutionRegistryV3 returns the transformations this API process can
// execute for an HLS delivery. Tone mapping is added only when local execution
// is allowed, the administrator permits a mode, and the configured FFmpeg and
// device have validated an executor in that mode. Planning and transport-time
// validation must share this view or a locally planned recipe can be rejected
// before FFmpeg starts.
func (h *PlaybackHandler) localHLSExecutionRegistryV3(ctx context.Context, mode tonemap.Mode) (*playback.TransformationRegistryV3, tonemap.ProbeResult, error) {
	settings := h.plannerSettingsV3(ctx)
	policy := tonemap.NewPolicy(settings.HardwareToneMapEnabled, settings.SoftwareToneMapEnabled)
	if !policy.Allows(mode) || !localHLSVideoRouteAllowedV3(ctx, h.playbackRoutingPolicyForContextV3(ctx)) {
		return h.transformationRegistryV3(ctx), tonemap.ProbeResult{}, nil
	}
	probe, err := h.localToneMapCapabilitiesForTransportV3(ctx)
	if err != nil {
		return nil, tonemap.ProbeResult{}, err
	}
	inventory := hlsToneMapCapabilityInventoryV3{localTranscodeFallbackOK: true, local: probe.Capabilities}
	return h.localHLSExecutionRegistryWithInputsV3(ctx, settings, inventory), probe, nil
}

// localHLSExecutionRegistryWithInputsV3 builds the local HLS execution
// registry from one consistent settings and capability snapshot.
func (h *PlaybackHandler) localHLSExecutionRegistryWithInputsV3(
	ctx context.Context,
	settings playback.PlannerSettingsV3,
	inventory hlsToneMapCapabilityInventoryV3,
) *playback.TransformationRegistryV3 {
	local := h.transformationRegistryV3(ctx)
	policy := tonemap.NewPolicy(settings.HardwareToneMapEnabled, settings.SoftwareToneMapEnabled)
	if policy == tonemap.PolicyNone || !inventory.localTranscodeFallbackOK {
		return local
	}
	capabilityAvailable := false
	for _, capability := range inventory.local {
		if policy.Allows(capability.Mode) && len(capability.SourceKinds) > 0 {
			capabilityAvailable = true
			break
		}
	}
	if capabilityAvailable {
		local = local.WithAdvertised([]playback.TransformationV3{{
			Name: playback.TransformationHDRToSDRToneMapV3, Executor: playback.ExecutorServerV3,
			RecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3,
		}})
	}
	return local
}

// progressiveRemuxPlanningRegistryWithInputsV3 reports only the remux
// transformations executable by policy-eligible progressive routes. The API
// proxy, and transcode pools are admitted only when policy leaves a legal
// progressive route through that executor.
func (h *PlaybackHandler) progressiveRemuxPlanningRegistryWithInputsV3(
	ctx context.Context,
	local *playback.TransformationRegistryV3,
	proxyAllowed bool,
) *playback.TransformationRegistryV3 {
	local = local.OnlyAdvertised(progressiveRemuxTransformationsV3(local.Advertised()))
	localAllowed, proxyExecutionAllowed, transcodeExecutionAllowed := progressiveRemuxExecutorAvailabilityV3(
		ctx, h.playbackRoutingPolicyForContextV3(ctx), proxyAllowed,
	)
	var merged []playback.TransformationV3
	if proxyExecutionAllowed {
		if enumerator, ok := h.NodePlanner.(proxyNodeEnumeratorV3); ok {
			for _, transformations := range h.pooledNodeTransformationsV3(ctx, nodeauth.TargetProxy, enumerator.ProxyNodeURLs()) {
				merged = append(merged, progressiveRemuxTransformationsV3(transformations)...)
			}
		}
	}
	if transcodeExecutionAllowed && h.NodeRecipeStore != nil && h.NodeRecipeStore.Enabled() &&
		h.progressiveRemuxRelayAvailableV3(ctx) {
		if enumerator, ok := h.NodePlanner.(transcodeNodeEnumeratorV3); ok {
			for _, entry := range h.pooledNodeCapabilitiesV3(ctx, nodeauth.TargetTranscode, transcodeNodeURLsForNewPlanV3(enumerator)) {
				if slices.Contains(entry.transportFeatures, playback.TransportFeatureProgressiveRemuxExecutionV1) {
					merged = append(merged, progressiveRemuxTransformationsV3(entry.transformations)...)
				}
			}
		}
	}
	if !localAllowed {
		return local.OnlyAdvertised(merged)
	}
	return local.WithAdvertised(merged)
}

func (h *PlaybackHandler) progressiveRemuxRelayAvailableV3(ctx context.Context) bool {
	enumerator, ok := h.NodePlanner.(proxyNodeEnumeratorV3)
	if !ok {
		return false
	}
	for _, entry := range h.pooledNodeCapabilitiesV3(ctx, nodeauth.TargetProxy, enumerator.ProxyNodeURLs()) {
		if slices.Contains(entry.transportFeatures, playback.TransportFeatureProgressiveRemuxRelayV1) {
			return true
		}
	}
	return false
}

func progressiveRemuxTransformationsV3(transformations []playback.TransformationV3) []playback.TransformationV3 {
	result := make([]playback.TransformationV3, 0, len(transformations))
	for _, transformation := range transformations {
		name := strings.TrimSpace(transformation.Name)
		if strings.EqualFold(name, playback.TransformationAudioToAACV3) ||
			strings.EqualFold(name, playback.TransformationServerDV7HDR10V3) {
			result = append(result, transformation)
		}
	}
	return result
}

func progressiveRemuxExecutorAvailabilityV3(ctx context.Context, policy config.PlaybackRoutingPolicy, proxyAllowed bool) (bool, bool, bool) {
	routes, err := routeCandidatesV3(ctx, noderouting.Request{
		Workload: noderouting.WorkloadRemux, Delivery: noderouting.DeliveryProgressiveRemux,
		Policy: policy, ProxyAllowed: proxyAllowed,
	})
	if err != nil {
		return false, false, false
	}
	var localAllowed, proxyExecutionAllowed, transcodeExecutionAllowed bool
	for _, candidate := range routes.Candidates {
		localAllowed = localAllowed || candidate.Execution == noderouting.ExecutionAPI
		proxyExecutionAllowed = proxyExecutionAllowed || candidate.Execution == noderouting.ExecutionProxy
		transcodeExecutionAllowed = transcodeExecutionAllowed || candidate.Execution == noderouting.ExecutionTranscode
	}
	return localAllowed, proxyExecutionAllowed, transcodeExecutionAllowed
}

// hlsPlanningRegistryWithInputsForClientV3 keeps transformation availability
// inside both the workload's execution boundary and this client's admitted
// egress boundary. The unscoped capability document uses proxyAllowed=true;
// one playback attempt supplies the client's actual proxy support.
func (h *PlaybackHandler) hlsPlanningRegistryWithInputsForClientV3(
	ctx context.Context,
	settings playback.PlannerSettingsV3,
	inventory hlsToneMapCapabilityInventoryV3,
	workload noderouting.Workload,
	proxyAllowed bool,
) *playback.TransformationRegistryV3 {
	local := h.localHLSExecutionRegistryWithInputsV3(ctx, settings, inventory)
	routingPolicy := h.playbackRoutingPolicyForContextV3(ctx)
	localAllowed, workerAllowed := hlsRouteExecutorAvailabilityForClientV3(ctx, workload, routingPolicy, proxyAllowed)
	if !workerAllowed {
		if !localAllowed {
			return local.OnlyAdvertised(nil)
		}
		return local
	}
	enumerator, ok := h.NodePlanner.(transcodeNodeEnumeratorV3)
	if !ok {
		if !localAllowed {
			return local.OnlyAdvertised(nil)
		}
		return local
	}
	nodeURLs := transcodeNodeURLsForNewPlanV3(enumerator)
	if len(nodeURLs) == 0 {
		if !localAllowed {
			return local.OnlyAdvertised(nil)
		}
		return local
	}
	var merged []playback.TransformationV3
	for _, transformations := range h.pooledNodeTransformationsV3(ctx, nodeauth.TargetTranscode, nodeURLs) {
		merged = append(merged, transformations...)
	}
	if !localAllowed {
		return local.OnlyAdvertised(merged)
	}
	return local.WithAdvertised(merged)
}

func localHLSVideoRouteAllowedV3(ctx context.Context, policy config.PlaybackRoutingPolicy) bool {
	return localHLSRouteAllowedV3(ctx, noderouting.WorkloadVideoTranscode, policy)
}

func localHLSRouteAllowedV3(ctx context.Context, workload noderouting.Workload, policy config.PlaybackRoutingPolicy) bool {
	localAllowed, _ := hlsRouteExecutorAvailabilityV3(ctx, workload, policy)
	return localAllowed
}

func hlsRouteExecutorAvailabilityV3(ctx context.Context, workload noderouting.Workload, policy config.PlaybackRoutingPolicy) (bool, bool) {
	return hlsRouteExecutorAvailabilityForClientV3(ctx, workload, policy, true)
}

func hlsRouteExecutorAvailabilityForClientV3(
	ctx context.Context,
	workload noderouting.Workload,
	policy config.PlaybackRoutingPolicy,
	proxyAllowed bool,
) (bool, bool) {
	var delivery noderouting.Delivery
	switch workload {
	case noderouting.WorkloadRemux:
		delivery = noderouting.DeliveryHLSRemux
	case noderouting.WorkloadVideoTranscode:
		delivery = noderouting.DeliveryHLSVideo
	default:
		return false, false
	}
	routes, err := routeCandidatesV3(ctx, noderouting.Request{
		Workload: workload, Delivery: delivery, Policy: policy, ProxyAllowed: proxyAllowed,
	})
	if err != nil {
		return false, false
	}
	var localAllowed, workerAllowed bool
	for _, candidate := range routes.Candidates {
		localAllowed = localAllowed || candidate.Execution == noderouting.ExecutionAPI
		workerAllowed = workerAllowed || candidate.NeedsTranscodeNode()
	}
	return localAllowed, workerAllowed
}

func (h *PlaybackHandler) hlsToneMapCapabilityInventoryForClientV3(
	ctx context.Context,
	proxyAllowed bool,
) (hlsToneMapCapabilityInventoryV3, error) {
	routingPolicy := h.playbackRoutingPolicyForContextV3(ctx)
	localAllowed, workerAllowed := hlsRouteExecutorAvailabilityForClientV3(
		ctx, noderouting.WorkloadVideoTranscode, routingPolicy, proxyAllowed,
	)
	fetchCtx, cancel := context.WithTimeout(ctx, h.toneMapPlanningTimeoutV3(localAllowed))
	defer cancel()

	type capabilityResult struct {
		probe tonemap.ProbeResult
		err   error
	}
	var localResult capabilityResult
	var localWG sync.WaitGroup
	if localAllowed {
		localWG.Add(1)
		go func() {
			defer localWG.Done()
			localResult.probe, localResult.err = h.localToneMapCapabilitiesV3(fetchCtx)
		}()
	}

	var nodeURLs []string
	if enumerator, ok := h.NodePlanner.(transcodeNodeEnumeratorV3); ok && workerAllowed {
		nodeURLs = withoutUnreachableRouteNodesV3(ctx, transcodeNodeURLsForNewPlanV3(enumerator))
	}
	results := make([]capabilityResult, len(nodeURLs))
	var wg sync.WaitGroup
	for i, nodeURL := range nodeURLs {
		wg.Add(1)
		go func(i int, nodeURL string) {
			defer wg.Done()
			remote, err := h.remoteToneMapCapabilitiesV3(fetchCtx, nodeURL, "", "")
			results[i].err = err
			if err != nil {
				slog.DebugContext(ctx, "protocol v3 node tone-map capability unavailable for planning", "component", "api", "node", logredact.SanitizeURL(nodeURL), "error", err)
				return
			}
			results[i].probe = remote
		}(i, nodeURL)
	}
	wg.Wait()
	localWG.Wait()

	inventory := hlsToneMapCapabilityInventoryV3{localTranscodeFallbackOK: localAllowed}
	var probeErr error
	if localAllowed {
		if localResult.err != nil {
			probeErr = errors.Join(probeErr, localResult.err)
		} else {
			inventory.local = localResult.probe.Capabilities
			inventory.union.Merge(localResult.probe)
		}
	}
	for _, remote := range results {
		if remote.err != nil {
			probeErr = errors.Join(probeErr, remote.err)
			continue
		}
		inventory.union.Merge(remote.probe)
	}
	return inventory, probeErr
}

type hlsPlanningSnapshotV3 struct {
	handler             *PlaybackHandler
	ctx                 context.Context
	settings            playback.PlannerSettingsV3
	localRegistry       *playback.TransformationRegistryV3
	proxyAllowed        bool
	needsToneMap        bool
	progressiveOnce     sync.Once
	progressiveRegistry *playback.TransformationRegistryV3
	remuxOnce           sync.Once
	remuxRegistry       *playback.TransformationRegistryV3
	videoOnce           sync.Once
	videoRegistry       *playback.TransformationRegistryV3
	inventoryOnce       sync.Once
	inventory           hlsToneMapCapabilityInventoryV3
	inventoryErr        error
	inventoryResolved   bool
	renditionOnce       sync.Once
	renditionExecutable bool
	remuxRenditionOnce  sync.Once
	remuxRendition      bool
	onDemandOnce        sync.Once
	onDemand            bool
	remuxOnDemandOnce   sync.Once
	remuxOnDemand       bool
}

func (snapshot *hlsPlanningSnapshotV3) subtitleRenditionExecutable() bool {
	snapshot.renditionOnce.Do(func() {
		snapshot.renditionExecutable = snapshot.handler.hlsSubtitleRenditionExecutableV3(snapshot.ctx, snapshot.proxyAllowed, playback.PlayTranscode, false)
	})
	return snapshot.renditionExecutable
}

func (snapshot *hlsPlanningSnapshotV3) remuxSubtitleRenditionExecutable() bool {
	snapshot.remuxRenditionOnce.Do(func() {
		snapshot.remuxRendition = snapshot.handler.hlsSubtitleRenditionExecutableV3(snapshot.ctx, snapshot.proxyAllowed, playback.PlayRemux, false)
	})
	return snapshot.remuxRendition
}

func (snapshot *hlsPlanningSnapshotV3) onDemandSubtitleRenditionsExecutable() bool {
	snapshot.onDemandOnce.Do(func() {
		snapshot.onDemand = snapshot.handler.hlsSubtitleRenditionExecutableV3(snapshot.ctx, snapshot.proxyAllowed, playback.PlayTranscode, true)
	})
	return snapshot.onDemand
}

func (snapshot *hlsPlanningSnapshotV3) remuxOnDemandSubtitleRenditionsExecutable() bool {
	snapshot.remuxOnDemandOnce.Do(func() {
		snapshot.remuxOnDemand = snapshot.handler.hlsSubtitleRenditionExecutableV3(snapshot.ctx, snapshot.proxyAllowed, playback.PlayRemux, true)
	})
	return snapshot.remuxOnDemand
}

// hlsSubtitleRenditionExecutableV3 reports whether a policy-eligible executor
// of an HLS transcode (playMethod PlayTranscode) or HLS copy remux (PlayRemux)
// can emit a subtitle rendition, or on-demand renditions of every text track
// (onDemand): this server, or a pooled transcode node advertising the
// transport features for it. Node selection then admits only capable nodes
// for a plan that carries one (transcodeEligibilityV3).
func (h *PlaybackHandler) hlsSubtitleRenditionExecutableV3(ctx context.Context, proxyAllowed bool, playMethod playback.PlayMethod, onDemand bool) bool {
	workload, features := noderouting.WorkloadVideoTranscode, []string{playback.TransportFeatureHLSSubtitleRenditionV1}
	if playMethod == playback.PlayRemux {
		workload, features = noderouting.WorkloadRemux, []string{playback.TransportFeatureHLSRemuxSubtitleRenditionV1}
	}
	if onDemand {
		features = append(features, playback.TransportFeatureHLSOnDemandSubtitleRenditionsV1)
	}
	localAllowed, workerAllowed := hlsRouteExecutorAvailabilityForClientV3(
		ctx, workload, h.playbackRoutingPolicyForContextV3(ctx), proxyAllowed,
	)
	if localAllowed {
		return true
	}
	enumerator, ok := h.NodePlanner.(transcodeNodeEnumeratorV3)
	if !workerAllowed || !ok {
		return false
	}
	for _, entry := range h.pooledNodeCapabilitiesV3(ctx, nodeauth.TargetTranscode, transcodeNodeURLsForNewPlanV3(enumerator)) {
		if hasAllStringsV3(entry.transportFeatures, features) {
			return true
		}
	}
	return false
}

// hasAllStringsV3 reports whether have lists every one of want.
func hasAllStringsV3(have, want []string) bool {
	for _, value := range want {
		if !slices.Contains(have, value) {
			return false
		}
	}
	return true
}

// subtitleRenditionRoutableV3 reports whether one policy-eligible executor can
// run a rendition plan whole: this server, or a pooled node that passes the
// filter node selection applies to the plan (transcodeEligibilityV3).
func (h *PlaybackHandler) subtitleRenditionRoutableV3(ctx context.Context, result playback.PlannerResultV3, proxyAllowed bool) bool {
	localAllowed, workerAllowed := hlsRouteExecutorAvailabilityForClientV3(
		ctx, routingWorkloadV3(result), h.playbackRoutingPolicyForContextV3(ctx), proxyAllowed,
	)
	if localAllowed {
		return true
	}
	enumerator, ok := h.NodePlanner.(transcodeNodeEnumeratorV3)
	if !workerAllowed || !ok {
		return false
	}
	eligible := h.transcodeEligibilityV3(ctx, result, nil)
	if eligible == nil {
		return true
	}
	for _, nodeURL := range transcodeNodeURLsForNewPlanV3(enumerator) {
		if eligible(&nodepool.Node{URL: nodeURL}) {
			return true
		}
	}
	return false
}

// cueIndexedSubtitleTrackTimeoutV3 bounds the read of a source's index that
// decides whether its text tracks become on-demand renditions. A cold index
// takes a fraction of a second; one held up longer plans the pipeline
// rendition rather than delay the start.
const cueIndexedSubtitleTrackTimeoutV3 = 3 * time.Second

// cueIndexReadsV3 shares one deadline for reading sources' indexes, and
// each file's answer, among the planning passes of one start or replan:
// alternate versions and fallbacks plan the same files again. The deadline
// is timeout after the first read begins, so the planning work before it
// (node and tone-map inventories can take seconds) doesn't use it up.
type cueIndexReadsV3 struct {
	timeout time.Duration
	// lookup reads a source's index (playback.CueIndexedSubtitleTracks).
	lookup   func(ctx context.Context, path string) (playback.CueIndexedSubtitles, error)
	mu       sync.Mutex
	deadline time.Time
	byPath   map[string]func() *playback.CueIndexedSubtitles
}

type cueIndexReadsKeyV3 struct{}

// withCueIndexReadsV3 starts the index reads of one start or replan.
func withCueIndexReadsV3(ctx context.Context) context.Context {
	return context.WithValue(ctx, cueIndexReadsKeyV3{}, newCueIndexReadsV3())
}

func newCueIndexReadsV3() *cueIndexReadsV3 {
	return &cueIndexReadsV3{
		timeout: cueIndexedSubtitleTrackTimeoutV3,
		lookup:  playback.CueIndexedSubtitleTracks,
		byPath:  map[string]func() *playback.CueIndexedSubtitles{},
	}
}

// readDeadline returns the reads' deadline, starting it at the first read.
func (reads *cueIndexReadsV3) readDeadline() time.Time {
	reads.mu.Lock()
	defer reads.mu.Unlock()
	if reads.deadline.IsZero() {
		reads.deadline = time.Now().Add(reads.timeout)
	}
	return reads.deadline
}

// cueIndexedSubtitleTracksV3 answers PlannerInputV3.CueIndexedSubtitleTracks
// for file, reading its index at most once per start or replan and within
// that request's deadline. A failed read answers none.
func cueIndexedSubtitleTracksV3(ctx context.Context, file *models.MediaFile) func() *playback.CueIndexedSubtitles {
	if file == nil || strings.TrimSpace(file.FilePath) == "" {
		return nil
	}
	reads, ok := ctx.Value(cueIndexReadsKeyV3{}).(*cueIndexReadsV3)
	if !ok {
		reads = newCueIndexReadsV3()
	}
	reads.mu.Lock()
	defer reads.mu.Unlock()
	if read, ok := reads.byPath[file.FilePath]; ok {
		return read
	}
	read := sync.OnceValue(func() *playback.CueIndexedSubtitles {
		readCtx, cancel := context.WithDeadline(ctx, reads.readDeadline())
		defer cancel()
		indexed, err := reads.lookupWithin(readCtx, file.FilePath)
		if err != nil {
			slog.InfoContext(ctx, "protocol v3 source index unreadable for on-demand subtitle renditions",
				logComponentKey, playbackLogValueV3, "media_file_id", file.ID, "error", err)
			return nil
		}
		return &indexed
	})
	reads.byPath[file.FilePath] = read
	return read
}

// lookupWithin answers lookup for path by ctx's deadline. The lookup stats
// the file before it can wait on ctx, and a stat on a stalled mount ignores
// ctx, so it runs on its own; one that outlives ctx finishes unobserved.
func (reads *cueIndexReadsV3) lookupWithin(ctx context.Context, path string) (playback.CueIndexedSubtitles, error) {
	type answer struct {
		indexed playback.CueIndexedSubtitles
		err     error
	}
	done := make(chan answer, 1)
	go func() {
		indexed, err := reads.lookup(ctx, path)
		done <- answer{indexed, err}
	}()
	select {
	case a := <-done:
		return a.indexed, a.err
	case <-ctx.Done():
		return playback.CueIndexedSubtitles{}, ctx.Err()
	}
}

func (snapshot *hlsPlanningSnapshotV3) progressiveRemuxRegistry() *playback.TransformationRegistryV3 {
	snapshot.progressiveOnce.Do(func() {
		snapshot.progressiveRegistry = snapshot.handler.progressiveRemuxPlanningRegistryWithInputsV3(
			snapshot.ctx, snapshot.localRegistry, snapshot.proxyAllowed,
		)
	})
	return snapshot.progressiveRegistry
}

func (snapshot *hlsPlanningSnapshotV3) resolveInventory() {
	snapshot.inventoryOnce.Do(func() {
		snapshot.inventoryResolved = true
		policy := tonemap.NewPolicy(snapshot.settings.HardwareToneMapEnabled, snapshot.settings.SoftwareToneMapEnabled)
		if policy != tonemap.PolicyNone {
			snapshot.inventory, snapshot.inventoryErr = snapshot.handler.hlsToneMapCapabilityInventoryForClientV3(
				snapshot.ctx, snapshot.proxyAllowed,
			)
		}
	})
}

func (snapshot *hlsPlanningSnapshotV3) hlsRemuxRegistry() *playback.TransformationRegistryV3 {
	snapshot.remuxOnce.Do(func() {
		snapshot.remuxRegistry = snapshot.handler.hlsPlanningRegistryWithInputsForClientV3(
			snapshot.ctx, snapshot.settings, hlsToneMapCapabilityInventoryV3{}, noderouting.WorkloadRemux,
			snapshot.proxyAllowed,
		)
	})
	return snapshot.remuxRegistry
}

func (snapshot *hlsPlanningSnapshotV3) hlsVideoRegistry() *playback.TransformationRegistryV3 {
	snapshot.videoOnce.Do(func() {
		if snapshot.needsToneMap {
			snapshot.resolveInventory()
		}
		snapshot.videoRegistry = snapshot.handler.hlsPlanningRegistryWithInputsForClientV3(
			snapshot.ctx, snapshot.settings, snapshot.inventory, noderouting.WorkloadVideoTranscode,
			snapshot.proxyAllowed,
		)
	})
	return snapshot.videoRegistry
}

func (snapshot *hlsPlanningSnapshotV3) toneMapCapabilities() tonemap.Capabilities {
	snapshot.resolveInventory()
	// A nil slice asks the planner to fall back to the local inventory.
	// A pending probe with no validated routes must keep the pool empty.
	if snapshot.inventory.union.Capabilities == nil && snapshot.inventory.union.VulkanTimedOut() {
		return tonemap.Capabilities{}
	}
	return snapshot.inventory.union.Capabilities
}

func (snapshot *hlsPlanningSnapshotV3) capabilityError() error {
	if !snapshot.inventoryResolved {
		return nil
	}
	return snapshot.inventoryErr
}

func retryIncompleteToneMapPlanningV3(result playback.PlannerResultV3, capabilityErr error) playback.PlannerResultV3 {
	if capabilityErr == nil || !result.ToneMapDependentRefusal() {
		return result
	}
	return retryablePlanningFailureV3(result, "Tone-map capability discovery is temporarily unavailable.")
}

func retryIncompletePlaybackSettingsV3(result playback.PlannerResultV3, settingsErr error) playback.PlannerResultV3 {
	if settingsErr == nil || result.Terminal == nil || !result.SettingsDependentRefusal {
		return result
	}
	return retryablePlanningFailureV3(result, "Playback settings are temporarily unavailable.")
}

// retryablePlanningFailureV3 replaces a refusal that rests on facts the server
// could not load with one the client retries. The new refusal names no
// setting, so the marker goes with the old one.
func retryablePlanningFailureV3(result playback.PlannerResultV3, message string) playback.PlannerResultV3 {
	result.Terminal = &playback.TerminalV3{Reason: transcodeStartFailedReasonV3, Message: message, Retryable: true}
	result.SettingsDependentRefusal = false
	return result
}

func (h *PlaybackHandler) planPlaybackWithCapabilitiesV3(ctx context.Context, input playback.PlannerInputV3) (playback.PlannerResultV3, error) {
	mode := headerAuthenticatedMediaV3(input.Request.ClientFeatures)
	proxyAllowed := !mode.headerAuth && h.JWTSecret != "" || mode.proxyEgress && h.proxyEgressOriginsAvailableV3()
	fileForToneMap := input.EffectiveFile
	if fileForToneMap == nil {
		fileForToneMap = input.RequestedFile
	}
	needsToneMap := fileForToneMap == nil || playback.SourceDescriptorFromFileV3(fileForToneMap, input.AudioTrackIndex).DynamicRange != playback.DynamicRangeSDRV3
	snapshot := &hlsPlanningSnapshotV3{
		handler: h, ctx: ctx, settings: input.Settings, localRegistry: input.Registry, proxyAllowed: proxyAllowed, needsToneMap: needsToneMap,
	}
	input.ProgressiveRemuxRegistry = snapshot.progressiveRemuxRegistry
	input.HLSRemuxRegistry = snapshot.hlsRemuxRegistry
	input.HLSVideoRegistry = snapshot.hlsVideoRegistry
	input.HLSToneMapCapabilities = snapshot.toneMapCapabilities
	input.SubtitleRenditionExecutable = snapshot.subtitleRenditionExecutable
	input.RemuxSubtitleRenditionExecutable = snapshot.remuxSubtitleRenditionExecutable
	input.OnDemandSubtitleRenditionsExecutable = snapshot.onDemandSubtitleRenditionsExecutable
	input.RemuxOnDemandSubtitleRenditionsExecutable = snapshot.remuxOnDemandSubtitleRenditionsExecutable
	if input.CueIndexedSubtitleTracks == nil {
		input.CueIndexedSubtitleTracks = cueIndexedSubtitleTracksV3(ctx, input.EffectiveFile)
	}
	input.LocalNetwork = streamlocation.FromContext(ctx) == streamlocation.Local
	if h.SubtitleTrackFacts != nil {
		input.SubtitleTrackFacts = h.SubtitleTrackFacts.SubtitleTrackFacts(ctx, input.EffectiveFile)
	}
	retry := keyRetryFromContext(ctx)
	result := retry.plan(&input)
	// A progressive copy with no executor cannot make a sibling playable.
	// Try the remaining routes before choosing a version. On the requested
	// file, keep the usual routing error unless audio permission blocked HLS.
	if input.Settings.ViewerAudioTranscodeDisabled && result.Plan != nil &&
		result.Plan.Delivery == playback.DeliveryRemuxProgressiveV3 && !h.progressiveRemuxRouteAvailableV3(ctx, mode) {
		input.AttemptedKeys = append(slices.Clone(input.AttemptedKeys),
			playback.PlanAttemptKeyV3(*result.Plan, input.Request.ClientPlaybackContext.Output.OutputContextID, nil))
		alternative := retry.plan(&input)
		sibling := input.EffectiveFile != nil && input.EffectiveFile.ID != input.RequestedFile.ID
		if sibling || alternative.Terminal == nil || alternative.Terminal.Reason == playback.TerminalAudioTranscodingDisabledV3 {
			result = alternative
		}
	}
	// On-demand renditions fall back to the single pipeline rendition, which
	// falls back to the sidecar.
	for range 2 {
		if !result.SubtitleRendition || result.Plan == nil || h.subtitleRenditionRoutableV3(ctx, result, proxyAllowed) {
			break
		}
		// The planning gate counts any executor that emits renditions, but
		// this recipe may need transformations only nodes without one
		// advertise. Marking the rendition attempted plans the next shape.
		input.AttemptedKeys = append(slices.Clone(input.AttemptedKeys),
			playback.PlanAttemptKeyV3(*result.Plan, input.Request.ClientPlaybackContext.Output.OutputContextID, nil))
		result = retry.plan(&input)
	}
	if result.ToneMapDependentRefusal() {
		policy := tonemap.NewPolicy(input.Settings.HardwareToneMapEnabled, input.Settings.SoftwareToneMapEnabled)
		if snapshot.inventory.union.ProbePending(policy, tonemap.ResolveSource(tonemap.MetadataForFile(fileForToneMap)).Kind) {
			return result, context.DeadlineExceeded
		}
		return result, snapshot.capabilityError()
	}
	return result, nil
}

// pooledNodeTransformationsV3 collects the advertised transformations of the
// given nodes, all of kind target, keyed by node URL. Stale cache entries are refreshed
// concurrently under a short planning deadline; nodes that cannot be reached
// contribute nothing (their failures are negatively cached), so planning
// degrades toward the local registry instead of blocking the start path.
func (h *PlaybackHandler) pooledNodeTransformationsV3(ctx context.Context, target nodeauth.Target, nodeURLs []string) map[string][]playback.TransformationV3 {
	capabilities := h.pooledNodeCapabilitiesV3(ctx, target, nodeURLs)
	byURL := make(map[string][]playback.TransformationV3, len(capabilities))
	for nodeURL, entry := range capabilities {
		byURL[nodeURL] = append([]playback.TransformationV3(nil), entry.transformations...)
	}
	return byURL
}

func (h *PlaybackHandler) pooledNodeCapabilitiesV3(ctx context.Context, target nodeauth.Target, nodeURLs []string) map[string]v3NodeCapabilityCache {
	nodeURLs = withoutUnreachableRouteNodesV3(ctx, nodeURLs)
	fetchCtx, cancel := context.WithTimeout(ctx, v3NodeCapabilityPlanTimeout)
	defer cancel()
	results := make([]v3NodeCapabilityCache, len(nodeURLs))
	available := make([]bool, len(nodeURLs))
	var wg sync.WaitGroup
	for i, nodeURL := range nodeURLs {
		wg.Add(1)
		go func(i int, nodeURL string) {
			defer wg.Done()
			entry, err := h.lookupRemoteCapabilitiesV3(fetchCtx, target, nodeURL, true)
			if err != nil {
				slog.DebugContext(ctx, "protocol v3 node capability unavailable for planning", "component", "api", "node", logredact.SanitizeURL(nodeURL), "error", err)
				return
			}
			results[i] = entry
			available[i] = true
		}(i, nodeURL)
	}
	wg.Wait()
	byURL := make(map[string]v3NodeCapabilityCache, len(nodeURLs))
	for i, entry := range results {
		if available[i] {
			byURL[nodeURLs[i]] = entry
		}
	}
	return byURL
}

func routingClassV3(result playback.PlannerResultV3) (noderouting.Workload, noderouting.Delivery, bool) {
	if result.Plan == nil {
		return "", "", false
	}
	switch result.Plan.Delivery {
	case playback.DeliveryOriginalHTTPV3:
		return noderouting.WorkloadDirectPlay, noderouting.DeliveryDirect, true
	case playback.DeliveryRemuxProgressiveV3:
		return noderouting.WorkloadRemux, noderouting.DeliveryProgressiveRemux, true
	case playback.DeliveryRemuxHLSV3:
		return noderouting.WorkloadRemux, noderouting.DeliveryHLSRemux, true
	case playback.DeliveryTranscodeHLSV3:
		return noderouting.WorkloadVideoTranscode, noderouting.DeliveryHLSVideo, true
	default:
		return "", "", false
	}
}

func routingWorkloadV3(result playback.PlannerResultV3) noderouting.Workload {
	workload, _, _ := routingClassV3(result)
	return workload
}

func (h *PlaybackHandler) playbackRoutingPolicyV3() config.PlaybackRoutingPolicy {
	return config.EffectivePlaybackRoutingPolicy(h.playbackConfig().Routing)
}

type playbackRoutingPolicySnapshotKeyV3 struct{}

func withPlaybackRoutingPolicySnapshotV3(ctx context.Context, policy config.PlaybackRoutingPolicy) context.Context {
	return context.WithValue(ctx, playbackRoutingPolicySnapshotKeyV3{}, config.EffectivePlaybackRoutingPolicy(policy))
}

func (h *PlaybackHandler) playbackRoutingPolicyForContextV3(ctx context.Context) config.PlaybackRoutingPolicy {
	if ctx != nil {
		if policy, ok := ctx.Value(playbackRoutingPolicySnapshotKeyV3{}).(config.PlaybackRoutingPolicy); ok {
			return policy
		}
	}
	return h.playbackRoutingPolicyV3()
}

func (h *PlaybackHandler) resolveHLSRouteWithPolicyV3(
	ctx context.Context,
	session *playback.Session,
	result playback.PlannerResultV3,
	policy config.PlaybackRoutingPolicy,
	proxyAllowed bool,
	excludedNodes map[string]struct{},
	excludedShapes map[string]struct{},
) noderouting.Decision {
	workload, delivery, ok := routingClassV3(result)
	if !ok || session == nil {
		return noderouting.Decision{Outcome: noderouting.OutcomePolicyUnsatisfied}
	}
	eligible := excludeUnreachableRouteNodesV3(ctx, h.transcodeEligibilityV3(ctx, result, excludedNodes))
	// A client that arrived through a network access provider can only use a
	// proxy that has a connected origin on that same overlay; on the default
	// path this is nil and every healthy proxy stays eligible. Filtering here
	// rather than at the URL builder keeps the resolver's fallbacks (API
	// egress, API relay to the transcode node) in charge of what happens next.
	proxyEligible := excludeUnreachableRouteNodesV3(ctx, nodepool.MediaReachableVia(netaccess.PathFromContext(ctx), directMediaFromContext(ctx), nil))
	decision, err := resolveRouteV3(ctx, noderouting.AdaptSessionPlanner(h.NodePlanner), noderouting.ResolveRequest{
		Request: noderouting.Request{
			Workload: workload, Delivery: delivery, Policy: policy, ProxyAllowed: proxyAllowed,
		},
		SessionID: session.ID, CurrentTranscodeURL: session.TranscodeNodeURL,
		EstimatedBitrateKbps: result.TargetBitrateKbps,
		TranscodeEligible:    eligible, ProxyEligible: proxyEligible, ExcludedShapeIDs: excludedShapes,
		UnreachableNodes: unreachableRouteNodesV3(ctx),
		TranscodesAudio:  result.TranscodeAudio,
	})
	if err != nil {
		slog.ErrorContext(ctx, "compile playback node route", "component", "noderouting", "error", err)
		return noderouting.Decision{Outcome: noderouting.OutcomePolicyUnsatisfied}
	}
	return decision
}

// predicateSessionPlannerV3 is the legacy planner seam that accepts an
// eligibility predicate without implementing the exact-route contract.
type predicateSessionPlannerV3 interface {
	PlanSessionWith(sessionID, currentTranscodeURL string, needsTranscode bool, estBitrateKbps int, eligible func(*nodepool.Node) bool) nodepool.Plan
}

// transcodeEligibilityV3 builds the node predicate the route resolver applies
// before it reserves. Plans that carry server transformations restrict
// selection to nodes whose advertised capabilities validate against the plan,
// so load balancing in a heterogeneous pool cannot land a recipe on a node that
// would reject it when a capable sibling exists. A nil predicate means every
// pooled node is acceptable.
func (h *PlaybackHandler) transcodeEligibilityV3(ctx context.Context, result playback.PlannerResultV3, excluded map[string]struct{}) func(*nodepool.Node) bool {
	// The per-node capability fan-out only pays for itself when a planner can
	// actually consume the predicate it produces. A planner that implements
	// neither the exact route contract nor the predicate seam would spend a
	// round of capability lookups on a filter nothing reads.
	_, exactPlanner := h.NodePlanner.(nodepool.RoutePlanner)
	_, predicatePlanner := h.NodePlanner.(predicateSessionPlannerV3)
	requiresProgressiveRemux := result.Plan != nil && result.Plan.Delivery == playback.DeliveryRemuxProgressiveV3
	if enumerator, ok := h.NodePlanner.(transcodeNodeEnumeratorV3); ok && (exactPlanner || predicatePlanner) &&
		(planRequiresServerTransformationsV3(result.Plan) || requiresProgressiveRemux || result.SubtitleRendition) {
		capable := make(map[string]struct{})
		for nodeURL, entry := range h.pooledNodeCapabilitiesV3(ctx, nodeauth.TargetTranscode, transcodeNodeURLsForNewPlanV3(enumerator)) {
			if requiresProgressiveRemux && !slices.Contains(entry.transportFeatures, playback.TransportFeatureProgressiveRemuxExecutionV1) {
				continue
			}
			if !hasAllStringsV3(entry.transportFeatures, playback.HLSSubtitleRenditionTransportFeaturesV3(result)) {
				continue
			}
			if planRequiresToneMapV3(result.Plan) {
				// A move skips the initial inventory pass. Retry in the background
				// even if the worker couldn't advertise any tone mapping yet.
				if entry.toneMapRetryDue(time.Now()) {
					h.refreshRemoteCapabilitiesV3(v3NodeCapabilityKey{target: nodeauth.TargetTranscode, url: nodepool.NormalizeNodeURL(nodeURL)})
				}
				if !entry.toneMapCapabilities.Supports(result.ToneMapMode, result.ToneMapSourceKind) {
					continue
				}
			}
			// A rehomed rendition whose plan record is gone has no plan to
			// check transformations against, as at that session's own start.
			if result.Plan != nil && validateAdvertisedTransformationsV3(result.Plan, entry.transformations) != nil {
				continue
			}
			capable[nodeURL] = struct{}{}
		}
		// The predicate runs under the planner lock: a set lookup only.
		return func(node *nodepool.Node) bool {
			if node == nil {
				return false
			}
			if _, skip := excluded[node.URL]; skip {
				return false
			}
			_, found := capable[node.URL]
			return found
		}
	}
	if len(excluded) == 0 {
		return nil
	}
	// No capability filter applies to this plan, but an exhausted node must
	// still be kept out of the selection.
	return func(node *nodepool.Node) bool {
		if node == nil {
			return false
		}
		_, skip := excluded[node.URL]
		return !skip
	}
}

// planRequiresToneMapV3 reports whether a plan contains the server-owned HDR
// to SDR transformation.
func planRequiresToneMapV3(plan *playback.PlanV3) bool {
	if plan == nil {
		return false
	}
	for _, transformation := range plan.Transformations {
		if transformation.Executor == playback.ExecutorServerV3 &&
			transformation.Name == playback.TransformationHDRToSDRToneMapV3 {
			return true
		}
	}
	return false
}

// A pending hardware conversion can make a recipe retryable only when the
// executor already supports the other transformations the plan requires.
func validateTransportExecutorV3(result playback.PlannerResultV3, advertised []playback.TransformationV3, probe tonemap.ProbeResult) error {
	requiresToneMap := planRequiresToneMapV3(result.Plan)
	pending := requiresToneMap && probe.ExecutorPending(result.ToneMapMode, result.ToneMapSourceKind)
	if err := validateRequiredTransformationsV3(result.Plan, advertised, pending); err != nil {
		return err
	}
	if pending {
		return context.DeadlineExceeded
	}
	if requiresToneMap && !probe.Supports(result.ToneMapMode, result.ToneMapSourceKind) {
		return fmt.Errorf("executor lacks %s %s tone mapping", result.ToneMapMode, result.ToneMapSourceKind)
	}
	return nil
}

// validateAdvertisedTransformationsV3 verifies that every server-executed
// transformation the plan requires is advertised — at the exact recipe
// version — by the executor under consideration (a pooled node's capability
// response or the local registry's Advertised set).
func validateAdvertisedTransformationsV3(plan *playback.PlanV3, advertised []playback.TransformationV3) error {
	return validateRequiredTransformationsV3(plan, advertised, false)
}

func validateRequiredTransformationsV3(plan *playback.PlanV3, advertised []playback.TransformationV3, toneMapPending bool) error {
	available := make(map[string]string, len(advertised))
	for _, transformation := range advertised {
		available[strings.ToLower(strings.TrimSpace(transformation.Name))] = strings.TrimSpace(transformation.RecipeVersion)
	}
	if plan == nil {
		return errors.New("playback plan is unavailable")
	}
	for _, required := range plan.Transformations {
		if strings.EqualFold(required.Executor, "client") {
			continue
		}
		version, ok := available[strings.ToLower(strings.TrimSpace(required.Name))]
		if !ok && toneMapPending && required.Name == playback.TransformationHDRToSDRToneMapV3 &&
			required.RecipeVersion == playback.TransformationHDRToSDRToneMapRecipeVersionV3 {
			continue
		}
		if !ok || version != strings.TrimSpace(required.RecipeVersion) {
			return fmt.Errorf("executor lacks transformation %s@%s", required.Name, required.RecipeVersion)
		}
	}
	return nil
}

// recordStartingDevice registers the device that started playback, so a
// device that plays without ever writing a device setting still appears in
// the profile's device registry with a current last_seen_at. Callers record
// only a playable decision; a terminal decision means the device did not play. A start always
// plays as the caller's own profile (profile_id must match X-Profile-Id), so
// the declared device is the caller's own device on the caller's own profile.
func (h *PlaybackHandler) recordStartingDevice(ctx context.Context, userID int, profileID string, device DeviceMetadata) {
	h.DeviceSightings.RecordFor(ctx, h.StoreProvider, userID, profileID, device)
}

// planningV3 is what every planning pass of one start or replan shares.
type planningV3 struct {
	// plannerRequestedFile is the planner's RequestedFile: the version the
	// attempt was started for, whichever version plays.
	plannerRequestedFile *models.MediaFile
	settings             playback.PlannerSettingsV3
	lowerVersion         *playback.LowerVersionV3
	attemptedKeys        []string
	// Only a start with no explicit or saved track can refine this preference on a sibling.
	preferredAudio *int
	// serverAudio marks every such start. The search for a version to play
	// directly, and that of a retried start, refine the track themselves,
	// before they rule a version out.
	serverAudio bool
	// desired is the attempt's track intent; nil remaps from the effective
	// file's selection instead. A start whose multipart resume moved to
	// another part sets it from the original selection, so a copy of that
	// part gets the same tracks even when the first copy lacks them.
	desired *playback.DesiredTracksV3
	// Set once an audio refusal rules out a version in this pass.
	audioLanguage string
	// sameTracksAs is the conversion a retried start keeps. While set, the
	// bandwidth search runs whatever the request allows, and takes only a
	// version that surely has the conversion's tracks.
	sameTracksAs *alternateCandidateV3
	// lastResort marks that search once the conversion was refused too. It then
	// settles for a version that only keeps the selected tracks.
	// otherAudioLanguage lets it change even the audio, when nothing else is left.
	lastResort, otherAudioLanguage bool
	// lowestBudget holds that last search to the lowest budget the request
	// planned under (keyRetryV3.budgetKbps), whatever its own pass allows.
	lowestBudget bool
}

// plannerInputV3 assembles the planner input for one pass of file. The HLS
// registries and tone-map capabilities are deliberately left unset:
// planPlaybackWithCapabilitiesV3 installs its own lazily memoized snapshot, so
// the inputs can never disagree.
func (h *PlaybackHandler) plannerInputV3(ctx context.Context, p planningV3, req playback.StartRequestV3, file *models.MediaFile, audioIndex int) playback.PlannerInputV3 {
	return h.plannerInputWithSubtitlesV3(ctx, p, req, file, audioIndex, h.downloadedSubtitleInventoryV3(ctx, file))
}

// plannerInputWithSubtitlesV3 is plannerInputV3 for a caller that has already
// listed file's downloaded subtitles.
func (h *PlaybackHandler) plannerInputWithSubtitlesV3(ctx context.Context, p planningV3, req playback.StartRequestV3, file *models.MediaFile, audioIndex int, additional []playback.SubtitleInventoryEntryV3) playback.PlannerInputV3 {
	return playback.PlannerInputV3{
		Request:              req,
		RequestedFile:        p.plannerRequestedFile,
		EffectiveFile:        file,
		LowerVersion:         lowerVersionForFileV3(p.lowerVersion, file),
		ServerBitrateCapKbps: serverBitrateCapV3(ctx),
		AudioTrackIndex:      audioIndex,
		Settings:             p.settings,
		Registry:             h.transformationRegistryV3(ctx),
		DVRPUStrippable:      h.lazyDVRPUStrippableV3(ctx, file),
		Now:                  time.Now(),
		AttemptedKeys:        p.attemptedKeys,
		AdditionalSubtitles:  additional,
	}
}

// startPassV3 is one planning pass of a start under one connection key: the
// request, file and audio track it planned, the plan, and the limit and
// comparison inputs the later steps need.
type startPassV3 struct {
	req                 playback.StartRequestV3
	file                *models.MediaFile
	audioIndex          int
	planning            planningV3
	result              playback.PlannerResultV3
	warnings            []playback.DegradationWarningV3
	learnedLimit        *playback.BandwidthLimitV3
	unlimitedReq        playback.StartRequestV3
	unlimitedFile       *models.MediaFile
	unlimitedAudioIndex int
	// read is the key the pass read its connection reading and limit under.
	read string
	// storeErr marks a pass that could not read the connection observations.
	storeErr    bool
	escalateErr *transportErrorV3

	replacedConversion *alternateCandidateV3
}

// planStartPassV3 plans a start from the request as the client sent it, under
// keys. It writes the request's own observations only when keys says so, and
// leaves the caller's request, file and audio track untouched so another pass
// can start from them again.
func (h *PlaybackHandler) planStartPassV3(r *http.Request, keys keyPassV3, req playback.StartRequestV3, requestedFile, alternateBase, effectiveFile *models.MediaFile, audioIndex, preferredAudio int, serverAudio bool, settings playback.PlannerSettingsV3, settingsErr error, resumeTracks *playback.DesiredTracksV3, replacedConversion *alternateCandidateV3) startPassV3 {
	pass := startPassV3{read: keys.read}
	connRow, hasConnRow, err := h.applyConnectionReadingRow(r, &req, keys.read)
	if err != nil {
		pass.storeErr = true
		return pass
	}
	// When admission would refuse audio conversion, or the requested version
	// is out of reach and was never refined, try the server's preference on
	// each candidate before discarding it. Otherwise only the winning version
	// needs its audio refined.
	refineAudio := serverAudio && settingsErr == nil
	if refineAudio && resumeTracks != nil {
		// A resume moved to another part, whose tracks can differ: refine
		// the server's choice on the part that plays, as a version switch does.
		// The comparison without the limit starts from the same track.
		audioIndex = h.playableStartAudioV3(r.Context(), req, requestedFile, effectiveFile, remapAudioIndexV3(requestedFile, effectiveFile, preferredAudio), settings)
	}
	// The start without the limit, planned only when the plan would carry the
	// limit's label, to check that the limit lowered it. A stall's estimate
	// goes with the limit; the connection's reading then stands in for it.
	pass.unlimitedReq, pass.unlimitedFile, pass.unlimitedAudioIndex = withoutObservedEstimateV3(req), effectiveFile, audioIndex
	record := keys.record
	learnedLimit, limitErr := h.applyLearnedLimitWithRow(r, &req, keys.writes, keys.read, record, nil, connRow, hasConnRow, keys.clearAlso)
	if limitErr != nil {
		pass.storeErr = true
		return pass
	}
	pass.learnedLimit = learnedLimit
	pass.planning = planningV3{plannerRequestedFile: requestedFile, settings: settings, desired: resumeTracks, serverAudio: refineAudio}
	retry := keyRetryFromContext(r.Context())
	retry.noteBudget(req)
	retry.planLowerVersions(&pass.planning)
	// The search of a retried start settles the audio of each version it tries.
	refinedBySearch := settings.ViewerAudioTranscodeDisabled || pass.planning.sameTracksAs != nil
	if refineAudio && (refinedBySearch || sourceOutOfReachV3(r.Context(), effectiveFile)) {
		pass.planning.preferredAudio = &preferredAudio
	}
	if replacedConversion == nil {
		bufferedBase := effectiveFile
		effectiveFile, req, audioIndex = h.lowerBufferedVersion(r, req, effectiveFile, effectiveFile, audioIndex, &pass.planning)
		if refineAudio && !refinedBySearch && effectiveFile != bufferedBase {
			audioIndex = h.playableStartAudioV3(r.Context(), req, requestedFile, effectiveFile, remapAudioIndexV3(requestedFile, effectiveFile, preferredAudio), settings)
		}
	}
	pass.planning.lowerVersion = h.lowerVersionV3(r.Context(), req, alternateBase, settings, requestAccessFilter(r))
	var planned alternateCandidateV3
	if replacedConversion == nil {
		planned, pass.warnings = h.planStartV3(r, pass.planning, req, alternateBase, effectiveFile, audioIndex)
	} else {
		// Apply the proxy budget while preserving the first pass's conversion
		// as the reference for quality and track selection.
		conversion := *replacedConversion
		conversion.request = req
		planned = h.preferDirectVersionV3(pinProxyEgressV3(h, r), pass.planning, alternateBase, conversion)
		if planned.replacedConversion == nil {
			return pass
		}
	}
	pass.req, pass.file, pass.audioIndex = planned.request, planned.file, planned.audioIndex
	pass.replacedConversion = planned.replacedConversion
	result := retryIncompleteToneMapPlanningV3(planned.result, planned.toneMapErr)
	result = retryIncompletePlaybackSettingsV3(result, settingsErr)
	// A refused progressive remux is escalated before the route is chosen, so
	// the route that is chosen is the one that will actually run.
	escalated, escalateErr := h.escalateRefusedProgressiveRemuxV3(r.Context(), headerAuthenticatedMediaV3(pass.req.ClientFeatures),
		func() playback.PlannerInputV3 {
			escalation := pass.planning
			escalation.settings = h.plannerSettingsV3(r.Context())
			return h.plannerInputV3(r.Context(), escalation, pass.req, pass.file, pass.audioIndex)
		}, result)
	pass.escalateErr = escalateErr
	if escalateErr == nil {
		result = escalated
	}
	pass.result = result
	return pass
}

// alternateStartAudioV3 refines a server preference on the version being
// tried. The matching track may need conversion while another can play as is.
func (h *PlaybackHandler) alternateStartAudioV3(ctx context.Context, p planningV3, req playback.StartRequestV3, file *models.MediaFile) int {
	chosen := remapAudioIndexV3(p.plannerRequestedFile, file, *p.preferredAudio)
	return h.playableStartAudioV3(ctx, req, p.plannerRequestedFile, file, chosen, p.settings)
}

// planStartV3 plans a start of effectiveFile. When the planner refuses it for a
// reason another version can avoid and the request allows other versions, the
// first authorized version of alternateBase that plans replaces it, with the
// warnings that choice adds. A refusal that stands is planned once more as
// though the item had no lower version. An effectiveFile that is out of reach
// counts as refused and is never planned. On Auto, a requested file whose video
// would be converted gives way to a version that plays directly.
func (h *PlaybackHandler) planStartV3(r *http.Request, p planningV3, req playback.StartRequestV3, alternateBase, effectiveFile *models.MediaFile, audioIndex int) (alternateCandidateV3, []playback.DegradationWarningV3) {
	ctx := r.Context()
	input := h.plannerInputV3(ctx, p, req, effectiveFile, audioIndex)
	outOfReach := sourceOutOfReachV3(ctx, effectiveFile)
	result, toneMapCapabilityErr := outOfReachResultV3(), error(nil)
	if !outOfReach {
		result, toneMapCapabilityErr = h.planPlaybackWithCapabilitiesV3(ctx, input)
	}
	planned := alternateCandidateV3{file: effectiveFile, request: req, audioIndex: audioIndex, result: result, toneMapErr: toneMapCapabilityErr}
	if result.PlayMethod == playback.PlayTranscode && req.QualityPreference == playback.QualityAutoV3 &&
		req.AllowsAlternateVersions() && effectiveFile.ID == p.plannerRequestedFile.ID {
		return h.preferDirectVersionV3(r, p, alternateBase, planned), nil
	}
	var warnings []playback.DegradationWarningV3
	if req.AllowsAlternateVersions() && result.AnotherVersionMayPlay() {
		accessFilter := requestAccessFilter(r)
		alternates, alternateErr := h.findAlternateFiles(ctx, alternateBase, accessFilter)
		if alternateErr != nil {
			alternates = nil
		}
		var subtitleDegraded, subtitleNotShown bool
		planned, subtitleDegraded, subtitleNotShown = h.planAlternateVersionV3(ctx, alternateFallbackV3{
			planning: p, accessFilter: accessFilter, alternates: alternates,
			mapTracks: func(candidate *models.MediaFile, candidateReq *playback.StartRequestV3) (int, bool, error) {
				alignEndV3(candidateReq, effectiveFile, candidate)
				if p.desired != nil {
					// As in lowerBufferedVersion, a server-chosen track is
					// refined again on the copy being tried.
					dropped, err := h.applyDesiredTracksV3(ctx, p.desired, candidate, candidateReq)
					if err == nil && p.preferredAudio != nil {
						return h.alternateStartAudioV3(ctx, p, *candidateReq, candidate), dropped, nil
					}
					return requestAudioIndexV3(candidate, *candidateReq), dropped, err
				}
				subtitleDropped, err := h.remapSubtitleSelectionV3(ctx, effectiveFile, candidate, candidateReq)
				if err == nil && p.preferredAudio != nil {
					return h.alternateStartAudioV3(ctx, p, *candidateReq, candidate), subtitleDropped, nil
				}
				return remapAudioIndexV3(alternateBase, candidate, audioIndex), subtitleDropped, err
			},
		}, planned)
		switch {
		case subtitleNotShown:
			warnings = append(warnings, playback.SubtitleNotShownWarningV3())
		case subtitleDegraded:
			warnings = append(warnings, playback.SubtitleTrackUnavailableWarningV3())
		}
	}
	if planned.result.Terminal != nil && !outOfReach {
		if fallback := h.planWithoutLowerVersionV3(ctx, input); fallback != nil {
			return *fallback, nil
		}
	}
	return planned, warnings
}

// preferDirectVersionV3 returns the first authorized version that can stand in for
// planned, whose video the server would convert, or planned when none can. The
// version must play directly over a route that is open now, keep the selected
// tracks and the choice of others, and be about as good as the conversion.
// planned already plays, so a version whose metadata needs repair or whose file
// isn't there is passed over rather than waited for.
func (h *PlaybackHandler) preferDirectVersionV3(r *http.Request, p planningV3, alternateBase *models.MediaFile, planned alternateCandidateV3) alternateCandidateV3 {
	ctx, source := r.Context(), planned.file
	alternates, err := h.findAlternateFiles(ctx, alternateBase, requestAccessFilter(r))
	if err != nil {
		return planned
	}
	alternates = slices.DeleteFunc(alternates, func(file *models.MediaFile) bool {
		descriptor := playback.SourceDescriptorFromFileV3(file, 0)
		return source.PresentationPartIndex != file.PresentationPartIndex || source.PresentationPartTotal != file.PresentationPartTotal ||
			min(source.Duration, file.Duration) <= 0 || !fillsSlotV3(planned.request, source, file) ||
			max(source.Duration, file.Duration)-min(source.Duration, file.Duration) > catalog.EditionRuntimeToleranceSeconds ||
			h.ProbeEnsurer != nil && scanner.NeedsCriticalProbeRepair(file) ||
			!playback.MatchesConversionQualityV3(planned.result.Plan, descriptor) ||
			playback.ResolveQualityPolicyV3(planned.request, descriptor).RequiresTranscode
	})
	if len(alternates) == 0 {
		return planned
	}
	checkCtx, cancel := missingFileCheckContext(ctx)
	defer cancel()
	if checkCtx.Err() != nil {
		return planned
	}
	channels := playback.StartAudioOutcomeFromResultV3(planned.result).Channels
	retry := keyRetryFromContext(ctx)
	for _, file := range reachableVersionsV3(checkCtx, alternates) {
		candidate := alternateCandidateV3{file: file, request: planned.request, audioIndex: remapAudioIndexV3(source, file, planned.audioIndex)}
		alignEndV3(&candidate.request, source, file)
		if start := candidate.request.StartPosition; start != nil && *start >= float64(file.Duration) {
			continue
		}
		if !selectSameSubtitleV3(source, file, &candidate.request) {
			continue
		}
		input := h.directPlayInputV3(ctx, p, candidate.request, file)
		// Check the underlying direct route for every track. An optional HLS
		// copy can replace that route only after the version qualifies.
		input.IgnoreClientCache = true
		plan := func(audioIndex int) playback.PlannerResultV3 {
			input.AudioTrackIndex = audioIndex
			return playback.PlanPlaybackV3(input)
		}
		if p.serverAudio {
			candidate.audioIndex = startAudioAmongV3(file, candidate.audioIndex, func(index int) playback.StartAudioOutcomeV3 {
				// A track that can't stand in for the conversion leaves the
				// version's others in play.
				result := plan(index)
				if outcome := playback.StartAudioOutcomeFromResultV3(result); result.PlayMethod == playback.PlayDirect && outcome.Channels >= channels {
					return outcome
				}
				return playback.StartAudioOutcomeV3{}
			}, func(index int) bool {
				return keepsSelectedAudioV3(planned, alternateCandidateV3{file: file, audioIndex: index}, false)
			})
			if candidate.audioIndex < 0 {
				continue
			}
		}
		candidate.result = plan(candidate.audioIndex)
		if candidate.result.PlayMethod == playback.PlayDirect &&
			playback.StartAudioOutcomeFromResultV3(candidate.result).Channels >= channels &&
			keepsTracksV3(planned, candidate, !p.serverAudio) && h.directRouteOpenV3(r, candidate) &&
			reachableSelectedSidecarV3(checkCtx, file, candidate.request.SubtitleTrackIndex) {
			if playback.HLSClientCacheV3(candidate.request) && (retry == nil || !retry.ignoreClientCache) {
				input.IgnoreClientCache = false
				candidate.result = plan(candidate.audioIndex)
			}
			candidate.replacedConversion = &planned
			return candidate
		}
	}
	return planned
}

// directRouteOpenV3 reports whether routing can serve candidate, a direct play,
// now. The API host always can unless the operator leaves direct play to
// proxies; then one the client can use must have room and be able to authorize
// the request.
func (h *PlaybackHandler) directRouteOpenV3(r *http.Request, candidate alternateCandidateV3) bool {
	if identityLocalFallbackAllowedV3(candidate.result, h.playbackRoutingPolicyForContextV3(r.Context())) {
		return true
	}
	mode := headerAuthenticatedMediaV3(candidate.request.ClientFeatures)
	if mode.headerAuth && (h.ProxyGrantStore == nil || !h.ProxyGrantStore.Enabled()) {
		return false
	}
	_, open := h.selectMediaHostV3(r, mode, candidate.result)
	return open
}

// selectSameSubtitleV3 points request, which selects a subtitle of source or
// none, at the same subtitle of target. False when target has none that is
// surely the same.
func selectSameSubtitleV3(source, target *models.MediaFile, request *playback.StartRequestV3) bool {
	if request.SubtitleTrackIndex == nil && request.SubtitleTrackID == "" {
		return true
	}
	index := sameSubtitleIndexV3(source, target, trackIdentityIndexV3(
		&playback.TrackIdentityV3{ID: request.SubtitleTrackID, Index: request.SubtitleTrackIndex}, source, subtitleTrackKindV3))
	if index < 0 {
		return false
	}
	request.SubtitleTrackIndex, request.SubtitleTrackID = &index, playback.TrackIDV3(target.ID, subtitleTrackKindV3, index)
	return true
}

// sameSubtitleIndexV3 is the combined index on target of source's subtitle at
// index, or -1 when it can't be told from the others. Tracks alike in language
// and forced/SDH flags can differ in content (signs and songs, full dialog),
// so the title must match, and match one track in each file. Where each file
// has a single such track, one without a title matches too. A subtitle with
// an unknown language or a download tied to one file matches nothing.
func sameSubtitleIndexV3(source, target *models.MediaFile, index int) int {
	from, to := subtitleTraitsV3(source), subtitleTraitsV3(target)
	if index < 0 || index >= len(from) {
		return -1
	}
	want := from[index]
	if singleLanguageV3(want.language) == "" {
		return -1
	}
	// Rows scanned before tags were normalized can still hold "eng" for "en".
	language := lang.CompatibleTag(want.language)
	alike := func(tracks []subtitleTraitV3) (variant, titled []int) {
		for i, got := range tracks {
			if lang.CompatibleTag(got.language) != language || got.forced != want.forced || got.hearingImpaired != want.hearingImpaired {
				continue
			}
			variant = append(variant, i)
			if want.title != "" && strings.EqualFold(got.title, want.title) {
				titled = append(titled, i)
			}
		}
		return variant, titled
	}
	fromVariant, fromTitled := alike(from)
	toVariant, toTitled := alike(to)
	if len(fromTitled) == 1 && len(toTitled) == 1 {
		return toTitled[0]
	}
	if len(fromVariant) == 1 && len(toVariant) == 1 && (want.title == "" || to[toVariant[0]].title == "") {
		return toVariant[0]
	}
	return -1
}

// subtitleTraitV3 is what tells one of a file's subtitles from another.
type subtitleTraitV3 struct {
	language, title         string
	forced, hearingImpaired bool
}

// subtitleTraitsV3 lists file's external and embedded subtitles by combined
// index, keeping titles that describe the track's content.
func subtitleTraitsV3(file *models.MediaFile) []subtitleTraitV3 {
	traits := make([]subtitleTraitV3, 0, len(file.ExternalSubtitles)+len(file.SubtitleTracks))
	for _, track := range file.ExternalSubtitles {
		title := track.Title
		if track.TitleIsFileName() {
			title = track.EmbeddedTitle
			if strings.TrimSpace(title) == "" {
				title = naming.SidecarSubtitleDescription(file.FilePath, track.Path)
			}
		}
		traits = append(traits, subtitleTraitV3{track.Language, strings.TrimSpace(title), track.Forced, track.HearingImpaired})
	}
	for _, track := range file.SubtitleTracks {
		title := strings.TrimSpace(track.EmbeddedTitle)
		if title == "" && !strings.EqualFold(strings.TrimSpace(track.Title), strings.TrimSpace(track.Codec)) {
			title = track.Title
		}
		traits = append(traits, subtitleTraitV3{track.Language, strings.TrimSpace(title), track.Forced, track.HearingImpaired})
	}
	return traits
}

// directPlayInputV3 plans file for direct play only. With no transformation
// and no lookup to ask, the planner can't reach a tone-map, encoder or node
// check, or read the file. The request stays whole, so the plan lists the
// file's usual qualities.
func (h *PlaybackHandler) directPlayInputV3(ctx context.Context, p planningV3, req playback.StartRequestV3, file *models.MediaFile) playback.PlannerInputV3 {
	input := playback.PlannerInputV3{
		Request:              req,
		RequestedFile:        p.plannerRequestedFile,
		EffectiveFile:        file,
		LowerVersion:         lowerVersionForFileV3(p.lowerVersion, file),
		ServerBitrateCapKbps: serverBitrateCapV3(ctx),
		Settings:             p.settings,
		Registry:             playback.NewTransformationRegistryV3(nil),
		Now:                  time.Now(),
		AttemptedKeys:        p.attemptedKeys,
		AdditionalSubtitles:  h.downloadedSubtitleInventoryV3(ctx, file),
	}
	if h.SubtitleTrackFacts != nil {
		input.SubtitleTrackFacts = h.SubtitleTrackFacts.SubtitleTrackFacts(ctx, file)
	}
	return input
}

// keepsTracksV3 reports whether candidate plays the audio track planned
// selected, offers its other audio languages, and has subtitles in the selected
// audio's language where planned does. Forced ones count apart, since players
// show them on their own.
func keepsTracksV3(planned, candidate alternateCandidateV3, viewerAudio bool) bool {
	if !keepsSelectedAudioV3(planned, candidate, viewerAudio) {
		return false
	}
	from, to := planned.file.AudioTracks, candidate.file.AudioTracks
	want := from[planned.audioIndex]
	for _, want := range from {
		if !slices.ContainsFunc(to, func(got models.AudioTrack) bool { return languageTagsAgreeV3(want.Language, got.Language) }) {
			return false
		}
	}
	for _, forced := range []bool{false, true} {
		offered := func(item playback.SubtitleInventoryItemV3) bool {
			return item.Forced == forced && !item.Unplayable && languageTagsAgreeV3(want.Language, item.Language)
		}
		if slices.ContainsFunc(planned.result.Plan.Subtitle.Inventory, offered) && !slices.ContainsFunc(candidate.result.Plan.Subtitle.Inventory, offered) {
			return false
		}
	}
	return true
}

// keepsSelectedAudioV3 reports whether candidate plays the audio track planned
// selected. Tracks without a language prove nothing, and a commentary or
// description track must carry the same title. So must a main track the viewer
// picked (viewerAudio), since a file can hold several mixes in one language.
// The title of a picked track, or its language when either has no title, must
// also name a single such track in each file.
func keepsSelectedAudioV3(planned, candidate alternateCandidateV3, viewerAudio bool) bool {
	from, to := planned.file.AudioTracks, candidate.file.AudioTracks
	if planned.audioIndex < 0 || planned.audioIndex >= len(from) || candidate.audioIndex < 0 || candidate.audioIndex >= len(to) {
		return false
	}
	want, got := from[planned.audioIndex], to[candidate.audioIndex]
	main, commentary := mediatrack.IsMainAudioTrack(want), mediatrack.IsCommentaryTrack(want)
	sameRole := func(track models.AudioTrack) bool {
		return mediatrack.IsMainAudioTrack(track) == main && mediatrack.IsCommentaryTrack(track) == commentary
	}
	if !languageTagsAgreeV3(want.Language, got.Language) || !sameRole(got) {
		return false
	}
	title, gotTitle := audioMixTitleV3(want), audioMixTitleV3(got)
	titled := title != "" && gotTitle != ""
	if titled && (viewerAudio || !main) && !strings.EqualFold(title, gotTitle) {
		return false
	}
	if !viewerAudio {
		return true
	}
	alike := func(tracks []models.AudioTrack) (count int) {
		for _, track := range tracks {
			// A bare tag agrees with several regions, so ask both tracks.
			if sameRole(track) && (languageTagsAgreeV3(want.Language, track.Language) || languageTagsAgreeV3(got.Language, track.Language)) &&
				(!titled || strings.EqualFold(title, audioMixTitleV3(track))) {
				count++
			}
		}
		return count
	}
	return alike(from) == 1 && alike(to) == 1
}

// playsMainAudioV3 reports whether candidate plays a main track, in whatever
// language.
func playsMainAudioV3(candidate alternateCandidateV3) bool {
	tracks := candidate.file.AudioTracks
	return candidate.audioIndex >= 0 && candidate.audioIndex < len(tracks) && mediatrack.IsMainAudioTrack(tracks[candidate.audioIndex])
}

// audioMixTitleV3 is the title that tells track from another mix, or "" when
// it has none. The scanner titles an untitled track with ffprobe's long name
// for its codec, which differs between two encodes of one mix.
func audioMixTitleV3(track models.AudioTrack) string {
	if title := strings.TrimSpace(track.EmbeddedTitle); title != "" {
		return title
	}
	title := strings.TrimSpace(track.Title)
	switch strings.ToLower(title) {
	case strings.ToLower(track.Codec),
		"aac (advanced audio coding)", "alac (apple lossless audio codec)",
		"atsc a/52a (ac-3)", "atsc a/52b (ac-3, e-ac-3)", "dca (dts coherent acoustics)",
		"flac (free lossless audio codec)", "mp3 (mpeg audio layer 3)", "opus (opus interactive audio codec)":
		return ""
	}
	return title
}

// cannotReplaceConversion reports whether file is out of the search for a
// lower original to play instead of a retried conversion: it ends before the
// start position. An unknown runtime counts as too short.
func (p planningV3) cannotReplaceConversion(file *models.MediaFile, position *float64) bool {
	return p.sameTracksAs != nil && position != nil && *position > 0 && *position >= float64(file.Duration)
}

// singleLanguageV3 is the primary language of tag, or "" when tag doesn't name
// one language, so two tracks with it can differ: an unknown or uncoded
// language, several languages, or none.
func singleLanguageV3(tag string) string {
	switch base := lang.PrimaryLanguage(tag); base {
	case "mis", "mul", "zxx":
		return ""
	default:
		return base
	}
}

// languageTagsAgreeV3 matches a bare tag to any region of its language, but not
// one region to another: en is en-US, es-419 isn't es-ES. A tag that doesn't
// name one language matches nothing.
func languageTagsAgreeV3(a, b string) bool {
	a, b = lang.CompatibleTag(a), lang.CompatibleTag(b)
	base := singleLanguageV3(a)
	return base != "" && base == lang.PrimaryLanguage(b) && (a == b || a == base || b == base)
}

// alternateFallbackV3 is how a start or a replan looks for another version of
// the item. The two differ in which versions they try and in how they move the
// viewer's tracks onto each.
type alternateFallbackV3 struct {
	planning     planningV3
	accessFilter catalog.AccessFilter
	// alternates are the versions to try, in order.
	alternates []*models.MediaFile
	// mapTracks moves the viewer's audio and subtitle selection, and a
	// channel's position, onto candidate by editing request. A start and a
	// replan move them from different files.
	// It returns the audio track to play, whether the subtitle was dropped,
	// and an error when the selection cannot move.
	mapTracks func(candidate *models.MediaFile, request *playback.StartRequestV3) (audioIndex int, subtitleDropped bool, err error)
	// requestedEdition is the edition the viewer asked for, which a replan
	// lists last when it was passed over only to keep the subtitle. Nil for a
	// start.
	requestedEdition *models.MediaFile
}

func (f alternateFallbackV3) isRequestedEdition(file *models.MediaFile) bool {
	return f.requestedEdition != nil && file.ID == f.requestedEdition.ID
}

func fallbackAudioLanguageV3(file *models.MediaFile, index int) string {
	if index < 0 || index >= len(file.AudioTracks) {
		return ""
	}
	return lang.PrimaryLanguage(file.AudioTracks[index].Language)
}

// A mounted alternate can lack the selected track. In that case the
// attempt still knows which language the viewer asked for.
func (p planningV3) selectedAudioLanguage(file *models.MediaFile, index int) string {
	if p.desired != nil && p.desired.Audio != nil {
		if language := lang.PrimaryLanguage(p.desired.Audio.Track.Language); language != "" {
			return language
		}
	}
	return fallbackAudioLanguageV3(file, index)
}

// planAlternateVersionV3 replaces planned, which the planner refused for a
// reason another version can avoid, with the first authorized version that
// plans. A version that drops the viewer's subtitle is held back in case none
// keeps it; when every version that plays drops it, planned's own file without
// the subtitle comes first. When none plays, keep the planned file's refusal.
func (h *PlaybackHandler) planAlternateVersionV3(ctx context.Context, f alternateFallbackV3, planned alternateCandidateV3) (chosen alternateCandidateV3, subtitleDegraded, subtitleNotShown bool) {
	// Audio permission alone blocked this track. A copy in another language
	// cannot replace it, even when the client can decode that copy.
	selectedLanguage := f.planning.selectedAudioLanguage(planned.file, planned.audioIndex)
	if planned.result.Terminal != nil && planned.result.Terminal.Reason == playback.TerminalAudioTranscodingDisabledV3 {
		f.planning.audioLanguage = selectedLanguage
	}
	var droppedSubtitle, matchingAudio *alternateCandidateV3
	if planned.request.FollowsSchedule() {
		// A version of another length can't show the whole program in its slot,
		// so it is tried after those that fill it.
		// A replan knows only the ID of a requested file that is gone.
		scheduled := f.planning.plannerRequestedFile
		if scheduled.Duration <= 0 {
			scheduled = planned.file
		}
		rank := func(file *models.MediaFile) int {
			if file != nil && fillsSlotV3(planned.request, scheduled, file) {
				return 0
			}
			return 1
		}
		slices.SortStableFunc(f.alternates, func(a, b *models.MediaFile) int { return cmp.Compare(rank(a), rank(b)) })
	}
	for _, alternate := range f.alternates {
		// Parts of a presentation share the item and edition, but play different content.
		if alternate == nil || alternate.PresentationPartIndex != planned.file.PresentationPartIndex {
			continue
		}
		candidate, subtitleDropped, ok := h.planAlternateCandidateV3(ctx, f, planned.request, alternate)
		if !ok {
			continue
		}
		switch {
		case candidate.result.Terminal != nil:
			// A video refusal can also lead to a copy that needs audio conversion.
			if candidate.result.Terminal.Reason == playback.TerminalAudioTranscodingDisabledV3 {
				f.planning.audioLanguage = selectedLanguage
			}
		case subtitleDropped:
			// Prefer a version that keeps the viewer's subtitle; hold this one
			// back in case none does. The requested edition outranks any other
			// version held back.
			if droppedSubtitle == nil || f.isRequestedEdition(candidate.file) {
				droppedSubtitle = &candidate
			}
			// A later audio refusal can rule out the first held copy.
			if selectedLanguage != "" && (matchingAudio == nil || f.isRequestedEdition(candidate.file)) &&
				fallbackAudioLanguageV3(candidate.file, candidate.audioIndex) == selectedLanguage {
				matchingAudio = &candidate
			}
		default:
			return candidate, false, false
		}
	}
	if f.planning.audioLanguage != "" {
		droppedSubtitle = matchingAudio
	}
	// A held-back requested edition is already the picture the viewer asked
	// for, so it keeps its place.
	if droppedSubtitle != nil && !f.isRequestedEdition(droppedSubtitle.file) && planned.result.SubtitleRefusal() {
		// The planner pinned planned's refusal on the subtitle, and every
		// sibling that plays drops the subtitle too. Playing planned's file
		// without it keeps its picture, when that plan can run.
		if candidate := h.planWithoutSubtitleV3(ctx, h.plannerInputV3(ctx, f.planning, planned.request, planned.file, planned.audioIndex)); candidate != nil {
			return *candidate, true, true
		}
	}
	if droppedSubtitle != nil {
		return *droppedSubtitle, true, false
	}
	return planned, false, false
}

// planAlternateCandidateV3 plans alternate with request's selection moved onto
// it. Skip versions that are missing, inaccessible or cannot carry the selection.
func (h *PlaybackHandler) planAlternateCandidateV3(ctx context.Context, f alternateFallbackV3, request playback.StartRequestV3, alternate *models.MediaFile) (candidate alternateCandidateV3, subtitleDropped, ok bool) {
	file := h.ensurePlaybackProbe(ctx, alternate)
	// The sibling was authorized on its stored resolution, which its first
	// probe can fill in above the viewer's ceiling.
	if !catalog.FileAllowedByAccess(file, f.accessFilter) || multipartSeekPastEnd(file, request.StartPosition) {
		return alternateCandidateV3{}, false, false
	}
	candidate = alternateCandidateV3{file: file, request: request}
	var err error
	candidate.audioIndex, subtitleDropped, err = f.mapTracks(file, &candidate.request)
	if err != nil {
		return alternateCandidateV3{}, false, false
	}
	if f.planning.audioLanguage != "" && fallbackAudioLanguageV3(file, candidate.audioIndex) != f.planning.audioLanguage {
		return alternateCandidateV3{}, false, false
	}
	if err := preflightPlaybackFile(ctx, file, h.MissingMarker, h.EventsHub); err != nil {
		return alternateCandidateV3{}, false, false
	}
	candidate.result, candidate.toneMapErr = h.planPlaybackWithCapabilitiesV3(ctx, h.plannerInputV3(ctx, f.planning, candidate.request, file, candidate.audioIndex))
	return candidate, subtitleDropped, true
}

// planWithoutLowerVersionV3 retries the original file under its own policy
// when no alternate could serve the lower quality. Return that plan or its
// refusal, since the initial refusal may only have directed us to a lower
// version. Nil means there was no lower version to reconsider.
func (h *PlaybackHandler) planWithoutLowerVersionV3(ctx context.Context, input playback.PlannerInputV3) *alternateCandidateV3 {
	if input.LowerVersion == nil {
		return nil
	}
	input.LowerVersion = nil
	result, toneMapErr := h.planPlaybackWithCapabilitiesV3(ctx, input)
	return &alternateCandidateV3{file: input.EffectiveFile, request: input.Request, audioIndex: input.AudioTrackIndex, result: result, toneMapErr: toneMapErr}
}

var errPreferredDirectVersionUnavailableV3 = errors.New("no suitable direct-play version is available on the chosen route")
var errRecheckOriginalRouteV3 = errors.New("the original file needs its own connection budget after a refused HLS copy")

// startPlaybackWithRetryV3 replans once for a lost proxy pin or a refused
// cache copy, and when an optional version or the conversion it was to replace
// cannot start. Each of those leaves one route fewer to try, so this ends. The
// search for a version also ends with the request's file-check deadline.
func (h *PlaybackHandler) startPlaybackWithRetryV3(r *http.Request, body []byte) (playback.DecisionResponseV3, error) {
	ctx, retry := withKeyRetryV3(withSourceReachV3(r.Context()))
	r = r.WithContext(ctx)
	for {
		response, err := h.startPlaybackApplicationV3(r, body)
		switch {
		case errors.Is(err, errRecheckOriginalRouteV3):
			retry.pinned, retry.ignoreClientCache = false, true
		case errors.Is(err, errPreferredDirectVersionUnavailableV3):
			retry.pinned, retry.unkeyed = false, retry.unkeyed || retry.apiHostLeft()
		case errors.Is(err, errPinnedRouteLostV3) && !retry.unkeyed:
			retry.unkeyed = true
		default:
			return response, err
		}
	}
}

func (h *PlaybackHandler) startPlaybackApplicationV3(r *http.Request, body []byte) (playback.DecisionResponseV3, error) {
	r = r.WithContext(withDownloadedSubtitlesCacheV3(withPlaybackRoutingPolicySnapshotV3(r.Context(), h.playbackRoutingPolicyV3())))
	timings := newPlaybackStartTimingsV3()
	var req playback.StartRequestV3
	defer func() { timings.log(r.Context(), req.PlaybackAttemptID) }()
	if err := json.Unmarshal(body, &req); err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid protocol v3 request body")
	}
	warnings, err := req.NormalizeAndValidate()
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", err.Error())
	}
	timings.mark("decode_validate")
	profileID := apimw.GetProfileID(r.Context())
	if profileID == "" {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "X-Profile-Id header is required")
	}
	if req.ProfileID != profileID {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "profile_id must match X-Profile-Id")
	}
	userID := apimw.GetUserID(r.Context())
	deviceID := deviceMetadataFromRequest(r).DeviceID
	requestDigests := newPlaybackStartRequestDigestsV3(body, deviceID)
	// Wave 1: overlap attempt idempotency lookup, direct-path state lookup,
	// authorized file load, and planner settings reads instead of paying four
	// serial Postgres RTTs. A replay answers from the stored attempt as soon as
	// that lookup returns, without waiting on the other three.
	var (
		existing      *playback.AttemptRecordV3
		lookupErr     error
		requestedFile *models.MediaFile
		fileErr       error
		settings      playback.PlannerSettingsV3
		settingsErr   error
		direct        *directRequestV3
		wave1         sync.WaitGroup

		directTook, fileLoadTook, settingsTook time.Duration
	)
	attemptLooked := make(chan struct{})
	go func() {
		defer close(attemptLooked)
		existing, lookupErr = h.PlanStoreV3.GetAttemptByPlaybackAttemptID(r.Context(), req.PlaybackAttemptID)
	}()
	// An early return below cancels the other three reads so they stop holding
	// database connections. Their results are recorded only on the path that
	// uses them.
	speculativeCtx, cancelSpeculative := context.WithCancel(r.Context())
	defer cancelSpeculative()
	// They can still run after an early return, when the request's headers are
	// the caller's again, so the read that uses them gets a copy.
	fileRequest := r.Clone(speculativeCtx)
	wave1.Add(3)
	go func() {
		defer wave1.Done()
		defer timeReadV3(&directTook)()
		direct = h.readDirectRequestV3(speculativeCtx, userID, req.MediaTransport, true)
	}()
	go func() {
		defer wave1.Done()
		defer timeReadV3(&fileLoadTook)()
		requestedFile, fileErr = h.loadAuthorizedFile(fileRequest, req.FileID)
	}()
	go func() {
		defer wave1.Done()
		defer timeReadV3(&settingsTook)()
		settings, settingsErr = h.plannerSettingsV3Result(speculativeCtx)
	}()
	<-attemptLooked
	timings.mark("idempotency")
	if lookupErr == nil {
		cancelSpeculative()
		return h.replayExistingStartAttemptV3(r.Context(), userID, profileID, req, requestDigests, existing)
	}
	if !errors.Is(lookupErr, playback.ErrSessionNotFound) {
		cancelSpeculative()
		return playback.DecisionResponseV3{}, playbackAttemptStoreOperationError(lookupErr, "Failed to check playback attempt idempotency")
	}
	wave1.Wait()
	timings.recordParallel("direct_state", directTook)
	timings.recordParallel("file_load_probe", fileLoadTook)
	timings.recordParallel("planner_settings", settingsTook)
	directCtx := attachDirectRequestV3(r.Context(), direct)
	r = r.WithContext(withServerBitrateCapV3(directCtx, requestBitrateCapV3(directCtx)))
	if fileErr != nil {
		return playback.DecisionResponseV3{}, playbackFileOperationError(fileErr)
	}
	partyRevision, err := h.preparePartyStart(r.Context(), userID, &req)
	if err != nil {
		return playback.DecisionResponseV3{}, err
	}
	requestedFile = h.ensurePlaybackProbe(r.Context(), requestedFile)
	timings.mark("file_load_probe")
	// The exact app identity is logged with every decision so a route or
	// terminal reported against one build is attributable without asking the
	// user which version they are running. It is read before the first
	// refusal below, which records who was refused.
	clientInfo := playbackClientInfoForStartV3(r, req.ClientPlaybackContext)
	if refusal := h.noLegalRouteV3(r.Context()); refusal != nil {
		return h.refuseStartV3(r.Context(), userID, profileID, req, requestDigests, requestedFile.ID, requestedFile.ID, startRefusalSubjectV3{client: clientInfo, mediaItemID: playbackProgressTarget(requestedFile)}, refusal)
	}
	audioIndex, audioDegraded, err := resolveV3AudioIndex(requestedFile, req.AudioTrackID, req.AudioTrackIndex)
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", err.Error())
	}
	if audioDegraded {
		warnings = append(warnings, playback.AudioTrackUnavailableWarningV3())
	}
	effectiveFile := requestedFile
	// Wave 2: overlap saved audio preference, filesystem preflight, and saved
	// resume position reads while preserving exact error precedence.
	needAudioPref := req.AudioTrackID == "" && req.AudioTrackIndex == nil
	needSaved := readsSavedPointV3(req, requestedFile)
	var (
		prefAudioIndex int
		prefSaved      bool
		prefAudioErr   error
		preflightErr   error
		saved          *userstore.WatchProgress
		savedErr       error
		wave2          sync.WaitGroup

		prefAudioTook, preflightTook, resumeTook time.Duration
	)
	wave2.Add(1)
	go func() {
		defer wave2.Done()
		defer timeReadV3(&preflightTook)()
		preflightErr = preflightPlaybackFile(r.Context(), effectiveFile, h.MissingMarker, h.EventsHub)
	}()
	if needAudioPref {
		wave2.Add(1)
		go func() {
			defer wave2.Done()
			defer timeReadV3(&prefAudioTook)()
			prefAudioIndex, prefSaved, prefAudioErr = h.preferredAudioTrackIndexV3(r.Context(), userID, profileID, deviceID, requestedFile)
		}()
	}
	if needSaved {
		wave2.Add(1)
		go func() {
			defer wave2.Done()
			defer timeReadV3(&resumeTook)()
			saved, savedErr = h.savedProgressV3(r.Context(), userID, profileID, requestedFile)
		}()
	}
	wave2.Wait()
	timings.recordParallel("audio_preference", prefAudioTook)
	timings.recordParallel("file_preflight", preflightTook)
	timings.recordParallel("resume", resumeTook)

	// serverAudio marks a track the server chose by preference alone, which
	// the request's capabilities may still refine below.
	serverAudio := false
	if needAudioPref {
		if prefAudioErr != nil {
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to load the saved audio preference")
		}
		audioIndex = prefAudioIndex
		serverAudio = !prefSaved
	}
	canStart := preflightErr == nil || h.canStartAnotherVersionV3(r, req, requestedFile, preflightErr)
	timings.mark("file_preflight")
	if !canStart {
		return playback.DecisionResponseV3{}, startPreflightOperationError(preflightErr, req.Origin)
	}
	// preferredAudio is that choice before the refinement, which a later
	// switch to another version refines again on that version.
	preferredAudio := audioIndex
	if serverAudio && settingsErr == nil && preflightErr == nil {
		audioIndex = h.playableStartAudioV3(r.Context(), req, requestedFile, requestedFile, audioIndex, settings)
		timings.mark("audio_capabilities")
	}
	// The viewer's intent on the requested file, before any version fallback
	// remaps it; replans restore it on a version that has it.
	intent := startIntentV3{partyRevision: partyRevision, audio: playback.DesiredAudioFromFile(requestedFile, audioIndex)}
	if req.SubtitleTrackID != "" || req.SubtitleTrackIndex != nil {
		intent.subtitle = &playback.TrackIdentityV3{ID: req.SubtitleTrackID, Index: copyOptionalIntV3(req.SubtitleTrackIndex)}
	}
	var holdUntil float64
	if needSaved {
		if savedErr != nil {
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to load saved playback progress")
		}
		start, opErr := h.applyStartResumeV3(r, req, requestedFile, audioIndex, saved)
		if opErr != nil {
			return playback.DecisionResponseV3{}, opErr
		}
		effectiveFile, audioIndex, req.StartPosition, holdUntil = start.file, start.audioIndex, start.position, start.holdUntil
	}
	// Set here and nowhere else: the durable request must not carry a client's.
	req.MultipartStart = nil
	if parttimeline.IsVideoPart(effectiveFile) || holdUntil > 0 {
		req.MultipartStart = &playback.MultipartStartV3{PartIndex: effectiveFile.PresentationPartIndex, HoldUntilSeconds: holdUntil}
	}
	var resumeTracks *playback.DesiredTracksV3
	if effectiveFile.ID != requestedFile.ID && parttimeline.IsVideoPart(effectiveFile) {
		subject := startRefusalSubjectV3{client: clientInfo, mediaItemID: playbackProgressTarget(effectiveFile)}
		index := trackIdentityIndexV3(intent.subtitle, requestedFile, "subtitle")
		if intent.subtitle != nil && index < 0 {
			return h.refuseStartV3(r.Context(), userID, profileID, req, requestDigests, requestedFile.ID, effectiveFile.ID, subject, &transportErrorV3{reason: "subtitle_track_invalid", message: "The selected subtitle identity is invalid."})
		}
		subtitle, err := h.desiredSubtitleFromFileV3(r.Context(), requestedFile, index)
		if err == nil {
			resumeTracks = &playback.DesiredTracksV3{Audio: intent.audio, Subtitle: subtitle}
			_, err = h.applyDesiredTracksV3(r.Context(), resumeTracks, effectiveFile, &req)
		}
		if err != nil {
			return h.refuseStartV3(r.Context(), userID, profileID, req, requestDigests, requestedFile.ID, effectiveFile.ID, subject, subtitleArtifactErrorV3("Failed to resolve the selected subtitle.", err))
		}
	}
	timings.mark("resume")
	// If resume selected a specific presentation part, alternate playback must
	// stay on that same part. Sibling parts are not interchangeable versions.
	alternateBase := requestedFile
	if effectiveFile.PresentationPartTotal > 1 && effectiveFile.PresentationPartIndex > 0 {
		alternateBase = effectiveFile
	}
	// The start plans under the connection key of the host that will serve its
	// media (see planUnderKeysV3). The request, file and audio track as they
	// stand here are what every pass starts from.
	baseReq, baseFile, baseAudioIndex := req, effectiveFile, audioIndex
	viewerAllowsAlternateVersions := req.AllowAlternateVersions
	retry := keyRetryFromContext(r.Context())
	if retry.keepsConversion() {
		// Keep the original through both hosts' bandwidth passes, including
		// when the conversion itself needs a proxy. Only a lower original can
		// replace it (keyRetryV3.planLowerVersions).
		baseReq.AllowAlternateVersions = new(false)
	}
	// Every planning pass of this start shares one bound on reading indexes.
	r = r.WithContext(withCueIndexReadsV3(r.Context()))
	var replacedConversion *alternateCandidateV3
	policy := h.playbackRoutingPolicyForContextV3(r.Context())
	pass, r := planUnderKeysV3(h, r, h.connectionKeyV3(r.Context(), mediaHostAPI),
		func(keys keyPassV3) startPassV3 {
			if replacedConversion != nil && keys.unkeyed {
				// The pinned proxy preview could not serve the optional
				// version. Retry the conversion under the key of its host.
				return startPassV3{}
			}
			planned := h.planStartPassV3(r, keys, baseReq, requestedFile, alternateBase, baseFile, baseAudioIndex, preferredAudio, serverAudio, settings, settingsErr, resumeTracks, replacedConversion)
			if replacedConversion == nil {
				replacedConversion = planned.replacedConversion
			}
			return planned
		},
		func(p startPassV3) playback.PlannerResultV3 { return p.result },
		func(p startPassV3) mediaAuthModeV3 {
			return withNativeDeliveryFeaturesV3(headerAuthenticatedMediaV3(p.req.ClientFeatures), p.req)
		},
		func(p startPassV3) bool { return p.storeErr })
	// A pass that failed to read the store planned nothing, so it can't rule
	// out the direct version.
	if pass.storeErr {
		return playback.DecisionResponseV3{}, dependencyUnavailableErrorV3("Playback state is temporarily unavailable")
	}
	if replacedConversion != nil && pass.replacedConversion == nil {
		if err := r.Context().Err(); err != nil {
			return playback.DecisionResponseV3{}, err
		}
		retry.replacedConversion = replacedConversion
		return playback.DecisionResponseV3{}, errPreferredDirectVersionUnavailableV3
	}
	req, effectiveFile, audioIndex, planning := pass.req, pass.file, pass.audioIndex, pass.planning
	// The retry pins only this start. Preserve the viewer's choice for later replans.
	req.AllowAlternateVersions = viewerAllowsAlternateVersions
	playsConversion := retry.keepsConversion() && effectiveFile.ID == retry.replacedConversion.file.ID
	intent.anotherVersionMayStart = pass.replacedConversion != nil || retry.keepsConversion()
	learnedLimit, unlimitedReq, unlimitedFile, unlimitedAudioIndex := pass.learnedLimit, pass.unlimitedReq, pass.unlimitedFile, pass.unlimitedAudioIndex
	if resumeTracks != nil && intent.subtitle != nil && pass.result.Plan != nil && pass.result.Plan.SelectedTracks.Subtitle == nil && len(pass.warnings) == 0 {
		warnings = append(warnings, playback.SubtitleTrackUnavailableWarningV3())
	}
	warnings = append(warnings, pass.warnings...)
	timings.mark("planning")
	result := pass.result
	if result.Terminal != nil && preflightErr != nil && sourceOutOfReachV3(r.Context(), effectiveFile) {
		// No other version plays either.
		return playback.DecisionResponseV3{}, startPreflightOperationError(preflightErr, req.Origin)
	}
	clientInfo.Origin = string(req.Origin)
	clientInfo = clientInfo.Normalized()
	refusalSubject := startRefusalSubjectV3{client: clientInfo, mediaItemID: playbackProgressTarget(effectiveFile), settingsDependent: result.SettingsDependentRefusal}
	if result.Terminal != nil {
		slog.InfoContext(r.Context(), "playback plan decided", append([]any{
			logComponentKey, playbackLogValueV3,
			requestIDLogKeyV3, chimw.GetReqID(r.Context()),
			"outcome", "terminal",
			"reason", result.Terminal.Reason,
			"file_id", effectiveFile.ID,
			"quality_preference", req.QualityPreference,
		}, clientInfo.LogAttrs()...)...)
		response, persistErr := h.persistTerminalStartDecisionV3(r.Context(), userID, profileID, req, requestDigests, requestedFile.ID, effectiveFile.ID, refusalSubject, playback.NewTerminalResponseV3(result.Terminal.Reason, result.Terminal.Message, result.Terminal.Retryable))
		if persistErr != nil {
			return playback.DecisionResponseV3{}, playbackPersistenceOperationError(persistErr)
		}
		if response.Terminal != nil {
			h.enqueueRouteEventV3(playback.RouteEventRecordV3{RouteEventV3: playback.RouteEventV3{ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: req.PlaybackAttemptID, Event: playback.RouteEventTerminalV3, FallbackReason: response.Terminal.Reason, OutputContextID: req.ClientPlaybackContext.Output.OutputContextID}, UserID: userID, ProfileID: profileID, ClientName: clientInfo.Name, ClientVersion: clientInfo.Version, ClientBuild: clientInfo.Build, ClientChannel: clientInfo.Channel, ClientModel: req.ClientPlaybackContext.Device.Model})
		}
		return response, nil
	}
	// A refused progressive remux was escalated inside the pass, before the
	// decision is logged or a session is opened, so the logged route is the one
	// that will actually run.
	if pass.escalateErr != nil {
		persistedResponse, persistErr := h.startFailureDecisionV3(r.Context(), userID, profileID, req, requestDigests, requestedFile.ID, effectiveFile.ID, refusalSubject, pass.escalateErr)
		if persistErr != nil {
			return playback.DecisionResponseV3{}, playbackPersistenceOperationError(persistErr)
		}
		return persistedResponse, nil
	}
	timings.mark("remux_escalation")
	// Marked on the plan that will run, after every fallback that can replace it.
	markLearnedLimit(&result, learnedLimit, requestedFile, pass.req, serverBitrateCapV3(r.Context()))
	if result.Plan != nil && result.Plan.BandwidthLimit != nil {
		// Bitrates alone cannot tell whether the requested file could play. When
		// compatibility, or the budget the start has without the limit, picks
		// the same version, or nothing plays without it, the limit lowered
		// nothing.
		readingErr := h.applyConnectionReading(r, &unlimitedReq, pass.read)
		// The lowest budget may be the limit's own.
		planning.lowestBudget = false
		var unlimited alternateCandidateV3
		if pass.replacedConversion != nil {
			conversion := *pass.replacedConversion
			conversion.request = unlimitedReq
			unlimited = h.preferDirectVersionV3(r, planning, alternateBase, conversion)
		} else {
			unlimitedFile, unlimitedReq, unlimitedAudioIndex = h.lowerBufferedVersion(r, unlimitedReq, unlimitedFile, unlimitedFile, unlimitedAudioIndex, &planning)
			unlimited, _ = h.planStartV3(r, planning, unlimitedReq, alternateBase, unlimitedFile, unlimitedAudioIndex)
		}
		if readingErr != nil || unlimited.result.Plan == nil || deliveredKbpsV3(result.Plan) >= deliveredKbpsV3(unlimited.result.Plan) {
			result.Plan.BandwidthLimit = nil
		}
		timings.mark("unlimited_planning")
	}
	// Matching across files isn't reversible. Remember a refined track on
	// this version without losing the selection on the requested file.
	if planning.serverAudio && effectiveFile.ID != requestedFile.ID &&
		(intent.audio == nil || intent.audio.ResolveOn(effectiveFile) != audioIndex) {
		intent.alternateAudio = playback.DesiredAudioFromFile(effectiveFile, audioIndex)
	}
	appendStartWarningsV3(&result, warnings)
	var response playback.DecisionResponseV3
	var statusErr *transportErrorV3
	tried := []*playback.PlanV3{result.Plan}
	if playsConversion && retry.conversionRefusal != nil {
		// Nothing can replace the conversion, which was refused already.
		statusErr = retry.conversionRefusal
	} else {
		response, statusErr = h.startPlannedPlaybackV3(r, userID, profileID, req, requestDigests, requestedFile, effectiveFile, audioIndex, intent, result, clientInfo)
		if fallback, ok := h.replanWithoutOptionalRouteV3(r.Context(), headerAuthenticatedMediaV3(req.ClientFeatures), func() (playback.PlannerInputV3, bool) {
			return h.plannerInputV3(r.Context(), planning, req, effectiveFile, audioIndex), true
		}, result, statusErr); ok {
			// The copy and the original can use different hosts. A refused
			// copy may not even have resolved a host to preview. Let the
			// original choose its route and version from the initial request.
			if result.ClientCacheCopy && fallback.Plan.Delivery == playback.DeliveryOriginalHTTPV3 &&
				!retry.ignoreClientCache && !retry.unkeyed &&
				h.connectionKeyV3(r.Context(), mediaHostAPI) != h.connectionKeyV3(r.Context(), mediaHostProxy) {
				return playback.DecisionResponseV3{}, errRecheckOriginalRouteV3
			}
			appendStartWarningsV3(&fallback, warnings)
			result, tried = fallback, append(tried, fallback.Plan)
			response, statusErr = h.startPlannedPlaybackV3(r, userID, profileID, req, requestDigests, requestedFile, effectiveFile, audioIndex, intent, result, clientInfo)
		}
	}
	timings.mark("session_transport_commit")
	if statusErr != nil {
		anotherMayStart := intent.anotherVersionMayStart && statusErr.leavesOtherRoutes() && r.Context().Err() == nil
		if anotherMayStart && !playsConversion && retry.versionFailed(pass.replacedConversion, policy, audioIndex, tried...) {
			return playback.DecisionResponseV3{}, errPreferredDirectVersionUnavailableV3
		}
		if retry.lost(statusErr) {
			return playback.DecisionResponseV3{}, errPinnedRouteLostV3
		}
		if anotherMayStart && playsConversion && retry.conversionRefusal == nil {
			retry.conversionRefusal = statusErr
			return playback.DecisionResponseV3{}, errPreferredDirectVersionUnavailableV3
		}
		if errors.Is(statusErr.cause, playback.ErrPartyPreparationExists) {
			return playback.DecisionResponseV3{}, preparationConflict()
		}
		if statusErr.reason == "playback_attempt_reused" {
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "playback_attempt_reused", statusErr.message)
		}
		failureAttrs := []any{
			logComponentKey, playbackLogValueV3,
			"reason", statusErr.reason,
			"retryable", statusErr.retryable,
			"playback_attempt_id", req.PlaybackAttemptID,
			"requested_file_id", requestedFile.ID,
			"effective_file_id", effectiveFile.ID,
		}
		if statusErr.cause != nil {
			failureAttrs = append(failureAttrs, "error", statusErr.cause)
		}
		switch {
		case statusErr.reason == policyErrorInternal:
			slog.ErrorContext(r.Context(), "protocol v3 planned playback failed", failureAttrs...)
		case statusErr.cause != nil:
			slog.WarnContext(r.Context(), "protocol v3 planned playback failed", failureAttrs...)
		default:
			slog.InfoContext(r.Context(), "protocol v3 planned playback failed", failureAttrs...)
		}
		return h.refuseStartV3(r.Context(), userID, profileID, req, requestDigests, requestedFile.ID, effectiveFile.ID, refusalSubject, statusErr)
	}
	timings.mark("response_ready")
	return response, nil
}

type playbackStartRequestDigestsV3 struct {
	current string
	legacy  string
}

// playbackClientInfoForStartV3 resolves the client's app identity for a v3
// start request. The X-Silo-Client-* headers win because they are present on
// every request; the start body's client_playback_context is the fallback for
// clients that report their app identity only there. All values stay opaque —
// they are trimmed and length-clamped when the session stamps them.
//
// The device is the one the client declared for the profile device registry,
// PlaybackCaller.DeclaredDevice.
//
// The fallback applies only to a client that named itself. client_playback_context
// carries no app name, so nothing in the body can identify a nameless client
// anyway — it is labeled from its user agent, and its app_version is a
// free-form platform string rather than the marketing version client_version
// promises. The web player, for one, reports the literal "web" there; taking it
// unconditionally would write "web" into the one field that is contractually
// semver, on every browser session.
func playbackClientInfoForStartV3(r *http.Request, clientContext playback.ClientPlaybackContextV3) playback.ClientInfo {
	info := playback.ClientInfoFromRequest(r)
	device, _ := r.Context().Value(playbackDeclaredDeviceContextKey{}).(DeviceMetadata)
	info.DeviceID, info.DevicePlatform = device.DeviceID, device.DevicePlatform
	if info.Name == "" {
		return info.Normalized()
	}
	if info.Version == "" {
		info.Version = strings.TrimSpace(clientContext.AppVersion)
	}
	if info.Build == "" {
		info.Build = strings.TrimSpace(clientContext.AppBuild)
	}
	if info.Channel == "" {
		info.Channel = strings.TrimSpace(clientContext.AppChannel)
	}
	// The header half is already normalized; body-sourced values have to be
	// clamped too before they reach the decision log and the route event.
	return info.Normalized()
}

// newPlaybackStartRequestDigestsV3 fingerprints both the body and normalized
// device identity because either can change the selected playback plan. It
// also retains the pre-device digest while attempts written by an older
// server can still be replayed during a rolling deployment.
func newPlaybackStartRequestDigestsV3(body []byte, deviceID string) playbackStartRequestDigestsV3 {
	hasher := sha256.New()
	_, _ = fmt.Fprintf(hasher, "%d:", len(body))
	_, _ = hasher.Write(body)
	_, _ = hasher.Write([]byte(deviceID))
	legacy := sha256.Sum256(body)
	return playbackStartRequestDigestsV3{
		current: hex.EncodeToString(hasher.Sum(nil)),
		legacy:  hex.EncodeToString(legacy[:]),
	}
}

func (d playbackStartRequestDigestsV3) matches(stored string) bool {
	return stored == "" || stored == d.current || stored == d.legacy
}

func appendStartWarningsV3(result *playback.PlannerResultV3, warnings []playback.DegradationWarningV3) {
	if result == nil || len(warnings) == 0 {
		return
	}
	if result.Plan != nil {
		result.Plan.DegradationWarnings = append(result.Plan.DegradationWarnings, warnings...)
	}
}

func (h *PlaybackHandler) replayExistingStartAttemptV3(ctx context.Context, userID int, profileID string, req playback.StartRequestV3, requestDigests playbackStartRequestDigestsV3, existing *playback.AttemptRecordV3) (playback.DecisionResponseV3, error) {
	if existing.UserID != userID || existing.ProfileID != profileID || existing.RequestedMediaFileID != req.FileID ||
		!requestDigests.matches(existing.RequestDigest) {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "playback_attempt_reused", "The playback attempt ID belongs to a different request")
	}
	response := decisionResponseFromAttemptV3(existing)
	// A terminal publishes no subtitle URLs, so it replays on either
	// surface; the surface check protects only a playable plan.
	if response.Terminal != nil {
		return response, nil
	}
	if err := requireAttemptAPISurfaceV3(existing, req.ClientFeatures); err != nil {
		return playback.DecisionResponseV3{}, err
	}
	// The replayed plan is only usable while its session is alive; a dead
	// session must surface as a retryable terminal so the client mints a
	// fresh attempt instead of replaying a plan it can never stream. A
	// stopped attempt is dead on every replica, whether or not this one
	// still holds the session.
	if existing.SessionID == "" {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Stored playback attempt has no replayable decision")
	}
	if existing.StoppedAt != nil {
		return playback.NewTerminalResponseV3(terminalSessionExpiredV3, "The playback session for this attempt has ended.", true), nil
	}
	if !h.hasLiveSessionV3(existing.SessionID) {
		return playback.NewTerminalResponseV3(terminalSessionExpiredV3, "The playback session for this attempt has ended.", true), nil
	}
	return h.gateReplayV3(ctx, userID, response)
}

func (h *PlaybackHandler) hasLiveSessionV3(sessionID string) bool {
	_, err := h.sessionMgr.GetSession(sessionID)
	return err == nil
}

// startPlannedPlaybackV3 creates a session and transport for an accepted plan.
func (h *PlaybackHandler) startPlannedPlaybackV3(r *http.Request, userID int, profileID string, req playback.StartRequestV3, requestDigests playbackStartRequestDigestsV3, requestedFile, effectiveFile *models.MediaFile, audioIndex int, intent startIntentV3, result playback.PlannerResultV3, clientInfo playback.ClientInfo) (playback.DecisionResponseV3, *transportErrorV3) {
	if result.Plan == nil {
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: "internal_error", message: "The server produced no playback plan."}
	}
	mode := withNativeDeliveryFeaturesV3(headerAuthenticatedMediaV3(req.ClientFeatures), req)
	mode.freshStart = true
	ctx := playback.WithClientInfo(r.Context(), clientInfo)
	if intent.partyRevision != 0 {
		ctx = playback.WithPartyPreparation(ctx)
	}
	ctx = remote.WithAttempt(ctx, req, apimw.LoginSessionID(r.Context()))
	session, err := h.sessionMgr.StartSessionWithFilesContext(ctx, userID, profileID, effectiveFile.ID, requestedFile.ID, result.PlayMethod, result.TranscodeAudio)
	if err != nil {
		return playback.DecisionResponseV3{}, sessionStartErrorV3(err)
	}
	// A sequence of slow route attempts can outlast a shared reservation.
	// Bound preparation through SaveAttempt. The durable plan takes over
	// accounting from there, so publication still uses the original request.
	request := r
	deadline := session.StartupDeadline()
	if !deadline.IsZero() {
		preparation, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		r = r.WithContext(preparation)
	}
	// alreadyEnded is set by an abort that found no session left to end: a stop
	// got there first.
	sessionID, alreadyEnded := session.ID, false
	abort := func() {
		err := h.stopPlaybackSessionByID(context.WithoutCancel(r.Context()), sessionID, "")
		alreadyEnded = errors.Is(err, playback.ErrSessionNotFound)
	}
	// discard is an abort without history or a provider notice.
	discard := func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), partyCleanupTimeout)
		defer cancel()
		alreadyEnded = errors.Is(h.discardRefusedStartSessionV3(cleanup, sessionID), playback.ErrSessionNotFound)
	}
	if intent.partyRevision != 0 || intent.anotherVersionMayStart || result.OptionalRoute() {
		// A failed preparation or a route we may retry has yet to play.
		abort = discard
	}
	if req.ProgressPersistence == playback.ProgressPersistenceClientV3 || !sessionKeepsMultipartProgressV3(effectiveFile, req.ClientFeatures) {
		if err := h.sessionMgr.SetProgressPersistenceDisabled(session.ID, true); err != nil {
			abort()
			return playback.DecisionResponseV3{}, &transportErrorV3{
				reason:  "internal_error",
				message: "Failed to establish the requested progress persistence policy.",
				cause:   err,
			}
		}
	}
	if err := h.sessionMgr.UpdateAudioTrack(session.ID, audioIndex, result.PlayMethod); err != nil {
		abort()
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: "internal_error", message: "Failed to select the playback audio track.", cause: err}
	}
	position := floatOrZeroHandlerV3(req.StartPosition)
	if err := h.sessionMgr.UpdateProgress(session.ID, position, intent.partyRevision != 0); err != nil {
		abort()
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: "internal_error", message: "Failed to initialize the playback timeline.", cause: err}
	}
	session, err = h.sessionMgr.GetSession(session.ID)
	if err != nil {
		abort()
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: "internal_error", message: "Failed to load the initialized playback session.", cause: err}
	}
	result.Plan.SessionID = session.ID
	if strings.TrimSpace(result.TranscodePreset) == "" {
		result.TranscodePreset = playback.NormalizeTranscodePreset(h.playbackConfig().TranscodePreset)
	}
	// The recipe is frozen after the transport, not before: only a started
	// transport knows which tone-map executor the node actually confirmed, and
	// the frozen recipe has to record that rather than the requested one.
	transport, transportErr := h.prepareTransportV3(r, session, effectiveFile, result, mode)
	if transportErr != nil {
		abort()
		if alreadyEnded {
			// Preparation can fail before it looks at the session again. The
			// stop is final all the same: nothing else may start for it.
			return playback.DecisionResponseV3{}, &transportErrorV3{
				reason: terminalSessionExpiredV3, message: "The playback session ended before its route could be prepared.", retryable: true, cause: transportErr,
			}
		}
		return playback.DecisionResponseV3{}, routePreparationErrorV3(transportErr)
	}
	// One line per final plan decision so route selection is reconstructible
	// from server logs.
	slog.InfoContext(r.Context(), "playback plan decided", append([]any{
		logComponentKey, playbackLogValueV3,
		requestIDLogKeyV3, chimw.GetReqID(r.Context()),
		"outcome", "plan",
		"decision_reason", result.Plan.DecisionReason,
		"delivery", result.Plan.Delivery,
		"play_method", string(result.PlayMethod),
		"requested_file_id", requestedFile.ID,
		"effective_file_id", effectiveFile.ID,
		"dv_profile", result.Plan.Source.DVProfile,
		"dynamic_range", result.Plan.Source.DynamicRange,
		"target_resolution", result.TargetResolution,
		"target_bitrate_kbps", result.TargetBitrateKbps,
		"quality_preference", req.QualityPreference,
		bandwidthEstimateLogKeyV3, intOrZeroHandlerV3(req.BandwidthEstimateKbps),
	}, clientInfo.LogAttrs()...)...)
	applyTransportToneMapModeV3(&result, transport)
	frozenRecipe, frozenErr := h.freezeExecutableRecipeV3(r.Context(), effectiveFile, result)
	if frozenErr != nil {
		transport.rollback()
		abort()
		return playback.DecisionResponseV3{}, subtitleArtifactErrorV3("Failed to freeze the selected subtitle identity.", frozenErr)
	}
	h.setPlanStreamURLsV3(r.Context(), result.Plan, transport, req.ClientFeatures, apimw.LoginSessionID(r.Context()) != "")
	attributeTransportV3(r.Context(), result.Plan, &transport, nil)
	startEntry := planAttributionEntryV3(result.Plan, transport)
	if err := h.attachSubtitleArtifactV3(r.Context(), session.ID, effectiveFile, result.Plan, result.SubtitleTrackIndex, &frozenRecipe, req.ClientFeatures); err != nil {
		transport.rollback()
		abort()
		return playback.DecisionResponseV3{}, subtitleArtifactErrorV3("Failed to prepare the selected subtitle artifact.", err)
	}
	response := playback.DecisionResponseV3{ProtocolVersion: playback.ProtocolV3, ServerFeatures: playback.NativeServerFeaturesV3(), Outcome: playback.OutcomePlayableV3, SessionID: session.ID, PlaybackPlan: result.Plan}
	record := playback.AttemptRecordV3{PlaybackAttemptID: req.PlaybackAttemptID, SessionID: session.ID, UserID: userID, ProfileID: profileID, RequestedMediaFileID: requestedFile.ID, EffectiveMediaFileID: effectiveFile.ID, CurrentPlanID: result.Plan.PlanID, CurrentPlan: *result.Plan, FrozenRecipe: frozenRecipe, NormalizedRequest: req, ServerBitrateCapKbps: serverBitrateCapV3(r.Context()), StartResponse: response, RequestDigest: requestDigests.current, ExpiresAt: time.Now().Add(playback.MaxTokenTTL), DesiredTracks: h.startDesiredTracksV3(r.Context(), requestedFile, intent, effectiveFile, result.Plan, frozenRecipe)}
	// The plan URL's st authorizes this attempt's media on its own only while
	// the login session that started it is active.
	record.LoginSessionID = apimw.LoginSessionID(r.Context())
	record.PartyPreparationRevision = intent.partyRevision
	record.PlanAttribution = playback.StartPlanAttribution(&startEntry)
	if err := h.updateV3SessionState(r.Context(), session, effectiveFile, result, transport, mode); err != nil {
		transport.rollback()
		abort()
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: "internal_error", message: "Failed to commit the live playback session.", cause: err}
	}
	// The startup grace runs from here, not from admission: a slow transport
	// preparation must not use up the client's wait for its startup timeout.
	if err := h.sessionMgr.MarkPlanCommitted(session.ID); err != nil {
		transport.rollback()
		abort()
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: "internal_error", message: "Failed to commit the live playback session.", cause: err}
	}
	var saveErr error
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		saveErr = context.DeadlineExceeded
	} else {
		saveErr = h.PlanStoreV3.SaveAttempt(r.Context(), record)
	}
	r = request
	if saveErr != nil {
		// Read before the cleanup below, which can outlast the deadline.
		reservationExpired := !deadline.IsZero() && !time.Now().Before(deadline)
		transport.rollback()
		// No client got this plan, so nothing played. The client may send the
		// start again, and each try would add a history entry.
		discard()
		// A database connect timeout is a DeadlineExceeded too, with time left.
		if reservationExpired && errors.Is(saveErr, context.DeadlineExceeded) {
			return playback.DecisionResponseV3{}, &transportErrorV3{reason: routePreparationFailedReasonV3, message: "The playback transport did not become ready in time.", retryable: true, cause: saveErr}
		}
		return h.replayDuplicateStartV3(r.Context(), userID, profileID, req, requestDigests, saveErr)
	}
	if commitErr := transport.commit(); commitErr != nil {
		// The attempt owns a durable slot now. Seal a refused preparation
		// immediately so the viewer can retry without waiting for expiry.
		if intent.partyRevision != 0 {
			h.abortPartyPreparation(r.Context(), session.ID)
		} else {
			abort()
		}
		persisted := *commitErr
		persisted.attemptPersisted = true
		return playback.DecisionResponseV3{}, &persisted
	}
	h.recordSessionRecipeV3(r.Context(), result.Plan.PlanID, &transport)
	if intent.partyRevision != 0 {
		if err := h.registerPartyPreparation(r.Context(), record); err != nil {
			return playback.DecisionResponseV3{}, &transportErrorV3{reason: "session_expired", message: err.Error(), retryable: true, attemptPersisted: true}
		}
	} else if started, err := h.sessionMgr.GetSession(session.ID); err == nil {
		// Before the 201: a pause or admin command the client confirms right
		// after the response updates this row, and finds nothing if the row
		// does not exist yet.
		h.SessionStarted(r.Context(), started, LifecycleFrontendNative)
	}
	// Start-side effects belong after both the attempt and transport commits:
	// retries that lose the idempotency race must not emit duplicate provider
	// scrobbles or analysis work for the short-lived session they roll back.
	h.raceCopySafetyV3(effectiveFile.ID, result.Plan)
	// Only explicit picks are saved, never the audio a start happened to play.
	var preferenceFile *models.MediaFile
	if requestedFile.ID != effectiveFile.ID && catalog.ResolveEditionAliases(
		[]*models.MediaFile{requestedFile, effectiveFile}, catalog.AccessFilter{},
	).AllowsSubstitution(requestedFile, effectiveFile) {
		preferenceFile = requestedFile
	}
	if intent.partyRevision == 0 {
		h.enqueuePlaybackStartSideEffectsV3(r.Context(), session, effectiveFile, preferenceFile, userID, profileID, nil, false)
	}
	h.prefetchSubtitlesV3(session.ID, effectiveFile, req, result)
	h.enqueueRouteEventV3(playback.RouteEventRecordV3{RouteEventV3: playback.RouteEventV3{ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: req.PlaybackAttemptID, SessionID: session.ID, PlanID: result.Plan.PlanID, Event: playback.RouteEventPlanSelectedV3, AppliedQuirkIDs: appliedQuirkIDsV3(result.Plan), QuirkRegistryRevision: appliedQuirkRevisionV3(result.Plan), OutputContextID: req.ClientPlaybackContext.Output.OutputContextID}, UserID: userID, ProfileID: profileID, ClientName: clientInfo.Name, ClientVersion: clientInfo.Version, ClientBuild: clientInfo.Build, ClientChannel: clientInfo.Channel, ClientModel: req.ClientPlaybackContext.Device.Model, RouteSnapshot: &playback.PlanRouteSnapshotV3{PlayMethod: string(result.PlayMethod), AdaptationReasons: frozenRecipe.AdaptationReasons}})
	return response, nil
}

// replayDuplicateStartV3 answers a start whose attempt row could not be saved
// because a concurrent duplicate saved it first: the duplicate's decision when
// it is the same request on a live session, otherwise the matching error.
func (h *PlaybackHandler) replayDuplicateStartV3(ctx context.Context, userID int, profileID string, req playback.StartRequestV3, requestDigests playbackStartRequestDigestsV3, saveErr error) (playback.DecisionResponseV3, *transportErrorV3) {
	// A transient failure must not be stored as this attempt's decision: every
	// retry would replay it after the database is back.
	failed := func(err error) *transportErrorV3 {
		transient := pgfault.Transient(err)
		return &transportErrorV3{reason: "internal_error", message: "Failed to persist the playback plan.", retryable: transient, dependencyUnavailable: transient, cause: err}
	}
	reused := errors.Is(saveErr, playback.ErrIdempotencyKeyReusedV3)
	if !reused && !errors.Is(saveErr, playback.ErrPlaybackAttemptExistsV3) {
		return playback.DecisionResponseV3{}, failed(saveErr)
	}
	existing, lookupErr := h.PlanStoreV3.GetAttemptByPlaybackAttemptID(ctx, req.PlaybackAttemptID)
	if pgfault.Transient(lookupErr) {
		return playback.DecisionResponseV3{}, failed(lookupErr)
	}
	if lookupErr != nil || existing.UserID != userID || existing.ProfileID != profileID || existing.RequestedMediaFileID != req.FileID || !requestDigests.matches(existing.RequestDigest) {
		if reused {
			return playback.DecisionResponseV3{}, &transportErrorV3{reason: "playback_attempt_reused", message: "The playback attempt ID was reused with different input."}
		}
		return playback.DecisionResponseV3{}, failed(saveErr)
	}
	if err := requireAttemptAPISurfaceV3(existing, req.ClientFeatures); err != nil {
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: "playback_attempt_reused", message: "The playback attempt belongs to a different API surface."}
	}
	// Replaying a concurrent duplicate is only valid while its session is
	// alive; otherwise tell the client to mint a new attempt rather than hand
	// it a plan it can never stream.
	if _, sessionErr := h.sessionMgr.GetSession(existing.SessionID); sessionErr != nil {
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: terminalSessionExpiredV3, message: "The playback session for this attempt has ended.", retryable: true}
	}
	replay, gateErr := h.gateReplayV3(ctx, userID, decisionResponseFromAttemptV3(existing))
	if gateErr != nil {
		// refuseStartV3 answers this with the 503 and stores no decision.
		return playback.DecisionResponseV3{}, &transportErrorV3{reason: codeInternalError, message: gateErr.Error(), retryable: true, dependencyUnavailable: true}
	}
	return replay, nil
}

func (h *PlaybackHandler) enqueuePlaybackStartSideEffectsV3(ctx context.Context, session *playback.Session, file, preferenceFile *models.MediaFile, userID int, profileID string, legacyAudioTrackIndex *int, partyStart bool) {
	if h == nil || session == nil || file == nil {
		return
	}
	h.v3StartEffectsOnce.Do(func() {
		h.v3StartEffectsQueue = make(chan playbackStartSideEffectsV3, playbackStartSideEffectsQueueSizeV3)
		h.v3StartEffectsMu.Lock() // progress reports read the map before the first start
		h.v3StartEffectsPending = make(map[string]*playbackStartSideEffectsStateV3)
		h.v3StartEffectsMu.Unlock()
		for range playbackStartSideEffectsWorkersV3 {
			go func() {
				for task := range h.v3StartEffectsQueue {
					h.runPlaybackStartSideEffectsV3(task)
				}
			}()
		}
	})

	taskCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), playbackStartSideEffectsTimeoutV3)
	state := &playbackStartSideEffectsStateV3{
		ctx:    taskCtx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	task := playbackStartSideEffectsV3{
		partyStart: partyStart,
		session:    *session,
		file:       *file,
		userID:     userID,
		profileID:  profileID,
		state:      state,

		legacyAudioTrackIndex: legacyAudioTrackIndex,
	}
	if preferenceFile != nil {
		task.preferenceFile = new(*preferenceFile)
	}
	h.v3StartEffectsMu.Lock()
	h.v3StartEffectsPending[session.ID] = state
	h.v3StartEffectsMu.Unlock()
	select {
	case h.v3StartEffectsQueue <- task:
	default:
		// Preserve side-effect durability and ordering under overload. The queue
		// bounds background work; a saturated server pays the old synchronous
		// cost instead of silently dropping a provider event.
		h.runPlaybackStartSideEffectsV3(task)
	}
}

// prefetchSubtitlesV3 asks for the embedded subtitle tracks a playback will
// likely want soon: the next episode's in the language of the subtitle it
// plays, and, for a client whose native embedded entry declares
// literal_override_tags, the playing file's plain-text tracks, whose facts
// the next plan or replan needs. The reads run detached and end with the
// session.
func (h *PlaybackHandler) prefetchSubtitlesV3(sessionID string, file *models.MediaFile, req playback.StartRequestV3, result playback.PlannerResultV3) {
	if h.SubtitlePrefetch == nil || file == nil {
		return
	}
	h.SubtitlePrefetch.SessionStarted(keptsub.PrefetchRequest{
		SessionID:         sessionID,
		File:              file,
		Language:          plannedSubtitleLanguageV3(file, result.SubtitleTrackIndex),
		LearnOverrideTags: declaresLiteralOverrideTagsV3(req),
	})
}

// plannedSubtitleLanguageV3 is the language of the sidecar or embedded
// subtitle at a plan's combined subtitle ordinal, or "".
func plannedSubtitleLanguageV3(file *models.MediaFile, ordinal int) string {
	switch {
	case ordinal < 0:
		return ""
	case ordinal < len(file.ExternalSubtitles):
		return file.ExternalSubtitles[ordinal].Language
	case ordinal-len(file.ExternalSubtitles) < len(file.SubtitleTracks):
		return file.SubtitleTracks[ordinal-len(file.ExternalSubtitles)].Language
	}
	return ""
}

// declaresLiteralOverrideTagsV3 reports a native embedded entry, on any
// delivery, that lists literal_override_tags.
func declaresLiteralOverrideTagsV3(req playback.StartRequestV3) bool {
	for _, delivery := range req.ClientPlaybackContext.Deliveries {
		for _, entry := range delivery.Subtitles.NativeEmbedded {
			for _, limitation := range entry.Limitations {
				if strings.EqualFold(strings.TrimSpace(limitation), playback.NativeEmbeddedLimitationLiteralOverrideTagsV3) {
					return true
				}
			}
		}
	}
	return false
}

func (h *PlaybackHandler) submitPlaybackStart(ctx context.Context, task playbackStartSideEffectsV3) {
	if task.partyStart {
		h.dispatchPartyStarts(ctx, task.session.ID)
		return
	}
	if task.session.DisableProgressPersistence || h.WatchScrobbler == nil {
		return
	}
	event, ok := h.sessionScrobbleEvent(ctx, &task.session, &task.file)
	if !ok {
		return
	}
	owner, err := h.playbackHistory(ctx, &task.session)
	if err != nil || !owner.Writer || (owner.ViewingID != "" && owner.ViewingID != task.session.ID) {
		return
	}
	if !h.startStands(ctx, task.session.ID) {
		return
	}
	if err := h.WatchScrobbler.ScrobbleStart(ctx, event); err != nil {
		slog.WarnContext(ctx, "failed to queue watch provider start scrobble", "component", "api", "session", task.session.ID, "error", err)
	}
}

func (h *PlaybackHandler) runPlaybackStartSideEffectsV3(task playbackStartSideEffectsV3) {
	state := task.state
	if state == nil {
		return
	}
	h.v3StartEffectsMu.Lock()
	state.started = true
	stopRequested := state.stopRequested
	h.v3StartEffectsMu.Unlock()
	defer func() {
		state.cancel()
		close(state.done)
		h.v3StartEffectsMu.Lock()
		if h.v3StartEffectsPending[task.session.ID] == state {
			delete(h.v3StartEffectsPending, task.session.ID)
		}
		h.v3StartEffectsMu.Unlock()
	}()
	if stopRequested {
		return
	}
	ctx := state.ctx
	if ctx.Err() == nil {
		h.submitPlaybackStart(ctx, task)
	}
	h.v3StartEffectsMu.Lock()
	state.told = true
	h.v3StartEffectsMu.Unlock()
	// After told: a report accepted from here on tells the provider itself. Those
	// before it left their pause to this, so it runs even when the start timed out.
	pauseCtx, cancelPause := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	h.scrobblePauseAfterStart(pauseCtx, task.session.ID)
	cancelPause()
	if ctx.Err() != nil {
		return
	}
	if h.ChapterThumbnailQueuer != nil {
		slog.InfoContext(ctx,
			"queueing chapter thumbnails", "component", "api",
			"source", "playback_start",
			"content_id", task.file.ContentID,
			"file_id", task.file.ID,
			"target_seconds", task.session.Position,
		)
		h.ChapterThumbnailQueuer.QueuePriorityFileAtPosition(ctx, task.file.ID, task.session.Position)
	}
	if ctx.Err() != nil {
		return
	}
	h.maybeQueueLazyPlaybackMarkers(ctx, &task.session, &task.file)
	if ctx.Err() != nil {
		return
	}
	if task.legacyAudioTrackIndex != nil {
		h.persistLegacyAudioPreferenceV3(ctx, task.session.ID, task.userID, task.profileID, &task.file, *task.legacyAudioTrackIndex)
	}
	preferenceFile := task.preferenceFile
	if preferenceFile == nil {
		preferenceFile = &task.file
	}
	h.persistSeriesPlaybackPreference(ctx, task.userID, task.profileID, preferenceFile)
	h.syncSessionsNow(ctx, "v3_start")
}

// playbackStartUntold reports whether this server still has to tell the watch
// provider that the play started.
func (h *PlaybackHandler) playbackStartUntold(sessionID string) bool {
	h.v3StartEffectsMu.Lock()
	defer h.v3StartEffectsMu.Unlock()
	state := h.v3StartEffectsPending[sessionID]
	return state != nil && !state.told
}

func (h *PlaybackHandler) waitForPlaybackStartSideEffectsV3(ctx context.Context, sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	h.v3StartEffectsMu.Lock()
	state := h.v3StartEffectsPending[sessionID]
	h.v3StartEffectsMu.Unlock()
	if state == nil {
		return
	}
	waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), playbackStartSideEffectsTimeoutV3)
	defer cancel()
	select {
	case <-state.done:
	case <-waitCtx.Done():
		slog.WarnContext(ctx, "timed out waiting for playback start side effects", logComponentKey, "api", "session", sessionID)
	}
}

func (h *PlaybackHandler) cancelPlaybackStartSideEffectsV3(ctx context.Context, sessionID string) {
	if h == nil || sessionID == "" {
		return
	}
	if h.SubtitlePrefetch != nil {
		h.SubtitlePrefetch.SessionEnded(sessionID)
	}
	h.v3StartEffectsMu.Lock()
	state := h.v3StartEffectsPending[sessionID]
	if state == nil {
		h.v3StartEffectsMu.Unlock()
		return
	}
	state.stopRequested = true
	state.cancel()
	started := state.started
	done := state.done
	h.v3StartEffectsMu.Unlock()
	// A queued task observes stopRequested before issuing any side effect. A
	// running task is allowed to unwind so provider start cannot cross the stop.
	if !started {
		return
	}
	waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), playbackStartSideEffectsTimeoutV3)
	defer cancel()
	select {
	case <-done:
	case <-waitCtx.Done():
		slog.WarnContext(ctx, "timed out canceling playback start side effects", logComponentKey, "api", "session", sessionID)
	}
}

// persistLegacyAudioPreferenceV3 is the audio preference write the frozen
// /api/v1 bridge makes on every start and track change. It serializes start
// and replan writes and rejects a delayed start value after the live session
// has already adopted a newer track.
func (h *PlaybackHandler) persistLegacyAudioPreferenceV3(ctx context.Context, sessionID string, userID int, profileID string, file *models.MediaFile, audioTrackIndex int) {
	h.v3AudioPreferenceMu.Lock()
	defer h.v3AudioPreferenceMu.Unlock()
	current, err := h.sessionMgr.GetSession(sessionID)
	if err != nil || current.AudioTrackIndex != audioTrackIndex {
		return
	}
	h.persistAudioPreference(ctx, userID, profileID, file, audioTrackIndex)
}

// prepareTransportV3 resolves the plan into a live local, remote, or identity
// transport. mode is the attempt's negotiated media-auth mode, resolved once by
// the caller and threaded down every branch (like localEgress) rather than
// re-derived per URL builder.
func (h *PlaybackHandler) prepareTransportV3(r *http.Request, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, mode mediaAuthModeV3) (preparedTransportV3, *transportErrorV3) {
	return h.prepareTransportWithPolicyV3(r, session, file, result, mode, h.playbackRoutingPolicyForContextV3(r.Context()))
}

func (h *PlaybackHandler) prepareTransportWithPolicyV3(r *http.Request, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, mode mediaAuthModeV3, policy config.PlaybackRoutingPolicy) (preparedTransportV3, *transportErrorV3) {
	mode.wholeTitle = mode.hlsClientCache && h.copyListsWholeTitleV3(r.Context(), file, result)
	var requested playback.TimelineV3
	if result.Plan != nil {
		requested = result.Plan.Timeline
	}
	transport, err := h.prepareTransportWithPolicyAndExclusionsV3(r, session, file, result, mode, policy, nil)
	if err != nil && mode.hlsClientCache && !result.ClientCacheCopy && errors.Is(err.cause, transcodenode.ErrKeyframePlaylistAttestationMismatch) {
		// Every node left is too old for a keyframe playlist. The client only
		// prefers one, and this route has no other to fall back to, so ask for
		// the copy those nodes have always run.
		result.Plan.Timeline = requested
		mode.hlsClientCache, mode.wholeTitle = false, false
		transport, err = h.prepareTransportWithPolicyAndExclusionsV3(r, session, file, result, mode, policy, nil)
	}
	if err == nil && mode.wholeTitle && !transport.keyframePlan.planned {
		// The executor kept FFmpeg's playlist after all, as a node too old to
		// report its plan does. That playlist grows from the beginning and does
		// not reach the requested position yet, so start there instead, once
		// the node confirms the first job is gone. rollbackRequired is not for
		// this: it adopts a job it cannot stop, and no session names this one.
		var cancelErr error
		if transport.nodeURL != "" {
			cancelErr = h.tm.CancelRemoteTranscode(r.Context(), transport.transportID, transport.nodeURL)
		}
		transport.rollback()
		result.Plan.Timeline = requested
		if cancelErr != nil {
			return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm that a replaced start stopped.", retryable: true, cause: cancelErr}
		}
		mode.wholeTitle = false
		transport, err = h.prepareTransportWithPolicyAndExclusionsV3(r, session, file, result, mode, policy, nil)
	}
	if err == nil {
		configurePlannedCopyTimelineV3(result.Plan, transport.keyframePlan)
	}
	return transport, err
}

// copyListsWholeTitleV3 reports whether result resumes an HLS copy whose
// source has the keyframe index a playlist of the whole title is planned from,
// and whose position that playlist reaches: it ends with the video, which audio
// can outlast.
// It is asked before anything starts, so a source without one costs no
// abandoned transport.
func (h *PlaybackHandler) copyListsWholeTitleV3(ctx context.Context, file *models.MediaFile, result playback.PlannerResultV3) bool {
	if result.Plan == nil || result.Plan.Delivery != playback.DeliveryRemuxHLSV3 ||
		result.Plan.Timeline.SourceStartSeconds <= 0 || file == nil || file.IsAudioOnly() {
		return false
	}
	plannedSeconds := h.plannedCopySeconds
	if plannedSeconds == nil {
		plannedSeconds = playback.PlannedCopySeconds
	}
	source := sourceExecutionMetadataV3(file, result)
	return result.Plan.Timeline.SourceStartSeconds < plannedSeconds(ctx, playback.TranscodeOpts{
		InputPath: file.FilePath, FFmpegPath: h.playbackConfig().FFmpegPath,
		SourceVideoCodec: source.VideoCodec, TargetCodecVideo: "copy", CopyVideoMPEGTS: playback.PlanCopiesVideoAsMPEGTSV3(*result.Plan),
		TotalDuration: source.DurationSeconds, SegmentDuration: playback.DefaultSegmentDuration, KeyframePlaylist: true,
	})
}

func (h *PlaybackHandler) prepareTransportWithPolicyAndExclusionsV3(
	r *http.Request,
	session *playback.Session,
	file *models.MediaFile,
	result playback.PlannerResultV3,
	mode mediaAuthModeV3,
	policy config.PlaybackRoutingPolicy,
	initialExcludedNodes map[string]struct{},
) (preparedTransportV3, *transportErrorV3) {
	timeline, timelineErr := h.prepareTransportTimelineV3(r.Context(), session, file, result, mode.wholeTitle)
	if timelineErr != nil {
		return preparedTransportV3{}, timelineErr
	}
	if result.Plan.Delivery != playback.DeliveryTranscodeHLSV3 && result.Plan.Delivery != playback.DeliveryRemuxHLSV3 {
		return h.prepareIdentityTransportV3(r, session, file, result, timeline, mode, policy, nil)
	}
	proxyAllowed := mode.proxyEgress || (!mode.headerAuth && h.JWTSecret != "")
	excludedNodes := make(map[string]struct{})
	maps.Copy(excludedNodes, initialExcludedNodes)
	excludedShapes := make(map[string]struct{})
	// Only mount refusals survive the switch to software. A node that
	// lacks hardware or failed to use it can still run the new recipe.
	conflictingNodes := make(map[string]struct{})
	var lastErr *transportErrorV3
	retry := keyRetryFromContext(r.Context())
	// Restore the pinned attempt's refusals on each top-level pass of the
	// unkeyed rerun. The software pass inherits its exclusions below and the
	// caller combines the two verdicts.
	if initialExcludedNodes == nil && retry != nil && retry.unkeyed && retry.refusedFileID == file.ID {
		maps.Copy(conflictingNodes, retry.refusedNodes)
		maps.Copy(excludedNodes, conflictingNodes)
		lastErr = retry.refusal
	}
	for attempts := 0; attempts < 32; attempts++ {
		decision := h.resolveHLSRouteWithPolicyV3(r.Context(), session, result, policy, proxyAllowed, excludedNodes, excludedShapes)
		if !decision.Selected() {
			if fallback, attempted, fallbackErr := h.prepareSoftwareToneMapFallbackWithPolicyV3(r, session, file, result, mode, policy, conflictingNodes); attempted {
				if fallbackErr == nil {
					return fallback, nil
				}
				if len(conflictingNodes) > 0 && fallbackErr.routeRefusal {
					if !retry.lost(fallbackErr) {
						return preparedTransportV3{}, lastErr
					}
					retry.refusedFileID, retry.refusedNodes = file.ID, conflictingNodes
					retry.refusal = lastErr
				}
				return fallback, combineTransportErrorsV3(lastErr, fallbackErr)
			}
			if lastErr != nil {
				return preparedTransportV3{}, lastErr
			}
			return preparedTransportV3{}, routeRefusalV3(r.Context(), decision.Outcome)
		}

		if decision.Shape.Execution == noderouting.ExecutionAPI {
			if capabilityErr := h.validateLocalTransportCapabilitiesV3(r.Context(), result); capabilityErr != nil {
				lastErr = combineTransportErrorsV3(lastErr, capabilityErr)
				excludedShapes[decision.Shape.ID] = struct{}{}
				continue
			}
			transport, transportErr := h.prepareLocalTransportV3(r, session, file, result, timeline, mode)
			if transportErr == nil {
				return transport, nil
			}
			lastErr = combineTransportErrorsV3(lastErr, transportErr)
			excludedShapes[decision.Shape.ID] = struct{}{}
			continue
		}

		plan := decision.Plan
		nodeURL := plan.TranscodeNode.URL
		var probe tonemap.ProbeResult
		var capabilityErr error
		if planRequiresToneMapV3(result.Plan) {
			probe, capabilityErr = h.remoteToneMapCapabilitiesV3(r.Context(), nodeURL, result.ToneMapMode, result.ToneMapSourceKind)
		}
		ineligible := false
		if capabilityErr == nil {
			transformations, err := h.remoteTransformationsV3(r.Context(), nodeauth.TargetTranscode, nodeURL)
			capabilityErr = err
			if err == nil {
				capabilityErr = validateTransportExecutorV3(result, transformations, probe)
				ineligible = capabilityErr != nil && !errors.Is(capabilityErr, context.DeadlineExceeded)
			}
		}
		if capabilityErr != nil {
			slog.WarnContext(r.Context(), "protocol v3 transcode node capability mismatch", "node", logredact.SanitizeURL(nodeURL), "error", capabilityErr)
			if releaser, ok := h.NodePlanner.(sessionReservationReleaserV3); ok {
				releaser.ReleaseSession(session.ID)
			}
			excludedNodes[nodeURL] = struct{}{}
			lastErr = combineTransportErrorsV3(lastErr, &transportErrorV3{reason: routeCapabilityUnavailableReasonV3, message: "No available worker can execute the selected playback recipe.", retryable: true, cause: capabilityErr, executorIneligible: ineligible})
			continue
		}

		transport, transportErr := h.prepareRemoteTransportV3(r, session, file, result, plan, timeline, mode)
		proxyAuthorityFailed := false
		if transportErr == nil {
			// URL construction is part of route preparation. A proxy route that
			// could not establish its authority must retry a legal API-egress shape,
			// never silently mutate the selected topology.
			if decision.Shape.Egress != noderouting.EgressProxy || strings.HasPrefix(transport.url, "http") {
				return transport, nil
			}
			apiEgressAllowed := false
			switch decision.Shape.Workload {
			case noderouting.WorkloadRemux:
				apiEgressAllowed = policy.RemuxEgress != config.PlaybackEgressProxyOnly
			case noderouting.WorkloadVideoTranscode:
				apiEgressAllowed = policy.VideoTranscodeEgress != config.PlaybackEgressProxyOnly
			}
			if apiEgressAllowed {
				// prepareRemoteTransportV3 already released only the unused proxy
				// half. Keep the running executor and publish its API relay rather
				// than stopping and restarting an identical generation.
				return transport, nil
			}
			transport.rollback()
			transportErr = &transportErrorV3{reason: routePreparationFailedReasonV3, message: "The selected proxy could not establish playback authority.", retryable: true}
			proxyAuthorityFailed = true
		}
		if releaser, ok := h.NodePlanner.(sessionReservationReleaserV3); ok {
			releaser.ReleaseSession(session.ID)
		}
		if transportErr.nodeStartConflict {
			conflictingNodes[nodeURL] = struct{}{}
		}
		if proxyAuthorityFailed {
			excludedShapes[decision.Shape.ID] = struct{}{}
		} else {
			excludedNodes[nodeURL] = struct{}{}
		}
		lastErr = combineTransportErrorsV3(lastErr, transportErr)
	}
	return preparedTransportV3{}, exhaustedRoutesErrorV3(lastErr)
}

// exhaustedRoutesErrorV3 ends a route loop that ran out of attempts. A final
// preflight rejection stays final; anything else may clear on a retry.
func exhaustedRoutesErrorV3(lastErr *transportErrorV3) *transportErrorV3 {
	if lastErr != nil && !lastErr.retryable && errors.Is(lastErr.cause, tonemap.ErrSourcePreflightRejected) {
		return lastErr
	}
	return &transportErrorV3{reason: routePreparationFailedReasonV3, message: "Playback route preparation exhausted every candidate.", retryable: true, cause: lastErr}
}

func (h *PlaybackHandler) checkReplacementAdmissionV3(
	ctx context.Context,
	session *playback.Session,
	result playback.PlannerResultV3,
) *transportErrorV3 {
	if session == nil {
		return &transportErrorV3{reason: "internal_error", message: "Playback route admission has no live session."}
	}
	if checker, ok := h.sessionMgr.(replacementAdmissionCheckerV3); ok {
		if err := checker.CheckReplacementAllowed(ctx, session.ID, result.PlayMethod, result.TranscodeAudio); err != nil {
			return sessionStartErrorV3(err)
		}
		return nil
	}
	if checker, ok := h.sessionMgr.(transcodePermissionChecker); ok &&
		(result.PlayMethod == playback.PlayTranscode || result.TranscodeAudio) {
		if err := checker.CheckTranscodingAllowed(ctx, session.UserID, result.PlayMethod == playback.PlayTranscode); err != nil {
			return sessionStartErrorV3(err)
		}
	}
	return nil
}

// canRetrySoftwareToneMapV3 permits a software retry only for an initial
// hardware selection whose policy allows it; frozen recovery recipes stay exact.
func canRetrySoftwareToneMapV3(result playback.PlannerResultV3) bool {
	return result.FrozenSourceMetadata == nil && result.ToneMapMode == tonemap.ModeHardware &&
		result.ToneMapPolicy.Allows(tonemap.ModeSoftware)
}

// prepareSoftwareToneMapFallbackWithPolicyV3 re-enters route preparation with a
// software tone-map recipe, so the retry re-derives its own timeline rather than
// inheriting the failed attempt's.
func (h *PlaybackHandler) prepareSoftwareToneMapFallbackWithPolicyV3(r *http.Request, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, mode mediaAuthModeV3, policy config.PlaybackRoutingPolicy, conflictingNodes map[string]struct{}) (preparedTransportV3, bool, *transportErrorV3) {
	if !canRetrySoftwareToneMapV3(result) {
		return preparedTransportV3{}, false, nil
	}
	fallbackResult := result
	fallbackResult.ToneMapMode = tonemap.ModeSoftware
	fallback, fallbackErr := h.prepareTransportWithPolicyAndExclusionsV3(r, session, file, fallbackResult, mode, policy, conflictingNodes)
	return fallback, true, fallbackErr
}

func (h *PlaybackHandler) validateLocalTransportCapabilitiesV3(ctx context.Context, result playback.PlannerResultV3) *transportErrorV3 {
	if !planRequiresServerTransformationsV3(result.Plan) {
		return nil
	}
	// Only a tone-mapped recipe depends on the tone-map probe. Any other recipe
	// is checked against the base registry, so an SDR transcode never waits on
	// a cold probe or fails when one times out.
	localRegistry, registryErr := h.probedTransformationRegistryV3(ctx)
	var probe tonemap.ProbeResult
	if planRequiresToneMapV3(result.Plan) {
		var err error
		localRegistry, probe, err = h.localHLSExecutionRegistryV3(ctx, result.ToneMapMode)
		if err != nil {
			return &transportErrorV3{reason: capabilityUnavailableReasonV3, message: "Local transcode capability validation is temporarily unavailable.", retryable: true, cause: err}
		}
	}
	if err := validateTransportExecutorV3(result, localRegistry.Advertised(), probe); err != nil {
		// A mismatch read from a failed or incomplete probe may clear on retry.
		ineligible := registryErr == nil && !errors.Is(err, context.DeadlineExceeded)
		return &transportErrorV3{reason: capabilityUnavailableReasonV3, message: "No available transcode executor can run the selected playback recipe.", retryable: true, cause: errors.Join(err, registryErr), executorIneligible: ineligible}
	}
	return nil
}

func (h *PlaybackHandler) validateLocalProgressiveCapabilitiesV3(ctx context.Context, result playback.PlannerResultV3) *transportErrorV3 {
	if !planRequiresServerTransformationsV3(result.Plan) {
		return nil
	}
	if err := validateAdvertisedTransformationsV3(result.Plan, h.transformationRegistryV3(ctx).Advertised()); err != nil {
		return &transportErrorV3{
			reason: routeCapabilityUnavailableReasonV3, message: "The API server cannot execute the selected progressive-remux recipe.",
			retryable: true, cause: err,
		}
	}
	return nil
}

func (h *PlaybackHandler) prepareTransportTimelineV3(ctx context.Context, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, wholeTitle bool) (preparedTimelineV3, *transportErrorV3) {
	if result.Plan == nil {
		return preparedTimelineV3{}, nil
	}

	requested := result.Plan.Timeline.SourceStartSeconds
	switch result.Plan.Delivery {
	case playback.DeliveryRemuxProgressiveV3, playback.DeliveryRemuxHLSV3:
		// Audio-only remuxes have no copied video keyframe to resolve. Keep the
		// requested position as their exact stream origin: the chunked output
		// clock restarts at zero and later seeks require another server reanchor.
		if file != nil && file.IsAudioOnly() {
			configureCopyRemuxTimelineV3(result.Plan, requested)
			return preparedTimelineV3{seekSeconds: requested, streamOriginSeconds: requested}, nil
		}
		if wholeTitle {
			configureCopyRemuxTimelineV3(result.Plan, 0)
			return preparedTimelineV3{copySeekAnchorResolved: true}, nil
		}
		origin, startSegment := 0.0, 0
		if requested > 0 {
			if file == nil || strings.TrimSpace(file.FilePath) == "" {
				return preparedTimelineV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "Failed to resolve remux seek position.", retryable: true, cause: errors.New("copy seek anchor requires a media file path")}
			}
			resolver := h.copySeekAnchor
			if resolver == nil {
				resolver = playback.ResolveCopySeekAnchor
			}
			var err error
			origin, startSegment, err = resolver(ctx, h.playbackConfig().FFmpegPath, file.FilePath, requested, 2)
			if err != nil {
				slog.ErrorContext(ctx, "failed to resolve protocol v3 copy-video seek anchor",
					"component", "api",
					"playback_session_id", session.ID,
					"requested_seek_seconds", requested,
					"error", err,
				)
				return preparedTimelineV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "Failed to resolve remux seek position.", retryable: true, cause: err}
			}
		}
		configureCopyRemuxTimelineV3(result.Plan, origin)
		return preparedTimelineV3{seekSeconds: requested, streamOriginSeconds: origin, startSegmentNumber: startSegment, copySeekAnchorResolved: true}, nil
	case playback.DeliveryTranscodeHLSV3:
		sourceMetadata := sourceExecutionMetadataV3(file, result)
		h.moveTailStartToLastVideoSegmentV3(ctx, session, file, result.Plan, sourceMetadata.DurationSeconds)
		seekSeconds, startSegment := configureHLSTimelineV3(result.Plan, result.TargetVideoCodec, playback.DefaultSegmentDuration, sourceMetadata.DurationSeconds)
		return preparedTimelineV3{seekSeconds: seekSeconds, streamOriginSeconds: result.Plan.Timeline.StreamOriginSeconds, startSegmentNumber: startSegment}, nil
	default:
		return preparedTimelineV3{}, nil
	}
}

// moveTailStartToLastVideoSegmentV3 moves an encoded transcode's start that
// lies past the end of the file's video (its stored duration runs longer) to
// the last segment that holds video; see playback.ResolveTranscodeStart. Only
// a start near the stored duration's end is probed, so other starts read
// nothing (playback.TranscodeStartNearStoredEnd). A
// probe that fails leaves the start as requested: it is how every start
// behaved before, and playback past the end still ends the stream.
func (h *PlaybackHandler) moveTailStartToLastVideoSegmentV3(ctx context.Context, session *playback.Session, file *models.MediaFile, plan *playback.PlanV3, durationSeconds float64) {
	requested := plan.Timeline.SourceStartSeconds
	if !playback.TranscodeStartNearStoredEnd(requested, durationSeconds) ||
		file == nil || strings.TrimSpace(file.FilePath) == "" || file.IsAudioOnly() {
		return
	}
	resolver := h.transcodeStart
	if resolver == nil {
		resolver = playback.ResolveTranscodeStart
	}
	start, err := resolver(ctx, h.playbackConfig().FFmpegPath, file.FilePath, requested, durationSeconds, playback.DefaultSegmentDuration)
	if err != nil {
		slog.WarnContext(ctx, "could not check whether a transcode starts past the end of its video",
			"component", "api",
			"playback_session_id", session.ID,
			"requested_seek_seconds", requested,
			"error", err,
		)
		return
	}
	if start >= requested {
		return
	}
	slog.InfoContext(ctx, "transcode start past the end of its video moved to the last video segment",
		"component", "api",
		"playback_session_id", session.ID,
		"requested_seek_seconds", requested,
		"start_seconds", start,
		"stored_duration_seconds", durationSeconds,
	)
	plan.Timeline.SourceStartSeconds = start
}

// planRequiresServerTransformationsV3 reports whether the plan carries any
// transformation the serving executor (local binary or transcode node) must
// perform, as opposed to client-executed ones.
func planRequiresServerTransformationsV3(plan *playback.PlanV3) bool {
	if plan == nil {
		return false
	}
	for _, transformation := range plan.Transformations {
		if !strings.EqualFold(transformation.Executor, playback.ExecutorClientV3) {
			return true
		}
	}
	return false
}

func (h *PlaybackHandler) prepareIdentityTransportV3(r *http.Request, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, timeline preparedTimelineV3, mode mediaAuthModeV3, policy config.PlaybackRoutingPolicy, excludedShapes map[string]struct{}) (preparedTransportV3, *transportErrorV3) {
	// The shared resolver removes proxy shapes when this client cannot address
	// an authorized origin, then applies the same policy ordering as every HLS
	// path. Legacy and authorized-origin attempts differ only in URL authority.
	decision, routeErr := h.resolveIdentityRouteV3(r, session.ID, result, mode, policy, excludedShapes)
	if routeErr != nil {
		return preparedTransportV3{}, routeErr
	}
	proxyNode := decision.Plan.ProxyNode
	transcodeNode := decision.Plan.TranscodeNode
	releaseReservation := func() {
		if releaser, ok := h.NodePlanner.(sessionReservationReleaserV3); ok {
			releaser.ReleaseSession(session.ID)
		}
	}
	var unlockLifecycle func()
	releaseLifecycle := func() {
		if unlockLifecycle == nil {
			return
		}
		unlockLifecycle()
		unlockLifecycle = nil
	}
	fallbackFromSelectedRoute := func(routeErr *transportErrorV3) (preparedTransportV3, *transportErrorV3) {
		releaseLifecycle()
		releaseReservation()
		fallbackExclusions := maps.Clone(excludedShapes)
		if fallbackExclusions == nil {
			fallbackExclusions = make(map[string]struct{})
		}
		fallbackExclusions[decision.Shape.ID] = struct{}{}
		fallback, fallbackErr := h.prepareIdentityTransportV3(r, session, file, result, timeline, mode, policy, fallbackExclusions)
		if fallbackErr == nil {
			return fallback, nil
		}
		return preparedTransportV3{}, combineTransportErrorsV3(routeErr, fallbackErr)
	}
	if transcodeNode != nil {
		transcodeCapabilities, capabilityErr := h.lookupRemoteCapabilitiesV3(r.Context(), nodeauth.TargetTranscode, transcodeNode.URL, false)
		if capabilityErr != nil || !slices.Contains(transcodeCapabilities.transportFeatures, playback.TransportFeatureProgressiveRemuxExecutionV1) {
			return fallbackFromSelectedRoute(&transportErrorV3{
				reason: routeCapabilityUnavailableReasonV3, message: "The selected transcode node cannot execute a progressive remux.",
				retryable: true, cause: capabilityErr,
			})
		}
	}
	if transcodeNode != nil && proxyNode != nil {
		proxyCapabilities, capabilityErr := h.lookupRemoteCapabilitiesV3(r.Context(), nodeauth.TargetProxy, proxyNode.URL, false)
		if capabilityErr != nil || !slices.Contains(proxyCapabilities.transportFeatures, playback.TransportFeatureProgressiveRemuxRelayV1) {
			return fallbackFromSelectedRoute(&transportErrorV3{
				reason: routeCapabilityUnavailableReasonV3, message: "The selected proxy cannot relay a progressive remux from a transcode node.",
				retryable: true, cause: capabilityErr,
			})
		}
	}
	var executorNode *nodepool.Node
	var executorTarget nodeauth.Target
	switch decision.Shape.Execution {
	case noderouting.ExecutionProxy:
		executorNode, executorTarget = proxyNode, nodeauth.TargetProxy
	case noderouting.ExecutionTranscode:
		executorNode, executorTarget = transcodeNode, nodeauth.TargetTranscode
	}
	if executorNode != nil && planRequiresServerTransformationsV3(result.Plan) {
		advertised, capabilityErr := h.remoteTransformationsV3(r.Context(), executorTarget, executorNode.URL)
		if capabilityErr == nil {
			capabilityErr = validateAdvertisedTransformationsV3(result.Plan, advertised)
		}
		if capabilityErr != nil {
			return fallbackFromSelectedRoute(&transportErrorV3{
				reason: routeCapabilityUnavailableReasonV3, message: "The selected node cannot execute the progressive-remux recipe.",
				retryable: true, cause: capabilityErr,
			})
		}
	}

	// A stop and a replacement must agree on the exact moment a progressive
	// authority becomes externally usable. Re-read the session after entering
	// their shared lifecycle boundary: if stop won, fail before publishing the
	// successor recipe or proxy grant; if replacement won, stop waits until its
	// commit or rollback has made that authority match the live session.
	if h.beforeIdentityLifecycleLockV3 != nil {
		h.beforeIdentityLifecycleLockV3()
	}
	unlockLifecycle = h.tm.LockSessionLifecycle(session.ID)
	// Accepted start/replan plans always carry their live session ID. Low-level
	// transport tests deliberately omit it so they can exercise route assembly
	// without reconstructing the surrounding request transaction.
	if result.Plan.SessionID != "" {
		if result.Plan.SessionID != session.ID {
			releaseLifecycle()
			releaseReservation()
			return preparedTransportV3{}, &transportErrorV3{
				reason: "internal_error", message: "The playback plan does not belong to the session being prepared.",
			}
		}
		currentSession, err := h.sessionMgr.GetSession(session.ID)
		if err != nil {
			releaseLifecycle()
			releaseReservation()
			return preparedTransportV3{}, &transportErrorV3{
				reason: terminalSessionExpiredV3, message: "The playback session ended before its route could be prepared.", retryable: true, cause: err,
			}
		}
		session = currentSession
	}
	routeSession := *session
	// The URL builders below refuse to mint a stream token for a session that
	// requires media authorization. The live session only learns the mode when
	// its stream state is committed, so stamp the route copy the builders see.
	routeSession.RequireMediaAuthorization = mode.headerAuth
	routeSession.PlayMethod = result.PlayMethod
	routeSession.BasePlayMethod = result.PlayMethod
	routeSession.MediaFileID = result.Plan.EffectiveMediaFileID
	routeSession.AudioTrackIndex = plannedAudioTrackIndexV3(result, session.AudioTrackIndex)
	routeSession.TranscodeAudio = result.TranscodeAudio
	routeSession.TargetAudioCodec = result.TargetAudioCodec
	routeSession.SourceAudioChannels = result.SourceAudioChannels
	routeSession.TargetAudioChannels = result.TargetAudioChannels
	routeSession.TargetAudioBitrateKbps = result.TargetAudioBitrateKbps
	routeSession.RemuxDVMode = remuxDVModeForPlanV3(result.Plan)
	routeSession.RemuxResumeLeadingPictureDrop = result.RemuxResumeLeadingPictureDrop
	// A replan starts without an egress identity. Do not let the previous
	// proxy's row or internal URL leak into an API-served replacement route.
	routeSession.RoutingEgressNodeID = 0
	routeSession.RoutingEgressNodeURL = ""
	routeSession.RoutingNetworkProvider = new(netaccess.PathFromContext(r.Context()).Provider)
	routeSession.RoutingWorkload = string(routingWorkloadV3(result))
	routeSession.RoutingExecution = string(decision.Shape.Execution)
	routeSession.RoutingEgress = string(decision.Shape.Egress)
	routeSession.RoutingExecutionNodeID = 0
	routeSession.RoutingExecutionNodeURL = ""
	if executorNode != nil {
		routeSession.RoutingExecutionNodeID = executorNode.ID
		routeSession.RoutingExecutionNodeURL = executorNode.URL
	}
	if proxyNode != nil {
		routeSession.RoutingEgressNodeID = proxyNode.ID
		routeSession.RoutingEgressNodeURL = proxyNode.URL
	}
	transportID := ""
	routeSession.TranscodeNodeURL = ""
	routeSession.TranscodeTransportID = ""
	if transcodeNode != nil {
		transportID = transportGenerationV3(session.ID, result.Plan.PlanID)
		routeSession.TranscodeNodeURL = transcodeNode.URL
		routeSession.TranscodeTransportID = transportID
	}
	if transcodeNode != nil {
		card := identityRecipeCard(&routeSession)
		card.InputPath = file.FilePath
		card.DVProfile = file.PrimaryDVProfile()
		card.AudioOnly = file.IsAudioOnly()
		if err := h.putRequiredNodeRecipeV3(r.Context(), transportID, card); err != nil {
			h.deleteNodeRecipeV3(r.Context(), transportID)
			authorityErr := &transportErrorV3{
				reason: string(noderouting.OutcomeCapacityUnavailable), message: "The transcode remux authority is temporarily unavailable.", retryable: true, cause: err,
			}
			return fallbackFromSelectedRoute(authorityErr)
		}
	}
	streamURL := fmt.Sprintf("/stream/%s", routeSession.ID)
	servedByProxy := false
	// priorGrant is the egress authority this attempt overwrote, if any. A
	// replan of a session that was already proxy-served must be able to put it
	// back: rolling back to the restored old plan leaves that plan's published
	// proxy URL live, and a deleted grant would 404 it.
	var priorGrant *playback.RecipeCard
	accessPath := netaccess.PathFromContext(r.Context())
	switch {
	case !mode.headerAuth:
		streamURL, servedByProxy = h.identityStreamURLV3(&routeSession, file, proxyNode, accessPath, directMediaFromContext(r.Context()))
	case mode.proxyEgress:
		streamURL, servedByProxy, priorGrant = h.identityGrantStreamURLWithPriorV3(r.Context(), &routeSession, file, proxyNode, accessPath, directMediaFromContext(r.Context()), !mode.freshStart)
	}
	reservationReleased := false
	if proxyNode != nil && !servedByProxy {
		// A planned proxy that could not be addressed (no signable token, no
		// file record, no writable grant) falls back to the local path, so its
		// reservation must be dropped now rather than pinning that node's budget
		// until it ages out.
		//
		// The fallback is local execution, so it honors the same
		// local-fallback gate the no-origins mode enforces: an authorized-origins
		// remux whose grant could not be written must not quietly spawn the
		// ffmpeg the operator disabled. Start-time escalation cannot cover this
		// case — it was legitimately skipped because the pool does offer a proxy.
		//
		// The pool did offer one, so the policy is satisfiable and only this
		// attempt's authority write failed. That is transient infrastructure, and
		// it is reported as such: the HLS path classifies the identical
		// proxy-authority failure retryable, and a non-retryable answer would
		// make a client give up on a route the next attempt can take.
		reservationReleased = true
		if transcodeNode != nil {
			h.deleteNodeRecipeV3(r.Context(), transportID)
			grantErr := &transportErrorV3{
				reason: string(noderouting.OutcomeCapacityUnavailable), message: "The transcode-to-proxy remux route is temporarily unavailable.", retryable: true,
			}
			return fallbackFromSelectedRoute(grantErr)
		}
		releaseReservation()
		if !identityLocalFallbackAllowedV3(result, policy) || h.validateLocalProgressiveCapabilitiesV3(r.Context(), result) != nil {
			releaseLifecycle()
			return preparedTransportV3{}, &transportErrorV3{
				reason:    string(noderouting.OutcomeCapacityUnavailable),
				message:   "The proxy egress route is temporarily unavailable.",
				retryable: true,
			}
		}
	}

	previousNodeURL := session.TranscodeNodeURL
	previousTransportID := remoteTransportID(session)
	committed := false
	if result.Plan != nil && result.Plan.Delivery == playback.DeliveryRemuxProgressiveV3 {
		if seek := timeline.seekSeconds; seek > 0 {
			streamURL = appendPlaybackQueryV3(streamURL, "seek", strconv.FormatFloat(seek, 'f', -1, 64))
			// The resume leading-picture workaround primes the copy from the
			// keyframe this plan's timeline starts on (playback.remuxIDRPrimer).
			if result.RemuxResumeLeadingPictureDrop && timeline.copySeekAnchorResolved {
				streamURL = appendPlaybackQueryV3(streamURL, playback.RemuxStreamOriginQueryParam, strconv.FormatFloat(timeline.streamOriginSeconds, 'f', -1, 64))
			}
		}
		if mode.progressiveRangeRefusal && h.egressRefusesRemuxRangeV3(r.Context(), servedByProxy, proxyNode) {
			streamURL = appendPlaybackQueryV3(streamURL, playback.RemuxRangeQueryParam, playback.RemuxRangeRefuse)
		}
	}
	workload := routingWorkloadV3(result)
	routingExecution := decision.Shape.Execution
	routingEgress := noderouting.EgressAPI
	egressNodeID := 0
	egressNodeURL := ""
	if servedByProxy {
		routingEgress = decision.Shape.Egress
		egressNodeID = proxyNode.ID
		egressNodeURL = proxyNode.URL
	} else {
		transcodeNode = nil
		transportID = ""
		if workload == noderouting.WorkloadRemux {
			routingExecution = noderouting.ExecutionAPI
		} else {
			routingExecution = noderouting.ExecutionNone
		}
	}
	// Only a proxy that actually runs the remux is this route's executor. Direct
	// play executes nothing, so naming the proxy there would report an execution
	// node for a workload with no execution at all — the same distinction
	// jellycompat draws when it records its identity assignment.
	executorID := 0
	executorURL := ""
	if routingExecution == noderouting.ExecutionProxy {
		executorID = egressNodeID
		executorURL = egressNodeURL
	} else if routingExecution == noderouting.ExecutionTranscode && transcodeNode != nil {
		executorID = transcodeNode.ID
		executorURL = transcodeNode.URL
	}
	nodeURL := ""
	if transcodeNode != nil {
		nodeURL = transcodeNode.URL
	}
	adoptSuccessor := func() {
		h.tm.CloseTranscodeSession(session.ID, "")
		if previousNodeURL != "" {
			h.tm.StopRemoteTranscode(previousTransportID, previousNodeURL)
			h.deleteNodeRecipeV3(r.Context(), previousTransportID)
		}
		h.revokeStaleProxyGrantOnCommitV3(r.Context(), session.ID, mode, servedByProxy)
		h.applyRemoteTransportMarkV3(r.Context(), session.ID, servedByProxy)
	}
	rollbackTransport := func(requireCancellation bool) error {
		if committed {
			return nil
		}
		if requireCancellation && nodeURL != "" && transportID != "" {
			if err := h.tm.CancelRemoteTranscode(r.Context(), transportID, nodeURL); err != nil {
				// applySession has already made this the live route. Keep its
				// authority and reservation intact so a later stop can retry the
				// cancellation instead of orphaning an admitted remote stream.
				committed = true
				adoptSuccessor()
				releaseLifecycle()
				return err
			}
		}
		committed = true
		if !requireCancellation && nodeURL != "" && transportID != "" {
			h.tm.StopRemoteTranscode(transportID, nodeURL)
		}
		// The session never reached the client, so a proxy admitted for it
		// must not keep consuming that node's job/bandwidth budget until the
		// reservation ages out — nor keep an egress grant for a transport
		// that was never committed.
		if servedByProxy && !reservationReleased {
			releaseReservation()
			h.restoreProxyGrantV3(r.Context(), session.ID, priorGrant)
		}
		h.deleteNodeRecipeV3(r.Context(), transportID)
		releaseLifecycle()
		return nil
	}
	return preparedTransportV3{
		sessionRecipe:      sessionRecipeCardV3(identityRecipeCard(&routeSession), session, result),
		url:                streamURL,
		nodeURL:            nodeURL,
		transportID:        transportID,
		routingWorkload:    workload,
		routingExecution:   routingExecution,
		routingExecutorID:  executorID,
		routingExecutorURL: executorURL,
		routingEgress:      routingEgress,
		routingEgressID:    egressNodeID,
		routingEgressURL:   egressNodeURL,
		commit: func() *transportErrorV3 {
			if committed {
				return nil
			}
			committed = true
			adoptSuccessor()
			releaseLifecycle()
			return nil
		},
		rollback: func() {
			_ = rollbackTransport(false)
		},
		rollbackRequired: func() error { return rollbackTransport(true) },
	}, nil
}

// revokeStaleProxyGrantOnCommitV3 drops the egress grant when an
// authorized-origins attempt commits onto a transport this server serves
// itself. A replan that moves a proxy-served session onto the API origin (or
// onto a local transcode) publishes a URL the proxy has no part in, and the
// surviving grant would keep the proxy authorized to serve the previous recipe
// for the rest of its TTL.
func (h *PlaybackHandler) revokeStaleProxyGrantOnCommitV3(ctx context.Context, sessionID string, mode mediaAuthModeV3, servedByProxy bool) {
	if !mode.proxyEgress || servedByProxy {
		return
	}
	h.deleteProxyGrantV3(ctx, sessionID)
}

// identityGrantStreamURLV3 builds the stream URL for a direct-play or
// progressive-remux session that negotiated authorized media origins: an
// absolute, credential-free proxy URL backed by a server-side grant, otherwise
// the API-local path.
//
// The proxy serves from the grant alone, so the grant has to carry everything
// the API-local path would have read from the session and the file record — the
// media path it opens, and the source facts (Dolby Vision profile, audio-only)
// its remux needs. Omitting either would not fail loudly: the proxy would serve
// a subtly different stream than the plan promised.
//
// The bool reports whether the returned URL is actually a proxy URL, so the
// caller can release the planner reservation when it is not. A grant that
// cannot be written is not fatal: this attempt simply stays on the API origin,
// which is exactly the behavior of a header-authenticated attempt that
// negotiated no origins at all. The third value is the grant this write
// displaced, for the caller's rollback.
//
// path is the client's access path: a proxy with no origin on it is treated
// like no proxy at all, before any grant is written, so the API relays.
func (h *PlaybackHandler) identityGrantStreamURLV3(ctx context.Context, s *playback.Session, file *models.MediaFile, proxyNode *nodepool.Node, path netaccess.Path, direct nodepool.DirectMedia) (string, bool, *playback.RecipeCard) {
	return h.identityGrantStreamURLWithPriorV3(ctx, s, file, proxyNode, path, direct, true)
}

func (h *PlaybackHandler) identityGrantStreamURLWithPriorV3(ctx context.Context, s *playback.Session, file *models.MediaFile, proxyNode *nodepool.Node, path netaccess.Path, direct nodepool.DirectMedia, fetchPrior bool) (string, bool, *playback.RecipeCard) {
	if proxyNode == nil || file == nil || s == nil {
		return h.playbackStreamURL(s), false, nil
	}
	base := proxyNode.MediaURLFor(path, direct)
	if base == "" {
		return h.playbackStreamURL(s), false, nil
	}
	card := identityRecipeCard(s)
	card.InputPath = file.FilePath
	card.DVProfile = file.PrimaryDVProfile()
	card.AudioOnly = file.IsAudioOnly()
	card.RoutingEgressNodeID = proxyNode.ID
	prior, stored := h.putProxyGrantV3(ctx, s.ID, card, fetchPrior)
	if !stored {
		return h.playbackStreamURL(s), false, nil
	}
	return base + "/stream/v3/" + s.ID, true, prior
}

// putProxyGrantV3 stores the recipe a designated proxy origin serves this
// session from, reporting whether the grant is actually retrievable. A replan
// overwrites the previous grant under the same session id, so the grant it
// displaces is returned for the caller to thread into its rollback: a
// replacement that fails to commit restores the old plan, and that plan's
// already-published proxy URL is only serviceable while its grant exists.
//
// The overwrite is deliberately not staged behind the commit. Between this Put
// and the transport commit the previously published client URL resolves the new
// recipe — same session, same user, same media authority, bounded by the replan
// window — which is the accepted cost of keeping one grant per session.
//
// A disabled store is a negative answer rather than a silent success: it
// accepts writes it cannot retrieve (the Redis-less integrated box), and
// publishing a proxy URL against one would hand the client a route that 404s.
func (h *PlaybackHandler) putProxyGrantV3(ctx context.Context, sessionID string, card playback.RecipeCard, fetchPrior bool) (*playback.RecipeCard, bool) {
	if h.ProxyGrantStore == nil || !h.ProxyGrantStore.Enabled() || sessionID == "" {
		return nil, false
	}
	var prior *playback.RecipeCard
	if fetchPrior {
		if existing, hadPrior := h.ProxyGrantStore.Get(ctx, sessionID); hadPrior {
			prior = existing
		}
	}
	if err := h.ProxyGrantStore.Put(ctx, sessionID, card); err != nil {
		slog.WarnContext(ctx, "protocol v3 proxy egress grant write failed; serving from the API origin",
			"component", "api", "playback_session_id", sessionID, "error", err)
		return nil, false
	}
	return prior, true
}

// restoreProxyGrantV3 undoes a replan's grant overwrite. A session that was
// already egressing from a proxy keeps serving its restored plan, so its grant
// has to come back rather than be revoked; a session that had none is revoked
// as before, because a grant for a transport that never committed would point a
// proxy at work that no longer exists.
func (h *PlaybackHandler) restoreProxyGrantV3(ctx context.Context, sessionID string, prior *playback.RecipeCard) {
	if h == nil || h.ProxyGrantStore == nil || sessionID == "" {
		return
	}
	if prior == nil {
		h.deleteProxyGrantV3(ctx, sessionID)
		return
	}
	if err := h.ProxyGrantStore.Put(context.WithoutCancel(ctx), sessionID, *prior); err != nil {
		slog.WarnContext(ctx, "failed to restore the previous proxy egress grant",
			"component", "api", "playback_session_id", sessionID, "error", err)
	}
}

// deleteProxyGrantV3 revokes a session's proxy egress authority. It runs
// wherever the session ends or its transport fails to commit: a grant that
// outlived its session would let a proxy keep serving bytes for playback the
// server considers over.
func (h *PlaybackHandler) deleteProxyGrantV3(ctx context.Context, sessionID string) {
	if h == nil || h.ProxyGrantStore == nil || sessionID == "" {
		return
	}
	if err := deleteRecipeCardV3(ctx, h.ProxyGrantStore, sessionID); err != nil {
		slog.WarnContext(ctx, "failed to revoke proxy egress grant",
			"component", "api", "playback_session_id", sessionID, "error", err)
	}
}

// putNodeRecipeV3 hands the transcode node the recipe it rebuilds this job from
// after a restart, keyed by the transport id the node serves it under (which is
// the id in every relayed node URL, not the playback session id).
//
// It exists because a header-authenticated attempt publishes no stream token, so
// neither the client nor this server's relay has a recipe to forward when the
// node comes back empty — the node would 404 until the client replanned. A node
// dying mid-stream is a normal event, so tokenless playback recovers from it the
// way a legacy token attempt already does.
//
// Best effort, exactly like the jellycompat handoff: the write is bounded and a
// failure only forfeits restart resilience for this session, never the start.
func (h *PlaybackHandler) putNodeRecipeV3(ctx context.Context, transportID string, card playback.RecipeCard) {
	if h == nil || h.NodeRecipeStore == nil || transportID == "" {
		return
	}
	putCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nodeRecipeWriteTimeoutV3)
	defer cancel()
	if err := h.NodeRecipeStore.Put(putCtx, transportID, card); err != nil {
		slog.WarnContext(ctx, "persist node transcode recipe failed; this session cannot survive a node restart",
			"component", "api", "playback_session_id", card.SessionID, "transport", transportID,
			"node", card.TranscodeNodeURL, "error", err)
	}
}

// putRequiredNodeRecipeV3 persists the active authority for a progressive
// remux executed by a transcode node. Unlike the reconstruction-only write
// above, this one is part of route admission: the node checks the record before
// every new remux request, and stop deletes it, so a still-valid stream token
// cannot resurrect FFmpeg after a node replacement.
func (h *PlaybackHandler) putRequiredNodeRecipeV3(ctx context.Context, transportID string, card playback.RecipeCard) error {
	if h == nil || h.NodeRecipeStore == nil || !h.NodeRecipeStore.Enabled() || transportID == "" {
		return errors.New("node recipe store unavailable")
	}
	putCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nodeRecipeWriteTimeoutV3)
	defer cancel()
	return h.NodeRecipeStore.Put(putCtx, transportID, card)
}

// deleteNodeRecipeV3 drops a transport's stored recipe so a buffered or retrying
// request cannot resurrect a transcode the server has replaced or ended. The
// store's TTL is only the backstop for the paths that never run (a crashed API
// process); every deliberate teardown deletes here.
func (h *PlaybackHandler) deleteNodeRecipeV3(ctx context.Context, transportID string) {
	if h == nil || h.NodeRecipeStore == nil || transportID == "" {
		return
	}
	if err := deleteRecipeCardV3(ctx, h.NodeRecipeStore, transportID); err != nil {
		slog.WarnContext(ctx, "failed to drop the node transcode recipe",
			"component", "api", "transport", transportID, "error", err)
	}
}

// deleteRequiredProgressiveRemuxAuthorityV3 makes a user-visible stop durable
// before the session and its retry path disappear. A progressive remux token
// can remain valid for 24 hours, so an unavailable authority store is a failed
// stop, not a best-effort cleanup: the caller must retain the session and let
// the client retry.
func (h *PlaybackHandler) deleteRequiredProgressiveRemuxAuthorityV3(ctx context.Context, session *playback.Session) error {
	if !requiresProgressiveRemuxAuthorityV3(session) {
		return nil
	}
	if h == nil || h.NodeRecipeStore == nil || !h.NodeRecipeStore.Enabled() {
		return errors.New("node recipe store unavailable")
	}
	return deleteRecipeCardV3(ctx, h.NodeRecipeStore, session.TranscodeTransportID)
}

func requiresProgressiveRemuxAuthorityV3(session *playback.Session) bool {
	return session != nil && session.TranscodeTransportID != "" && session.TranscodeNodeURL != "" &&
		session.RoutingWorkload == string(noderouting.WorkloadRemux) &&
		session.RoutingExecution == string(noderouting.ExecutionTranscode)
}

// resolveIdentityRouteV3 resolves direct and progressive routes through the
// same policy compiler as HLS, including the transcode-execution/proxy-egress
// progressive route.
func (h *PlaybackHandler) resolveIdentityRouteV3(r *http.Request, sessionID string, result playback.PlannerResultV3, mode mediaAuthModeV3, policy config.PlaybackRoutingPolicy, initialExcludedShapes map[string]struct{}) (noderouting.Decision, *transportErrorV3) {
	workload, delivery, ok := routingClassV3(result)
	if !ok {
		return noderouting.Decision{}, &transportErrorV3{reason: string(noderouting.OutcomePolicyUnsatisfied), message: "The playback delivery has no legal node route.", retryable: false}
	}
	proxyAllowed := mode.proxyEgress || (!mode.headerAuth && h.JWTSecret != "")
	excludedShapes := maps.Clone(initialExcludedShapes)
	if excludedShapes == nil {
		excludedShapes = make(map[string]struct{})
	}
	if result.Plan != nil && result.Plan.Delivery == playback.DeliveryRemuxProgressiveV3 &&
		h.validateLocalProgressiveCapabilitiesV3(r.Context(), result) != nil {
		excludedShapes[noderouting.ShapeProgressiveRemuxAPI] = struct{}{}
	}
	if delivery == noderouting.DeliveryProgressiveRemux &&
		(h.NodeRecipeStore == nil || !h.NodeRecipeStore.Enabled()) {
		// A signed stream token can outlive a transcode-node process by 24 hours.
		// Without durable active-transport authority, a stopped remux could be
		// replayed after that node restarts and start FFmpeg again.
		excludedShapes[noderouting.ShapeProgressiveRemuxTranscodeProxy] = struct{}{}
	}
	var relayEligible func(*nodepool.Node) bool
	if delivery == noderouting.DeliveryProgressiveRemux {
		relayEligible, _ = h.proxyTransportFeatureEligibilityV3(r.Context(), playback.TransportFeatureProgressiveRemuxRelayV1)
	}
	// Both proxy predicates are narrowed to proxies the client can actually
	// reach on its access path (see resolveHLSRouteWithPolicyV3). With no
	// reachable proxy the resolver falls through to the API-egress shapes, or
	// reports capacity unavailable under a proxy_only policy.
	accessPath := netaccess.PathFromContext(r.Context())
	direct := directMediaFromContext(r.Context())
	decision, err := resolveRouteV3(r.Context(), noderouting.AdaptSessionPlanner(h.NodePlanner), noderouting.ResolveRequest{
		Request: noderouting.Request{
			Workload: workload, Delivery: delivery,
			Policy: policy, ProxyAllowed: proxyAllowed,
		},
		SessionID: sessionID, EstimatedBitrateKbps: identityStreamBitrateKbpsV3(result),
		TranscodeEligible:      excludeUnreachableRouteNodesV3(r.Context(), h.transcodeEligibilityV3(r.Context(), result, nil)),
		ProxyEligible:          excludeUnreachableRouteNodesV3(r.Context(), nodepool.MediaReachableVia(accessPath, direct, relayEligible)),
		ProxyExecutionEligible: excludeUnreachableRouteNodesV3(r.Context(), nodepool.MediaReachableVia(accessPath, direct, h.identityProxyEligibilityV3(r.Context(), result))),
		ExcludedShapeIDs:       excludedShapes,
		UnreachableNodes:       unreachableRouteNodesV3(r.Context()),
		TranscodesAudio:        result.TranscodeAudio,
	})
	if err != nil {
		return noderouting.Decision{}, &transportErrorV3{reason: string(noderouting.OutcomePolicyUnsatisfied), message: "The playback routing policy is invalid.", retryable: false, cause: err}
	}
	if !decision.Selected() {
		return noderouting.Decision{}, routeRefusalV3(r.Context(), decision.Outcome)
	}
	return decision, nil
}

// proxyTransportFeatureEligibilityV3 narrows proxy selection to pooled proxies
// that advertise feature, and reports whether some proxy may not. Capabilities
// are read here, before planning, so the planner lock only sees a map lookup.
func (h *PlaybackHandler) proxyTransportFeatureEligibilityV3(ctx context.Context, feature string) (eligible func(*nodepool.Node) bool, someLack bool) {
	enumerator, ok := h.NodePlanner.(proxyNodeEnumeratorV3)
	if !ok {
		return func(*nodepool.Node) bool { return false }, true
	}
	nodeURLs := enumerator.ProxyNodeURLs()
	capable := make(map[string]struct{})
	for nodeURL, entry := range h.pooledNodeCapabilitiesV3(ctx, nodeauth.TargetProxy, nodeURLs) {
		if slices.Contains(entry.transportFeatures, feature) {
			capable[nodeURL] = struct{}{}
		}
	}
	return func(node *nodepool.Node) bool {
		if node == nil {
			return false
		}
		_, supported := capable[node.URL]
		return supported
	}, len(capable) < len(nodeURLs)
}

// applyRemoteTransportMarkV3 records whether the committed route's media bytes
// leave this server or another node.
//
// Every committed transition calls it, including the ones that serve locally:
// a session replanned from a proxy onto the integrated transcoder would
// otherwise keep a stale mark, and the widened idle grace it grants would hold
// that session's stream and transcode slots for five minutes after the local
// stream disconnected without an explicit stop.
func (h *PlaybackHandler) applyRemoteTransportMarkV3(ctx context.Context, sessionID string, remote bool) {
	if err := h.sessionMgr.SetRemoteTransport(sessionID, remote); err != nil &&
		!errors.Is(err, playback.ErrSessionNotFound) {
		slog.WarnContext(ctx, "failed to record transport locality",
			"component", "api", "playback_session_id", sessionID, "remote", remote, "error", err)
	}
}

// identityProxyEligibilityV3 narrows proxy selection to proxies that can
// execute the plan's frozen recipe when one is required. A nil predicate means
// any healthy proxy will do.
//
// The narrowing happens before selection rather than after, mirroring how HLS
// filters transcode nodes: rejecting a single round-robin pick would abandon
// the whole pool, so a capable sibling with free capacity would sit unused
// while playback fell back to the API — or was refused outright when policy
// forbids API execution.
//
// Direct play copies bytes and needs no recipe, so it skips the probe entirely
// and any healthy proxy serves it.
func (h *PlaybackHandler) identityProxyEligibilityV3(ctx context.Context, result playback.PlannerResultV3) func(*nodepool.Node) bool {
	enumerator, enumerable := h.NodePlanner.(proxyNodeEnumeratorV3)
	if !enumerable || !planRequiresServerTransformationsV3(result.Plan) {
		return nil
	}

	capable := make(map[string]struct{})
	for nodeURL, advertised := range h.pooledNodeTransformationsV3(ctx, nodeauth.TargetProxy, enumerator.ProxyNodeURLs()) {
		if validateAdvertisedTransformationsV3(result.Plan, advertised) == nil {
			capable[nodeURL] = struct{}{}
		}
	}
	if len(capable) == 0 {
		slog.WarnContext(ctx, "protocol v3 no proxy advertises the planned recipe",
			"component", "api", "delivery", result.Plan.Delivery)
	}
	// The predicate runs under the planner lock: a set lookup only.
	return func(node *nodepool.Node) bool {
		if node == nil {
			return false
		}
		_, ok := capable[node.URL]
		return ok
	}
}

func identityLocalFallbackAllowedV3(result playback.PlannerResultV3, policy config.PlaybackRoutingPolicy) bool {
	workload, _, ok := routingClassV3(result)
	if !ok {
		return false
	}
	if workload == noderouting.WorkloadDirectPlay {
		return policy.DirectPlayEgress != config.PlaybackEgressProxyOnly
	}
	return policy.RemuxExecution != config.PlaybackExecutionWorkerOnly &&
		policy.RemuxEgress != config.PlaybackEgressProxyOnly
}

// escalateRefusedProgressiveRemuxV3 replaces a progressive remux that the
// header-authenticated transport is guaranteed to refuse.
//
// Without authorized media origins that mode bypasses the proxy identity routes
// (a proxy authenticates from the signed URL token this mode exists to remove),
// so any remux left on the API is work with nowhere to run once policy forbids
// API execution — the route resolver turns it into a terminal routing conflict
// that nothing will ever satisfy. remux_execution=worker_only refuses the
// container-only copy exactly as it refuses one carrying server
// transformations, so both escalate: what decides is whether the resolver
// leaves this attempt any progressive route at all, not how heavy the recipe
// is. HLS is the same recipe on a delivery the API can relay from a pooled
// transcode node, so plan it here rather than making the client discover the
// refusal and recover through a replan round trip.
//
// A client that cannot execute an HLS delivery has no such alternative: it gets
// a non-retryable error naming the policy, because retrying is exactly what it
// must not do.
//
// An attempt that negotiated authorized media origins has an executor again —
// a proxy runs the remux from its grant, exactly as it does for a legacy
// attempt — so nothing is escalated while the pool actually offers a proxy.
// With origins negotiated but no proxy configured the refusal is back, and so
// is this escalation.
//
// plannerInput is evaluated only on the escalation path: rebuilding it costs a
// settings resolution and a downloaded-subtitle listing, which the overwhelming
// majority of starts must not pay for a route they never take.
func (h *PlaybackHandler) escalateRefusedProgressiveRemuxV3(ctx context.Context, mode mediaAuthModeV3, plannerInput func() playback.PlannerInputV3, result playback.PlannerResultV3) (playback.PlannerResultV3, *transportErrorV3) {
	if result.Terminal != nil || result.Plan == nil ||
		result.Plan.Delivery != playback.DeliveryRemuxProgressiveV3 ||
		h.progressiveRemuxRouteAvailableV3(ctx, mode) {
		return result, nil
	}
	input := plannerInput()
	outputContextID := input.Request.ClientPlaybackContext.Output.OutputContextID
	next := input
	next.AttemptedKeys = append(append([]string(nil), input.AttemptedKeys...),
		playback.PlanAttemptKeyV3(*result.Plan, outputContextID, nil))
	next.Now = time.Now()
	escalated, capabilityErr := h.planPlaybackWithCapabilitiesV3(ctx, next)
	if capabilityErr != nil {
		// The escalation target depends on a capability lookup that failed, so
		// nothing is known about whether HLS would run. Ask the client to retry
		// rather than report the remux terminal as final.
		return result, &transportErrorV3{
			reason:    capabilityUnavailableReasonV3,
			message:   "Transcode capability validation is temporarily unavailable.",
			retryable: true,
			cause:     capabilityErr,
		}
	}
	if escalated.Terminal != nil || escalated.Plan == nil || escalated.Plan.Delivery == playback.DeliveryRemuxProgressiveV3 {
		reason := ""
		if escalated.Terminal != nil {
			reason = escalated.Terminal.Reason
		}
		slog.WarnContext(ctx, "protocol v3 header-authenticated remux has no executable delivery",
			logComponentKey, playbackLogValueV3,
			"delivery", result.Plan.Delivery,
			"replanned_terminal_reason", reason,
		)
		return result, &transportErrorV3{
			reason:  "local_transcode_disabled",
			message: "This server does not run playback conversions locally, and the client accepts no delivery that a transcode node can serve.",
		}
	}
	slog.InfoContext(ctx, "protocol v3 escalated refused progressive remux",
		logComponentKey, playbackLogValueV3,
		"delivery", escalated.Plan.Delivery,
		"decision_reason", escalated.Plan.DecisionReason,
	)
	return escalated, nil
}

// progressiveRemuxRouteAvailableV3 reports whether policy leaves this attempt
// any progressive-remux route it could actually reach: an API-egress shape the
// API may execute, or a proxy-egress shape whose proxies this client can
// address. It gates the escalation above, so a false answer means the delivery
// is refused for every candidate, not merely that the preferred one is busy.
// A proxy this request found not answering does not count: a replan leaving a
// dead proxy would otherwise keep the remux and fail on route capacity instead
// of moving to HLS on a transcode node.
func (h *PlaybackHandler) progressiveRemuxRouteAvailableV3(ctx context.Context, mode mediaAuthModeV3) bool {
	proxyAllowed := mode.proxyEgress || (!mode.headerAuth && h.JWTSecret != "")
	reachableProxy := false
	if enumerator, ok := h.NodePlanner.(proxyNodeEnumeratorV3); ok {
		reachableProxy = len(withoutUnreachableRouteNodesV3(ctx, enumerator.ProxyNodeURLs())) > 0
	}
	compiled, err := routeCandidatesV3(ctx, noderouting.Request{
		Workload: noderouting.WorkloadRemux, Delivery: noderouting.DeliveryProgressiveRemux,
		Policy: h.playbackRoutingPolicyForContextV3(ctx), ProxyAllowed: proxyAllowed,
	})
	if err != nil {
		return false
	}
	for _, shape := range compiled.Candidates {
		if shape.Egress == noderouting.EgressAPI {
			return true
		}
		if mode.headerAuth {
			if reachableProxy && h.proxyEgressOriginsAvailableV3() {
				return true
			}
			continue
		}
		if reachableProxy && h.JWTSecret != "" {
			return true
		}
	}
	return false
}

// identityStreamBitrateKbpsV3 estimates the bitrate a proxy will egress for an
// identity delivery, so bandwidth-capped proxies admit it accurately. The plan's
// effective recipe is authoritative (a remux that downmixes audio egresses less
// than the source); the source descriptor is the fallback.
func identityStreamBitrateKbpsV3(result playback.PlannerResultV3) int {
	if result.Plan == nil {
		return 0
	}
	if effective := result.Plan.EffectiveRecipe.BitrateKbps; effective != nil && *effective > 0 {
		return *effective
	}
	if source := result.Plan.Source.BitrateKbps; source > 0 {
		return source
	}
	return 0
}

// identityStreamURLV3 builds the stream URL for a direct-play or
// progressive-remux session: an absolute proxy URL when one was planned,
// otherwise the API-local path.
//
// The proxy serves from the token alone, so the token has to carry everything
// the API-local path would have read from the session and the file record: the
// media path it opens, and the Dolby Vision profile its remux needs to strip a
// dangling Profile 7 RPU. Omitting either would not fail loudly — the proxy
// would serve a subtly different stream than the plan promised.
//
// The bool reports whether the returned URL is actually a proxy URL, so the
// caller can release the planner reservation when it is not.
//
// A session that requires media authorization never gets a proxy URL: the proxy
// serves from the signed token alone, which is exactly the credential that mode
// keeps out of client-visible URLs. It falls back to the API-local path, whose
// builder omits the token for the same reason.
//
// path is the client's access path; a proxy with no origin on it falls back
// the same way, and the caller releases the reservation.
func (h *PlaybackHandler) identityStreamURLV3(s *playback.Session, file *models.MediaFile, proxyNode *nodepool.Node, path netaccess.Path, direct nodepool.DirectMedia) (string, bool) {
	if proxyNode == nil || file == nil || (s != nil && s.RequireMediaAuthorization) {
		return h.playbackStreamURL(s), false
	}
	base := proxyNode.MediaURLFor(path, direct)
	if base == "" {
		return h.playbackStreamURL(s), false
	}
	card := identityRecipeCard(s)
	card.InputPath = file.FilePath
	card.RoutingEgressNodeID = proxyNode.ID
	claims := card.ToClaims()
	claims.DVProfile = file.PrimaryDVProfile()
	claims.AudioOnly = file.IsAudioOnly()
	token := h.signStreamClaimsFor(proxyNode, claims)
	if token == "" {
		return h.playbackStreamURL(s), false
	}
	if s.PlayMethod == playback.PlayRemux {
		if claims.PlayMethod == streamtoken.PlayMethodAudioDownmixRemux {
			return base + "/stream/remux/audio-v2/" + token, true
		}
		return base + "/stream/remux/" + token, true
	}
	return base + "/stream/direct/" + token, true
}

// preferredAudioTrackIndexV3 answers what an omitted audio track means: the
// language this profile has settled on for this series, this library, this
// device, or generally — the same resolution the catalog performs when it
// publishes `effective_audio_track_index`, so the track a client sees on the
// detail page is the track that plays when it does not ask for one, unless
// playableStartAudioV3 finds one this request plays without conversion.
// saved reports that the viewer's saved series track decided, which plays as
// saved.
//
// The client sends a track identity only when the viewer picked one. Defaulting
// to ordinal zero instead would silently play the first track on the reel.
func (h *PlaybackHandler) preferredAudioTrackIndexV3(ctx context.Context, userID int, profileID, deviceID string, file *models.MediaFile) (index int, saved bool, err error) {
	if file == nil || len(file.AudioTracks) == 0 || h.StoreProvider == nil {
		return 0, false, nil
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		slog.ErrorContext(ctx, "protocol v3 start: audio preference store lookup failed", "component", "api", "user_id", userID, "error", err)
		return 0, false, err
	}
	seriesID := h.playbackPreferenceKey(ctx, file)
	var seriesPref *playback.AudioTrackPreference
	if seriesID != "" {
		stored, prefErr := store.GetAudioPreference(ctx, profileID, seriesID)
		if prefErr != nil {
			slog.ErrorContext(ctx, "protocol v3 start: series audio preference lookup failed", "component", "api", "profile_id", profileID, "series_id", seriesID, "error", prefErr)
			return 0, false, prefErr
		}
		if stored != nil {
			seriesPref = &playback.AudioTrackPreference{AudioTrackIndex: stored.AudioTrackIndex, AudioLanguage: stored.AudioLanguage, TrackSignature: stored.TrackSignature}
		}
	}
	rc := settingsresolve.Context{
		ProfileID:  profileID,
		DeviceID:   deviceID,
		LibraryIDs: []int{file.MediaFolderID},
	}
	if seriesID != "" {
		rc.SeriesIDs = []string{seriesID}
	}
	preferredLang, err := resolvedPlaybackAudioLanguage(ctx, store, rc)
	if err != nil {
		slog.ErrorContext(ctx, "protocol v3 start: canonical audio preference lookup failed", "component", "api", "profile_id", profileID, "device_id", deviceID, "error", err)
		return 0, false, err
	}
	if seriesPref != nil {
		// Only a stored language can validate a saved index. The item's
		// original language says nothing about a previous track's identity.
		seriesPref.AudioLanguage = preferredLang
	}
	// The preference key is the content whose metadata names the original
	// language: the movie itself, or an episode's series.
	preferredLang, _ = playback.ResolveAudioLanguage(preferredLang, func() string {
		return h.originalLanguage(ctx, seriesID)
	})

	chosen := playback.SelectAudioTrack(file.AudioTracks, preferredLang, seriesPref)
	return normalizeAudioTrackIndex(file, chosen), playback.SavedAudioTrackChosen(file.AudioTracks, seriesPref, chosen), nil
}

// playableStartAudioV3 refines a preference-chosen start track by planning
// file, the version that plays, once per candidate
// (playback.PreferUnconvertedAudioTrackV3): a same-language track this request
// plays unconverted replaces one it would convert. Each plan takes the
// escalation the start applies to a progressive remux with no route. The plan
// for the chosen track alone settles most starts.
func (h *PlaybackHandler) playableStartAudioV3(ctx context.Context, req playback.StartRequestV3, requestedFile, file *models.MediaFile, chosen int, settings playback.PlannerSettingsV3) int {
	if file == nil || len(file.AudioTracks) < 2 {
		return chosen
	}
	// Every candidate track plans from one input, so one subtitle listing and
	// one Dolby Vision probe serve them all.
	base := h.plannerInputV3(ctx, planningV3{plannerRequestedFile: requestedFile, settings: settings}, req, file, chosen)
	return playback.PreferUnconvertedAudioTrackV3(file, chosen, func(index int) playback.StartAudioOutcomeV3 {
		return playback.StartAudioOutcomeFromResultV3(h.planStartAudioV3(ctx, base, index))
	})
}

// planStartAudioV3 plans input with the audio track at index, on the route the
// start would take. The result is empty when no route could be settled.
func (h *PlaybackHandler) planStartAudioV3(ctx context.Context, input playback.PlannerInputV3, index int) playback.PlannerResultV3 {
	input.AudioTrackIndex = index
	input.Now = time.Now()
	result, capabilityErr := h.planPlaybackWithCapabilitiesV3(ctx, input)
	if capabilityErr != nil {
		return playback.PlannerResultV3{}
	}
	result, escalateErr := h.escalateRefusedProgressiveRemuxV3(ctx, headerAuthenticatedMediaV3(input.Request.ClientFeatures), func() playback.PlannerInputV3 { return input }, result)
	if escalateErr != nil {
		return playback.PlannerResultV3{}
	}
	return result
}

// savedProgressV3 reads the profile's saved row for file's item, or nil when
// there is none. It is read before planning rather than after session creation
// because the plan's timeline is cut at the start position: a route chosen for
// zero and then seeked to 40 minutes is a different route. applyStartResumeV3
// decides what the row means for a start.
func (h *PlaybackHandler) savedProgressV3(ctx context.Context, userID int, profileID string, file *models.MediaFile) (*userstore.WatchProgress, error) {
	targetID := playbackProgressTarget(file)
	if h.StoreProvider == nil || targetID == "" {
		return nil, nil
	}
	store, err := h.StoreProvider.ForUser(ctx, userID)
	if err != nil {
		slog.ErrorContext(ctx, "protocol v3 start: resume store lookup failed", "component", "api", "user_id", userID, "error", err)
		return nil, err
	}
	progress, err := store.GetProgress(ctx, profileID, targetID)
	if err != nil {
		slog.ErrorContext(ctx, "protocol v3 start: resume progress lookup failed", "component", "api", "target", targetID, "error", err)
		return nil, err
	}
	return progress, nil
}

// A copy remux starts at the preceding keyframe selected by the demuxer, not
// necessarily at the requested source position. Its player clock therefore
// begins at the resolved stream origin and advances through the copied pre-roll
// before reaching the requested position. Neither progressive nor growing HLS
// copy transports can seek arbitrarily inside their current response.
func configureCopyRemuxTimelineV3(plan *playback.PlanV3, origin float64) {
	if plan == nil {
		return
	}
	// configurePlannedCopyTimelineV3 completes this window once the
	// transport turns out to serve a keyframe plan.
	plan.Timeline.PlayerStartSeconds = max(0, plan.Timeline.SourceStartSeconds-origin)
	plan.Timeline.StreamOriginSeconds = origin
	plan.Timeline.TimelineOffsetSeconds = origin
	plan.Timeline.SeekWindowStartSeconds = &origin
	plan.Timeline.SeekWindowEndSeconds = nil
	plan.Timeline.CanSeekAnywhere = false
	plan.Timeline.SeekRestoration = "source_position"
}

// configurePlannedCopyTimelineV3 publishes a keyframe-planned copy remux's
// timeline once its executor has started it. Such a session serves one
// complete playlist, every segment listed from its first start, so a player
// can seek anywhere in it without a new transport:
//
//   - planned from the source's start, it takes an encoded VOD's shape
//     (configureHLSTimelineV3): seekable anywhere, restored at the player's
//     position;
//   - a resume's playlist starts at its origin, so its window runs from there
//     to the playlist's end, and a seek before the origin still needs one.
//
// A playlist spans the first keyframe to the video end. Audio can start
// earlier or end later. When those durations differ by more than a segment,
// advertise only the range the playlist covers on the player's clock.
//
// A copy that kept FFmpeg's growing playlist, or one whose executor didn't
// report its playlist's length (a node from before that, whose playlist may
// end before the runtime), keeps the open window configureCopyRemuxTimelineV3
// gave it.
func configurePlannedCopyTimelineV3(plan *playback.PlanV3, report keyframePlanV3) {
	if plan == nil || !report.planned || report.seconds <= 0 || plan.Delivery != playback.DeliveryRemuxHLSV3 {
		return
	}
	runtime := plan.Source.DurationSeconds
	if report.resume || runtime != nil && report.seconds+playback.DefaultSegmentDuration < *runtime {
		if plan.Timeline.SeekWindowStartSeconds == nil {
			return
		}
		end := *plan.Timeline.SeekWindowStartSeconds + report.seconds
		plan.Timeline.SeekWindowEndSeconds = &end
		return
	}
	plan.Timeline.SeekWindowStartSeconds = nil
	plan.Timeline.SeekWindowEndSeconds = nil
	plan.Timeline.CanSeekAnywhere = true
	plan.Timeline.SeekRestoration = seekRestorationPlayerV3
}

func appendPlaybackQueryV3(rawURL, key, value string) string {
	separator := "?"
	if strings.ContainsRune(rawURL, '?') {
		separator = "&"
	}
	return rawURL + separator + key + "=" + value
}

// softwareToneMapRetryOptsV3 returns the software executor for a one-shot
// hardware fallback when the recipe is allowed to adapt to live capabilities.
func (h *PlaybackHandler) softwareToneMapRetryOptsV3(ctx context.Context, opts playback.TranscodeOpts, frozenSourceMetadata bool) (playback.TranscodeOpts, bool) {
	if frozenSourceMetadata || opts.ToneMapMode != tonemap.ModeHardware ||
		!opts.ToneMapPolicy.Allows(tonemap.ModeSoftware) {
		return opts, false
	}
	capabilities, err := h.localToneMapCapabilitiesForTransportV3(ctx)
	if err != nil {
		return opts, false
	}
	if !capabilities.Supports(tonemap.ModeSoftware, opts.ToneMapSourceKind) {
		return opts, false
	}
	opts.ToneMapMode = tonemap.ModeSoftware
	opts.ToneMapFilter = capabilities.FilterFor(tonemap.ModeSoftware, opts.ToneMapSourceKind)
	opts.HWAccel = playback.HWAccelNone
	return opts, true
}

type localTransportStartupFailureV3 struct {
	// A second GPU must not re-enable a compositor which just failed.
	cpuSubtitleRetry *playback.TranscodeOpts
	decodeRetry      *playback.AutoTranscodePipeline
	deadline         time.Time
	cause            error
	failedToStart    bool
	wasRunning       bool
	failedDevice     string
}

// startReadyLocalPlaybackTransportV3 returns only after the first manifest is
// safe to serve. A session that fails readiness is closed before the failure is
// returned so every caller gets the same startup cleanup behavior.
func (h *PlaybackHandler) startReadyLocalPlaybackTransportV3(ctx context.Context, opts playback.TranscodeOpts) (*playback.TranscodeSession, *localTransportStartupFailureV3) {
	startedAt := time.Now()
	ts, err := h.startLocalPlaybackTransport(ctx, opts)
	spawnFinishedAt := time.Now()
	if err != nil {
		slog.InfoContext(ctx, "playback transport startup timing",
			logComponentKey, playbackLogValueV3,
			requestIDLogKeyV3, chimw.GetReqID(ctx),
			"transport", "local",
			"session", opts.SessionID,
			"playback_session_id", opts.SessionID,
			"spawn_ms", spawnFinishedAt.Sub(startedAt).Milliseconds(),
			"manifest_wait_ms", int64(0),
			"total_ms", time.Since(startedAt).Milliseconds(),
			"outcome", "spawn_failed",
		)
		return nil, &localTransportStartupFailureV3{cause: err, failedToStart: true}
	}
	manifestDeadline := spawnFinishedAt.Add(playback.ManifestStartupTimeout)
	if _, err := ts.WaitForGenerationManifestContext(ctx, time.Until(manifestDeadline)); err != nil {
		slog.InfoContext(ctx, "playback transport startup timing",
			logComponentKey, playbackLogValueV3,
			requestIDLogKeyV3, chimw.GetReqID(ctx),
			"transport", "local",
			"session", opts.SessionID,
			"playback_session_id", opts.SessionID,
			"spawn_ms", spawnFinishedAt.Sub(startedAt).Milliseconds(),
			"manifest_wait_ms", time.Since(spawnFinishedAt).Milliseconds(),
			"total_ms", time.Since(startedAt).Milliseconds(),
			"outcome", "readiness_failed",
		)
		failure := &localTransportStartupFailureV3{
			decodeRetry:  ts.DecodeRetryPipeline(opts, err),
			deadline:     manifestDeadline,
			cause:        err,
			wasRunning:   ts.IsRunning(),
			failedDevice: ts.Opts().HWDevice,
		}
		_ = ts.Close()
		// Retry only the failed subtitle stage before replacing the HDR
		// executor. This applies on the original device and on a second GPU.
		if failure.wasRunning || ctx.Err() != nil || opts.ToneMapMode != tonemap.ModeHardware ||
			!errors.Is(err, playback.ErrGPUCompositeFailed) {
			return nil, failure
		}
		retry := failure.decodeRetry
		deadline, ok := retry.ResumeHardwareStage(manifestDeadline, failure.failedDevice)
		if !ok {
			return nil, failure
		}
		ready, failed := h.startReadyAutoLocalPlaybackTransportV3(ctx, retry, deadline)
		if failed != nil {
			next := retry.Current()
			next.HWDevice = opts.HWDevice
			failed.cpuSubtitleRetry = &next
		}
		return ready, failed
	}
	slog.InfoContext(ctx, "playback transport startup timing",
		logComponentKey, playbackLogValueV3,
		requestIDLogKeyV3, chimw.GetReqID(ctx),
		"transport", "local",
		"session", opts.SessionID,
		"playback_session_id", opts.SessionID,
		"spawn_ms", spawnFinishedAt.Sub(startedAt).Milliseconds(),
		"manifest_wait_ms", time.Since(spawnFinishedAt).Milliseconds(),
		"total_ms", time.Since(startedAt).Milliseconds(),
		"outcome", transportStartupReadyV3,
	)
	return ts, nil
}

// newAutoTranscodePipelineV3 prepares the hw_accel=auto fallback order for a
// local start. The pipeline is disabled for every other request.
func (h *PlaybackHandler) newAutoTranscodePipelineV3(ctx context.Context, opts playback.TranscodeOpts, freshSource bool) *playback.AutoTranscodePipeline {
	if h.autoTranscodePipelineV3 != nil {
		return h.autoTranscodePipelineV3(ctx, opts)
	}
	if freshSource {
		return playback.NewCatalogAutoTranscodePipeline(ctx, opts)
	}
	return playback.NewAutoTranscodePipeline(ctx, opts)
}

// startReadyAutoLocalPlaybackTransportV3 runs the startup pipeline until
// one path produces its first manifest. A frozen hardware tone map can
// only retry its renderer on the selected GPU. Failed attempts are
// closed by the pipeline loop, so the failure carries the same cleanup
// guarantee as startReadyLocalPlaybackTransportV3.
func (h *PlaybackHandler) startReadyAutoLocalPlaybackTransportV3(ctx context.Context, pipeline *playback.AutoTranscodePipeline, stageDeadline time.Time) (*playback.TranscodeSession, *localTransportStartupFailureV3) {
	startedAt := time.Now()
	attempts := 0
	ts, err := playback.StartReadyTranscode(ctx, pipeline, playback.TranscodeStartup{
		StageDeadline: stageDeadline,
		Start: func(ctx context.Context, opts playback.TranscodeOpts) (*playback.TranscodeSession, error) {
			attempts++
			return h.startLocalPlaybackTransport(ctx, opts)
		},
	})
	outcome := transportStartupReadyV3
	var failure *localTransportStartupFailureV3
	var startupErr *playback.TranscodeStartupError
	switch {
	case err == nil:
	case errors.As(err, &startupErr):
		outcome = "readiness_failed"
		failure = &localTransportStartupFailureV3{
			cause:        startupErr,
			wasRunning:   startupErr.WasRunning,
			failedDevice: startupErr.FailedDevice,
		}
	default:
		outcome = "spawn_failed"
		failure = &localTransportStartupFailureV3{cause: err, failedToStart: true}
	}
	slog.InfoContext(ctx, "playback transport startup timing",
		logComponentKey, playbackLogValueV3,
		requestIDLogKeyV3, chimw.GetReqID(ctx),
		"transport", "local",
		"session", pipeline.Current().SessionID,
		"playback_session_id", pipeline.Current().SessionID,
		"attempts", attempts,
		"total_ms", time.Since(startedAt).Milliseconds(),
		"outcome", outcome,
	)
	return ts, failure
}

// prepareLocalTransportV3 starts a local HLS generation for the selected plan.
func (h *PlaybackHandler) prepareLocalTransportV3(r *http.Request, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, timeline preparedTimelineV3, mode mediaAuthModeV3) (preparedTransportV3, *transportErrorV3) {
	cfg := h.playbackConfig()
	if err := os.MkdirAll(cfg.TranscodeDir, 0o755); err != nil {
		return preparedTransportV3{}, &transportErrorV3{reason: "internal_error", message: "Failed to prepare the transcode directory.", cause: err}
	}
	outputSubdir := transportGenerationV3(session.ID, result.Plan.PlanID)
	outputDir := filepath.Join(cfg.TranscodeDir, outputSubdir)
	videoCodec := result.TargetVideoCodec
	if result.Plan.Delivery == playback.DeliveryRemuxHLSV3 {
		videoCodec = "copy"
	}
	sourceMetadata := sourceExecutionMetadataV3(file, result)
	sourceProfile, sourceBitDepth := sourceVideoTranscodeFactsV3(file, result)
	transcodePreset := playback.NormalizeTranscodePreset(cfg.TranscodePreset)
	if frozen := strings.TrimSpace(result.TranscodePreset); frozen != "" {
		transcodePreset = playback.NormalizeTranscodePreset(frozen)
	}
	unlock := h.tm.LockSessionLifecycle(session.ID)
	opts := playback.TranscodeOpts{InputPath: file.FilePath, MediaFileID: file.ID, OutputDir: outputDir, OutputSubdir: outputSubdir, SessionID: session.ID, SourceVideoCodec: sourceMetadata.VideoCodec, SourceVideoProfile: sourceProfile, SourceVideoBitDepth: sourceBitDepth, SourceVideoProgressive: sourceMetadata.VideoProgressive, SourceVideoWidth: sourceMetadata.VideoWidth, SourceVideoHeight: sourceMetadata.VideoHeight, SourceFrameRate: sourceMetadata.VideoFrameRate, SourceAudioChannels: result.SourceAudioChannels, SoftwareVideoDecode: sourceMetadata.SoftwareVideoDecode, ToneMapPolicy: result.ToneMapPolicy, ToneMapMode: result.ToneMapMode, ToneMapSourceKind: result.ToneMapSourceKind, ToneMapRecipeVersion: result.ToneMapRecipeVersion, ToneMapPreflightRequired: result.ToneMapPreflightRequired, ToneMapSourceRevision: result.ToneMapSourceRevision, VideoBitstreamFilter: videoBitstreamFilterForPlanV3(result.Plan), VideoSampleEntry: videoSampleEntryForPlanV3(result.Plan), VideoRange: copyHLSVideoRangeV3(file, result, videoCodec), SeekSeconds: timeline.seekSeconds, StreamOriginSeconds: timeline.streamOriginSeconds, CopySeekAnchorResolved: timeline.copySeekAnchorResolved, StartSegmentNumber: timeline.startSegmentNumber, TargetResolution: result.TargetResolution, TargetCodecVideo: videoCodec, TargetCodecAudio: result.TargetAudioCodec, TargetAudioChannels: result.TargetAudioChannels, TargetAudioBitrateKbps: result.TargetAudioBitrateKbps, TargetBitrateKbps: result.TargetBitrateKbps, SegmentDuration: playback.DefaultSegmentDuration, SegmentRetentionSeconds: cfg.SegmentRetentionSeconds, FFmpegPath: cfg.FFmpegPath, HWAccel: cfg.HWAccel, HWDevice: cfg.HWDevice, TranscodePreset: transcodePreset, AudioTrackIndex: plannedAudioTrackIndexV3(result, session.AudioTrackIndex), SubtitleTrackIndex: result.SubtitleTransportTrackIndex, SubtitleBurnIn: result.SubtitleBurnIn, SubtitleCodec: result.SubtitleCodec, SubtitleRendition: result.SubtitleRendition, SubtitleRenditionTracks: result.SubtitleRenditionTracks, SubtitleRenditionSource: result.SubtitleRenditionSource, TotalDuration: sourceMetadata.DurationSeconds, FastStart: true, NodeType: playbackNodeIntegratedV3, ExecutionMode: playbackNodeIntegratedV3, FFmpegLogSink: h.FFmpegLogSink}
	opts.CopyVideoMPEGTS = playback.PlanCopiesVideoAsMPEGTSV3(*result.Plan)
	opts.KeyframePlaylist = videoCodec == "copy" && (mode.hlsClientCache || cfg.KeyframePlaylistFor(opts.CopyVideoMPEGTS))
	opts.CopyAudioCodec = copiedAudioCodecV3(result)
	if opts.ToneMapMode != "" {
		opts.ToneMapDVConfigPresent = sourceMetadata.ToneMapDVConfigPresent
		opts.ToneMapDVBLCompatIDPresent = sourceMetadata.ToneMapDVBLCompatIDPresent
		opts.ToneMapDVBLPresent = sourceMetadata.ToneMapDVBLPresent
		opts.ToneMapDVRPUPresent = sourceMetadata.ToneMapDVRPUPresent
		capabilities, capabilityErr := h.localToneMapCapabilitiesForTransportV3(r.Context())
		if capabilityErr == nil && capabilities.ExecutorPending(opts.ToneMapMode, opts.ToneMapSourceKind) {
			capabilityErr = context.DeadlineExceeded
		}
		if capabilityErr != nil {
			unlock()
			return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "Local tone-map capability validation is temporarily unavailable.", retryable: true, cause: capabilityErr}
		}
		opts.ToneMapFilter = capabilities.FilterFor(opts.ToneMapMode, opts.ToneMapSourceKind)
		if opts.ToneMapMode == tonemap.ModeHardware {
			opts.HWAccel = capabilities.BackendFor(opts.ToneMapMode, opts.ToneMapSourceKind)
		} else {
			opts.HWAccel = playback.HWAccelNone
		}
	}
	opts.HLSVariableSubstitution = mode.hlsVariableSubstitution
	usedToneMapFallback := false
	var ts *playback.TranscodeSession
	var startupFailure *localTransportStartupFailureV3
	// Check the requested offset as well as the aligned FFmpeg seek.
	// A resume within the first segment can align back to zero.
	freshSource := result.FrozenSourceMetadata == nil && result.Plan.Timeline.SourceStartSeconds == 0
	autoPipeline := h.newAutoTranscodePipelineV3(r.Context(), opts, freshSource)
	if autoPipeline.Enabled() {
		// hw_accel=auto walks GPU decode and encode, CPU decode with GPU
		// encode, then software, so the legacy retry below never applies. An
		// enabled pipeline never carries a tone-map recipe.
		ts, startupFailure = h.startReadyAutoLocalPlaybackTransportV3(r.Context(), autoPipeline, time.Time{})
	} else {
		// A seek can align to segment zero but must keep the frozen path.
		if result.FrozenSourceMetadata == nil && result.Plan.Timeline.SourceStartSeconds == 0 && opts.VulkanQueueCandidate() {
			ts, startupFailure = h.startReadyAutoLocalPlaybackTransportV3(r.Context(), autoPipeline, time.Time{})
		} else {
			ts, startupFailure = h.startReadyLocalPlaybackTransportV3(r.Context(), opts)
		}
	}
	if autoPipeline.Enabled() && startupFailure != nil {
		unlock()
		if startupFailure.failedToStart {
			return preparedTransportV3{}, toneMapExecutionTransportErrorV3(startupFailure.cause, "Failed to start the playback transport.")
		}
		return preparedTransportV3{}, manifestStartupTransportErrorV3(startupFailure.wasRunning, startupFailure.cause)
	}
	if startupFailure != nil && !startupFailure.failedToStart && r.Context().Err() != nil {
		// The client left while FFmpeg worked toward its first manifest. A
		// retry would run for nobody while holding the session lifecycle
		// lock, and the failure says nothing about the device.
		unlock()
		return preparedTransportV3{}, manifestStartupTransportErrorV3(startupFailure.wasRunning, startupFailure.cause)
	}
	if startupFailure != nil && startupFailure.failedToStart {
		if opts.VulkanQueueCandidate() && r.Context().Err() != nil {
			unlock()
			return preparedTransportV3{}, toneMapExecutionTransportErrorV3(startupFailure.cause, "Failed to start the playback transport.")
		}
		if softwareOpts, eligible := h.softwareToneMapRetryOptsV3(r.Context(), opts, result.FrozenSourceMetadata != nil); eligible {
			slog.WarnContext(r.Context(), "hardware tone-map failed to start; retrying once in software",
				logComponentKey, playbackLogValueV3, "playback_session_id", session.ID, "error", startupFailure.cause)
			opts = softwareOpts
			usedToneMapFallback = true
			ts, startupFailure = h.startReadyLocalPlaybackTransportV3(r.Context(), opts)
		}
	}
	if startupFailure != nil && startupFailure.failedToStart {
		unlock()
		return preparedTransportV3{}, toneMapExecutionTransportErrorV3(startupFailure.cause, "Failed to start the playback transport.")
	}
	if startupFailure != nil {
		transportErr := manifestStartupTransportErrorV3(startupFailure.wasRunning, startupFailure.cause)
		stage, _ := errors.AsType[*playback.TranscodeStartupError](startupFailure.cause)
		if usedToneMapFallback || stage != nil && stage.RetryUnsafe {
			unlock()
			return preparedTransportV3{}, transportErr
		}

		if fallbackOpts, eligible := h.softwareToneMapRetryOptsV3(r.Context(), opts, result.FrozenSourceMetadata != nil); eligible {
			slog.WarnContext(r.Context(), "hardware tone-map failed during startup; retrying once in software",
				logComponentKey, playbackLogValueV3,
				"playback_session_id", session.ID,
				"failed_device", startupFailure.failedDevice,
				"error", startupFailure.cause)
			opts = fallbackOpts
			ts, startupFailure = h.startReadyLocalPlaybackTransportV3(r.Context(), opts)
			if startupFailure != nil && startupFailure.failedToStart {
				unlock()
				return preparedTransportV3{}, toneMapExecutionTransportErrorV3(startupFailure.cause, "Failed to start the software tone-map fallback.")
			}
			if startupFailure != nil {
				unlock()
				return preparedTransportV3{}, manifestStartupTransportErrorV3(startupFailure.wasRunning, startupFailure.cause)
			}
		} else if startupFailure.wasRunning || (startupFailure.cpuSubtitleRetry != nil && !playback.ParseHWDeviceSet(opts.HWDevice).Multi()) {
			unlock()
			return preparedTransportV3{}, transportErr
		} else if decodeRetry := startupFailure.decodeRetry; decodeRetry.Enabled() {
			// A subtitle filter retry continues the original hardware stage.
			// A decoder rejection starts a fresh CPU decode stage.
			deadline, retry := decodeRetry.ResumeHardwareStage(startupFailure.deadline, startupFailure.failedDevice)
			if !retry {
				unlock()
				return preparedTransportV3{}, transportErr
			}
			slog.WarnContext(r.Context(), "hardware transcode failed during startup; trying a safer path",
				logComponentKey, playbackLogValueV3,
				"playback_session_id", session.ID,
				"failed_device", startupFailure.failedDevice,
				"error", startupFailure.cause)
			ts, startupFailure = h.startReadyAutoLocalPlaybackTransportV3(r.Context(), decodeRetry, deadline)
			if startupFailure != nil {
				unlock()
				if startupFailure.failedToStart {
					return preparedTransportV3{}, toneMapExecutionTransportErrorV3(startupFailure.cause, "Failed to start the playback transport.")
				}
				return preparedTransportV3{}, manifestStartupTransportErrorV3(startupFailure.wasRunning, startupFailure.cause)
			}
		} else {
			// The Vulkan startup loop already used the hardware retry.
			if stage != nil && stage.HardwareRetryUsed {
				unlock()
				return preparedTransportV3{}, transportErr
			}
			// FFmpeg and GPU drivers can fail before producing their first segment
			// even though the recipe is valid. Retry one clean generation, preferring
			// another configured render device so a transient device failure does not
			// become an immediate client-visible transport error.
			retryOpts := opts
			if startupFailure.cpuSubtitleRetry != nil {
				retryOpts = *startupFailure.cpuSubtitleRetry
			}
			retryOpts.AvoidHWDevice = startupFailure.failedDevice
			retryOpts.HWAccel = playback.StartupRetryHWAccel(opts)
			slog.WarnContext(r.Context(), "local transcode crashed during startup; retrying once",
				logComponentKey, playbackLogValueV3,
				"playback_session_id", session.ID,
				"failed_device", startupFailure.failedDevice,
				"configured_devices", retryOpts.HWDevice,
				"error", startupFailure.cause)
			ts, startupFailure = h.startReadyLocalPlaybackTransportV3(r.Context(), retryOpts)
			if startupFailure != nil && startupFailure.failedToStart {
				unlock()
				return preparedTransportV3{}, toneMapExecutionTransportErrorV3(startupFailure.cause, "Failed to start the playback transport.")
			}
			if startupFailure != nil {
				unlock()
				return preparedTransportV3{}, manifestStartupTransportErrorV3(startupFailure.wasRunning, startupFailure.cause)
			}
		}
	}
	url := fmt.Sprintf("/playback/transcode/%s/master.m3u8", session.ID)
	card := playback.NewRecipeCard(session.UserID, session.ProfileID, file.ID, "", ts.RecipeOpts())
	card.OriginalStartedAt = session.StartedAt
	card.StreamLocation = session.StreamLocation
	card.RoutingNetworkProvider = new(netaccess.PathFromContext(r.Context()).Provider)
	card.RoutingWorkload = string(routingWorkloadV3(result))
	card.RoutingExecution = string(noderouting.ExecutionAPI)
	card.RoutingEgress = string(noderouting.EgressAPI)
	if !mode.headerAuth {
		url = transcodeManifestURL(session.ID, h.signSessionToken(card, mode.headerAuth), mode.hlsQueryStreamToken)
	}
	committed := false
	previousNodeURL, previousTransportID := h.liveTranscodeRouteV3(session)
	return preparedTransportV3{
		sessionRecipe:    sessionRecipeCardV3(card, session, result),
		url:              withTransportMarkerV3(url, session.ID, outputSubdir, mode),
		generation:       outputSubdir,
		hwAccel:          ts.Opts().EffectiveEncoderHWAccel(),
		toneMapMode:      ts.Opts().ToneMapMode,
		routingWorkload:  routingWorkloadV3(result),
		routingExecution: noderouting.ExecutionAPI,
		routingEgress:    noderouting.EgressAPI,
		keyframePlan:     keyframePlanV3{planned: ts.Opts().KeyframePlanned, resume: ts.Opts().KeyframePlanResume, seconds: ts.KeyframePlanSeconds()},
		commit: func() *transportErrorV3 {
			if committed {
				return nil
			}
			committed = true
			previous, accepted := h.tm.SwapTranscodeSession(session.ID, ts)
			if !accepted {
				unlock()
				return &transportErrorV3{
					reason:    transcodeStartFailedReasonV3,
					message:   "The playback transport could not be published during shutdown.",
					retryable: true,
				}
			}
			// A local transcode is never proxy-served, so an authorized-origins
			// replan landing here has to revoke the grant it is replacing.
			h.revokeStaleProxyGrantOnCommitV3(r.Context(), session.ID, mode, false)
			h.applyRemoteTransportMarkV3(r.Context(), session.ID, false)
			unlock()
			if previous != nil && previous != ts {
				_ = previous.Close()
			}
			if previousNodeURL != "" {
				h.tm.StopRemoteTranscode(previousTransportID, previousNodeURL)
				h.deleteNodeRecipeV3(r.Context(), previousTransportID)
			}
			ts.SetRestartHook(func(ctx context.Context) {
				h.maybeStartThrottler(ctx, ts)
				h.tm.MonitorLocalTranscodeExit(session.ID, ts)
			})
			h.tm.StartInitialThrottler(r.Context(), ts)
			h.tm.MonitorLocalTranscodeExit(session.ID, ts)
			return nil
		},
		rollback: func() {
			if committed {
				return
			}
			committed = true
			_ = ts.Close()
			unlock()
		},
	}, nil
}

func manifestStartupTransportErrorV3(running bool, cause error) *transportErrorV3 {
	message := "The playback transport failed before media became ready."
	if running {
		message = "The playback transport did not become ready in time."
	}
	return &transportErrorV3{reason: transcodeStartFailedReasonV3, message: message, retryable: running, cause: cause}
}

// sourcePreflightRejectedMessageV3 tells the viewer, and an admin reading the
// log, that the file failed the tone-map check, so a retry gets the same
// answer. The check also rejects an executor's bad output, so the message
// names both causes.
const sourcePreflightRejectedMessageV3 = "This file's HDR video failed Silo's conversion check, so trying again won't help. Its HDR metadata may not match the video, or the transcoder may not convert it correctly."

func toneMapExecutionTransportErrorV3(cause error, message string) *transportErrorV3 {
	if errors.Is(cause, tonemap.ErrSourcePreflightRejected) {
		message = sourcePreflightRejectedMessageV3
	}
	return &transportErrorV3{
		reason:    transcodeStartFailedReasonV3,
		message:   message,
		retryable: !errors.Is(cause, tonemap.ErrSourceRevisionChanged) && !errors.Is(cause, tonemap.ErrSourcePreflightRejected),
		cause:     cause,
	}
}

func combineTransportErrorsV3(first, second *transportErrorV3) *transportErrorV3 {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	// A route skipped because its executor can't run the recipe says nothing
	// about the file, so a route that ran keeps its reason, message and
	// retryability. Otherwise any retryable failure makes the result retryable,
	// and the reason and message come from a retryable side, so a final
	// verdict's "won't help" message never rides on a retryable result.
	if first.executorIneligible != second.executorIneligible {
		attempted := first
		if first.executorIneligible {
			attempted = second
		}
		combined := *attempted
		combined.cause = errors.Join(first.cause, second.cause)
		return &combined
	}
	combined := *second
	if first.retryable && !second.retryable {
		combined = *first
	}
	combined.retryable = first.retryable || second.retryable
	combined.cause = errors.Join(first.cause, second.cause)
	return &combined
}

// prepareRemoteTransportV3 starts an HLS generation on the selected transcode node.
func (h *PlaybackHandler) prepareRemoteTransportV3(r *http.Request, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, nodePlan nodepool.Plan, timeline preparedTimelineV3, mode mediaAuthModeV3) (preparedTransportV3, *transportErrorV3) {
	node := nodePlan.TranscodeNode
	transportID := transportGenerationV3(session.ID, result.Plan.PlanID)
	videoCodec := result.TargetVideoCodec
	if result.Plan.Delivery == playback.DeliveryRemuxHLSV3 {
		videoCodec = "copy"
	}
	sourceMetadata := sourceExecutionMetadataV3(file, result)
	sourceProfile, sourceBitDepth := sourceVideoTranscodeFactsV3(file, result)
	// The node's own override wins over this host's cluster-wide setting; every
	// other node gets the cluster value verbatim, "auto" included, so the node
	// still resolves it against live hardware at session start.
	hwAccel := node.EffectiveHWAccel(h.playbackConfig().HWAccel)
	toneMapFilter := ""
	if result.ToneMapMode != "" {
		capabilities, err := h.remoteToneMapCapabilitiesV3(r.Context(), node.URL, result.ToneMapMode, result.ToneMapSourceKind)
		if err != nil || !capabilities.Supports(result.ToneMapMode, result.ToneMapSourceKind) {
			return preparedTransportV3{}, &transportErrorV3{reason: capabilityUnavailableReasonV3, message: "The selected node cannot run the tone-map recipe.", retryable: true, cause: err, executorIneligible: err == nil && !capabilities.ExecutorPending(result.ToneMapMode, result.ToneMapSourceKind)}
		}
		toneMapFilter = capabilities.FilterFor(result.ToneMapMode, result.ToneMapSourceKind)
		if result.ToneMapMode == tonemap.ModeHardware {
			hwAccel = capabilities.BackendFor(result.ToneMapMode, result.ToneMapSourceKind)
		} else {
			hwAccel = playback.HWAccelNone
		}
	}
	transcodePreset := playback.NormalizeTranscodePreset(h.playbackConfig().TranscodePreset)
	if frozen := strings.TrimSpace(result.TranscodePreset); frozen != "" {
		transcodePreset = playback.NormalizeTranscodePreset(frozen)
	}
	req := transcodenode.TranscodeStartRequest{SessionID: transportID, PlaybackSessionID: session.ID, UserID: session.UserID, ProfileID: session.ProfileID, MediaFileID: file.ID, InputPath: file.FilePath, SourceVideoCodec: sourceMetadata.VideoCodec, SourceVideoProfile: sourceProfile, SourceVideoBitDepth: sourceBitDepth, SourceVideoProgressive: sourceMetadata.VideoProgressive, SourceVideoWidth: sourceMetadata.VideoWidth, SourceVideoHeight: sourceMetadata.VideoHeight, SourceFrameRate: sourceMetadata.VideoFrameRate, SourceAudioChannels: result.SourceAudioChannels, SoftwareVideoDecode: sourceMetadata.SoftwareVideoDecode, ToneMapPolicy: result.ToneMapPolicy, ToneMapMode: result.ToneMapMode, ToneMapSourceKind: result.ToneMapSourceKind, ToneMapRecipeVersion: result.ToneMapRecipeVersion, ToneMapPreflightRequired: result.ToneMapPreflightRequired, ToneMapSourceRevision: result.ToneMapSourceRevision, VideoBitstreamFilter: videoBitstreamFilterForPlanV3(result.Plan), VideoSampleEntry: videoSampleEntryForPlanV3(result.Plan), VideoRange: copyHLSVideoRangeV3(file, result, videoCodec), SeekSeconds: timeline.seekSeconds, StreamOriginSeconds: timeline.streamOriginSeconds, CopySeekAnchorResolved: timeline.copySeekAnchorResolved, StartSegmentNumber: timeline.startSegmentNumber, TargetResolution: result.TargetResolution, TargetCodecVideo: videoCodec, TargetCodecAudio: result.TargetAudioCodec, TargetAudioChannels: result.TargetAudioChannels, TargetAudioBitrateKbps: result.TargetAudioBitrateKbps, TargetBitrateKbps: result.TargetBitrateKbps, SegmentDuration: playback.DefaultSegmentDuration, HWAccel: hwAccel, TranscodePreset: transcodePreset, AudioTrackIndex: plannedAudioTrackIndexV3(result, session.AudioTrackIndex), SubtitleTrackIndex: result.SubtitleTransportTrackIndex, SubtitleBurnIn: result.SubtitleBurnIn, SubtitleCodec: result.SubtitleCodec, SubtitleRendition: result.SubtitleRendition, SubtitleRenditionTracks: result.SubtitleRenditionTracks, SubtitleRenditionSource: result.SubtitleRenditionSource, TotalDuration: sourceMetadata.DurationSeconds, RequireReady: true}
	req.ThrottleSeconds = playback.ConfiguredTranscodeThrottleSeconds(r.Context(), h.SettingsRepo)
	if strings.EqualFold(videoCodec, "copy") {
		req.CopyFMP4RecipeVersion = playback.CopyFMP4RecipeVersion
	}
	grant, err := nodesource.GrantFile(r.Context(), h.SourceGrants, node.ID, file)
	if err != nil {
		return preparedTransportV3{}, &transportErrorV3{reason: "transcode_node_unavailable", message: "The selected transcode node could not be granted the source.", retryable: !errors.Is(err, nodesource.ErrSourceGone), cause: err}
	}
	req.SourceGrant = grant
	req.CopyVideoMPEGTS = playback.PlanCopiesVideoAsMPEGTSV3(*result.Plan)
	req.HLSVariableSubstitution = mode.hlsVariableSubstitution
	req.KeyframePlaylist = videoCodec == "copy" && (mode.hlsClientCache || h.playbackConfig().KeyframePlaylistFor(req.CopyVideoMPEGTS))
	req.CopyAudioCodec = copiedAudioCodecV3(result)
	if playback.IsAudioToAACStereoDownmixV3(req.SourceAudioChannels, req.TargetCodecAudio, req.TargetAudioChannels) {
		// Remote attestation uses the explicit effective layout even though zero
		// means stereo to the local AAC argument builder.
		req.TargetAudioChannels = 2
		req.AudioRecipeVersion = playback.TransformationAudioToAACRecipeVersionV3
	} else {
		// SourceAudioChannels is a v2 recipe field at the node boundary. Omit it
		// for ordinary encodes so they cannot be mistaken for partial v2 work.
		req.SourceAudioChannels = 0
	}
	if req.ToneMapMode != "" {
		req.ToneMapDVConfigPresent = sourceMetadata.ToneMapDVConfigPresent
		req.ToneMapDVBLCompatIDPresent = sourceMetadata.ToneMapDVBLCompatIDPresent
		req.ToneMapDVBLPresent = sourceMetadata.ToneMapDVBLPresent
		req.ToneMapDVRPUPresent = sourceMetadata.ToneMapDVRPUPresent
	}
	remoteStartAt := time.Now()
	nodeResp, status, err := h.startRemotePlaybackTransport(r.Context(), node.URL, req)
	remoteOutcome := transportStartupReadyV3
	if err != nil || status != http.StatusAccepted {
		remoteOutcome = playbackRemoteOutcomeFailedV3
	}
	slog.InfoContext(r.Context(), "playback transport startup timing",
		logComponentKey, playbackLogValueV3,
		requestIDLogKeyV3, chimw.GetReqID(r.Context()),
		"transport", "remote",
		"session", session.ID,
		"playback_session_id", session.ID,
		"total_ms", time.Since(remoteStartAt).Milliseconds(),
		"status", status,
		"outcome", remoteOutcome,
	)
	// Only the node can tell its mount refusal from a text subtitle it could
	// not stage, and only that refusal rules it out for a software retry.
	mountRefusal := errors.Is(err, nodesource.ErrMountMismatch) || errors.Is(err, nodesource.ErrMountUnresponsive)
	if err != nil && !mountRefusal {
		if req.ToneMapMode != "" && (errors.Is(err, tonemap.ErrSourceRevisionChanged) ||
			errors.Is(err, tonemap.ErrSourcePreflightRejected) ||
			errors.Is(err, playback.ErrToneMapSourceValidationUnavailable) ||
			errors.Is(err, playback.ErrToneMapExecutorUnavailable)) {
			h.tm.StopRemoteTranscode(transportID, node.URL)
			return preparedTransportV3{}, toneMapExecutionTransportErrorV3(err, "The selected transcode node rejected the playback transport.")
		}
		// A timeout can fire after the node actually started the job; the
		// stop is a harmless 404 when it never did, and reaps an orphan
		// full-length transcode when it did.
		h.tm.StopRemoteTranscodeAfterFailure(transportID, node.URL, err)
		return preparedTransportV3{}, &transportErrorV3{reason: "transcode_node_unavailable", message: "The selected transcode node is unavailable.", retryable: true, cause: err}
	}
	if status != http.StatusAccepted {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{
			reason:            transcodeStartFailedReasonV3,
			message:           "The selected transcode node rejected the playback transport.",
			retryable:         true,
			cause:             err,
			nodeStartConflict: mountRefusal,
		}
	}
	if err := transcodenode.ValidateAudioRecipeAttestation(req, nodeResp); err != nil {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm the audio recipe.", retryable: true, cause: err}
	}
	if err := transcodenode.ValidateCopyFMP4RecipeAttestation(req, nodeResp); err != nil {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm the copy-video recipe.", retryable: true, cause: err}
	}
	if err := transcodenode.ValidateThrottleAttestation(req, nodeResp); err != nil {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm the throttle policy.", retryable: true, cause: err}
	}
	if err := transcodenode.ValidateKeyframePlaylistAttestation(req, nodeResp); err != nil {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm the keyframe playlist.", retryable: true, cause: err}
	}
	if err := transcodenode.ValidateCopyVideoMPEGTSAttestation(req, nodeResp); err != nil {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm MPEG-TS packaging.", retryable: true, cause: err}
	}
	if err := transcodenode.ValidateCopyAudioCodecAttestation(req, nodeResp); err != nil {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm the copied audio codec.", retryable: true, cause: err}
	}
	if err := transcodenode.ValidateSubtitleRenditionAttestation(req, nodeResp); err != nil {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm the subtitle rendition.", retryable: true, cause: err}
	}
	if req.ToneMapMode != "" && nodeResp.ToneMapMode != req.ToneMapMode {
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return preparedTransportV3{}, &transportErrorV3{reason: transcodeStartFailedReasonV3, message: "The selected transcode node did not confirm the tone-map recipe.", retryable: true}
	}
	confirmedToneMapMode := tonemap.Mode("")
	if req.ToneMapMode != "" {
		confirmedToneMapMode = nodeResp.ToneMapMode
	}
	card := remoteTranscodeRecipeCardV3(session, file, node.URL, transportID, req, nodeResp, toneMapFilter)
	card.RoutingWorkload = string(routingWorkloadV3(result))
	card.RoutingNetworkProvider = new(netaccess.PathFromContext(r.Context()).Provider)
	card.RoutingExecutionNodeID = node.ID
	card.RoutingExecution = string(noderouting.ExecutionTranscode)
	card.RoutingEgress = string(noderouting.EgressAPI)
	// The node never sees the token, so the API relaying its playlist reads
	// the negotiated playlist form from the token's claims.
	card.HLSVariableSubstitution = mode.hlsVariableSubstitution
	if nodePlan.ProxyNode != nil {
		card.RoutingEgress = string(noderouting.EgressProxy)
		card.RoutingEgressNodeID = nodePlan.ProxyNode.ID
	}
	confirmedHWAccel := card.EffectiveEncoderHWAccel()
	url := fmt.Sprintf("/playback/transcode/%s/master.m3u8", session.ID)
	// Either URL builder only returns an absolute proxy URL when a proxy was
	// planned and its authority (a signed token, or a stored grant) could
	// actually be established; otherwise the client fetches the manifest from
	// this server and the local liveness path applies.
	servedByProxy := false
	// See prepareIdentityTransportV3: the displaced grant is what a failed
	// replan of an already-proxy-served session has to put back.
	var priorGrant *playback.RecipeCard
	accessPath := netaccess.PathFromContext(r.Context())
	switch {
	case !mode.headerAuth:
		url = h.buildProxyManifestURL(card, nodePlan.ProxyNode, mode.headerAuth, mode.hlsQueryStreamToken, accessPath, directMediaFromContext(r.Context()))
		servedByProxy = nodePlan.ProxyNode != nil && strings.HasPrefix(url, "http")
	case mode.proxyEgress:
		url, servedByProxy, priorGrant = h.grantManifestURLWithPriorV3(r.Context(), card, nodePlan.ProxyNode, accessPath, directMediaFromContext(r.Context()), !mode.freshStart)
	}
	if mode.headerAuth {
		// No client-visible URL carries a stream token in this mode, so neither the
		// client nor the API relay can hand the node its recipe back after the node
		// restarts. Store it for the node to fetch. Both sub-modes need it: the
		// API-local relay is the fallback whenever a proxy origin is not used, and
		// the proxy relays the same tokenless node URLs when it is.
		h.putNodeRecipeV3(r.Context(), transportID, card)
	}
	if nodePlan.ProxyNode != nil && !servedByProxy {
		// The planner charged a proxy for a stream that will not cross it (no
		// writable grant, or a legacy no-token fallback). Give back the proxy half
		// of the reservation now rather than let it pin that node's job slot and
		// estimated bandwidth until it ages out; the transcode node keeps its half,
		// because it is running the job.
		if releaser, ok := h.NodePlanner.(sessionProxyReservationReleaserV3); ok {
			releaser.ReleaseSessionProxy(session.ID)
		}
	}
	committed := false
	unlock := h.tm.LockSessionLifecycle(session.ID)
	previousNodeURL, previousTransportID := h.liveTranscodeRouteV3(session)
	routingEgress := noderouting.EgressAPI
	egressNodeID := 0
	egressNodeURL := ""
	if servedByProxy {
		routingEgress = noderouting.EgressProxy
		egressNodeID = nodePlan.ProxyNode.ID
		egressNodeURL = nodePlan.ProxyNode.URL
	}
	adoptSuccessor := func() {
		h.tm.CloseTranscodeSession(session.ID, "")
		if previousNodeURL != "" {
			h.tm.StopRemoteTranscode(previousTransportID, previousNodeURL)
			h.deleteNodeRecipeV3(r.Context(), previousTransportID)
		}
		h.revokeStaleProxyGrantOnCommitV3(r.Context(), session.ID, mode, servedByProxy)
		h.applyRemoteTransportMarkV3(r.Context(), session.ID, servedByProxy)
	}
	rollbackTransport := func(requireCancellation bool) error {
		if committed {
			return nil
		}
		if requireCancellation {
			if err := h.tm.CancelRemoteTranscode(r.Context(), transportID, node.URL); err != nil {
				// Preserve the admitted successor route for a retryable stop. Its
				// live session, authority, and reservation must continue to agree.
				committed = true
				adoptSuccessor()
				unlock()
				return err
			}
		} else {
			h.tm.StopRemoteTranscode(transportID, node.URL)
		}
		committed = true
		// The node job this recipe rebuilds is gone, so the recipe must go too.
		h.deleteNodeRecipeV3(r.Context(), transportID)
		// The accepted node job is gone; drop the planner reservation too so
		// repeated failed starts cannot pin the node's max-job or bandwidth
		// budget until the reservation ages out.
		if releaser, ok := h.NodePlanner.(sessionReservationReleaserV3); ok {
			releaser.ReleaseSession(session.ID)
		}
		// An egress grant written for a transport that never committed would
		// point a proxy at a transcode that no longer exists.
		if servedByProxy {
			h.restoreProxyGrantV3(r.Context(), session.ID, priorGrant)
		}
		unlock()
		return nil
	}
	var rollbackRequired func() error
	if routingWorkloadV3(result) == noderouting.WorkloadRemux {
		rollbackRequired = func() error { return rollbackTransport(true) }
	}
	return preparedTransportV3{sessionRecipe: sessionRecipeCardV3(card, session, result), url: withTransportMarkerV3(url, session.ID, transportID, mode), generation: transportID, nodeURL: node.URL, transportID: transportID, hwAccel: confirmedHWAccel, toneMapMode: confirmedToneMapMode,
		routingWorkload: routingWorkloadV3(result), routingExecution: noderouting.ExecutionTranscode, routingExecutorID: node.ID, routingExecutorURL: node.URL,
		routingEgress: routingEgress, routingEgressID: egressNodeID, routingEgressURL: egressNodeURL,
		keyframePlan: keyframePlanV3{planned: nodeResp.KeyframePlanned, resume: nodeResp.KeyframePlanResume, seconds: nodeResp.KeyframePlanSeconds},
		commit: func() *transportErrorV3 {
			if committed {
				return nil
			}
			committed = true
			adoptSuccessor()
			unlock()
			return nil
		}, rollback: func() {
			_ = rollbackTransport(false)
		}, rollbackRequired: rollbackRequired}, nil
}

// liveTranscodeRouteV3 is the transcode route the session runs now, which a
// replacement stops once it commits. Callers read it under the session
// lifecycle lock, not from the snapshot they planned with: a move off a dead
// node commits under that lock, so a route read here is the one the commit
// replaces. A session the manager no longer has falls back to the snapshot.
func (h *PlaybackHandler) liveTranscodeRouteV3(session *playback.Session) (nodeURL, transportID string) {
	if current, err := h.sessionMgr.GetSession(session.ID); err == nil && current != nil {
		return current.TranscodeNodeURL, remoteTransportID(current)
	}
	return session.TranscodeNodeURL, remoteTransportID(session)
}

// remoteTranscodeRecipeCardV3 captures the byte-affecting recipe of a started
// remote transcode. It is what a proxy relays from (grant) or a client carries
// (signed token), and what a restarted node reconstructs from, so it must
// reflect the parameters the node accepted rather than the ones requested: the
// node reports the hardware acceleration it actually used, and whether it
// decoded video on the CPU. Software decode is the request's value OR the
// node's, so an older node that omits the field keeps the requested value.
//
// toneMapFilter is the resolved FFmpeg filter for the confirmed executor; it is
// not part of the node's request/response contract, so the caller supplies it.
func remoteTranscodeRecipeCardV3(session *playback.Session, file *models.MediaFile, nodeURL, transportID string, req transcodenode.TranscodeStartRequest, nodeResp transcodenode.TranscodeStartResponse, toneMapFilter string) playback.RecipeCard {
	hw := firstNonEmptyHandlerV3(strings.TrimSpace(nodeResp.HWAccel), strings.TrimSpace(req.HWAccel))
	card := playback.NewRecipeCard(session.UserID, session.ProfileID, file.ID, nodeURL, playback.TranscodeOpts{InputPath: req.InputPath, SessionID: session.ID, TranscodeTransportID: transportID, SourceVideoCodec: req.SourceVideoCodec, SourceVideoProfile: req.SourceVideoProfile, SourceVideoBitDepth: req.SourceVideoBitDepth, SourceVideoProgressive: req.SourceVideoProgressive, SourceVideoWidth: req.SourceVideoWidth, SourceVideoHeight: req.SourceVideoHeight, SourceFrameRate: req.SourceFrameRate, SourceAudioChannels: req.SourceAudioChannels, SoftwareVideoDecode: req.SoftwareVideoDecode || nodeResp.SoftwareVideoDecode, ToneMapPolicy: req.ToneMapPolicy, ToneMapMode: req.ToneMapMode, ToneMapSourceKind: req.ToneMapSourceKind, ToneMapFilter: toneMapFilter, ToneMapRecipeVersion: req.ToneMapRecipeVersion, ToneMapPreflightRequired: req.ToneMapPreflightRequired, ToneMapSourceRevision: req.ToneMapSourceRevision, VideoBitstreamFilter: req.VideoBitstreamFilter, VideoSampleEntry: req.VideoSampleEntry, VideoRange: req.VideoRange, SeekSeconds: req.SeekSeconds, StreamOriginSeconds: req.StreamOriginSeconds, CopySeekAnchorResolved: req.CopySeekAnchorResolved, StartSegmentNumber: req.StartSegmentNumber, TargetResolution: req.TargetResolution, TargetCodecVideo: req.TargetCodecVideo, TargetCodecAudio: req.TargetCodecAudio, TargetAudioChannels: req.TargetAudioChannels, TargetAudioBitrateKbps: req.TargetAudioBitrateKbps, TargetBitrateKbps: req.TargetBitrateKbps, SegmentDuration: req.SegmentDuration, KeyframePlaylist: req.KeyframePlaylist, KeyframePlanResume: nodeResp.KeyframePlanResume, HWAccel: hw, TranscodePreset: req.TranscodePreset, AudioTrackIndex: req.AudioTrackIndex, RequireAudioTrack: req.RequireAudioTrack, SubtitleTrackIndex: req.SubtitleTrackIndex, SubtitleBurnIn: req.SubtitleBurnIn, SubtitleCodec: req.SubtitleCodec, SubtitleRendition: req.SubtitleRendition, SubtitleRenditionTracks: req.SubtitleRenditionTracks, SubtitleRenditionSource: req.SubtitleRenditionSource, TotalDuration: req.TotalDuration, ThrottleSeconds: req.ThrottleSeconds})
	card.ToneMapDVConfigPresent = req.ToneMapDVConfigPresent
	card.CopyVideoMPEGTS = req.CopyVideoMPEGTS
	card.CopyAudioCodec = req.CopyAudioCodec
	// Whether the node serves the keyframe plan, and on which timeline: a
	// move to another node must serve the same playlist and line its
	// segments up with the ones the player has.
	card.KeyframePlanned = nodeResp.KeyframePlanned
	if nodeResp.KeyframePlanned {
		card.KeyframePlanTimeline = nodeResp.KeyframePlanTimeline
	}
	if encoderHWAccel := strings.TrimSpace(nodeResp.EncoderHWAccel); encoderHWAccel != "" {
		card.EncoderHWAccel = encoderHWAccel
	}
	card.ToneMapDVBLCompatIDPresent = req.ToneMapDVBLCompatIDPresent
	card.ToneMapDVBLPresent = req.ToneMapDVBLPresent
	card.ToneMapDVRPUPresent = req.ToneMapDVRPUPresent
	// Stamp the immutable session creation time onto every copy of this recipe —
	// client token, proxy grant, and node recipe alike — so telemetry can age the
	// session correctly after any reconstruct.
	card.OriginalStartedAt = session.StartedAt
	card.StreamLocation = session.StreamLocation
	return card
}

// grantManifestURLV3 is buildProxyManifestURL's authorized-origins sibling: it
// stores the session's transcode recipe as a proxy grant and returns the
// credential-free manifest URL on that origin. Segment URIs stay relative to
// the manifest, so the same /stream/v3/{session_id}/... family serves both.
//
// Without a planned proxy — or a proxy the client cannot reach on its access
// path, or when the grant cannot be stored — the client fetches the manifest
// from this server, which relays the same node. The third value is the grant
// this write displaced, for the caller's rollback.
func (h *PlaybackHandler) grantManifestURLV3(ctx context.Context, card playback.RecipeCard, proxyNode *nodepool.Node, path netaccess.Path, direct nodepool.DirectMedia) (string, bool, *playback.RecipeCard) {
	return h.grantManifestURLWithPriorV3(ctx, card, proxyNode, path, direct, true)
}

func (h *PlaybackHandler) grantManifestURLWithPriorV3(ctx context.Context, card playback.RecipeCard, proxyNode *nodepool.Node, path netaccess.Path, direct nodepool.DirectMedia, fetchPrior bool) (string, bool, *playback.RecipeCard) {
	localURL := fmt.Sprintf("/playback/transcode/%s/master.m3u8", card.SessionID)
	if proxyNode == nil {
		return localURL, false, nil
	}
	base := proxyNode.MediaURLFor(path, direct)
	if base == "" {
		return localURL, false, nil
	}
	card.RoutingEgressNodeID = proxyNode.ID
	prior, stored := h.putProxyGrantV3(ctx, card.SessionID, card, fetchPrior)
	if !stored {
		return localURL, false, nil
	}
	return base + "/stream/v3/" + card.SessionID + "/master.m3u8", true, prior
}

// sourceExecutionMetadataV3 freezes the source facts used by a remote executor.
func sourceExecutionMetadataV3(file *models.MediaFile, result playback.PlannerResultV3) playback.SourceExecutionMetadataV3 {
	if result.FrozenSourceMetadata != nil {
		return scopeToneMapSourceMetadataV3(*result.FrozenSourceMetadata, result.ToneMapMode)
	}
	if file == nil {
		return playback.SourceExecutionMetadataV3{}
	}
	videoCodec, profile, bitDepth := playback.SourceVideoTranscodeFacts(file)
	videoWidth, videoHeight := playback.SourceVideoDimensions(file)
	track := models.VideoTrack{}
	if len(file.VideoTracks) > 0 {
		track = file.VideoTracks[0]
	}
	metadata := playback.SourceExecutionMetadataV3{
		VideoCodec:                 videoCodec,
		VideoProfile:               profile,
		VideoBitDepth:              bitDepth,
		VideoProgressive:           playback.SourceVideoProgressive(file),
		VideoWidth:                 videoWidth,
		VideoHeight:                videoHeight,
		VideoFrameRate:             playback.FileFrameRate(file),
		SoftwareVideoDecode:        playback.RequiresSoftwareVideoDecode(videoCodec, profile, bitDepth),
		DurationSeconds:            float64(file.Duration),
		ToneMapSourceKind:          result.ToneMapSourceKind,
		ToneMapPreflightRequired:   result.ToneMapPreflightRequired,
		ToneMapSourceRevision:      result.ToneMapSourceRevision,
		ToneMapDVConfigPresent:     track.DVConfigPresent,
		ToneMapDVBLCompatIDPresent: track.DVBLCompatIDPresent,
		ToneMapDVBLPresent:         track.DVBLPresent,
		ToneMapDVRPUPresent:        track.DVRPUPresent,
	}
	return scopeToneMapSourceMetadataV3(metadata, result.ToneMapMode)
}

// Dolby Vision provenance is part of a frozen tone-map recipe, not a general
// source description. Leaving it attached to a video-copy remux makes the
// execution boundary correctly reject the orphaned fields as a partial recipe.
func scopeToneMapSourceMetadataV3(metadata playback.SourceExecutionMetadataV3, mode tonemap.Mode) playback.SourceExecutionMetadataV3 {
	if mode != "" {
		return metadata
	}
	metadata.ToneMapSourceKind = ""
	metadata.ToneMapPreflightRequired = false
	metadata.ToneMapSourceRevision = tonemap.SourceRevision{}
	metadata.ToneMapDVConfigPresent = false
	metadata.ToneMapDVBLCompatIDPresent = false
	metadata.ToneMapDVBLPresent = false
	metadata.ToneMapDVRPUPresent = false
	return metadata
}

func sourceVideoTranscodeFactsV3(file *models.MediaFile, result playback.PlannerResultV3) (string, int) {
	if result.FrozenSourceMetadata != nil {
		return result.FrozenSourceMetadata.VideoProfile, result.FrozenSourceMetadata.VideoBitDepth
	}
	_, profile, bitDepth := playback.SourceVideoTranscodeFacts(file)
	return profile, bitDepth
}

// v3SessionStreamState builds the durable stream state for a prepared transport.
func (h *PlaybackHandler) v3SessionStreamState(ctx context.Context, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, transport preparedTransportV3, mode mediaAuthModeV3) playback.SessionStreamState {
	generation := transport.generation
	if generation == "" {
		// A transport that publishes no HLS URL still gets a generation of its
		// own, so the playlist of the HLS transport it replaced is superseded
		// too and cannot revive that transcode from the recipe its URLs carry.
		planID := ""
		if result.Plan != nil {
			planID = result.Plan.PlanID
		}
		generation = transportGenerationV3(session.ID, planID)
	}
	state := playback.SessionStreamState{
		PlayMethod:                    result.PlayMethod,
		BasePlayMethod:                result.PlayMethod,
		AudioTrackIndex:               plannedAudioTrackIndexV3(result, session.AudioTrackIndex),
		TranscodeAudio:                result.TranscodeAudio,
		AdaptationReasons:             result.AdaptationReasons,
		Subtitle:                      playback.SessionSubtitleFromPlanV3(result.Plan),
		RemuxDVMode:                   remuxDVModeForPlanV3(result.Plan),
		RemuxResumeLeadingPictureDrop: result.RemuxResumeLeadingPictureDrop,
		TranscodeHWAccel:              transport.hwAccel,
		ToneMapMode:                   transport.toneMapMode,
		TranscodeNodeURL:              transport.nodeURL,
		TranscodeTransportID:          transport.transportID,
		TransportGeneration:           generation,
		TranscodeRouteSet:             true,
		RoutingNetworkProvider:        new(netaccess.PathFromContext(ctx).Provider),
		RoutingWorkload:               string(transport.routingWorkload),
		RoutingExecution:              string(transport.routingExecution),
		RoutingExecutionNodeID:        transport.routingExecutorID,
		RoutingExecutionNodeURL:       transport.routingExecutorURL,
		RoutingEgress:                 string(transport.routingEgress),
		RoutingEgressNodeID:           transport.routingEgressID,
		RoutingEgressNodeURL:          transport.routingEgressURL,
		MediaTransport:                transport.mediaTransport,
		PathGeneration:                transport.pathGeneration,
		RequireMediaAuthorization:     mode.headerAuth,
		MediaAuthorizationSet:         true,
		ClientIP:                      clientip.FromContext(ctx),
		ClientName:                    session.ClientName,
		ClientVersion:                 session.ClientVersion,
		ClientUserAgent:               session.ClientUserAgent,
		StreamBitrateKbps:             result.TargetBitrateKbps,
		TargetVideoCodec:              result.TargetVideoCodec,
		TargetAudioCodec:              result.TargetAudioCodec,
		SourceAudioChannels:           result.SourceAudioChannels,
		TargetAudioChannels:           result.TargetAudioChannels,
		TargetAudioBitrateKbps:        result.TargetAudioBitrateKbps,
		TargetResolution:              result.TargetResolution,
		SubtitleTrackIndex:            result.SubtitleTransportTrackIndex,
		SubtitleBurnIn:                result.SubtitleBurnIn,
	}
	applyPlannedOutputToSessionState(&state, file, result)
	if state.StreamBitrateKbps <= 0 {
		state.StreamBitrateKbps = result.TargetAudioBitrateKbps
	}
	if state.StreamBitrateKbps <= 0 {
		state.StreamBitrateKbps = fileBitrateKbps(file)
	}
	return state
}

func applyPlannedOutputToSessionState(state *playback.SessionStreamState, file *models.MediaFile, result playback.PlannerResultV3) {
	if result.PlayMethod == playback.PlayTranscode {
		state.TargetBitrateKbps = result.TargetBitrateKbps
	}
	if result.Plan == nil {
		if strings.EqualFold(state.TargetVideoCodec, "copy") {
			state.TargetResolution, state.TargetBitrateKbps = "", 0
		}
		return
	}
	state.PlanID = result.Plan.PlanID
	if result.Plan.Delivery == playback.DeliveryTranscodeHLSV3 || result.Plan.Delivery == playback.DeliveryRemuxHLSV3 {
		state.SegmentDuration = playback.DefaultSegmentDuration
	}
	sourceContainer := ""
	if file != nil {
		sourceContainer = file.Container
	}
	out := playback.ResolvePlannedOutputV3(
		*result.Plan,
		result.PlayMethod,
		sourceExecutionMetadataV3(file, result).VideoCodec,
		result.TargetVideoCodec,
		sourceContainer,
	)
	state.TargetVideoCodec = out.TargetVideoCodec
	state.OutputProtocol = out.OutputProtocol
	state.OutputContainer = out.OutputContainer
	if out.ClearsVideoTarget {
		// A copy applies neither target. Report none, as a session rebuilt from
		// its recipe card does, so the fields do not change on a restart.
		state.TargetResolution, state.TargetBitrateKbps = "", 0
	}
}

func (h *PlaybackHandler) updateV3SessionState(ctx context.Context, session *playback.Session, file *models.MediaFile, result playback.PlannerResultV3, transport preparedTransportV3, mode mediaAuthModeV3) error {
	return h.sessionMgr.UpdateStreamState(session.ID, h.v3SessionStreamState(ctx, session, file, result, transport, mode))
}

// copiedAudioCodecV3 is the source codec of the audio track an HLS remux
// copies (the plan keeps the source codec when it converts nothing), or empty
// when the audio is encoded. fMP4 segments add aac_adtstoasc for AAC.
func copiedAudioCodecV3(result playback.PlannerResultV3) string {
	if result.Plan == nil || playback.TranscodesAudio(result.TargetAudioCodec) {
		return ""
	}
	return result.Plan.EffectiveRecipe.AudioCodec
}

func plannedAudioTrackIndexV3(result playback.PlannerResultV3, fallback int) int {
	if result.Plan != nil && result.Plan.SelectedTracks.Audio != nil && result.Plan.SelectedTracks.Audio.Index != nil {
		return *result.Plan.SelectedTracks.Audio.Index
	}
	return fallback
}

// withTransportMarkerV3 names an HLS transport generation on the stream URL a
// plan publishes, when the attempt negotiated hls_transport_marker_v1. The
// playlist echoes the query into its segment URIs, so a player's requests keep
// naming the transport its playlist came from after a replan replaces it
// (playback.TransportSuperseded). Without the opt-in the URL stays unmarked,
// and an unmarked request is never refused.
func withTransportMarkerV3(rawURL, sessionID, generation string, mode mediaAuthModeV3) string {
	marker := playback.TransportMarker(sessionID, generation)
	if marker == "" || !mode.hlsTransportMarker {
		return rawURL
	}
	return appendPlaybackQueryV3(rawURL, playback.TransportQueryParam, url.QueryEscape(marker))
}

func transportGenerationV3(sessionID, planID string) string {
	planSuffix := strings.TrimPrefix(planID, "plan:")
	if len(planSuffix) > 12 {
		planSuffix = planSuffix[:12]
	}
	return sessionID + "-" + planSuffix + "-" + uuid.NewString()[:8]
}

// attachSubtitleArtifactV3 republishes the plan's subtitle inventory with
// session-scoped URLs, then resolves the plan's selected ordinal against it and
// stamps that entry's URL onto the artifact. Publishing and resolution share one
// ordering implementation, so an artifact URL can never point at a different
// track than the inventory entry the client selected.
//
// The inventory is scoped unconditionally, not only when a track is selected:
// spec §8 makes it the authoritative track list and says a sidecar entry carries
// a `url` "once a session exists to scope it to" — which is true here for every
// entry, whatever the current selection is. Gating it on the selection published
// a URL-less menu whenever playback started with subtitles off, so a client
// building its picker from the inventory (the Cast receiver's text tracks, for
// one) had nothing fetchable to offer.
func (h *PlaybackHandler) attachSubtitleArtifactV3(ctx context.Context, sessionID string, file *models.MediaFile, plan *playback.PlanV3, selectedIndex int, recipe *playback.ExecutableRecipeV3, clientFeatures []string) error {
	if plan == nil || file == nil {
		return nil
	}
	var frozenDownloaded *subtitles.DownloadedSubtitle
	if recipe != nil && recipe.SubtitleSource == playback.SubtitleSourceDownloadedV3 {
		if h == nil || h.SubtitleRepo == nil || recipe.DownloadedSubtitleID <= 0 {
			return errors.New("the frozen downloaded subtitle is unavailable")
		}
		selected, err := h.SubtitleRepo.GetDownloadedSubtitle(ctx, recipe.DownloadedSubtitleID)
		if err != nil {
			return wrapSubtitleStoreErrorV3(err)
		}
		if selected == nil || selected.MediaFileID != file.ID {
			return errors.New("the frozen downloaded subtitle is unavailable for the selected media file")
		}
		frozenDownloaded = selected
	}
	inventory := playback.ScopeSubtitleInventoryV3(sessionID, file, plan.Subtitle.Inventory, clientFeatures)
	// A restored plan has client correlation IDs but no transient downloaded
	// identities. Refresh its menu as before; fresh plans keep the inventory
	// they just resolved, and the executable recipe pins the selected track.
	if playback.SubtitleInventoryNeedsDownloadedIdentityV3(plan.Subtitle.Inventory) {
		if h == nil || h.SubtitleRepo == nil {
			return errors.New("the downloaded subtitle inventory is unavailable")
		}
		downloaded, err := h.listDownloadedSubtitlesRawV3(ctx, file.ID)
		if err != nil {
			return wrapSubtitleStoreErrorV3(err)
		}
		rebuilt := playback.BuildSubtitleInventoryV3(file, downloadedSubtitleEntriesV3(file, downloaded))
		// The rebuild knows no request to evaluate native selection against,
		// nor the stream's renditions; keep what planning decided for each
		// embedded track that is still the same stream.
		for i := range rebuilt {
			planned, ok := playback.SubtitleInventoryItemAtV3(plan.Subtitle.Inventory, rebuilt[i].CombinedIndex)
			if ok && planned.Source == playback.SubtitleSourceEmbeddedV3 && rebuilt[i].StreamIndex != nil && planned.StreamIndex != nil && *planned.StreamIndex == *rebuilt[i].StreamIndex {
				rebuilt[i].NativeSelectable = planned.NativeSelectable
				rebuilt[i].HLSRendition = planned.HLSRendition
			}
		}
		inventory = playback.ScopeSubtitleInventoryV3(sessionID, file, rebuilt, clientFeatures)
	}
	if h == nil || h.FileNamesVisible == nil || !h.FileNamesVisible(ctx) {
		playback.HideSidecarFileNamesV3(inventory, file)
	}
	plan.Subtitle.Inventory = inventory
	// Only render and convert publish a client-fetchable artifact; off and
	// burn_in have none by definition. Clear rather than leave whatever the plan
	// arrived with: a seek reanchor replays record.CurrentPlan verbatim
	// (frozenSeekReanchorResultV3), so a plan that once rendered a sidecar would
	// otherwise keep republishing that artifact after the selection changed —
	// which is exactly the stale `mode: "off"` plus artifact pair observed in
	// the field, and enough for a client to alias the artifact onto the track it
	// is actually playing. An off decision carries no track either, so its
	// track_id goes with the artifact; burn_in keeps the track it burns in.
	if selectedIndex < 0 || (plan.Subtitle.Mode != playback.SubtitleRenderV3 && plan.Subtitle.Mode != playback.SubtitleConvertV3) {
		plan.Subtitle.Artifact = nil
		plan.Subtitle.Embedded = nil
		plan.Subtitle.HLSRendition = nil
		if plan.Subtitle.Mode == playback.SubtitleOffV3 {
			plan.Subtitle.TrackID = ""
		}
		return nil
	}
	item, ok := playback.SubtitleInventoryItemAtV3(inventory, selectedIndex)
	if !ok && frozenDownloaded == nil {
		return errors.New("selected subtitle artifact is absent from the frozen inventory")
	}
	if embedded := plan.Subtitle.Embedded; embedded != nil {
		if plan.Delivery != playback.DeliveryOriginalHTTPV3 || plan.Subtitle.Mode != playback.SubtitleRenderV3 || !ok || item.Source != playback.SubtitleSourceEmbeddedV3 || item.TrackID != plan.Subtitle.TrackID {
			return errors.New("invalid embedded subtitle route")
		}
		ordinal := selectedIndex - len(file.ExternalSubtitles)
		// A frozen route without a container track ID was selected by stream
		// index, so a container ID recorded on the file since (the Matroska
		// track number backfill) does not change the track the client plays.
		if ordinal < 0 || ordinal >= len(file.SubtitleTracks) || file.SubtitleTracks[ordinal].Index != embedded.StreamIndex ||
			(embedded.ContainerTrackID != "" && file.SubtitleTracks[ordinal].ContainerTrackID != embedded.ContainerTrackID) {
			return errors.New("the selected embedded subtitle identity changed")
		}
		plan.Subtitle.Artifact = nil
		return nil
	}
	if plan.Subtitle.HLSRendition != nil {
		// The track is carried by the HLS stream's own playlist; the
		// inventory keeps its sidecar URL for a later selection.
		if (plan.Delivery != playback.DeliveryTranscodeHLSV3 && plan.Delivery != playback.DeliveryRemuxHLSV3) || !ok || item.Source != playback.SubtitleSourceEmbeddedV3 || item.TrackID != plan.Subtitle.TrackID {
			return errors.New("invalid HLS subtitle rendition route")
		}
		plan.Subtitle.Artifact = nil
		return nil
	}
	if frozenDownloaded == nil && item.URL == "" {
		return fmt.Errorf("subtitle track %d is %s and has no fetchable artifact", selectedIndex, item.Delivery)
	}
	format := strings.ToLower(item.Codec)
	source := item.Source
	url := item.URL
	if frozenDownloaded != nil {
		format = strings.ToLower(string(frozenDownloaded.Format))
		source = playback.SubtitleSourceDownloadedV3
		ext := playback.SubtitleSidecarExtV3(format, source, clientFeatures)
		url = playback.DownloadedSubtitleStreamURLV3(sessionID, selectedIndex, ext, file.ID, frozenDownloaded.ID)
		// The plan's selected ordinal must advertise the same opaque URL as the
		// artifact even if another downloaded row was inserted before a seek.
		for index := range plan.Subtitle.Inventory {
			if plan.Subtitle.Inventory[index].CombinedIndex == selectedIndex {
				plan.Subtitle.Inventory[index].URL = url
				plan.Subtitle.Inventory[index].Codec = string(frozenDownloaded.Format)
				break
			}
		}
	}
	// Inventory codec names describe the source; artifact metadata describes
	// the bytes served at its URL (SRT/mov_text are delivered as WebVTT unless
	// the client negotiated original SRT).
	format = strings.TrimPrefix(playback.SubtitleSidecarExtV3(format, source, clientFeatures), ".")
	mime := subtitleMIMEV3(format)
	if plan.Subtitle.Mode == playback.SubtitleConvertV3 {
		format = playback.SubtitleFormatVTTV3
		mime = playback.SubtitleMIMEVTTV3
		url = forceSubtitleExtensionV3(url, playback.SubtitleExtVTTV3)
	}
	plan.Subtitle.Artifact = &playback.SubtitleArtifactV3{URL: url, MIMEType: mime, Format: format, TimingOriginSeconds: 0}
	return nil
}

// downloadedSubtitleInventoryV3 lists the downloaded and AI-generated tracks
// that follow the file's own tracks in the combined-ordinal space. The
// repository orders by created_at, so the ordinals it produces are stable. A
// failed lookup lists nothing, so planning carries on as if the file had no
// such tracks; listDownloadedSubtitlesV3 reports the failure instead.
func (h *PlaybackHandler) downloadedSubtitleInventoryV3(ctx context.Context, file *models.MediaFile) []playback.SubtitleInventoryEntryV3 {
	entries, _ := h.listDownloadedSubtitlesV3(ctx, file)
	return entries
}

type downloadedSubtitlesCacheKeyV3 struct{}

type downloadedSubtitlesCacheV3 struct {
	mu      sync.Mutex
	entries map[int][]subtitles.DownloadedSubtitle
}

func withDownloadedSubtitlesCacheV3(ctx context.Context) context.Context {
	return context.WithValue(ctx, downloadedSubtitlesCacheKeyV3{}, &downloadedSubtitlesCacheV3{
		entries: make(map[int][]subtitles.DownloadedSubtitle, 2),
	})
}

func (h *PlaybackHandler) listDownloadedSubtitlesRawV3(ctx context.Context, fileID int) ([]subtitles.DownloadedSubtitle, error) {
	if h == nil || h.SubtitleRepo == nil {
		return nil, nil
	}
	if cache, ok := ctx.Value(downloadedSubtitlesCacheKeyV3{}).(*downloadedSubtitlesCacheV3); ok && cache != nil {
		cache.mu.Lock()
		rows, found := cache.entries[fileID]
		cache.mu.Unlock()
		if found {
			return rows, nil
		}
		rows, err := h.SubtitleRepo.ListDownloadedSubtitles(ctx, fileID)
		if err != nil {
			// A failed read is not cached: a later lookup in the same start
			// that needs the inventory retries, as it did before the cache.
			return nil, err
		}
		cache.mu.Lock()
		cache.entries[fileID] = rows
		cache.mu.Unlock()
		return rows, nil
	}
	return h.SubtitleRepo.ListDownloadedSubtitles(ctx, fileID)
}

// listDownloadedSubtitlesV3 is downloadedSubtitleInventoryV3 that reports a
// failed lookup, wrapped as a subtitle-store outage.
func (h *PlaybackHandler) listDownloadedSubtitlesV3(ctx context.Context, file *models.MediaFile) ([]playback.SubtitleInventoryEntryV3, error) {
	if h == nil || h.SubtitleRepo == nil || file == nil {
		return nil, nil
	}
	downloaded, err := h.listDownloadedSubtitlesRawV3(ctx, file.ID)
	if err != nil {
		return nil, wrapSubtitleStoreErrorV3(err)
	}
	return downloadedSubtitleEntriesV3(file, downloaded), nil
}

// selectsDownloadedSubtitleV3 reports whether request selects a subtitle past
// file's own external and embedded tracks, the range downloaded subtitles
// occupy.
func selectsDownloadedSubtitleV3(file *models.MediaFile, request playback.StartRequestV3) bool {
	if file == nil {
		return false
	}
	index := -1
	if request.SubtitleTrackIndex != nil {
		index = *request.SubtitleTrackIndex
	} else if request.SubtitleTrackID != "" {
		if fileID, kind, ordinal, ok := playback.ParseTrackIDV3(request.SubtitleTrackID); ok && kind == subtitleTrackKindV3 && fileID == file.ID {
			index = ordinal
		}
	}
	return index >= len(file.ExternalSubtitles)+len(file.SubtitleTracks)
}

// downloadedSubtitleEntriesV3 converts downloaded rows into inventory entries
// at the ordinals that follow the file's external and embedded tracks.
func downloadedSubtitleEntriesV3(file *models.MediaFile, downloaded []subtitles.DownloadedSubtitle) []playback.SubtitleInventoryEntryV3 {
	if file == nil {
		return nil
	}
	base := len(file.ExternalSubtitles) + len(file.SubtitleTracks)
	result := make([]playback.SubtitleInventoryEntryV3, 0, len(downloaded))
	for index, value := range downloaded {
		result = append(result, playback.SubtitleInventoryEntryV3{
			CombinedIndex:        base + index,
			Codec:                string(value.Format),
			Source:               playback.SubtitleSourceDownloadedV3,
			Language:             value.Language,
			Label:                downloadedSubtitleLabelV3(value),
			HearingImpaired:      value.HearingImpaired,
			DownloadedSubtitleID: value.ID,
		})
	}
	return result
}

func downloadedSubtitleLabelV3(value subtitles.DownloadedSubtitle) string {
	if value.ReleaseName == "" && value.Provider == "" {
		return ""
	}
	return value.ReleaseName + " (" + value.Provider + ")"
}

// replanPlaybackApplicationV3 validates the request and serializes the
// decision per session. Keep both locks through replay or transport commit.
func (h *PlaybackHandler) replanPlaybackApplicationV3(r *http.Request, sessionID string, body []byte, mayAwaitDirect bool) (playback.DecisionResponseV3, error) {
	userID := apimw.GetUserID(r.Context())
	profileID := apimw.GetProfileID(r.Context())
	if userID == 0 || profileID == "" {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusUnauthorized, "unauthorized", "Authentication and profile are required")
	}
	var req playback.ReplanRequestV3
	if err := json.Unmarshal(body, &req); err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid replan request")
	}
	// Reject malformed identity/bounds before admission. When
	// client_features is omitted, temporarily allow the only validation rule
	// that depends on the durable start request; the authoritative merge and a
	// second full validation happen after the attempt is loaded below.
	preflightReq := req
	if preflightReq.ClientFeatures == nil {
		preflightReq.ClientFeatures = []string{playback.FeatureClientVideoTransforms}
	}
	if err := preflightReq.Validate(); err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid replan request")
	}
	// Wait for the API host to confirm the direct path before taking a replan
	// slot and the session locks. A seek reanchor keeps the session's transport
	// and does not wait.
	if mayAwaitDirect && req.MediaTransport == playback.MediaTransportDirectV3 && req.EffectiveOperation() != playback.ReplanOperationSeekReanchorV3 {
		h.awaitDirectPathV3(r.Context(), userID)
	}
	releaseSlot, err := h.acquireReplanSlotV3(r.Context())
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusServiceUnavailable, "replan_capacity_exhausted", "The server is replanning too many sessions; retry shortly")
	}
	defer releaseSlot()
	unlockReplan, err := h.lockReplanV3(r.Context(), sessionID)
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusServiceUnavailable, "replan_capacity_exhausted", "The server is replanning too many sessions; retry shortly")
	}
	defer unlockReplan()
	unlockStore, err := h.PlanStoreV3.AcquireSessionLock(r.Context(), sessionID)
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to serialize the replan request")
	}
	defer unlockStore()
	record, err := h.PlanStoreV3.GetAttempt(r.Context(), sessionID)
	if err != nil {
		// A store outage must read as retryable, not as the session being
		// gone: clients tear playback down on session_not_found.
		if !errors.Is(err, playback.ErrSessionNotFound) {
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to load the playback attempt")
		}
		return playback.DecisionResponseV3{}, replanSessionNotFoundV3()
	}
	if record.UserID != userID || record.ProfileID != profileID {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusForbidden, "forbidden", "Session belongs to another profile")
	}
	if err := requireAttemptAPISurfaceV3(record, nil); err != nil {
		return playback.DecisionResponseV3{}, err
	}
	// A stop can land on another replica during the path wait or while this
	// request queues. The local session can outlive that stop. Check the locked
	// record before reserving a lease or replaying a completed decision.
	if record.StoppedAt != nil {
		return playback.DecisionResponseV3{}, h.stoppedAttemptError(r.Context(), sessionID, record)
	}
	if record.PlaybackAttemptID != req.PlaybackAttemptID {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "stale_playback_plan", "The failed plan is no longer current")
	}
	// Replan feature advertisement is optional. Validate transformations against
	// the durable start-time features when the client omits the unchanged list;
	// otherwise a valid replan can be rejected before executeReplanV3 gets the
	// chance to perform the same merge.
	if req.ClientFeatures == nil {
		req.ClientFeatures = append([]string(nil), record.NormalizedRequest.ClientFeatures...)
	}
	// The attempt-sticky features are fixed at start. Neither an omitted/empty
	// feature list nor a later opt-in can add or drop one mid-attempt: media
	// authentication would leave two security contracts alive for one session
	// (a legacy URL from an earlier plan stays usable until its signed recipe
	// expires), and a dropped software-decode opt-in would silently convert a
	// direct route into a transcode and persist that downgrade into the durable
	// normalized request. Stop/start is the explicit boundary for both.
	//
	// This is the single place attempt stickiness is enforced: everything
	// downstream — the durable normalized request, the transport's media-auth
	// mode, the planner's evidence tiers — reads the pinned list.
	req.ClientFeatures = playback.PinAttemptStickyFeaturesV3(req.ClientFeatures, record.NormalizedRequest.ClientFeatures)
	playback.PinHLSVariableSubstitutionV3(&req.ClientPlaybackContext, record.NormalizedRequest)
	if err := req.Validate(); err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusBadRequest, "bad_request", "Invalid replan request")
	}
	if _, err := h.sessionMgr.GetSession(sessionID); err != nil {
		return playback.DecisionResponseV3{}, replanSessionNotFoundV3()
	}
	return h.reserveReplanV3(r, sessionID, body, record, req)
}

// reserveReplanV3 uses the original body for idempotency. A completed
// request can replay only while its decision still matches the live attempt.
func (h *PlaybackHandler) reserveReplanV3(r *http.Request, sessionID string, body []byte, record *playback.AttemptRecordV3, req playback.ReplanRequestV3) (playback.DecisionResponseV3, error) {
	digestBytes := sha256.Sum256(body)
	digest := hex.EncodeToString(digestBytes[:])
	lease, err := h.PlanStoreV3.BeginReplan(
		r.Context(),
		sessionID,
		req.ReplanRequestID,
		digest,
		record.CurrentReplanRequestID,
		time.Now().Add(replanLeaseDurationV3),
	)
	if errors.Is(err, playback.ErrIdempotencyKeyReusedV3) {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "idempotency_key_reused", "The replan request ID was reused with different input")
	}
	if errors.Is(err, playback.ErrStaleReplanLeaseV3) {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "stale_playback_plan", "A newer replacement plan is already active")
	}
	if err != nil {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to reserve the replan request")
	}
	if lease.State == playback.ReplanLeaseInFlightV3 {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "replan_in_progress", "An identical replan is still in progress")
	}
	if lease.State == playback.ReplanLeaseCompletedV3 {
		if record.CurrentReplanRequestID != req.ReplanRequestID || !completedReplanResponseMatchesAttemptV3(lease.Response, record) {
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "stale_playback_plan", "A newer replacement plan is already active")
		}
		if _, err := h.sessionMgr.GetSession(sessionID); err != nil {
			return playback.DecisionResponseV3{}, replanSessionNotFoundV3()
		}
		var replay playback.DecisionResponseV3
		if err := json.Unmarshal(lease.Response, &replay); err != nil {
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to decode the completed replan decision")
		}
		return h.gateReplayV3(r.Context(), record.UserID, replay)
	}
	return h.runOwnedReplanV3(r, sessionID, record, req, lease)
}

// runOwnedReplanV3 commits the replacement or releases its lease before
// the caller unlocks the session.
func (h *PlaybackHandler) runOwnedReplanV3(r *http.Request, sessionID string, record *playback.AttemptRecordV3, req playback.ReplanRequestV3, lease playback.ReplanLeaseV3) (playback.DecisionResponseV3, error) {
	leaseCompleted := false
	defer func() {
		if leaseCompleted {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), replanReleaseTimeoutV3)
		defer cancel()
		if err := h.PlanStoreV3.ReleaseReplan(releaseCtx, sessionID, req.ReplanRequestID, lease.LeaseToken); err != nil {
			slog.ErrorContext(r.Context(), "protocol v3 replan lease release failed", "component", "api", "session", sessionID, "replan_request_id", req.ReplanRequestID, "error", err)
		}
	}()
	if record.CurrentPlanID != req.FailedPlanID {
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "stale_playback_plan", "The failed plan is no longer current")
	}
	response, updated, transport, replanErr := h.executeReplanWithRetryV3(r, record, req)
	if transport != nil && transport.endPreparation != nil {
		defer transport.endPreparation()
	}
	if replanErr != nil {
		if transport != nil {
			transport.rollback()
		}
		if replanErr.dependencyUnavailable {
			// A dependency that is down decides no replan: nothing is stored, the
			// lease is released, and the same request runs again once it answers.
			return playback.DecisionResponseV3{}, dependencyUnavailableErrorV3(replanErr.message)
		}
		response := playback.NewTerminalResponseV3(replanErr.reason, replanErr.message, replanErr.retryable)
		encoded, _ := json.Marshal(response)
		terminalRecord := *record
		terminalRecord.CurrentReplanRequestID = req.ReplanRequestID
		// A terminal replan serves no plan; it still moves the revision the
		// stored attribution is current through.
		terminalRecord.PlanAttribution = playback.ReplanPlanAttribution(req.ReplanRequestID, nil)
		if err := h.PlanStoreV3.CompleteReplan(r.Context(), sessionID, req.ReplanRequestID, lease.LeaseToken, record.CurrentReplanRequestID, encoded, terminalRecord); err != nil {
			if errors.Is(err, playback.ErrAttemptStoppedV3) {
				return playback.DecisionResponseV3{}, replanSessionNotFoundV3()
			}
			if errors.Is(err, playback.ErrReplanSupersededV3) {
				return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "stale_playback_plan", "A newer replacement plan is already active")
			}
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to persist the terminal replan decision")
		}
		leaseCompleted = true
		return response, nil
	}
	updated.CurrentReplanRequestID = req.ReplanRequestID
	encoded, _ := json.Marshal(response)
	var rollbackSession func() error
	if transport != nil && transport.applySession != nil {
		var err error
		rollbackSession, err = transport.applySession()
		if err != nil {
			// With no session to restore, only the transport can fail.
			rollbackErr, _ := rollbackFailedReplanV3(transport, nil)
			if rollbackErr != nil {
				slog.ErrorContext(r.Context(), "protocol v3 unapplied replacement transport cancellation failed", "session", sessionID, "error", rollbackErr)
				return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to cancel the unapplied replacement transport")
			}
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to commit the live replacement session")
		}
	}
	completeCtx, cancelComplete := transport.completionContext(r.Context())
	defer cancelComplete()
	if err := h.PlanStoreV3.CompleteReplan(completeCtx, sessionID, req.ReplanRequestID, lease.LeaseToken, record.CurrentReplanRequestID, encoded, updated); err != nil { //nolint:nestif // each rollback failure is handled where it happens
		if errors.Is(err, playback.ErrAttemptStoppedV3) {
			// A stop landed on another replica while this replan ran: tear the
			// replacement transport and the local session down and report the
			// session gone; the deny marker refuses the plan anyway. The abort
			// below makes a failed session restore moot.
			transportRollbackErr, _ := rollbackFailedReplanV3(transport, rollbackSession)
			if transportRollbackErr != nil {
				slog.ErrorContext(r.Context(), "protocol v3 replacement transport cancellation failed", "session", sessionID, "error", transportRollbackErr)
			}
			_ = h.abortPlaybackSessionByID(context.WithoutCancel(r.Context()), sessionID)
			return playback.DecisionResponseV3{}, replanSessionNotFoundV3()
		}
		transportRollbackErr, sessionRollbackErr := rollbackFailedReplanV3(transport, rollbackSession)
		if transportRollbackErr != nil {
			slog.ErrorContext(r.Context(), "protocol v3 replacement transport cancellation failed", "session", sessionID, "error", transportRollbackErr)
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to cancel the replacement transport")
		}
		if sessionRollbackErr != nil {
			slog.ErrorContext(r.Context(), "protocol v3 replacement rollback failed", "session", sessionID, "error", sessionRollbackErr)
			_ = h.stopPlaybackSessionByID(context.WithoutCancel(r.Context()), sessionID, "")
		}
		if errors.Is(err, playback.ErrReplanSupersededV3) {
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusConflict, "stale_playback_plan", "A newer replacement plan is already active")
		}
		return playback.DecisionResponseV3{}, playbackOperationError(http.StatusInternalServerError, "internal_error", "Failed to commit the replacement plan")
	}
	leaseCompleted = true
	if transport != nil {
		if commitErr := transport.commit(); commitErr != nil {
			_ = h.abortPlaybackSessionByID(context.WithoutCancel(r.Context()), sessionID)
			return playback.DecisionResponseV3{}, playbackOperationError(http.StatusServiceUnavailable, commitErr.reason, commitErr.message)
		}
		h.recordSessionRecipeV3(r.Context(), updated.CurrentPlanID, transport)
		if transport.afterDurableCommit != nil {
			transport.afterDurableCommit()
		}
	}
	h.raceCopySafetyV3(updated.EffectiveMediaFileID, response.PlaybackPlan)
	return response, nil
}

// replanSessionNotFoundV3 is the v1 playback_session_not_found body; the v2
// adapter maps its status to the not-found problem.
func replanSessionNotFoundV3() *PlaybackOperationError {
	return playbackOperationError(http.StatusNotFound, playbackSessionNotFoundErrorCode, "Playback session not found")
}

// rollbackFailedReplanV3 cancels a remotely admitted replacement before it
// restores the predecessor session. If cancellation cannot be confirmed, the
// successor remains live and authoritative so a later stop can retry it.
func rollbackFailedReplanV3(transport *preparedTransportV3, rollbackSession func() error) (transportErr, sessionErr error) {
	if transport != nil {
		if transport.rollbackRequired != nil {
			if err := transport.rollbackRequired(); err != nil {
				return err, nil
			}
		} else {
			transport.rollback()
		}
	}
	if rollbackSession != nil {
		return nil, rollbackSession()
	}
	return nil, nil
}

// raceCopySafetyV3 resolves an unknown H.264 copy-safety verdict behind a plan
// that stream-copies video. It is called after the durable commit on both the
// start and replan paths, so the scan only ever chases a route a client was
// actually handed, and it returns immediately — no response waits on it.
func (h *PlaybackHandler) raceCopySafetyV3(fileID int, plan *playback.PlanV3) {
	if h == nil || h.CopySafetyRacer == nil || fileID <= 0 || plan == nil {
		return
	}
	h.CopySafetyRacer.RaceScanForPlan(fileID, plan)
}

// replanPlanningV3 is what every planning pass of one replan shares: the
// requested edition (loaded, and as the planner names it), the version playing
// and its request, for an output change to fall back to, and the lower
// version, settings and failed routes the planner works from.
type replanPlanningV3 struct {
	planningV3
	operation                    playback.ReplanOperationV3
	requestedFile                *models.MediaFile
	currentEffectiveFile         *models.MediaFile
	currentEffectiveStart        playback.StartRequestV3
	keptActiveEditionForSubtitle bool
	// renditionTracks answers which tracks of the file playing the source's
	// index reads, from the on-demand renditions its stream already serves,
	// so a track change plans the same renditions without reading the index
	// again and can keep the stream. Nil reads the index.
	renditionTracks *pinnedRenditionTracksV3
}

// pinnedRenditionTracksV3 is the set of on-demand rendition tracks the
// running HLS stream of file fileID serves, which may be none.
type pinnedRenditionTracksV3 struct {
	fileID   int
	indexed  *playback.CueIndexedSubtitles
	onDemand bool
}

// pinnedRenditionTracksForRecordV3 pins the on-demand renditions the attempt's
// current HLS stream serves, or returns nil when its plan isn't one.
func pinnedRenditionTracksForRecordV3(record *playback.AttemptRecordV3) *pinnedRenditionTracksV3 {
	if record == nil || !isHLSDeliveryV3(record.CurrentPlan.Delivery) || !record.FrozenRecipe.ValidFor(record.CurrentPlan) {
		return nil
	}
	frozen := record.FrozenRecipe
	tracks := make(map[uint64]bool, len(frozen.SubtitleRenditionTracks))
	for _, track := range frozen.SubtitleRenditionTracks {
		tracks[track.TrackNumber] = true
	}
	return &pinnedRenditionTracksV3{
		fileID:   record.EffectiveMediaFileID,
		indexed:  &playback.CueIndexedSubtitles{Tracks: tracks, Source: frozen.SubtitleRenditionSource},
		onDemand: len(tracks) > 0,
	}
}

// cueIndexedSubtitleTracks is the planner seam for a replan of start on file.
// While the replan stays on the file playing, it answers the renditions the
// stream serves without reading the index: a stream serving none then keeps
// serving none, so turning subtitles off or choosing a sidecar keeps it. A
// stream without on-demand renditions whose replan selects an embedded text
// track restarts anyway, for its single rendition, so that replan reads the
// index and may move to on-demand renditions. Nil reads the index.
func (pinned *pinnedRenditionTracksV3) cueIndexedSubtitleTracks(file *models.MediaFile, start playback.StartRequestV3) func() *playback.CueIndexedSubtitles {
	if pinned == nil || file == nil || file.ID != pinned.fileID ||
		!pinned.onDemand && selectsEmbeddedTextSubtitleV3(file, start) {
		return nil
	}
	return func() *playback.CueIndexedSubtitles { return pinned.indexed }
}

// selectsEmbeddedTextSubtitleV3 reports whether start selects an embedded
// track of file that an HLS rendition can carry.
func selectsEmbeddedTextSubtitleV3(file *models.MediaFile, start playback.StartRequestV3) bool {
	index := -1
	switch {
	case start.SubtitleTrackIndex != nil:
		index = *start.SubtitleTrackIndex
	case start.SubtitleTrackID != "":
		if fileID, kind, ordinal, ok := playback.ParseTrackIDV3(start.SubtitleTrackID); ok && kind == subtitleTrackKindV3 && fileID == file.ID {
			index = ordinal
		}
	}
	ordinal := index - len(file.ExternalSubtitles)
	return index >= 0 && ordinal >= 0 && ordinal < len(file.SubtitleTracks) &&
		playback.SubtitleRenditionCodecSupported(file.SubtitleTracks[ordinal].Codec)
}

// onDemandSubtitleSwitchV3 reports a failure_recovery classified
// subtitle_track_changed on a stream serving on-demand renditions.
func onDemandSubtitleSwitchV3(record *playback.AttemptRecordV3, req playback.ReplanRequestV3) bool {
	return record != nil && req.EffectiveOperation() == playback.ReplanOperationFailureRecoveryV3 &&
		req.Failure.Classification == failureSubtitleTrackChangedV3 && len(record.FrozenRecipe.SubtitleRenditionTracks) > 0
}

// replanPassV3 is a replan's plan and how it degraded the viewer's audio and
// subtitle selection.
type replanPassV3 struct {
	alternateCandidateV3
	audioDegraded, subtitleDegraded, subtitleNotShown bool
}

// replanKeyPassV3 is one planning pass of a replan under one connection key.
type replanKeyPassV3 struct {
	start               playback.StartRequestV3
	file                *models.MediaFile
	audioIndex          int
	result              playback.PlannerResultV3
	planning            replanPlanningV3
	plannerSettingsErr  error
	learnedLimit        *playback.BandwidthLimitV3
	unlimitedStart      playback.StartRequestV3
	unlimitedFile       *models.MediaFile
	unlimitedAudioIndex int
	audioDegraded       bool
	subtitleDegraded    bool
	subtitleNotShown    bool
	// read is the key the pass read its connection reading and limit under.
	read string
	err  *transportErrorV3
}

// planReplanV3 plans a replan of effectiveFile for start. An output change the
// planner refuses falls back to the version playing, and a refusal another
// version can avoid falls back to another version (planReplanAlternateV3).
// audioDegraded is the audio selection's state before planning.
func (h *PlaybackHandler) planReplanV3(r *http.Request, p replanPlanningV3, start playback.StartRequestV3, effectiveFile *models.MediaFile, audioIndex int, audioDegraded bool) (replanPassV3, *transportErrorV3) {
	// An output change that falls back to the playing edition plans under the
	// same estimate, and so the same limit.
	currentEffectiveStart := p.currentEffectiveStart
	currentEffectiveStart.BandwidthEstimateKbps = start.BandwidthEstimateKbps
	currentEffectiveStart.BandwidthEstimateSource = start.BandwidthEstimateSource
	additional, inventoryErr := h.listDownloadedSubtitlesV3(r.Context(), effectiveFile)
	if inventoryErr != nil && (p.operation == playback.ReplanOperationTrackChangeV3 || p.operation == playback.ReplanOperationQualityChangeV3) && selectsDownloadedSubtitleV3(effectiveFile, start) {
		// A failed lookup says nothing about whether the selected track
		// exists. Planning without it would turn the subtitle off, and
		// later replans start from that plan's tracks, so it would stay
		// off for the rest of the session. The playing plan carries on
		// and the viewer can repeat the change.
		return replanPassV3{}, subtitleArtifactErrorV3("Downloaded subtitles are temporarily unavailable.", inventoryErr)
	}
	input := h.plannerInputWithSubtitlesV3(r.Context(), p.planningV3, start, effectiveFile, audioIndex, additional)
	input.CueIndexedSubtitleTracks = p.renditionTracks.cueIndexedSubtitleTracks(effectiveFile, start)
	result, toneMapCapabilityErr := h.planPlaybackWithCapabilitiesV3(r.Context(), input)
	if p.operation == playback.ReplanOperationOutputChangeV3 && result.Terminal != nil && effectiveFile.ID != p.currentEffectiveFile.ID {
		// Retrying the mounted file can replace the audio refusal with a
		// video refusal. Keep the language for the subsequent version search.
		if result.Terminal.Reason == playback.TerminalAudioTranscodingDisabledV3 {
			p.audioLanguage = p.selectedAudioLanguage(effectiveFile, audioIndex)
		}
		// Returning to the requested edition is speculative during an output
		// refresh. Any terminal from that probe must fall back to the edition
		// already playing, not only HDR/alternate-selection terminals: its audio,
		// subtitle, or delivery constraints may still differ from the active file.
		mountedAudio, degraded, err := resolveV3AudioIndex(p.currentEffectiveFile, currentEffectiveStart.AudioTrackID, currentEffectiveStart.AudioTrackIndex)
		if err != nil {
			return replanPassV3{}, &transportErrorV3{reason: trackUnavailableReasonV3, message: err.Error()}
		}
		if p.audioLanguage == "" || fallbackAudioLanguageV3(p.currentEffectiveFile, mountedAudio) == p.audioLanguage {
			start = currentEffectiveStart
			start.FileID = p.currentEffectiveFile.ID
			effectiveFile = p.currentEffectiveFile
			audioIndex, audioDegraded = mountedAudio, degraded
			input = h.plannerInputV3(r.Context(), p.planningV3, start, effectiveFile, audioIndex)
			input.CueIndexedSubtitleTracks = p.renditionTracks.cueIndexedSubtitleTracks(effectiveFile, start)
			result, toneMapCapabilityErr = h.planPlaybackWithCapabilitiesV3(r.Context(), input)
		}
	}
	planned := replanPassV3{alternateCandidateV3: alternateCandidateV3{file: effectiveFile, request: start, audioIndex: audioIndex, result: result, toneMapErr: toneMapCapabilityErr}, audioDegraded: audioDegraded}
	if start.AllowsAlternateVersions() && result.AnotherVersionMayPlay() && replanAllowsAlternateFileV3(p.operation) {
		planned.alternateCandidateV3, planned.subtitleDegraded, planned.subtitleNotShown = h.planReplanAlternateV3(r, p, planned.alternateCandidateV3)
	}
	return planned, nil
}

// planReplanAlternateV3 looks for another version of the item after the planner
// refused planned for a reason another version can avoid
// (planAlternateVersionV3). When none plays, planned's file is planned once
// more as though the item had no lower version.
func (h *PlaybackHandler) planReplanAlternateV3(r *http.Request, p replanPlanningV3, planned alternateCandidateV3) (chosen alternateCandidateV3, subtitleDegraded, subtitleNotShown bool) {
	ctx := r.Context()
	accessFilter := requestAccessFilter(r)
	alternates, alternateErr := h.findAlternateFiles(ctx, p.requestedFile, accessFilter)
	switch {
	case p.operation == playback.ReplanOperationTrackChangeV3 && planned.result.Terminal.Reason == playback.TerminalAudioTranscodingDisabledV3:
		// A track change starts on the mounted version. The requested file,
		// excluded by sibling discovery, may carry the new track without conversion.
		if p.requestedFile.ID != planned.file.ID && p.requestedFile.MissingSince == nil && catalog.FileAllowedByAccess(p.requestedFile, accessFilter) {
			alternates = append([]*models.MediaFile{p.requestedFile}, alternates...)
		}
	case p.keptActiveEditionForSubtitle:
		// The requested edition was passed over only to keep the subtitle;
		// it can still play without it if nothing else can, whether or not
		// sibling discovery succeeded.
		alternates = append(alternates, p.requestedFile)
	case alternateErr != nil:
		alternates = nil
	}
	// The refused file is not an alternate of itself.
	alternates = slices.DeleteFunc(slices.Clone(alternates), func(alternate *models.MediaFile) bool {
		return alternate.ID == planned.file.ID
	})
	chosen, subtitleDegraded, subtitleNotShown = h.planAlternateVersionV3(ctx, alternateFallbackV3{
		planning: p.planningV3, accessFilter: accessFilter, alternates: alternates,
		mapTracks: func(candidate *models.MediaFile, candidateStart *playback.StartRequestV3) (int, bool, error) {
			// From where the viewer is: planned's position can be cut to its start.
			candidateStart.StartPosition = p.currentEffectiveStart.StartPosition
			alignEndV3(candidateStart, p.currentEffectiveFile, candidate)
			var candidateAudioIndex int
			var subtitleDropped bool
			var err error
			if p.desired != nil {
				subtitleDropped, err = h.applyDesiredTracksV3(ctx, p.desired, candidate, candidateStart)
				candidateAudioIndex = requestAudioIndexV3(candidate, *candidateStart)
			} else {
				candidateAudioIndex = remapAudioIndexV3(planned.file, candidate, planned.audioIndex)
				subtitleDropped, err = h.remapSubtitleSelectionV3(ctx, planned.file, candidate, candidateStart)
			}
			if err == nil {
				candidateStart.FileID = candidate.ID
			}
			return candidateAudioIndex, subtitleDropped, err
		},
		requestedEdition: p.requestedFile,
	}, planned)
	if chosen.result.Terminal != nil {
		if fallback := h.planWithoutLowerVersionV3(ctx, h.plannerInputV3(ctx, p.planningV3, planned.request, planned.file, planned.audioIndex)); fallback != nil {
			return *fallback, false, false
		}
	}
	return chosen, subtitleDegraded, subtitleNotShown
}

// reuseActiveTransportV3 keeps the active transport for a replan that changes
// only a sidecar subtitle: a sidecar selection changes the plan and subtitle
// artifact, but not the audio and video bytes the stream carries.
//
// For HLS those bytes are FFmpeg's output. Keep the active HLS generation and its
// transport window so a client remount cannot strand itself between the
// killed old window and a replacement window that starts elsewhere. The
// requested source position still belongs to this replan: translate it onto
// the reused window instead of rewinding to the previous plan's start.
//
// Direct play keeps its stream URL the same way. A proxy URL carries a
// freshly signed token in its path, so a re-signed URL for the same file
// would look like a new stream and make the client reopen it from byte 0.
func (h *PlaybackHandler) reuseActiveTransportV3(ctx context.Context, session *playback.Session, record *playback.AttemptRecordV3, plan *playback.PlanV3, adaptationReasons []string) preparedTransportV3 {
	plan.Stream = record.CurrentPlan.Stream
	reusedTimeline := record.CurrentPlan.Timeline
	reusedTimeline.SourceStartSeconds = plan.Timeline.SourceStartSeconds
	reusedTimeline.PlayerStartSeconds = max(0, reusedTimeline.SourceStartSeconds-reusedTimeline.StreamOriginSeconds)
	plan.Timeline = reusedTimeline
	plan.ExpiresAt = record.CurrentPlan.ExpiresAt
	transport := reusedTransportV3(session, record.CurrentPlan.Stream.URL)
	transport.sessionRecipe = h.reusedSessionRecipeV3(ctx, session.ID, record.CurrentPlanID)
	if transport.sessionRecipe != nil {
		// The bytes are unchanged, but a subtitle change can change why
		// the route adapts.
		transport.sessionRecipe.AdaptationReasons = adaptationReasons
		transport.sessionRecipe.Subtitle = playback.SessionSubtitleFromPlanV3(plan)
	}
	slog.InfoContext(ctx, "protocol v3 replan reused active A/V transport",
		logComponentKey, playbackLogValueV3,
		"delivery", plan.Delivery,
		"playback_session_id", session.ID,
		"previous_plan_id", record.CurrentPlanID,
		"plan_id", plan.PlanID,
	)
	return transport
}

// appendReplanDegradationWarningsV3 discloses a replan's track degradations
// on plan: an audio track it could not keep, or a subtitle it could not keep
// or will not show.
func appendReplanDegradationWarningsV3(plan *playback.PlanV3, audioDegraded, subtitleDegraded, subtitleNotShown bool) {
	if audioDegraded {
		plan.DegradationWarnings = append(plan.DegradationWarnings, playback.AudioTrackUnavailableWarningV3())
	}
	if subtitleDegraded {
		warning := playback.SubtitleTrackUnavailableWarningV3()
		if subtitleNotShown {
			warning = playback.SubtitleNotShownWarningV3()
		}
		plan.DegradationWarnings = appendWarningOnceV3(plan.DegradationWarnings, warning)
	}
}

// planMayHaveRunOnDirectPathV3 reports whether the attempt served its current
// plan over the direct path, or cannot tell because its plan attribution is
// missing or not current.
func planMayHaveRunOnDirectPathV3(record *playback.AttemptRecordV3) bool {
	entries, current := playback.ReportedPlanAttribution(record.PlanAttribution, record.CurrentReplanRequestID, record.CurrentPlanID)
	return !current || slices.ContainsFunc(entries, func(entry playback.PlanAttributionEntryV3) bool {
		return entry.MediaTransport == playback.MediaTransportDirectV3
	})
}

// executeReplanWithRetryV3 prepares an atomic replacement for a failed playback
// route. When the commit of the pinned plan finds the proxy gone (see
// planUnderKeysV3), it plans the replacement once more under no connection key.
func (h *PlaybackHandler) executeReplanWithRetryV3(r *http.Request, record *playback.AttemptRecordV3, req playback.ReplanRequestV3) (playback.DecisionResponseV3, playback.AttemptRecordV3, *preparedTransportV3, *transportErrorV3) {
	ctx, retry := withKeyRetryV3(withSourceReachV3(r.Context()))
	response, updated, transport, replanErr := h.executeReplanV3(r.WithContext(ctx), record, req)
	if !retry.lost(replanErr) {
		return response, updated, transport, replanErr
	}
	retry.unkeyed = true
	return h.executeReplanV3(r.WithContext(ctx), record, req)
}

// executeReplanV3 prepares an atomic replacement for a failed playback route.
func (h *PlaybackHandler) executeReplanV3(r *http.Request, record *playback.AttemptRecordV3, req playback.ReplanRequestV3) (playback.DecisionResponseV3, playback.AttemptRecordV3, *preparedTransportV3, *transportErrorV3) {
	r = r.WithContext(withPlaybackRoutingPolicySnapshotV3(r.Context(), h.playbackRoutingPolicyV3()))
	r = r.WithContext(withServerBitrateCapV3(r.Context(), record.ServerBitrateCapKbps))
	r = r.WithContext(withCueIndexReadsV3(r.Context()))
	audioDegraded := false
	subtitleDegraded := false
	// subtitleNotShown marks a subtitle the effective file has but cannot
	// show, as opposed to one the file lacks.
	subtitleNotShown := false
	reservationHeld := false
	reservationHandedOff := false
	cancelReservation := func() {
		if reservationHeld {
			if canceller, ok := h.sessionMgr.(replacementReservationCancellerV3); ok {
				canceller.CancelReplacementReservation(record.SessionID)
			}
			reservationHeld = false
		}
	}
	defer func() {
		if !reservationHandedOff {
			cancelReservation()
		}
	}()
	start := record.NormalizedRequest
	// The replan names its own transport: an omitted field means regular, not
	// the transport the attempt started with.
	start.MediaTransport = req.MediaTransport
	operation := req.EffectiveOperation()
	if onDemandSubtitleSwitchV3(record, req) {
		// A client that switched among on-demand renditions in its player may
		// report it as a subtitle_track_changed recovery. That is a track
		// change: it stays on the file playing, selects the track it names,
		// and turns subtitles off when it names none.
		operation = playback.ReplanOperationTrackChangeV3
	}
	seekReanchor := operation == playback.ReplanOperationSeekReanchorV3
	// The device's direct state is read here, once, before any route is
	// resolved, on a seek reanchor as on every other replan. Any path wait
	// ran in replanPlaybackApplicationV3, outside the locks.
	r = r.WithContext(h.withDirectRequestV3(r.Context(), record.UserID, req.MediaTransport, false))
	if seekReanchor && record.CurrentPlan.MediaTransport == playback.MediaTransportDirectV3 {
		// A seek replays the stream the session already plays, and a session on
		// the direct path is attributed to the API host's connection: the seek
		// is planned without proxy shapes, so it stays on the API host when a
		// legal API route exists and ends in the usual final refusal when none
		// does. A regular session seeks as it always did.
		r = r.WithContext(withoutProxyV3(r.Context()))
	}
	if refusal := h.noLegalRouteV3(r.Context()); refusal != nil {
		return playback.DecisionResponseV3{}, *record, nil, refusal
	}
	seekFailureRecovery := operation == playback.ReplanOperationSeekFailureRecoveryV3
	seekScopedRecovery := seekReanchor || seekFailureRecovery
	// A seek reanchor must keep its route; every other replan first finds out
	// whether the session's nodes still answer, so neither the plan nor the
	// route is built on a node that went away.
	var unreachableNodes map[string]struct{}
	if !seekReanchor {
		if current, err := h.sessionMgr.GetSession(record.SessionID); err == nil {
			unreachableNodes = h.unreachableSessionNodesV3(r.Context(), current)
			r = r.WithContext(withUnreachableRouteNodesV3(r.Context(), unreachableNodes))
		}
	}
	trackChange := operation == playback.ReplanOperationTrackChangeV3
	// A subtitle switch the client already made on the playing stream, and
	// reports as a failure recovery, is expressed in the mounted file's
	// inventory like a track_change, and its answer must be the same media:
	// it stays on the effective file as a track_change does.
	pinnedTrackChange := trackChange ||
		(operation == playback.ReplanOperationFailureRecoveryV3 && req.Failure.Classification == failureSubtitleTrackChangedV3)
	qualityChange := operation == playback.ReplanOperationQualityChangeV3
	outputChange := operation == playback.ReplanOperationOutputChangeV3
	// User-intent operations replace the legacy audio PATCH and client-recipe
	// transcode start. Nothing failed, so their previous route stays eligible:
	// neither attempted-key history nor the failed-plan exclusion applies.
	userIntentOperation := trackChange || qualityChange || outputChange
	// A proxy-origin source refusal means the media route may be sound while
	// the selected egress is not. Retry the same plan through the API origin
	// before excluding its plan key and considering another source or route.
	proxyOriginRecovery := !userIntentOperation &&
		req.Failure.Classification == "sourceRefused" &&
		strings.HasPrefix(record.CurrentPlan.Stream.URL, "http")
	intentChange := false
	if seekScopedRecovery {
		if err := validateSeekRecoveryRequestV3(record, req); err != nil {
			reason := "seek_reanchor_intent_mismatch"
			if seekFailureRecovery {
				reason = "seek_failure_recovery_intent_mismatch"
			}
			return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{
				reason:  reason,
				message: err.Error(),
			}
		}
		// Reconstruct the complete route intent from the durable current attempt.
		// A seek request is not an authority boundary for replacing capability or
		// device evidence: accepting those fields here could make the same file
		// select a materially different route based on request-only claims.
		start.FileID = record.EffectiveMediaFileID
		start.StartPosition = &req.PositionSeconds
		applySelectedTracksToStartV3(&start, record.CurrentPlan.SelectedTracks)
	} else {
		// Failure replans may omit unchanged tracks. The durable current plan
		// holds the authoritative effective-file selections; the normalized
		// request can still carry requested-edition identities after an
		// alternate-version fallback, and validating those against the
		// effective file would reject an otherwise valid replan. Seed from
		// the plan first, then overlay the request's explicit changes.
		applySelectedTracksToStartV3(&start, record.CurrentPlan.SelectedTracks)
		switch {
		case trackChange:
			intentChange = audioSelectionDiffersFromStartV3(req.SelectedTracks, start) ||
				subtitleSelectionDiffersFromStartV3(req.SelectedTracks, start)
		case qualityChange:
			intentChange = qualityIntentChangedV3(req, start, record.EffectiveMediaFileID, record.RequestedMediaFileID)
		case outputChange:
			intentChange = true
		default:
			switch req.Failure.Classification {
			case "quality_changed":
				intentChange = qualityIntentChangedV3(req, start, record.EffectiveMediaFileID, record.RequestedMediaFileID)
			case "audio_track_changed":
				intentChange = audioSelectionDiffersFromStartV3(req.SelectedTracks, start)
			case "subtitle_track_changed":
				intentChange = subtitleSelectionDiffersFromStartV3(req.SelectedTracks, start)
			case "output_route_changed":
				intentChange = req.ClientPlaybackContext.Output.OutputContextID != start.ClientPlaybackContext.Output.OutputContextID
			}
		}
		// Failure replans use the current effective file. Quality/output intent may
		// restart source selection from the requested edition, but a track change
		// is expressed in the mounted alternate's inventory and must stay pinned to
		// that file or its combined ordinals can select unrelated tracks.
		start.FileID = record.EffectiveMediaFileID
		if intentChange && !pinnedTrackChange {
			start.FileID = record.RequestedMediaFileID
		}
		if strings.TrimSpace(req.QualityPreference) != "" {
			// Replans may omit unchanged intent. Normalizing an absent quality
			// would silently reset a fixed rung to "auto".
			start.QualityPreference = req.QualityPreference
		}
		start.StartPosition = &req.PositionSeconds
		start.Metered = req.Metered
		start.BandwidthEstimateKbps = copyOptionalIntV3(req.BandwidthEstimateKbps)
		start.BandwidthEstimateSource = req.BandwidthEstimateSource
		start.ObservedThroughputKbps = copyOptionalIntV3(req.ObservedThroughputKbps)
		start.LearnedLimit = req.LearnedLimit
		start.BandwidthCapKbps = copyOptionalIntV3(req.BandwidthCapKbps)
		start.Capabilities = req.Capabilities
		start.ClientPlaybackContext = req.ClientPlaybackContext
		if req.ClientFeatures != nil {
			// Feature advertisement is single-location (top-level); a replan
			// that sends it refreshes the durable request's copy alongside the
			// capability payloads. Omission keeps the start-time features.
			start.ClientFeatures = req.ClientFeatures
		}
		if trackChange {
			// A track_change is the only operation where an omitted subtitle
			// means "subtitles off". Failure, seek, and quality replans may omit
			// unchanged identities and must not erase the durable selection.
			applySelectedTracksToStartV3(&start, req.SelectedTracks)
		} else {
			applySelectedTrackOverridesToStartV3(&start, req.SelectedTracks)
		}
	}
	start.ClientFeatures = withoutFailedSubtitleRoutesV3(start.ClientFeatures, record.NormalizedRequest.ClientFeatures, req.Failure.Classification)
	requestedFallbackID := record.EffectiveMediaFileID
	effectiveFallbackID := record.RequestedMediaFileID
	if seekScopedRecovery {
		// Edition fallback is useful for ordinary failure replans, but never for
		// a seek operation: the caller asked to move within the currently mounted
		// source, not to select another version when that source disappears.
		requestedFallbackID = 0
		effectiveFallbackID = 0
	}
	requestedFile, err := h.loadFileByPreferredID(r.Context(), record.RequestedMediaFileID, requestedFallbackID)
	requestedEditionResolved := err == nil && requestedFile != nil && requestedFile.ID == record.RequestedMediaFileID
	if err != nil || requestedFile == nil {
		if !seekScopedRecovery {
			return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{reason: "source_unavailable", message: "The requested media source is unavailable."}
		}
		// The requested edition is identity-only once another effective edition
		// is mounted. Seeking must depend on that effective file remaining
		// available, not on an inactive original edition still resolving.
		requestedFile = &models.MediaFile{ID: record.RequestedMediaFileID}
	}
	plannerRequestedFile := requestedFile
	if requestedFile.ID != record.RequestedMediaFileID {
		// The live loader may fall back to the current effective file when the
		// original edition is gone. Keep that file for metadata/remapping while
		// preserving the durable requested-edition identity in every new plan.
		plannerRequestedFile = &models.MediaFile{ID: record.RequestedMediaFileID}
	}
	// The original request may name a different part, whose clock does not
	// match the reported position.
	if parttimeline.IsVideoPart(requestedFile) && (record.NormalizedRequest.MultipartStart == nil ||
		record.NormalizedRequest.MultipartStart.PartIndex != requestedFile.PresentationPartIndex ||
		multipartSeekPastEnd(requestedFile, start.StartPosition)) {
		effectiveFallbackID = 0
	}
	currentEffectiveFile, err := h.loadFileByPreferredID(r.Context(), record.EffectiveMediaFileID, effectiveFallbackID)
	if err != nil || currentEffectiveFile == nil {
		return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{reason: "source_unavailable", message: "The effective media source is unavailable."}
	}
	// An implicit resume can move playback to another part. Keep the
	// original ID for plan identity, but choose versions and remap tracks
	// only within the part whose clock the client is reporting.
	if parttimeline.IsVideoPart(currentEffectiveFile) && (requestedFile.PresentationPartIndex != currentEffectiveFile.PresentationPartIndex ||
		multipartSeekPastEnd(requestedFile, start.StartPosition)) {
		requestedFile = currentEffectiveFile
		requestedEditionResolved = false
	}
	effectiveFile := currentEffectiveFile
	if !seekReanchor {
		// A seek reanchor reuses the frozen recipe, which already names the
		// stored subtitle; every other replan plans the request's ordinal.
		// Kept before the snapshot below, so an output change that falls
		// back to the playing file plans the kept ordinal too.
		if h.keepPlayingDownloadedSubtitleV3(r.Context(), record, currentEffectiveFile, &start) {
			subtitleDegraded = true
		}
	}
	currentEffectiveStart := start
	keptActiveEditionForSubtitle := false
	// What the viewer asked for, which a fallback version may not carry. Any
	// move to another file resolves it afresh rather than remapping whatever
	// the current plan could deliver.
	desired := h.replanDesiredTracksV3(r.Context(), record, currentEffectiveFile)
	// Replans the viewer asked for can carry a choice: a track change, and a
	// quality or output change echoing a track the client switched to locally
	// without telling the server. A failure recovery may send a track the
	// client fell back to, so only its track-change classifications count.
	choosesTracks := userIntentOperation || req.Failure.Classification == "audio_track_changed" || req.Failure.Classification == "subtitle_track_changed"
	if choosesTracks && !seekScopedRecovery {
		var intentErr error
		desired, intentErr = h.updateDesiredTracksV3(r.Context(), desired, record.CurrentPlan.SelectedTracks, req.SelectedTracks, trackChange, currentEffectiveFile)
		if intentErr != nil {
			// The pick cannot be recorded while downloaded subtitles are
			// unreadable; the playing plan keeps its tracks and the change
			// can be repeated.
			return playback.DecisionResponseV3{}, *record, nil, subtitleArtifactErrorV3("Downloaded subtitles are temporarily unavailable.", intentErr)
		}
	}
	if currentEffectiveFile.ID != record.EffectiveMediaFileID {
		// The playing copy's row is gone and another file took over. The plan's
		// track identities name the missing file, so resolve them again.
		tracks := desired
		if tracks == nil {
			tracks = &playback.DesiredTracksV3{}
		}
		dropped, err := h.applyDesiredTracksV3(r.Context(), tracks, currentEffectiveFile, &start)
		if err != nil {
			return playback.DecisionResponseV3{}, *record, nil, subtitleArtifactErrorV3("Downloaded subtitles are temporarily unavailable.", err)
		}
		subtitleDegraded = subtitleDegraded || dropped
		if gone := record.CurrentPlan.Source.DurationSeconds; gone != nil {
			alignEndV3(&start, &models.MediaFile{Duration: int(*gone)}, currentEffectiveFile)
		}
		currentEffectiveStart = start
	}
	if intentChange && !trackChange {
		// Prefer returning to the requested edition, but a quality/output/track
		// change must not abandon a healthy active alternate merely because the
		// inactive original has gone missing since playback started. A reported
		// subtitle switch stays on the version playing.
		if !pinnedTrackChange && requestedEditionResolved && preflightPlaybackFile(r.Context(), requestedFile, h.MissingMarker, h.EventsHub) == nil {
			effectiveFile = requestedFile
		}
		// Track identities only need remapping when the effective edition
		// actually changes. Remapping within the same file would degrade an
		// exact selection to a best-match lookup — e.g. moving a listener
		// from an eng/ac3 commentary track to the identically-shaped main
		// track on a quality change.
		if currentEffectiveFile.ID != effectiveFile.ID {
			candidateStart := start
			alignEndV3(&candidateStart, currentEffectiveFile, effectiveFile)
			var remapErr error
			subtitleDropped := false
			if desired != nil {
				subtitleDropped, remapErr = h.applyDesiredTracksV3(r.Context(), desired, effectiveFile, &candidateStart)
			} else {
				remapErr = remapAudioSelectionV3(currentEffectiveFile, effectiveFile, &candidateStart)
				if remapErr == nil && (candidateStart.SubtitleTrackIndex != nil || candidateStart.SubtitleTrackID != "") {
					subtitleDropped, remapErr = h.remapSubtitleSelectionV3(r.Context(), currentEffectiveFile, effectiveFile, &candidateStart)
				}
			}
			// An output refresh may make the requested edition viable again,
			// but it must not retire a healthy active alternate merely because
			// the viewer selected a track unique to that alternate. Other intent
			// changes must not drop the viewer's subtitle to get back there either.
			// Staying keeps the selection, so a fallback can still prefer a
			// version that has it.
			// Staying only helps when the version playing shows the subtitle;
			// when it already lost it, leaving costs nothing.
			keepForSubtitle := subtitleDropped && record.CurrentPlan.SelectedTracks.Subtitle != nil
			keepActiveEdition := (outputChange && remapErr != nil) || keepForSubtitle
			if keepActiveEdition {
				effectiveFile = currentEffectiveFile
				keptActiveEditionForSubtitle = keepForSubtitle
			} else if errors.Is(remapErr, errSubtitleStoreUnavailableV3) {
				// The playing plan keeps its subtitle; the change can be
				// repeated once the downloaded subtitles can be read.
				return playback.DecisionResponseV3{}, *record, nil, subtitleArtifactErrorV3("Downloaded subtitles are temporarily unavailable.", remapErr)
			} else if remapErr != nil {
				return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{reason: trackUnavailableReasonV3, message: remapErr.Error()}
			} else {
				start = candidateStart
				subtitleDegraded = subtitleDegraded || subtitleDropped
			}
		}
	}
	start.FileID = effectiveFile.ID
	if err := preflightPlaybackFile(r.Context(), effectiveFile, h.MissingMarker, h.EventsHub); err != nil {
		return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{
			reason:  "source_unavailable",
			message: "The effective media source is unavailable.",
			// As for a channel's start (startPreflightOperationError).
			retryable: record.NormalizedRequest.Origin == playback.PlayOriginTVV3 && isPlaybackFileUnconfirmed(err),
			cause:     err,
		}
	}
	seekDuration := float64(effectiveFile.Duration)
	if seekReanchor && record.FrozenRecipe.ValidFor(record.CurrentPlan) {
		seekDuration = record.FrozenRecipe.SourceDurationSeconds
	}
	if seekScopedRecovery && seekDuration > 0 && req.PositionSeconds > seekDuration {
		return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{
			reason:  "invalid_seek_position",
			message: "The requested seek position is beyond the end of the selected media source.",
		}
	}
	if _, err := start.NormalizeAndValidate(); err != nil {
		return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{reason: "invalid_replan", message: err.Error()}
	}
	audioIndex := 0
	if !seekReanchor {
		audioIndex, audioDegraded, err = resolveV3AudioIndex(effectiveFile, start.AudioTrackID, start.AudioTrackIndex)
		if err != nil {
			return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{reason: trackUnavailableReasonV3, message: err.Error()}
		}
	}
	// A recovery whose node stopped answering failed on the node, not on its
	// recipe: keep the failed plan eligible so the replacement can run the same
	// recipe on another node instead of stepping down or running out of plans.
	// So does a replan that moves the media between the direct path and the
	// regular one: the path failed, not the recipe (Media Transport in
	// docs/direct-connections-api.md). A move onto the direct path counts only
	// when the API host served the failed plan over the regular path and its
	// direct path to the device is live, so the replacement runs over that
	// direct path or on a proxy, never on the path that failed. It counts once
	// for a plan in an attempt: when the attempt already served the plan over
	// the direct path, or its attribution cannot tell, the plan is excluded, so
	// a recipe that fails on its own is not passed between the two paths at
	// every recovery.
	currentDirect := record.CurrentPlan.MediaTransport == playback.MediaTransportDirectV3
	leavesDirectPath := currentDirect && req.MediaTransport != playback.MediaTransportDirectV3
	entersDirectPath := !currentDirect && strings.HasPrefix(record.CurrentPlan.Stream.URL, "/") &&
		directRequestFromContext(r.Context()).apiDirect() && !planMayHaveRunOnDirectPathV3(record)
	nodeRecovery := !userIntentOperation && (len(unreachableNodes) > 0 || leavesDirectPath || entersDirectPath)
	currentKey := playback.PlanAttemptKeyV3(record.CurrentPlan, record.NormalizedRequest.ClientPlaybackContext.Output.OutputContextID, req.LocalMutations)
	attemptedKeys := []string(nil)
	if !intentChange && !seekReanchor && !userIntentOperation {
		failedKey := strings.TrimSpace(req.PlanAttemptKey)
		for _, key := range req.AttemptedPlanKeys {
			if trimmed := strings.TrimSpace(key); nodeRecovery && (trimmed == failedKey || trimmed == currentKey) {
				continue
			}
			attemptedKeys = append(attemptedKeys, key)
		}
		if !proxyOriginRecovery && !nodeRecovery && !containsStringExactV3(attemptedKeys, req.PlanAttemptKey) {
			attemptedKeys = append(attemptedKeys, req.PlanAttemptKey)
		}
	}
	if !seekReanchor && !userIntentOperation && (!intentChange || seekFailureRecovery) {
		// Always exclude the durable server recipe so stale or malformed client
		// history cannot immediately re-select the route that just failed and
		// ping-pong the session. A client-reported local mutation (for example a
		// PCM recovery route) is folded into the failed plan's key here — the
		// server owns the hash; clients only echo opaque keys.
		if !proxyOriginRecovery && !nodeRecovery && !containsStringExactV3(attemptedKeys, currentKey) {
			attemptedKeys = append(attemptedKeys, currentKey)
		}
		if len(req.LocalMutations) > 0 && !proxyOriginRecovery && !nodeRecovery {
			// The unmutated recipe already failed before the client mutated it
			// locally; exclude it as well.
			unmutatedKey := playback.PlanAttemptKeyV3(record.CurrentPlan, record.NormalizedRequest.ClientPlaybackContext.Output.OutputContextID, nil)
			if !containsStringExactV3(attemptedKeys, unmutatedKey) {
				attemptedKeys = append(attemptedKeys, unmutatedKey)
			}
		}
	}
	// A quality change, and an output change that went back to the requested
	// edition, choose a version again. Under a buffering budget that must not
	// be the source that stalled. A track change stays on the mounted version.
	choosesVersion := qualityChange || (intentChange && !pinnedTrackChange)
	edition := effectiveFile
	if effectiveFile.EditionKey != requestedFile.EditionKey {
		edition = requestedFile
	}
	// The playing transcode is still mounted here: whether the client was
	// waiting on it tells an encoder-paced stall from a slow link.
	outputBound := func() bool { return h.transcodeOutputBoundV3(r.Context(), record.SessionID, unreachableNodes) }
	// Every pass starts from the request, file and audio track as they stand
	// here (see planUnderKeysV3).
	baseStart, baseFile, baseAudioIndex := start, effectiveFile, audioIndex
	baseAudioDegraded, baseSubtitleDegraded, baseSubtitleNotShown := audioDegraded, subtitleDegraded, subtitleNotShown
	planPass := func(keys keyPassV3) replanKeyPassV3 {
		pass := replanKeyPassV3{
			start: baseStart, file: baseFile, audioIndex: baseAudioIndex,
			audioDegraded: baseAudioDegraded, subtitleDegraded: baseSubtitleDegraded, subtitleNotShown: baseSubtitleNotShown,
			read: keys.read,
		}
		var toneMapCapabilityErr error
		passPlanning := planningV3{plannerRequestedFile: plannerRequestedFile, attemptedKeys: attemptedKeys, desired: desired}
		if !seekScopedRecovery {
			if err := h.applyConnectionReading(r, &pass.start, keys.read); err != nil {
				pass.err = &transportErrorV3{reason: "internal_error", message: "Connection observations are temporarily unavailable.", retryable: true, cause: err}
				return pass
			}
		}
		// The replan without the learned limit, planned again only when the plan
		// would carry the limit's label, to check that the limit lowered it. A
		// stall's estimate goes with the limit; the connection's reading then
		// stands in for it.
		pass.unlimitedStart, pass.unlimitedFile, pass.unlimitedAudioIndex = withoutObservedEstimateV3(pass.start), pass.file, pass.audioIndex
		if !seekReanchor {
			var limitErr error
			pass.learnedLimit, limitErr = h.applyLearnedLimit(r, &pass.start, keys.writes && !seekScopedRecovery, keys.read, keys.record, outputBound, keys.clearAlso)
			if limitErr != nil {
				pass.err = &transportErrorV3{reason: "internal_error", message: "Connection observations are temporarily unavailable.", retryable: true, cause: limitErr}
				return pass
			}
			passPlanning.settings, pass.plannerSettingsErr = h.plannerSettingsV3Result(r.Context())
			if choosesVersion {
				pass.file, pass.start, pass.audioIndex = h.lowerBufferedVersion(r, pass.start, pass.file, edition, pass.audioIndex, &passPlanning)
			}
			// After a multipart resume requestedFile names the playing part.
			// It can still offer lower qualities even if we cannot return to the original.
			if requestedEditionResolved || parttimeline.IsVideoPart(requestedFile) {
				passPlanning.lowerVersion = h.lowerVersionV3(r.Context(), pass.start, requestedFile, passPlanning.settings, requestAccessFilter(r))
			}
		}
		pass.planning = replanPlanningV3{
			planningV3: passPlanning,
			operation:  operation, requestedFile: requestedFile,
			currentEffectiveFile: currentEffectiveFile, currentEffectiveStart: currentEffectiveStart,
			keptActiveEditionForSubtitle: keptActiveEditionForSubtitle,
			renditionTracks:              pinnedRenditionTracksForRecordV3(record),
		}
		if seekReanchor {
			if pass.err = h.reanchorFrozenSeekV3(r.Context(), record, req.PositionSeconds, &pass); pass.err != nil {
				return pass
			}
		} else {
			planned, planErr := h.planReplanV3(r, pass.planning, pass.start, pass.file, pass.audioIndex, pass.audioDegraded)
			if planErr != nil {
				pass.err = planErr
				return pass
			}
			pass.start, pass.file, pass.audioIndex, pass.result, toneMapCapabilityErr = planned.request, planned.file, planned.audioIndex, planned.result, planned.toneMapErr
			pass.audioDegraded, pass.subtitleNotShown = planned.audioDegraded, planned.subtitleNotShown
			pass.subtitleDegraded = pass.subtitleDegraded || planned.subtitleDegraded
		}
		pass.result = retryIncompleteToneMapPlanningV3(pass.result, toneMapCapabilityErr)
		pass.result = retryIncompletePlaybackSettingsV3(pass.result, pass.plannerSettingsErr)
		if !seekReanchor {
			// A freshly planned replan can land on the same refused progressive
			// remux a start would have; escalate it identically. A seek reanchor
			// replays the frozen recipe verbatim and must not change route identity,
			// so it is excluded — its route was escalated when the attempt started.
			// Media authentication and the hls playlist form are attempt-sticky
			// (pinned in HandleReplanPlaybackV3), so this mode always equals the one
			// the attempt started under.
			escalated, escalateErr := h.escalateRefusedProgressiveRemuxV3(r.Context(), withNativeDeliveryFeaturesV3(headerAuthenticatedMediaV3(pass.start.ClientFeatures), pass.start),
				func() playback.PlannerInputV3 {
					escalation := pass.planning.planningV3
					escalation.settings = h.plannerSettingsV3(r.Context())
					return h.plannerInputV3(r.Context(), escalation, pass.start, pass.file, pass.audioIndex)
				}, pass.result)
			if escalateErr != nil {
				pass.err = escalateErr
				return pass
			}
			pass.result = escalated
		}
		return pass
	}
	if proxyOriginRecovery {
		// The retry is served by the API origin, so every pass plans for that
		// host and reads its connection key, not the refusing proxy's.
		policy := h.playbackRoutingPolicyForContextV3(r.Context())
		policy.DirectPlayEgress = config.PlaybackEgressAPIOnly
		policy.RemuxEgress = config.PlaybackEgressAPIOnly
		policy.VideoTranscodeEgress = config.PlaybackEgressAPIOnly
		r = r.WithContext(withPlaybackRoutingPolicySnapshotV3(r.Context(), policy))
	}
	var pass replanKeyPassV3
	if seekReanchor {
		// A seek reanchor keeps its route and reads no connection.
		pass = planPass(keyPassV3{})
	} else {
		pass, r = planUnderKeysV3(h, r, h.sessionConnectionKeyV3(r.Context(), record.SessionID), planPass,
			func(p replanKeyPassV3) playback.PlannerResultV3 { return p.result },
			func(p replanKeyPassV3) mediaAuthModeV3 {
				return withNativeDeliveryFeaturesV3(headerAuthenticatedMediaV3(p.start.ClientFeatures), p.start)
			},
			func(p replanKeyPassV3) bool { return p.err != nil })
	}
	if pass.err != nil {
		return playback.DecisionResponseV3{}, *record, nil, pass.err
	}
	start, effectiveFile, result := pass.start, pass.file, pass.result
	audioIndex = pass.audioIndex
	audioDegraded, subtitleDegraded, subtitleNotShown = pass.audioDegraded, pass.subtitleDegraded, pass.subtitleNotShown
	learnedLimit, planning := pass.learnedLimit, pass.planning
	unlimitedStart, unlimitedFile, unlimitedAudioIndex := pass.unlimitedStart, pass.unlimitedFile, pass.unlimitedAudioIndex
	// Media authentication and the hls playlist form are attempt-sticky (pinned
	// in HandleReplanPlaybackV3), so they always equal the ones the attempt
	// started under: a reused transport cannot change the session's media
	// security contract or the playlist form it serves. The progressive range
	// refusal follows this replan's own request: it only changes the
	// progressive URL this replan publishes.
	mode := withNativeDeliveryFeaturesV3(headerAuthenticatedMediaV3(start.ClientFeatures), start)
	// Marked on the plan that will run, after every fallback that can replace it.
	markLearnedLimit(&result, learnedLimit, requestedFile, start, serverBitrateCapV3(r.Context()))
	// A replan that starts from the version playing and stays on it (a track
	// change, a recovery, Auto again) keeps the version an earlier plan chose:
	// when the limit lowered that plan, it still lowers this one. Any other
	// label stands only if the same replan without the limit plays more, as
	// bitrates alone cannot tell whether the requested file could play.
	staysLimited := (!intentChange || pinnedTrackChange) && effectiveFile.ID == record.EffectiveMediaFileID && record.CurrentPlan.BandwidthLimit != nil
	if result.Plan != nil && result.Plan.BandwidthLimit != nil && !staysLimited {
		var readingErr error
		if !seekScopedRecovery {
			readingErr = h.applyConnectionReading(r, &unlimitedStart, pass.read)
		}
		if choosesVersion {
			unlimitedFile, unlimitedStart, unlimitedAudioIndex = h.lowerBufferedVersion(r, unlimitedStart, unlimitedFile, edition, unlimitedAudioIndex, &planning.planningV3)
		}
		unlimited, unlimitedErr := h.planReplanV3(r, planning, unlimitedStart, unlimitedFile, unlimitedAudioIndex, false)
		if readingErr != nil || unlimitedErr != nil || unlimited.result.Plan == nil || deliveredKbpsV3(result.Plan) >= deliveredKbpsV3(unlimited.result.Plan) {
			result.Plan.BandwidthLimit = nil
		}
	}
	if result.Terminal != nil {
		// A terminal replan serves no plan; it still moves the revision the
		// stored attribution is current through, as the transport-error branch of
		// the caller does.
		terminalRecord := *record
		terminalRecord.PlanAttribution = playback.ReplanPlanAttribution(req.ReplanRequestID, nil)
		return playback.NewTerminalResponseV3(result.Terminal.Reason, result.Terminal.Message, result.Terminal.Retryable), terminalRecord, nil, nil
	}
	// Replans degrade the same two ways starts do, and clients read the same
	// contract: silently swapping audio to the default or turning subtitles
	// off mid-session is worse than the refusal this replaced.
	appendReplanDegradationWarningsV3(result.Plan, audioDegraded, subtitleDegraded, subtitleNotShown)
	session, err := h.sessionMgr.GetSession(record.SessionID)
	if err != nil {
		return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{reason: terminalSessionExpiredV3, message: "The playback session has expired.", retryable: true}
	}
	replacementManager, ok := h.sessionMgr.(replacementStateManagerV3)
	if !ok {
		return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{reason: "internal_error", message: "The live session manager does not support atomic replacement."}
	}
	// A surround conversion refused by admission or route preparation is
	// replaced once by the route it improved on, and the replacement is
	// rebuilt from admission. A seek reanchor replays its frozen recipe, so
	// it reports the refusal instead.
	optionalFallbackUsed := false
	optionalFallback := func(refusal *transportErrorV3) (playback.PlannerResultV3, bool) {
		if seekReanchor || optionalFallbackUsed {
			return result, false
		}
		// The fallback is planned as planReplanV3 plans: the attempt's pinned
		// renditions, and no plan at all when a selected downloaded subtitle
		// cannot be listed, so the refusal stands rather than turn it off.
		fallback, ok := h.replanWithoutOptionalRouteV3(r.Context(), mode, func() (playback.PlannerInputV3, bool) {
			additional, inventoryErr := h.listDownloadedSubtitlesV3(r.Context(), effectiveFile)
			if inventoryErr != nil && selectsDownloadedSubtitleV3(effectiveFile, start) {
				return playback.PlannerInputV3{}, false
			}
			input := h.plannerInputWithSubtitlesV3(r.Context(), planning.planningV3, start, effectiveFile, audioIndex, additional)
			input.CueIndexedSubtitleTracks = planning.renditionTracks.cueIndexedSubtitleTracks(effectiveFile, start)
			return input, true
		}, result, refusal)
		if ok {
			optionalFallbackUsed = true
			cancelReservation()
			appendReplanDegradationWarningsV3(fallback.Plan, audioDegraded, subtitleDegraded, subtitleNotShown)
		}
		return fallback, ok
	}
	var artifactRecipe playback.ExecutableRecipeV3
	var transport preparedTransportV3
	var transportReused bool
	// A sequence of slow route attempts can outlast a shared encoder claim.
	// Bound preparation and the durable commit to it; publication and rollback
	// still use the original request.
	request := r
	var completeBy time.Time
	endPreparation := func() {}
	defer func() {
		if !reservationHandedOff {
			endPreparation()
		}
	}()
	for {
		admissionErr := h.checkReplacementAdmissionV3(r.Context(), session, result)
		if fallback, ok := optionalFallback(admissionErr); ok {
			result = fallback
			continue
		}
		if admissionErr != nil {
			return playback.DecisionResponseV3{}, *record, nil, admissionErr
		}
		_, reservationHeld = h.sessionMgr.(replacementReservationCancellerV3)
		if bounded, ok := h.sessionMgr.(replacementDeadlineV3); ok {
			completeBy = bounded.ReplacementDeadline(session.ID)
		}
		if !completeBy.IsZero() {
			preparation, cancel := context.WithDeadline(request.Context(), completeBy)
			endPreparation = cancel
			r = request.WithContext(preparation)
		}
		result.Plan.SessionID = session.ID
		artifactRecipe = record.FrozenRecipe
		if !seekReanchor {
			frozenRecipe, frozenErr := h.freezeExecutableRecipeV3(r.Context(), effectiveFile, result)
			if frozenErr != nil {
				return playback.DecisionResponseV3{}, *record, nil, subtitleArtifactErrorV3("Failed to freeze the selected subtitle identity.", frozenErr)
			}
			artifactRecipe = frozenRecipe
			result.TranscodePreset = artifactRecipe.TranscodePreset
		}
		// Resolve every fallible subtitle and frozen-route check before transport
		// preparation publishes a stable proxy grant. An existing client can issue
		// a GET against that grant immediately, even though this replan response has
		// not returned yet, so errors after publication would require canceling an
		// already admitted successor.
		// Every replan keeps the SRT representation the attempt already published;
		// a seek reanchor must also reproduce its frozen artifact exactly. An
		// attempt started by a server that did not know subrip_sidecar_v1 may carry
		// the feature beside WebVTT URLs.
		artifactFeatures := replanSubtitleFeaturesV3(record, start.ClientFeatures)
		if err := h.attachSubtitleArtifactV3(r.Context(), session.ID, effectiveFile, result.Plan, result.SubtitleTrackIndex, &artifactRecipe, artifactFeatures); err != nil {
			return playback.DecisionResponseV3{}, *record, nil, subtitleArtifactErrorV3("Failed to prepare the selected subtitle artifact.", err)
		}
		if seekReanchor {
			if err := validateSeekReanchorPlanV3(record, result.Plan); err != nil {
				changedFields := seekReanchorIdentityChangesV3(record, result.Plan)
				slog.ErrorContext(r.Context(), "protocol v3 seek reanchor changed route identity",
					"session", record.SessionID,
					"playback_attempt_id", record.PlaybackAttemptID,
					"changed_fields", changedFields,
				)
				return playback.DecisionResponseV3{}, *record, nil, &transportErrorV3{
					reason:  "seek_reanchor_route_changed",
					message: err.Error(),
				}
			}
		}
		transportReused = false
		if pinnedTrackChange && len(unreachableNodes) == 0 && h.hasActiveTransportV3(session, record) && retainedPlanLastsV3(record, time.Now()) {
			proxyAllowed := mode.proxyEgress || (!mode.headerAuth && h.JWTSecret != "")
			policy := h.playbackRoutingPolicyForContextV3(r.Context())
			if reusedRecipe, ok := sidecarOnlyReplanV3(record, result.Plan, artifactRecipe, req.ClientPlaybackContext.Output.OutputContextID); ok &&
				reusedRouteAllowedV3(r.Context(), session, result, policy, proxyAllowed) &&
				h.reusedMediaOriginCurrentV3(r.Context(), session, record.CurrentPlan.Stream.URL) {
				artifactRecipe = reusedRecipe
				result.ToneMapMode = reusedRecipe.ToneMapMode
				transportReused = true
			}
		}
		if transportReused {
			transport = h.reuseActiveTransportV3(r.Context(), session, record, result.Plan, result.AdaptationReasons)
		} else {
			var transportErr *transportErrorV3
			transport, transportErr = h.prepareTransportV3(r, session, effectiveFile, result, mode)
			r = request
			if fallback, ok := optionalFallback(routePreparationErrorV3(transportErr)); ok {
				endPreparation()
				result = fallback
				continue
			}
			if transportErr != nil {
				return playback.DecisionResponseV3{}, *record, nil, transportErr
			}
			applyTransportToneMapModeV3(&result, transport)
			// Transport preparation can only attest the executor's tone-map mode;
			// every other frozen identity field was validated above. Copy that one
			// receipt into the already validated recipe instead of rerunning a
			// fallible subtitle-identity freeze after authority publication.
			artifactRecipe.ToneMapMode = result.ToneMapMode
		}
		break
	}
	r = request
	transport.completeBy, transport.endPreparation = completeBy, endPreparation
	h.setPlanStreamURLsV3(r.Context(), result.Plan, transport, start.ClientFeatures, record.LoginSessionID != "")
	var keptSession *playback.Session
	if transportReused || seekReanchor {
		keptSession = session
	}
	attributeTransportV3(r.Context(), result.Plan, &transport, keptSession)
	response := playback.DecisionResponseV3{ProtocolVersion: playback.ProtocolV3, ServerFeatures: playback.NativeServerFeaturesV3(), Outcome: playback.OutcomePlayableV3, SessionID: session.ID, PlaybackPlan: result.Plan}
	updated := *record
	updated.CurrentPlanID = result.Plan.PlanID
	updated.CurrentPlan = *result.Plan
	replanEntry := planAttributionEntryV3(result.Plan, transport)
	updated.PlanAttribution = playback.ReplanPlanAttribution(req.ReplanRequestID, &replanEntry)
	// A seek reanchor replays the durable recipe verbatim (updated already
	// carries it); re-freezing from live inventory could only re-introduce
	// the drift this path exists to exclude. Every other replan just accepted
	// a freshly planned route and must freeze its recipe — loudly, because a
	// recipe with a silently missing subtitle identity would disable drift
	// detection for every later seek on this attempt.
	if !seekReanchor {
		updated.FrozenRecipe = artifactRecipe
	}
	updated.NormalizedRequest = start
	updated.DesiredTracks = nil
	if desired != nil {
		desired.PlanID = result.Plan.PlanID
		updated.DesiredTracks = desired
	}
	updated.EffectiveMediaFileID = effectiveFile.ID
	updated.ExpiresAt = time.Now().Add(playback.MaxTokenTTL)
	if transportReused {
		if expiresAt, parseErr := time.Parse(time.RFC3339, result.Plan.ExpiresAt); parseErr == nil {
			updated.ExpiresAt = expiresAt
		}
	}
	originalRollback := transport.rollback
	originalRollbackRequired := transport.rollbackRequired
	replacement := playback.SessionReplacement{
		EffectiveMediaFileID: effectiveFile.ID,
		StreamState:          h.v3SessionStreamState(r.Context(), session, effectiveFile, result, transport, mode),
	}
	if seekScopedRecovery {
		replacement.PositionSeconds = &req.PositionSeconds
		replacement.PositionSequence = record.LastSequence
		replacement.PreservePaused = true
	}
	transport.applySession = func() (func() error, error) {
		rollback, err := replacementManager.ApplyReplacement(session.ID, replacement)
		if err != nil {
			return nil, err
		}
		return func() error {
			return replacementManager.RollbackReplacement(session.ID, rollback)
		}, nil
	}
	transport.afterDurableCommit = func() {
		cancelReservation()
		h.syncSessionsNow(r.Context(), "v3_replan")
		event := playback.RouteEventPlanSelectedV3
		clientModel := req.ClientPlaybackContext.Device.Model
		if seekReanchor {
			event = playback.RouteEventRuntimeCorrectionSucceededV3
			clientModel = start.ClientPlaybackContext.Device.Model
		}
		h.enqueueRouteEventV3(playback.RouteEventRecordV3{RouteEventV3: playback.RouteEventV3{ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: req.PlaybackAttemptID, SessionID: session.ID, PlanID: result.Plan.PlanID, PlanAttemptID: req.PlanAttemptID, PlanAttemptKey: playback.PlanAttemptKeyV3(*result.Plan, start.ClientPlaybackContext.Output.OutputContextID, nil), Event: event, FallbackReason: req.Failure.Classification, AppliedQuirkIDs: appliedQuirkIDsV3(result.Plan), QuirkRegistryRevision: appliedQuirkRevisionV3(result.Plan), OutputContextID: start.ClientPlaybackContext.Output.OutputContextID}, UserID: session.UserID, ProfileID: session.ProfileID, ClientName: session.ClientName, ClientVersion: session.ClientVersion, ClientBuild: session.ClientBuild, ClientChannel: session.ClientChannel, ClientModel: clientModel, RouteSnapshot: &playback.PlanRouteSnapshotV3{PlayMethod: string(result.PlayMethod), AdaptationReasons: artifactRecipe.AdaptationReasons}})
	}
	transport.rollback = func() {
		originalRollback()
		cancelReservation()
	}
	if originalRollbackRequired != nil {
		transport.rollbackRequired = func() error {
			if err := originalRollbackRequired(); err != nil {
				return err
			}
			cancelReservation()
			return nil
		}
	}
	reservationHandedOff = true
	return response, updated, &transport, nil
}

// applyTransportToneMapModeV3 records an executor fallback in the result before
// the durable recipe and session state are committed.
func applyTransportToneMapModeV3(result *playback.PlannerResultV3, transport preparedTransportV3) {
	if result != nil && transport.toneMapMode != "" {
		result.ToneMapMode = transport.toneMapMode
	}
}

// reanchorFrozenSeekV3 replays the attempt's frozen recipe for a seek
// reanchor into pass.result. A subtitle the frozen route no longer carries, or a
// recipe that cannot be reopened, is a transport error.
func (h *PlaybackHandler) reanchorFrozenSeekV3(ctx context.Context, record *playback.AttemptRecordV3, position float64, pass *replanKeyPassV3) *transportErrorV3 {
	if err := h.validateFrozenSubtitleIdentityV3(ctx, pass.file, record.FrozenRecipe); err != nil {
		return subtitleArtifactErrorV3("The selected subtitle is no longer available at its frozen route.", err)
	}
	result, err := frozenSeekReanchorResultV3(record, position, time.Now())
	if err != nil {
		return &transportErrorV3{
			reason:    "seek_reanchor_recipe_unavailable",
			message:   "The active playback recipe cannot be reopened; start a new playback attempt.",
			retryable: true,
		}
	}
	pass.result = result
	return nil
}

func frozenSeekReanchorResultV3(record *playback.AttemptRecordV3, position float64, now time.Time) (playback.PlannerResultV3, error) {
	if record == nil || !record.FrozenRecipe.ValidFor(record.CurrentPlan) {
		return playback.PlannerResultV3{}, errors.New("the active playback recipe is unavailable")
	}
	plan := record.CurrentPlan
	plan.ExpiresAt = playback.NewPlanExpiryV3(now)
	plan.Timeline = playback.TimelineV3{
		SourceStartSeconds: position,
		PlayerStartSeconds: position,
		CanSeekAnywhere:    true,
		SeekRestoration:    seekRestorationPlayerV3,
	}
	return record.FrozenRecipe.PlannerResult(&plan), nil
}

type subtitleIndexLocationV3 struct {
	source string
	offset int
}

// classifySubtitleIndexV3 maps the combined subtitle index used by
// buildSubtitleURLs to its inventory segment and segment-local offset.
func classifySubtitleIndexV3(file *models.MediaFile, index int) (subtitleIndexLocationV3, bool) {
	if file == nil || index < 0 {
		return subtitleIndexLocationV3{}, false
	}
	externalCount := len(file.ExternalSubtitles)
	if index < externalCount {
		return subtitleIndexLocationV3{source: playback.SubtitleSourceExternalV3, offset: index}, true
	}
	embeddedOffset := index - externalCount
	if embeddedOffset < len(file.SubtitleTracks) {
		return subtitleIndexLocationV3{source: playback.SubtitleSourceEmbeddedV3, offset: embeddedOffset}, true
	}
	return subtitleIndexLocationV3{
		source: playback.SubtitleSourceDownloadedV3,
		offset: embeddedOffset - len(file.SubtitleTracks),
	}, true
}

// freezeExecutableRecipeV3 extends the pure planner freeze with the identity
// of the selected sidecar subtitle. The combined subtitle index space
// (externals, then embedded, then downloaded — see buildSubtitleURLs) is not
// stable across inventory changes, so the index alone cannot anchor a durable
// selection. A downloaded selection whose identity cannot be established is
// an error: silently omitting it would disable drift detection for exactly
// the seeks this recipe exists to protect.
func (h *PlaybackHandler) freezeExecutableRecipeV3(_ context.Context, file *models.MediaFile, result playback.PlannerResultV3) (playback.ExecutableRecipeV3, error) {
	recipe := playback.FreezeExecutableRecipeV3(result)
	if file != nil {
		sourceMetadata := sourceExecutionMetadataV3(file, playback.PlannerResultV3{})
		recipe.SourceVideoCodec = sourceMetadata.VideoCodec
		recipe.SourceVideoProfile = sourceMetadata.VideoProfile
		recipe.SourceVideoBitDepth = sourceMetadata.VideoBitDepth
		recipe.SourceVideoProgressive = sourceMetadata.VideoProgressive
		recipe.SourceVideoWidth = sourceMetadata.VideoWidth
		recipe.SourceVideoHeight = sourceMetadata.VideoHeight
		recipe.SourceFrameRate = sourceMetadata.VideoFrameRate
		recipe.SoftwareVideoDecode = sourceMetadata.SoftwareVideoDecode
		recipe.SourceDurationSeconds = sourceMetadata.DurationSeconds
	}
	if h != nil && strings.TrimSpace(recipe.TranscodePreset) == "" {
		recipe.TranscodePreset = playback.NormalizeTranscodePreset(h.playbackConfig().TranscodePreset)
	}
	if file == nil || result.SubtitleTrackIndex < 0 {
		return recipe, nil
	}
	// A downloaded row ID was selected from the planner's inventory snapshot.
	// Treat it as authoritative before consulting the mutable combined-index
	// segments: an external or embedded subtitle added after planning must not
	// make this downloaded selection look like a different source.
	if recipe.DownloadedSubtitleID > 0 {
		recipe.SubtitleSource = playback.SubtitleSourceDownloadedV3
		return recipe, nil
	}
	location, ok := classifySubtitleIndexV3(file, result.SubtitleTrackIndex)
	if !ok {
		return recipe, nil
	}
	switch location.source {
	case playback.SubtitleSourceExternalV3:
		recipe.SubtitleSource = playback.SubtitleSourceExternalV3
		recipe.ExternalSubtitlePath = file.ExternalSubtitles[location.offset].Path
	case playback.SubtitleSourceEmbeddedV3:
		recipe.SubtitleSource = playback.SubtitleSourceEmbeddedV3
		recipe.EmbeddedStreamIndex = file.SubtitleTracks[location.offset].Index
	case playback.SubtitleSourceDownloadedV3:
		if recipe.DownloadedSubtitleID <= 0 {
			return playback.ExecutableRecipeV3{}, errors.New("the selected downloaded subtitle has no stable identity")
		}
	}
	return recipe, nil
}

// validateFrozenSubtitleIdentityV3 confirms the frozen combined subtitle
// index still resolves to the identical inventory entry it was frozen
// against. It mirrors the segment layout of buildSubtitleURLs so a change in
// any earlier segment's size — which shifts every later index — is detected
// as an identity mismatch rather than silently re-resolved.
func (h *PlaybackHandler) validateFrozenSubtitleIdentityV3(ctx context.Context, file *models.MediaFile, recipe playback.ExecutableRecipeV3) error {
	if recipe.SubtitleSource == "" {
		return nil
	}
	if file == nil || recipe.SubtitleTrackIndex < 0 {
		return errors.New("the frozen subtitle selection is unavailable")
	}
	if recipe.SubtitleSource == playback.SubtitleSourceDownloadedV3 {
		if h == nil || h.SubtitleRepo == nil || recipe.DownloadedSubtitleID <= 0 {
			return errors.New("the downloaded subtitle inventory is unavailable")
		}
		downloaded, err := h.SubtitleRepo.GetDownloadedSubtitle(ctx, recipe.DownloadedSubtitleID)
		if err != nil {
			return wrapSubtitleStoreErrorV3(err)
		}
		if downloaded == nil || downloaded.MediaFileID != file.ID {
			return errors.New("the frozen downloaded subtitle identity changed")
		}
		return nil
	}
	location, ok := classifySubtitleIndexV3(file, recipe.SubtitleTrackIndex)
	if !ok || location.source != recipe.SubtitleSource {
		return errors.New("the frozen subtitle inventory segment changed")
	}
	switch recipe.SubtitleSource {
	case playback.SubtitleSourceExternalV3:
		if file.ExternalSubtitles[location.offset].Path != recipe.ExternalSubtitlePath {
			return errors.New("the frozen external subtitle identity changed")
		}
	case playback.SubtitleSourceEmbeddedV3:
		if file.SubtitleTracks[location.offset].Index != recipe.EmbeddedStreamIndex {
			return errors.New("the frozen embedded subtitle identity changed")
		}
	default:
		return errors.New("the frozen subtitle identity is unrecognized")
	}
	return nil
}

func validateSeekRecoveryRequestV3(record *playback.AttemptRecordV3, req playback.ReplanRequestV3) error {
	if record == nil {
		return errors.New("the current playback attempt is unavailable")
	}
	wantedQuality, _ := playback.NormalizeQualityV3(record.NormalizedRequest.QualityPreference)
	requestedQuality, _ := playback.NormalizeQualityV3(req.QualityPreference)
	if requestedQuality != wantedQuality {
		return errors.New("seek recovery cannot change playback quality")
	}
	if req.ClientPlaybackContext.Output.OutputContextID != record.NormalizedRequest.ClientPlaybackContext.Output.OutputContextID {
		return errors.New("seek recovery cannot change the output route")
	}
	if !sameSelectedTracksV3(req.SelectedTracks, record.CurrentPlan.SelectedTracks) {
		return errors.New("seek recovery cannot change selected tracks")
	}
	return nil
}

// seekReanchorIdentityChangesV3 returns only bounded, non-secret field names.
// It is safe for structured logs: values, URLs, headers, tokens, and subtitle
// artifact locations are deliberately excluded.
func seekReanchorIdentityChangesV3(record *playback.AttemptRecordV3, candidate *playback.PlanV3) []string {
	if record == nil || candidate == nil {
		return []string{"route"}
	}
	current := record.CurrentPlan
	changed := make([]string, 0, 16)
	add := func(name string, differs bool) {
		if differs {
			changed = append(changed, name)
		}
	}
	add("plan_id", candidate.PlanID != record.CurrentPlanID || candidate.PlanID != current.PlanID)
	add("requested_file_id", candidate.RequestedMediaFileID != record.RequestedMediaFileID)
	add("effective_file_id", candidate.EffectiveMediaFileID != record.EffectiveMediaFileID)
	add("delivery", candidate.Delivery != current.Delivery)
	add("protocol", candidate.Stream.Protocol != current.Stream.Protocol)
	add("container", candidate.Stream.Container != current.Stream.Container)
	add("mime_type", candidate.Stream.MIMEType != current.Stream.MIMEType)
	add("header_refresh", candidate.Stream.HeaderRefresh != current.Stream.HeaderRefresh)
	add("video_codec", candidate.EffectiveRecipe.VideoCodec != current.EffectiveRecipe.VideoCodec)
	add("video_sample_entry", candidate.EffectiveRecipe.VideoSampleEntry != current.EffectiveRecipe.VideoSampleEntry)
	add("segment_container", candidate.EffectiveRecipe.SegmentContainer != current.EffectiveRecipe.SegmentContainer)
	add("audio_codec", candidate.EffectiveRecipe.AudioCodec != current.EffectiveRecipe.AudioCodec)
	add("resolution", !optionalIntEqualV3(candidate.EffectiveRecipe.Width, current.EffectiveRecipe.Width) || !optionalIntEqualV3(candidate.EffectiveRecipe.Height, current.EffectiveRecipe.Height))
	add("frame_rate", !optionalFloatEqualV3(candidate.EffectiveRecipe.FrameRate, current.EffectiveRecipe.FrameRate))
	add("bitrate", !optionalIntEqualV3(candidate.EffectiveRecipe.BitrateKbps, current.EffectiveRecipe.BitrateKbps))
	add("dynamic_range", candidate.EffectiveRecipe.DynamicRange != current.EffectiveRecipe.DynamicRange)
	add("audio_channels", !optionalIntEqualV3(candidate.EffectiveRecipe.AudioChannels, current.EffectiveRecipe.AudioChannels) || candidate.EffectiveRecipe.AudioLayout != current.EffectiveRecipe.AudioLayout)
	add("selected_audio", !sameTrackIdentityV3(candidate.SelectedTracks.Audio, current.SelectedTracks.Audio))
	add("selected_subtitle", !sameTrackIdentityV3(candidate.SelectedTracks.Subtitle, current.SelectedTracks.Subtitle))
	add("subtitle_mode", candidate.Subtitle.Mode != current.Subtitle.Mode || candidate.Subtitle.TrackID != current.Subtitle.TrackID)
	add("subtitle_embedded_route", !sameEmbeddedSubtitleRouteV3(candidate.Subtitle.Embedded, current.Subtitle.Embedded))
	add("subtitle_hls_rendition", !sameHLSSubtitleRenditionV3(candidate.Subtitle.HLSRendition, current.Subtitle.HLSRendition))
	add("subtitle_artifact_route", !sameSubtitleArtifactRouteV3(candidate.Subtitle.Artifact, current.Subtitle.Artifact))
	add("subtitle_fidelity", candidate.SubtitleFidelityPolicy != current.SubtitleFidelityPolicy)
	add("transformations", !sameTransformationsV3(candidate.Transformations, current.Transformations))
	add("quirks", !sameAppliedQuirksV3(candidate.AppliedQuirks, current.AppliedQuirks))
	add("runtime_corrections", !sameStringMultisetV3(candidate.RuntimeCorrections, current.RuntimeCorrections))
	add("claims", candidate.Claims != current.Claims)
	return changed
}

func validateSeekReanchorPlanV3(record *playback.AttemptRecordV3, candidate *playback.PlanV3) error {
	if record == nil || candidate == nil {
		return errors.New("seek reanchor produced no playback route")
	}
	changedFields := seekReanchorIdentityChangesV3(record, candidate)
	if len(changedFields) == 0 {
		return nil
	}
	if containsStringExactV3(changedFields, "plan_id") {
		return errors.New("seek reanchor changed the playback plan identity")
	}
	if containsStringExactV3(changedFields, "requested_file_id") || containsStringExactV3(changedFields, "effective_file_id") {
		return errors.New("seek reanchor changed the selected media version")
	}
	if containsStringExactV3(changedFields, "selected_audio") || containsStringExactV3(changedFields, "selected_subtitle") {
		return errors.New("seek reanchor changed selected tracks")
	}
	return errors.New("seek reanchor changed the playback route semantics")
}

func sameEmbeddedSubtitleRouteV3(left, right *playback.EmbeddedSubtitleV3) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// withoutFailedSubtitleRoutesV3 removes the subtitle routes this attempt may
// no longer use from a replan's client features.
//
// Native selection is negotiated at start and can only be disabled during an
// attempt: a confirmed failure stays disabled even when a later replan resends
// the full feature advertisement. A subtitle rendition the player could not
// select would fail the same way on the next intent replan, which forgets the
// attempted plan keys, so it is dropped from the durable request too; the
// attempt-sticky pinning then keeps it dropped.
func withoutFailedSubtitleRoutesV3(features, negotiated []string, failureClassification string) []string {
	if !playback.HasFeatureV3(negotiated, playback.FeatureEmbeddedSubtitlesV3) || failureClassification == playback.FailureSubtitleEmbeddedFailedV3 {
		features = playback.WithoutFeatureV3(features, playback.FeatureEmbeddedSubtitlesV3)
	}
	if failureClassification == playback.FailureSubtitleHLSRenditionFailedV3 {
		features = playback.WithoutFeatureV3(features, playback.FeatureHLSSubtitleRenditionsV3)
	}
	return features
}

func sameHLSSubtitleRenditionV3(left, right *playback.HLSSubtitleRenditionV3) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func sameSubtitleArtifactRouteV3(left, right *playback.SubtitleArtifactV3) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	// Signed URLs and timing origins are allowed to rotate when a transport is
	// reopened; the player-facing artifact representation is not.
	return left.MIMEType == right.MIMEType && left.Format == right.Format
}

func sameTransformationsV3(left, right []playback.TransformationV3) bool {
	if len(left) != len(right) {
		return false
	}
	matched := make([]bool, len(right))
	for _, candidate := range left {
		found := false
		for index, current := range right {
			if !matched[index] && candidate.Name == current.Name && candidate.Executor == current.Executor &&
				candidate.RecipeVersion == current.RecipeVersion && sameStringMultisetV3(candidate.ValidatedClaims, current.ValidatedClaims) {
				matched[index] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func sameAppliedQuirksV3(left, right []playback.AppliedQuirkV3) bool {
	if len(left) != len(right) {
		return false
	}
	matched := make([]bool, len(right))
	for _, candidate := range left {
		found := false
		for index, current := range right {
			if !matched[index] && candidate == current {
				matched[index] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func sameStringMultisetV3(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	counts := make(map[string]int, len(left))
	for _, value := range left {
		counts[value]++
	}
	for _, value := range right {
		counts[value]--
		if counts[value] < 0 {
			return false
		}
	}
	return true
}

// sidecarOnlyReplanV3 proves that a track-change plan can keep the active
// A/V transport: the HLS generation, or the original file a direct play
// streams. Subtitle identity and claims are intentionally excluded:
// those are the point of the replan and are delivered by the independently
// addressed sidecar artifact. Every field that can change the audio and video
// bytes the stream carries remains part of the comparison.
func sidecarOnlyReplanV3(record *playback.AttemptRecordV3, candidate *playback.PlanV3, candidateRecipe playback.ExecutableRecipeV3, outputContextID string) (playback.ExecutableRecipeV3, bool) {
	if record == nil || candidate == nil || record.CurrentPlan.Stream.URL == "" ||
		!record.FrozenRecipe.ValidFor(record.CurrentPlan) || !candidateRecipe.ValidFor(*candidate) ||
		record.NormalizedRequest.ClientPlaybackContext.Output.OutputContextID != outputContextID ||
		record.EffectiveMediaFileID != candidate.EffectiveMediaFileID ||
		record.CurrentPlan.RequestedMediaFileID != candidate.RequestedMediaFileID ||
		record.CurrentPlan.EffectiveMediaFileID != candidate.EffectiveMediaFileID ||
		!reusableDeliveryV3(record.CurrentPlan.Delivery) || record.CurrentPlan.Delivery != candidate.Delivery ||
		record.CurrentPlan.Subtitle.Mode == playback.SubtitleBurnInV3 || candidate.Subtitle.Mode == playback.SubtitleBurnInV3 ||
		!subtitleRenditionsServedV3(record, candidate, candidateRecipe) ||
		!sameTrackIdentityV3(record.CurrentPlan.SelectedTracks.Audio, candidate.SelectedTracks.Audio) {
		return candidateRecipe, false
	}
	// The planner prefers hardware whenever both executors are currently
	// available, but the active transport may have fallen back to software after
	// its plan was accepted. A sidecar-only replan must compare against and carry
	// that effective mode or it will replace byte-identical running output merely
	// because planning preferred hardware again.
	effectiveCandidateRecipe := candidateRecipe
	if effectiveMode := record.FrozenRecipe.ToneMapMode; effectiveMode != "" && candidateRecipe.ToneMapPolicy.Allows(effectiveMode) {
		effectiveCandidateRecipe.ToneMapMode = effectiveMode
	}
	if record.CurrentPlan.Stream.Protocol != candidate.Stream.Protocol ||
		record.CurrentPlan.Stream.Container != candidate.Stream.Container ||
		record.CurrentPlan.Stream.MIMEType != candidate.Stream.MIMEType ||
		record.CurrentPlan.Stream.HeaderRefresh != candidate.Stream.HeaderRefresh ||
		!sameExecutableAVRecipeV3(record.FrozenRecipe, effectiveCandidateRecipe) ||
		!sameEffectiveAVRecipeV3(record.CurrentPlan.EffectiveRecipe, candidate.EffectiveRecipe) ||
		record.CurrentPlan.Claims.Video != candidate.Claims.Video ||
		record.CurrentPlan.Claims.Audio != candidate.Claims.Audio ||
		!sameTransformationsV3(record.CurrentPlan.Transformations, candidate.Transformations) ||
		!sameAppliedQuirksV3(record.CurrentPlan.AppliedQuirks, candidate.AppliedQuirks) ||
		!sameStringMultisetV3(record.CurrentPlan.RuntimeCorrections, candidate.RuntimeCorrections) {
		return candidateRecipe, false
	}
	return effectiveCandidateRecipe, true
}

func isHLSDeliveryV3(delivery playback.DeliveryV3) bool {
	return delivery == playback.DeliveryRemuxHLSV3 || delivery == playback.DeliveryTranscodeHLSV3
}

// reusableDeliveryV3 reports whether a sidecar-only replan can keep a
// delivery's running transport.
func reusableDeliveryV3(delivery playback.DeliveryV3) bool {
	return isHLSDeliveryV3(delivery) || delivery == playback.DeliveryOriginalHTTPV3
}

// subtitleRenditionsServedV3 reports whether the running stream already
// serves every subtitle rendition a track-change plan needs. A pipeline
// rendition is part of what FFmpeg emits, so only an unchanged one keeps the
// stream. On-demand renditions are the stream's playlists: a plan that lists
// the same tracks of the same source version keeps it whichever one it
// selects, or none, since choosing among them is the player's media
// selection. Dropping renditions is fine: the client stops selecting them.
func subtitleRenditionsServedV3(record *playback.AttemptRecordV3, candidate *playback.PlanV3, candidateRecipe playback.ExecutableRecipeV3) bool {
	frozen := record.FrozenRecipe
	if len(candidateRecipe.SubtitleRenditionTracks) > 0 {
		return frozen.SubtitleRendition && frozen.SubtitleRenditionSource == candidateRecipe.SubtitleRenditionSource &&
			sameSubtitleRenditionTracksV3(frozen.SubtitleRenditionTracks, candidateRecipe.SubtitleRenditionTracks)
	}
	if candidate.Subtitle.HLSRendition == nil {
		return true
	}
	return record.CurrentPlan.Subtitle.HLSRendition != nil && frozen.SubtitleRendition && len(frozen.SubtitleRenditionTracks) == 0 &&
		frozen.SubtitleTransportTrackIndex == candidateRecipe.SubtitleTransportTrackIndex
}

// sameSubtitleRenditionTracksV3 compares two on-demand rendition lists as
// playlists: the same tracks in the same order under the same names. Which
// one is the default does not matter.
func sameSubtitleRenditionTracksV3(left, right []playback.SubtitleRenditionTrack) bool {
	return slices.EqualFunc(left, right, func(a, b playback.SubtitleRenditionTrack) bool {
		a.Default, b.Default = false, false
		return a == b
	})
}

// sameExecutableAVRecipeV3 reports whether two frozen A/V recipes are equivalent.
func sameExecutableAVRecipeV3(left, right playback.ExecutableRecipeV3) bool {
	return left.PlayMethod == right.PlayMethod &&
		left.TranscodeAudio == right.TranscodeAudio &&
		left.TargetVideoCodec == right.TargetVideoCodec &&
		left.TargetAudioCodec == right.TargetAudioCodec &&
		left.SourceAudioChannels == right.SourceAudioChannels &&
		left.TargetAudioChannels == right.TargetAudioChannels &&
		left.TargetAudioBitrateKbps == right.TargetAudioBitrateKbps &&
		left.TargetResolution == right.TargetResolution &&
		left.TargetBitrateKbps == right.TargetBitrateKbps &&
		left.SourceVideoCodec == right.SourceVideoCodec &&
		left.SourceVideoProfile == right.SourceVideoProfile &&
		left.SourceVideoBitDepth == right.SourceVideoBitDepth &&
		left.SourceVideoProgressive == right.SourceVideoProgressive &&
		left.SourceVideoWidth == right.SourceVideoWidth &&
		left.SourceVideoHeight == right.SourceVideoHeight &&
		left.SourceFrameRate == right.SourceFrameRate &&
		playback.NormalizeTranscodePreset(left.TranscodePreset) == playback.NormalizeTranscodePreset(right.TranscodePreset) &&
		left.SoftwareVideoDecode == right.SoftwareVideoDecode &&
		left.SourceDurationSeconds == right.SourceDurationSeconds &&
		left.ToneMapPolicy == right.ToneMapPolicy &&
		left.ToneMapMode == right.ToneMapMode &&
		left.ToneMapSourceKind == right.ToneMapSourceKind &&
		left.ToneMapRecipeVersion == right.ToneMapRecipeVersion &&
		left.ToneMapPreflightRequired == right.ToneMapPreflightRequired &&
		left.ToneMapSourceRevision == right.ToneMapSourceRevision &&
		left.ToneMapDVConfigPresent == right.ToneMapDVConfigPresent &&
		left.ToneMapDVBLCompatIDPresent == right.ToneMapDVBLCompatIDPresent &&
		left.ToneMapDVBLPresent == right.ToneMapDVBLPresent &&
		left.ToneMapDVRPUPresent == right.ToneMapDVRPUPresent &&
		left.CopyVideoMPEGTS == right.CopyVideoMPEGTS
}

func sameEffectiveAVRecipeV3(left, right playback.EffectiveRecipeV3) bool {
	return left.VideoCodec == right.VideoCodec && left.AudioCodec == right.AudioCodec &&
		left.SegmentContainer == right.SegmentContainer &&
		optionalIntEqualV3(left.Width, right.Width) && optionalIntEqualV3(left.Height, right.Height) &&
		optionalFloatEqualV3(left.FrameRate, right.FrameRate) &&
		optionalIntEqualV3(left.BitrateKbps, right.BitrateKbps) &&
		left.DynamicRange == right.DynamicRange &&
		optionalIntEqualV3(left.AudioChannels, right.AudioChannels) && left.AudioLayout == right.AudioLayout
}

// reusedTransportV3 reconstructs transport facts for a session's running
// transport.
func reusedTransportV3(session *playback.Session, streamURL string) preparedTransportV3 {
	transport := preparedTransportV3{url: streamURL}
	if session != nil {
		transport.routingWorkload = noderouting.Workload(session.RoutingWorkload)
		transport.routingExecution = noderouting.Execution(session.RoutingExecution)
		transport.routingExecutorID = session.RoutingExecutionNodeID
		transport.routingExecutorURL = session.RoutingExecutionNodeURL
		transport.routingEgress = noderouting.Egress(session.RoutingEgress)
		transport.routingEgressID = session.RoutingEgressNodeID
		transport.routingEgressURL = session.RoutingEgressNodeURL
		transport.nodeURL = session.TranscodeNodeURL
		transport.transportID = session.TranscodeTransportID
		transport.generation = session.TransportGeneration
		if transport.generation == "" {
			// The URL is republished unchanged, so its marker names the
			// running transport; recording any other generation would
			// refuse the player this replan keeps.
			transport.generation = playback.TransportGenerationFromURL(session.ID, streamURL)
		}
		transport.hwAccel = session.TranscodeHWAccel
		transport.toneMapMode = session.ToneMapMode
	}
	transport.commit = func() *transportErrorV3 { return nil }
	transport.rollback = func() {}
	return transport
}

// reusedRouteAllowedV3 checks the running transport against the routing
// snapshot for this replan. Soft preferences do not interrupt healthy bytes,
// but a hard execution/egress boundary or client-incompatible proxy route must
// force normal replacement preparation.
func reusedRouteAllowedV3(ctx context.Context, session *playback.Session, result playback.PlannerResultV3, policy config.PlaybackRoutingPolicy, proxyAllowed bool) bool {
	workload, delivery, ok := routingClassV3(result)
	if !ok || session == nil {
		return false
	}
	compiled, err := routeCandidatesV3(ctx, noderouting.Request{
		Workload: workload, Delivery: delivery, Policy: policy, ProxyAllowed: proxyAllowed,
	})
	if err != nil {
		return false
	}
	for _, shape := range compiled.Candidates {
		if shape.Workload == noderouting.Workload(session.RoutingWorkload) &&
			shape.Execution == noderouting.Execution(session.RoutingExecution) &&
			shape.Egress == noderouting.Egress(session.RoutingEgress) {
			return true
		}
	}
	return false
}

// reuseExpiryMarginV3 is how long the plan a sidecar-only replan would keep
// must still run. A reused transport keeps the plan's expiry and the stream
// credential issued with it; within this margin of that deadline the replan
// prepares a fresh transport instead, which renews the attempt.
const reuseExpiryMarginV3 = time.Hour

// retainedPlanLastsV3 reports whether the current plan runs long enough past
// now for a replan to keep its transport.
func retainedPlanLastsV3(record *playback.AttemptRecordV3, now time.Time) bool {
	expiresAt, err := time.Parse(time.RFC3339, record.CurrentPlan.ExpiresAt)
	return err == nil && expiresAt.Sub(now) > reuseExpiryMarginV3
}

// reusedMediaOriginCurrentV3 reports whether the running transport's stream
// URL and media transport are still what a fresh preparation would publish to
// this request, so a replan may hand them back unchanged. The media transport
// must be the one attributeTransportV3 would choose (direct on the API host's
// current direct path, regular otherwise): a client leaving a failed direct
// path must not be told to stay on it. A proxy URL must still be that proxy's
// published base for the client's access path followed by its /stream/
// routes: the client may have moved to another path, or the proxy may have
// lost or changed the base it publishes. The proxy must also still be the
// enabled node the session's egress names: a direct-play token carries that
// node's id, which a proxy registered again at the same URL refuses.
func (h *PlaybackHandler) reusedMediaOriginCurrentV3(ctx context.Context, session *playback.Session, streamURL string) bool {
	if session == nil {
		return false
	}
	egress := noderouting.Egress(session.RoutingEgress)
	if d := directRequestFromContext(ctx); d != nil {
		want, generation := d.mediaTransportFor(egress)
		if cmp.Or(session.MediaTransport, playback.MediaTransportRegularV3) != want ||
			(want == playback.MediaTransportDirectV3 && session.PathGeneration != generation) {
			return false
		}
	}
	if egress != noderouting.EgressProxy {
		// The API publishes only paths of its own. An absolute URL here is a
		// proxy route another process committed while this session kept an
		// older one.
		return strings.HasPrefix(streamURL, "/")
	}
	lookup, ok := h.NodePlanner.(proxyNodeLookupV3)
	if !ok {
		return false
	}
	node, ok := lookup.ProxyNodeByURL(session.RoutingEgressNodeURL)
	if !ok || !node.Enabled || node.ID != session.RoutingEgressNodeID {
		return false
	}
	base := node.MediaURLFor(netaccess.PathFromContext(ctx), directMediaFromContext(ctx))
	return base != "" && strings.HasPrefix(streamURL, base+"/stream/")
}

// hasActiveTransportV3 reports whether the session still runs the transport
// its current plan published. Direct play has nothing to keep running: the
// URL it published serves the file for as long as its token is valid. Its
// routing checks read this process's session, so that session must be the one
// that committed the current plan; a session another API process rebuilt from
// an older stream token carries no plan and may name an older route.
func (h *PlaybackHandler) hasActiveTransportV3(session *playback.Session, record *playback.AttemptRecordV3) bool {
	if h == nil || session == nil {
		return false
	}
	if record != nil && record.CurrentPlan.Delivery == playback.DeliveryOriginalHTTPV3 {
		return session.PlayMethod == playback.PlayDirect && session.PlanID != "" && session.PlanID == record.CurrentPlanID
	}
	if session.TranscodeNodeURL != "" {
		return true
	}
	return h.tm.GetTranscodeSession(session.ID) != nil
}

func applySelectedTracksToStartV3(start *playback.StartRequestV3, selected playback.SelectedTracksV3) {
	if start == nil {
		return
	}
	if selected.Audio != nil {
		start.AudioTrackID = selected.Audio.ID
		start.AudioTrackIndex = copyOptionalIntV3(selected.Audio.Index)
	}
	if selected.Subtitle != nil {
		start.SubtitleTrackID = selected.Subtitle.ID
		start.SubtitleTrackIndex = copyOptionalIntV3(selected.Subtitle.Index)
	} else {
		start.SubtitleTrackID = ""
		start.SubtitleTrackIndex = nil
	}
}

// applySelectedTrackOverridesToStartV3 overlays only identities the caller
// actually sent. Replan bodies are intentionally sparse for every operation
// except track_change, so an omitted subtitle here means "unchanged", not
// "off". The exact-replacement helper above remains the authority for an
// explicit track_change and for reconstructing a durable plan selection.
func applySelectedTrackOverridesToStartV3(start *playback.StartRequestV3, selected playback.SelectedTracksV3) {
	if start == nil {
		return
	}
	if selected.Audio != nil {
		start.AudioTrackID = selected.Audio.ID
		start.AudioTrackIndex = copyOptionalIntV3(selected.Audio.Index)
	}
	if selected.Subtitle != nil {
		start.SubtitleTrackID = selected.Subtitle.ID
		start.SubtitleTrackIndex = copyOptionalIntV3(selected.Subtitle.Index)
	}
}

// audioSelectionDiffersFromStartV3 reports whether the replan's audio
// selection names a track other than the start request's. An omitted audio
// identity means "unchanged" — clients may not resend the current track.
func audioSelectionDiffersFromStartV3(selected playback.SelectedTracksV3, start playback.StartRequestV3) bool {
	return selected.Audio != nil &&
		(selected.Audio.ID != start.AudioTrackID || !optionalIntEqualV3(selected.Audio.Index, start.AudioTrackIndex))
}

// subtitleSelectionDiffersFromStartV3 reports whether the replan's subtitle
// selection differs from the start request's. Unlike audio, a nil subtitle is
// an explicit "subtitles off" and counts as a change when one was selected.
func subtitleSelectionDiffersFromStartV3(selected playback.SelectedTracksV3, start playback.StartRequestV3) bool {
	if selected.Subtitle == nil {
		return start.SubtitleTrackIndex != nil
	}
	return selected.Subtitle.ID != start.SubtitleTrackID || !optionalIntEqualV3(selected.Subtitle.Index, start.SubtitleTrackIndex)
}

// keepPlayingDownloadedSubtitleV3 moves request's subtitle to the combined
// ordinal the playing stored subtitle holds on file now, when request only
// carries over the playing plan's subtitle. That ordinal goes stale when a
// stored subtitle before it is deleted, and the next one added takes its
// place; replanning it would switch the viewer to the added track. When the
// playing stored subtitle was deleted, the request's subtitle is cleared, so
// no unrelated track takes its ordinal, and dropped reports it. A new choice
// is left alone, and so is the request when the stored subtitles cannot be
// read.
func (h *PlaybackHandler) keepPlayingDownloadedSubtitleV3(ctx context.Context, record *playback.AttemptRecordV3, file *models.MediaFile, request *playback.StartRequestV3) (dropped bool) {
	if h.SubtitleRepo == nil || record == nil || file == nil || request == nil || record.EffectiveMediaFileID != file.ID {
		return false
	}
	recipe := record.FrozenRecipe
	if !recipe.ValidFor(record.CurrentPlan) || recipe.SubtitleSource != playback.SubtitleSourceDownloadedV3 || recipe.DownloadedSubtitleID <= 0 {
		return false
	}
	requested := trackIdentityIndexV3(&playback.TrackIdentityV3{ID: request.SubtitleTrackID, Index: request.SubtitleTrackIndex}, file, "subtitle")
	if requested < 0 || requested != trackIdentityIndexV3(record.CurrentPlan.SelectedTracks.Subtitle, file, "subtitle") {
		return false
	}
	downloaded, err := h.SubtitleRepo.ListDownloadedSubtitles(ctx, file.ID)
	if err != nil {
		return false
	}
	index := sameFileSubtitleIndexV3(playback.DesiredSubtitleTrackV3{
		Source: playback.SubtitleSourceDownloadedV3, DownloadedSubtitleID: recipe.DownloadedSubtitleID,
	}, file, downloaded)
	if index < 0 {
		request.SubtitleTrackIndex = nil
		request.SubtitleTrackID = ""
		return true
	}
	if index == requested {
		return false
	}
	request.SubtitleTrackIndex = &index
	request.SubtitleTrackID = playback.TrackIDV3(file.ID, "subtitle", index)
	return false
}

func sameSelectedTracksV3(left, right playback.SelectedTracksV3) bool {
	return sameTrackIdentityV3(left.Audio, right.Audio) && sameTrackIdentityV3(left.Subtitle, right.Subtitle)
}

func sameTrackIdentityV3(left, right *playback.TrackIdentityV3) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.ID == right.ID && optionalIntEqualV3(left.Index, right.Index)
}

func copyOptionalIntV3(value *int) *int {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func optionalPositiveIntV3(value *int) int {
	if value == nil || *value <= 0 {
		return 0
	}
	return *value
}

func bandwidthEstimateRelaxedV3(previous, next *int) bool {
	prev := optionalPositiveIntV3(previous)
	if prev == 0 {
		return false
	}
	curr := optionalPositiveIntV3(next)
	return curr == 0 || curr > prev
}

func qualityIntentChangedV3(req playback.ReplanRequestV3, start playback.StartRequestV3, effectiveFileID, requestedFileID int) bool {
	nextQuality, _ := playback.NormalizeQualityV3(req.QualityPreference)
	if nextQuality != start.QualityPreference ||
		optionalPositiveIntV3(req.BandwidthCapKbps) != optionalPositiveIntV3(start.BandwidthCapKbps) ||
		req.LearnedLimit == playback.LearnedLimitClearV3 {
		return true
	}
	if bandwidthEstimateRelaxedV3(start.BandwidthEstimateKbps, req.BandwidthEstimateKbps) {
		return true
	}
	return nextQuality == playback.QualityAutoV3 &&
		optionalPositiveIntV3(req.BandwidthEstimateKbps) == 0 &&
		effectiveFileID != requestedFileID
}

// lowerVersionV3 finds the version that serves lower qualities of a 4K
// version when 4K transcoding is disabled or the server prefers transcoding a
// lower version: the first non-4K candidate in the alternate-version fallback
// order, the one that fallback adopts when a lower quality refuses the 4K
// source. It reads stored metadata only; the menu is built on every start and
// must not pay for probes. Nil when the policy transcodes the 4K source, the
// request pins its version, or the item has no lower version.
func (h *PlaybackHandler) lowerVersionV3(ctx context.Context, req playback.StartRequestV3, base *models.MediaFile, settings playback.PlannerSettingsV3, filter catalog.AccessFilter) *playback.LowerVersionV3 {
	transcodes4K := settings.Allow4KTranscode && !settings.PreferLowerVersionTranscode
	if base == nil || transcodes4K || !settings.TranscodeEnabled || !req.AllowsAlternateVersions() || !playback.Is4KMediaFileV3(base) {
		return nil
	}
	alternates, err := h.findAlternateFiles(ctx, base, filter)
	if err != nil {
		return nil
	}
	for _, alternate := range alternates {
		// A part of a multi-part version falls back only to the same part.
		// These rows are not probed, so only a known duration can rule one out.
		if (base.PresentationPartTotal > 1 && alternate.PresentationPartIndex != base.PresentationPartIndex) ||
			(alternate.Duration > 0 && (multipartSeekPastEnd(alternate, req.StartPosition) || !fillsSlotV3(req, base, alternate))) {
			continue
		}
		if playback.Is4KMediaFileV3(alternate) {
			// Candidates are ordered non-4K first; the rest are 4K too.
			return nil
		}
		return &playback.LowerVersionV3{
			Requested: playback.SourceDescriptorFromFileV3(base, 0),
			Lower:     playback.SourceDescriptorFromFileV3(alternate, 0),
		}
	}
	return nil
}

// lowerVersionForFileV3 is the lower version for a plan of file. When the
// alternate-version fallback plays a lower version other than the first one,
// that plan's menu describes the version it plays, with the probed metadata
// the fallback just read.
func lowerVersionForFileV3(lower *playback.LowerVersionV3, file *models.MediaFile) *playback.LowerVersionV3 {
	if lower == nil || file == nil || playback.Is4KMediaFileV3(file) {
		return lower
	}
	return &playback.LowerVersionV3{Requested: lower.Requested, Lower: playback.SourceDescriptorFromFileV3(file, 0)}
}

// planWithoutSubtitleV3 plans input's file again with the selected subtitle
// cleared. It returns nil unless that plan can run: a progressive remux this
// attempt cannot reach must escalate here, because the caller drops a sibling
// that already plays in favor of the result.
func (h *PlaybackHandler) planWithoutSubtitleV3(ctx context.Context, input playback.PlannerInputV3) *alternateCandidateV3 {
	input.Request.SubtitleTrackID, input.Request.SubtitleTrackIndex = "", nil
	result, toneMapErr := h.planPlaybackWithCapabilitiesV3(ctx, input)
	if result.Terminal != nil {
		return nil
	}
	result, escalateErr := h.escalateRefusedProgressiveRemuxV3(ctx, headerAuthenticatedMediaV3(input.Request.ClientFeatures), func() playback.PlannerInputV3 { return input }, result)
	if escalateErr != nil {
		return nil
	}
	return &alternateCandidateV3{file: input.EffectiveFile, request: input.Request, audioIndex: input.AudioTrackIndex, result: result, toneMapErr: toneMapErr}
}

// alternateCandidateV3 is a planned alternate version held back while the
// fallback loop looks for a better one.
type alternateCandidateV3 struct {
	file       *models.MediaFile
	request    playback.StartRequestV3
	audioIndex int
	result     playback.PlannerResultV3
	toneMapErr error

	replacedConversion *alternateCandidateV3
}

// appendWarningOnceV3 adds warning unless one with the same code is already
// present, so a subtitle dropped by both the version remap and the planner's
// policy fallback is reported once.
func appendWarningOnceV3(warnings []playback.DegradationWarningV3, warning playback.DegradationWarningV3) []playback.DegradationWarningV3 {
	if slices.ContainsFunc(warnings, func(existing playback.DegradationWarningV3) bool { return existing.Code == warning.Code }) {
		return warnings
	}
	return append(warnings, warning)
}

func replanAllowsAlternateFileV3(operation playback.ReplanOperationV3) bool {
	switch operation {
	case playback.ReplanOperationFailureRecoveryV3, playback.ReplanOperationQualityChangeV3, playback.ReplanOperationOutputChangeV3, playback.ReplanOperationTrackChangeV3:
		// Quality, output, and track changes can make another version the only
		// viable route. In particular, a bitmap subtitle can require video burn-in
		// that an HDR source cannot support while an SDR alternate can. The
		// subtitle identity is remapped before the alternate is adopted; seek-only
		// operations remain pinned to the mounted source.
		return true
	default:
		return false
	}
}

// A canceled request must give up its slot even while a previous replan
// still owns the session. Count both owners and waiters until they leave.
func (h *PlaybackHandler) lockReplanV3(ctx context.Context, sessionID string) (func(), error) {
	h.v3ReplanMu.Lock()
	if h.v3ReplanLocks == nil {
		h.v3ReplanLocks = make(map[string]*v3ReplanLock)
	}
	entry := h.v3ReplanLocks[sessionID]
	if entry == nil {
		entry = &v3ReplanLock{gate: semaphore.NewWeighted(1)}
		h.v3ReplanLocks[sessionID] = entry
	}
	entry.refs++
	h.v3ReplanMu.Unlock()
	unref := func() {
		h.v3ReplanMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(h.v3ReplanLocks, sessionID)
		}
		h.v3ReplanMu.Unlock()
	}
	if err := entry.gate.Acquire(ctx, 1); err != nil {
		unref()
		return nil, err
	}
	return func() {
		entry.gate.Release(1)
		unref()
	}, nil
}

// maxConcurrentReplansV3 bounds simultaneous replan executions. Each replan
// pins one pooled DB connection for its advisory session lock while issuing
// further store queries from the same pool; without a bound, a recovery storm
// (a transcode node dying with dozens of active sessions) turns every pool
// connection into a lock holder and the inner queries deadlock against them.
const maxConcurrentReplansV3 = 8

// sessionLockCapacityAdvisorV3 lets a plan store cap replan concurrency below
// the fixed default when its own connection budget is smaller; a pool sized at
// or below the default would otherwise let lock holders starve the inner
// store queries that must complete before any lock is released.
type sessionLockCapacityAdvisorV3 interface {
	SessionLockCapacity() int
}

// acquireReplanSlotV3 blocks until a replan slot frees or the request context
// is cancelled; excess replans queue here holding no DB resources at all.
func (h *PlaybackHandler) acquireReplanSlotV3(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.v3ReplanSlotsOnce.Do(func() {
		capacity := maxConcurrentReplansV3
		if advisor, ok := h.PlanStoreV3.(sessionLockCapacityAdvisorV3); ok {
			if advised := advisor.SessionLockCapacity(); advised > 0 && advised < capacity {
				capacity = advised
			}
		}
		h.v3ReplanSlots = make(chan struct{}, capacity)
	})
	select {
	case h.v3ReplanSlots <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-h.v3ReplanSlots }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func terminalStartRouteEventV3(event playback.RouteEventV3) bool {
	return event.Event == playback.RouteEventTerminalV3 &&
		event.SessionID == "" && event.PlanID == "" &&
		event.PlanAttemptID == "" && event.PlanAttemptKey == ""
}

// StartV3Maintenance expires cached signed responses, old telemetry and
// connection observations past their retention on the application lifecycle
// rather than on latency-sensitive playback requests.
func (h *PlaybackHandler) StartV3Maintenance(ctx context.Context) {
	if h == nil || h.PlanStoreV3 == nil || ctx == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				// Each job gets its own deadline, so a plan-outcome backlog that
				// uses up the store's cleanup cannot skip connection retention.
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if _, err := h.PlanStoreV3.CleanupExpired(cleanupCtx, now); err != nil {
					slog.Warn("playback v3 cleanup failed", "error", err)
				}
				cancel()
				retentionCtx, cancelRetention := context.WithTimeout(context.Background(), 30*time.Second)
				if err := h.Connections.Cleanup(retentionCtx); err != nil {
					slog.WarnContext(retentionCtx, "playback connection retention failed", "error", err)
				}
				cancelRetention()
			}
		}
	}()
}

func (h *PlaybackHandler) allowRouteEventV3(userID int, attemptID string) bool {
	attemptKey := fmt.Sprintf("attempt:%d:%s", userID, attemptID)
	userKey := fmt.Sprintf("user:%d", userID)
	now := time.Now()
	h.v3EventRateMu.Lock()
	defer h.v3EventRateMu.Unlock()
	if h.v3EventRates == nil {
		h.v3EventRates = make(map[string]v3EventRate)
	}
	attemptEntry := h.v3EventRates[attemptKey]
	if attemptEntry.windowStart.IsZero() || now.Sub(attemptEntry.windowStart) >= time.Minute {
		attemptEntry = v3EventRate{windowStart: now}
	}
	userEntry := h.v3EventRates[userKey]
	if userEntry.windowStart.IsZero() || now.Sub(userEntry.windowStart) >= time.Minute {
		userEntry = v3EventRate{windowStart: now}
	}
	if attemptEntry.count >= 120 || userEntry.count >= 600 {
		return false
	}
	attemptEntry.count++
	userEntry.count++
	h.v3EventRates[attemptKey] = attemptEntry
	h.v3EventRates[userKey] = userEntry
	if len(h.v3EventRates) > 10_000 {
		for candidate, value := range h.v3EventRates {
			if now.Sub(value.windowStart) > 2*time.Minute {
				delete(h.v3EventRates, candidate)
			}
		}
	}
	return true
}

func (h *PlaybackHandler) enqueueRouteEventV3(event playback.RouteEventRecordV3) {
	if h == nil || h.PlanStoreV3 == nil {
		return
	}
	h.v3EventOnce.Do(func() {
		h.v3EventQueue = make(chan playback.RouteEventRecordV3, 512)
		// The store is captured with the queue rather than read per event. The
		// goroutine below outlives the request that started it, so re-reading
		// the field would be an unsynchronized read of handler state — harmless
		// in production, where the router wires PlanStoreV3 once before serving,
		// and a real data race against any caller that replaces it afterwards.
		// Capturing also matches what the queue is: work batched for the store
		// that existed when it was created.
		store := h.PlanStoreV3
		connections := h.Connections
		go func() {
			for value := range h.v3EventQueue {
				recordRouteEventV3(store, value, connections)
			}
		}()
	})
	select {
	case h.v3EventQueue <- event:
	default:
		if event.EventPersisted {
			// Its event_id is already committed, so a retry would stop at the
			// dedup: finish the event here rather than lose its summary.
			recordRouteEventV3(h.PlanStoreV3, event, h.Connections)
			return
		}
		slog.Warn("playback route event dropped", "event", event.Event, "playback_attempt_id", event.PlaybackAttemptID)
		if _, carriesEvidence := playback.PlanOutcomeFromRouteEvent(event); carriesEvidence {
			playback.RecordEvidenceLost(playback.EvidenceLostQueueFull)
		}
	}
}

// planDeliveryLookupTimeout bounds the lookup that labels a plan summary's
// metrics, inside the route event write's own two seconds.
const planDeliveryLookupTimeout = 500 * time.Millisecond

// recordRouteEventV3 writes one queued route event and feeds the metrics
// derived from it; a plan summary also becomes its connection's latest. Only a
// newly inserted row is observed: a v2 retry after a lost 202 reuses its
// event_id and must not be counted twice.
func recordRouteEventV3(store playback.PlanStoreV3, event playback.RouteEventRecordV3, connections *connectionstore.Store) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	inserted := event.EventPersisted
	if !inserted {
		var err error
		inserted, err = store.RecordRouteEvent(ctx, event)
		if err != nil {
			slog.Warn("playback route event write failed", "error", err, "event", event.Event)
			if _, carriesEvidence := playback.PlanOutcomeFromRouteEvent(event); carriesEvidence {
				playback.RecordEvidenceLost(playback.EvidenceLostEventWriteFailed)
			}
			return
		}
	}
	if inserted {
		if lookup, ok := store.(interface {
			PlanDelivery(context.Context, string, string) (string, error)
		}); ok && event.Event == playback.RouteEventPlanSummaryV3 {
			// The delivery only labels the summary's metrics; without it they
			// count under "unknown". It gets a short budget of its own, so a
			// slow lookup cannot starve the summary and sample writes below.
			lookupCtx, cancelLookup := context.WithTimeout(ctx, planDeliveryLookupTimeout)
			var err error
			event.Delivery, err = lookup.PlanDelivery(lookupCtx, event.PlaybackAttemptID, event.PlanID)
			cancelLookup()
			if err != nil {
				slog.Warn("playback plan delivery lookup failed", "error", err)
			}
		}
		playback.ObserveStoredRouteEvent(event)
		if event.Event == playback.RouteEventPlanSummaryV3 {
			summary := connectionstore.PlanSummary{PlanID: event.PlanID, ReportedAt: event.ReceivedAt, Diagnostics: event.Diagnostics}
			if err := connections.ReportSummary(ctx, event.UserID, event.ConnectionDeviceID, event.ConnectionKey, summary); err != nil {
				slog.Warn("playback connection summary write failed", "error", err)
			}
			if !event.SampleApplied {
				if kbps, ok := playbackThroughputKbpsV3(event.Diagnostics); ok {
					if err := connections.ReportSample(ctx, event.UserID, event.ConnectionDeviceID, event.ConnectionKey, kbps, event.SampleLifetime, event.ObservedAt); err != nil {
						slog.Warn("playback connection sample write failed", "error", err)
					}
				}
			}
			if !event.RecoveryApplied && event.RecoveryHeadroomKbps > 0 {
				if err := connections.ReportPlaybackRecovery(ctx, event.UserID, event.ConnectionDeviceID, event.ConnectionKey, event.RecoveryHeadroomKbps, event.RecoveryCleanPlayed, event.RecoveryTargetKbps, event.RecoveryCleanEndAt); err != nil {
					slog.Warn("playback connection recovery retry failed", "error", err)
				}
			}
		}
		foldPlanOutcomeV3(store, event)
	}
}

// planOutcomeFoldTimeout bounds the plan outcome fold. The fold runs last and
// on a context of its own: the raw write and the lookups above may have used
// up the two seconds they share, and the fold must neither wait on them nor
// hold the queue behind a slow statement.
const planOutcomeFoldTimeout = time.Second

// foldPlanOutcomeV3 merges a newly stored route event into its plan's outcome
// row for the admin Problems view. A failure loses only that evidence: it logs
// and counts, and the raw row, the metrics and the Auto-planning sample the
// event already fed stay.
func foldPlanOutcomeV3(store playback.PlanStoreV3, event playback.RouteEventRecordV3) {
	outcome, ok := playback.PlanOutcomeFromRouteEvent(event)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), planOutcomeFoldTimeout)
	defer cancel()
	if err := store.RecordPlanOutcome(ctx, outcome); err != nil {
		slog.Warn("playback plan outcome fold failed", "error", err, "event", event.Event)
		playback.RecordEvidenceLost(playback.EvidenceLostFoldFailed)
	}
}

// plannerSettingsV3 reads the live settings used by capability discovery,
// where failures intentionally degrade to an omitted capability in a 200.
func (h *PlaybackHandler) plannerSettingsV3(ctx context.Context) playback.PlannerSettingsV3 {
	settings, _ := h.plannerSettingsV3Result(ctx)
	return settings
}

type serverSettingsBatchGetter interface {
	GetMany(ctx context.Context, keys ...string) (map[string]string, error)
}

// plannerSettingsV3Result reads the live settings used for an actual planning
// decision. Callers must not persist a policy terminal when the store is down.
func (h *PlaybackHandler) plannerSettingsV3Result(ctx context.Context) (settings playback.PlannerSettingsV3, err error) {
	settings.TranscodeEnabled = h.playbackConfig().TranscodeEnabled
	viewerTranscode := h.viewerTranscodeDisabledV3(ctx)
	defer func() {
		disabled := <-viewerTranscode
		settings.ViewerTranscodeDisabled, settings.ViewerAudioTranscodeDisabled = disabled.video, disabled.audio
	}()
	if h.SettingsRepo != nil {
		keys := [...]string{
			config.Allow4KTranscodeSettingKey,
			config.PlaybackTranscodeHardwareToneMapSettingKey,
			config.PlaybackTranscodeSoftwareToneMapSettingKey,
			config.PlaybackAllowHEVCEncodingSettingKey,
			config.PlaybackPreferLowerVersionTranscodeSettingKey,
		}
		var values [5]string
		if batch, ok := h.SettingsRepo.(serverSettingsBatchGetter); ok {
			loaded, batchErr := batch.GetMany(ctx, keys[:]...)
			if batchErr != nil {
				return settings, fmt.Errorf("load planner settings: %w", batchErr)
			}
			for index, key := range keys {
				values[index] = loaded[key]
			}
		} else {
			var errs [5]error
			var group sync.WaitGroup
			group.Add(len(keys))
			for index, key := range keys {
				go func() {
					defer group.Done()
					values[index], errs[index] = h.SettingsRepo.Get(ctx, key)
				}()
			}
			group.Wait()
			if errs[0] != nil {
				return settings, fmt.Errorf("load 4K transcode setting: %w", errs[0])
			}
			if errs[1] != nil {
				return settings, fmt.Errorf("load hardware tone-map setting: %w", errs[1])
			}
			if errs[2] != nil {
				return settings, fmt.Errorf("load software tone-map setting: %w", errs[2])
			}
			if errs[3] != nil {
				return settings, fmt.Errorf("load HEVC encoding setting: %w", errs[3])
			}
			if errs[4] != nil {
				return settings, fmt.Errorf("load lower-version transcode setting: %w", errs[4])
			}
		}
		settings.Allow4KTranscode = config.AdminSettingEnabled(keys[0], values[0])
		settings.HardwareToneMapEnabled = config.AdminSettingEnabled(keys[1], values[1])
		settings.SoftwareToneMapEnabled = config.AdminSettingEnabled(keys[2], values[2])
		settings.AllowHEVCEncoding = config.AdminSettingEnabled(keys[3], values[3])
		settings.PreferLowerVersionTranscode = config.AdminSettingEnabled(keys[4], values[4])
	}
	return settings, nil
}

type viewerLimitsReaderV3 interface {
	LimitsForUser(ctx context.Context, userID int) (playback.SessionLimits, error)
}

// viewerTranscodeV3 is what session admission would refuse the requesting
// account: a video transcode, and an audio conversion.
type viewerTranscodeV3 struct {
	video, audio bool
}

// viewerTranscodeDisabledV3 looks up, concurrently with the server settings,
// whether the requesting account may start a video transcode or convert audio.
// Admission is the authority, and refuses an audio conversion only when video
// transcoding is off too. A failed lookup plans as though the account may
// transcode: the quality ladder stays advertised, and a version that needs a
// conversion is not passed over for one that plays as it is, so admission
// refuses it.
func (h *PlaybackHandler) viewerTranscodeDisabledV3(ctx context.Context) <-chan viewerTranscodeV3 {
	result := make(chan viewerTranscodeV3, 1)
	userID := apimw.GetUserID(ctx)
	reader, ok := h.sessionMgr.(viewerLimitsReaderV3)
	if userID <= 0 || !ok {
		result <- viewerTranscodeV3{}
		return result
	}
	go func() {
		limits, err := reader.LimitsForUser(ctx, userID)
		// A start that returned early cancels this read; that is not a failure.
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "load viewer playback limits for planning", "component", "playback", "user_id", userID, "error", err)
		}
		if err != nil {
			result <- viewerTranscodeV3{}
			return
		}
		result <- viewerTranscodeV3{video: limits.TranscodingDisabled, audio: limits.TranscodingDisabled && limits.AudioTranscodingDisabled}
	}()
	return result
}

// resolveV3AudioIndex returns the audio index to play, whether the requested
// selection had to be degraded to get there, and an error only when the request
// itself is malformed.
func resolveV3AudioIndex(file *models.MediaFile, trackID string, fallback *int) (int, bool, error) {
	index := 0
	if trackID != "" {
		fileID, kind, ordinal, ok := playback.ParseTrackIDV3(trackID)
		if !ok || kind != "audio" || file == nil || fileID != file.ID {
			// A malformed identity is a client bug, not a content mismatch.
			return 0, false, errors.New("selected audio track identity is invalid")
		}
		index = ordinal
	} else if fallback != nil {
		index = *fallback
	}
	if index < 0 {
		// Request validation rejects this first; a negative index is a client
		// bug, not a track the file lacks.
		return 0, false, errors.New("selected audio track index is invalid")
	}
	if file == nil || len(file.AudioTracks) == 0 {
		return 0, index != 0, nil
	}
	if index >= len(file.AudioTracks) {
		// A carried-over selection that does not exist on this file is not a
		// reason to refuse playback. The commonest source is the next episode
		// in a series having a different track layout to the one the viewer
		// chose on, and failing there means a dead screen and a manual replay.
		// Fall back to the file's own default and say so in the plan.
		return normalizeAudioTrackIndex(file, index), true, nil
	}
	return index, false, nil
}

// remapAudioIndexV3 rebinds an audio ordinal chosen on source to the closest
// track on target. An ordinal means nothing on another file: the same
// position can hold another language once codecs, layouts or order differ.
func remapAudioIndexV3(source, target *models.MediaFile, index int) int {
	if source == nil || target == nil || index < 0 || index >= len(source.AudioTracks) {
		return normalizeAudioTrackIndex(target, index)
	}
	if source.ID == target.ID || len(target.AudioTracks) == 0 {
		return normalizeAudioTrackIndex(target, index)
	}
	return playback.MatchAudioTrackAcrossVersions(source.AudioTracks, target.AudioTracks, index)
}

// remapAudioSelectionV3 rebinds the request's audio selection when the
// effective media file changes. ID-only selections are equally file-bound:
// the stale ID would be rejected against the new file's track list
// downstream, so derive the source index from it and remap like any other.
func remapAudioSelectionV3(source, target *models.MediaFile, request *playback.StartRequestV3) error {
	if request == nil || source == nil || target == nil || source.ID == target.ID {
		return nil
	}
	if request.AudioTrackIndex == nil {
		if request.AudioTrackID == "" {
			return nil
		}
		fileID, kind, ordinal, ok := playback.ParseTrackIDV3(request.AudioTrackID)
		if !ok || kind != "audio" || fileID != source.ID {
			return errors.New("The selected audio track identity is invalid for the source file.")
		}
		request.AudioTrackIndex = &ordinal
	}
	remapped := remapAudioIndexV3(source, target, *request.AudioTrackIndex)
	request.AudioTrackIndex = &remapped
	request.AudioTrackID = playback.TrackIDV3(target.ID, "audio", remapped)
	return nil
}

// remapSubtitleSelectionV3 rebases a subtitle selection onto the file that will
// actually be played. It reports whether the selection had to be dropped, and
// errors only when the request itself is malformed.
func (h *PlaybackHandler) remapSubtitleSelectionV3(ctx context.Context, source, target *models.MediaFile, request *playback.StartRequestV3) (bool, error) {
	if request == nil || source == nil || target == nil || source.ID == target.ID {
		return false, nil
	}
	if request.SubtitleTrackIndex == nil {
		// ID-only selections are equally file-bound: the stale ID would be
		// parsed against the alternate file's track list downstream, so
		// derive the source index from it and remap like any other.
		if request.SubtitleTrackID == "" {
			return false, nil
		}
		fileID, kind, ordinal, ok := playback.ParseTrackIDV3(request.SubtitleTrackID)
		if !ok || kind != "subtitle" || fileID != source.ID {
			return false, errors.New("selected subtitle track identity is invalid for the source file")
		}
		request.SubtitleTrackIndex = &ordinal
	}
	index := *request.SubtitleTrackIndex
	if index < 0 {
		return false, errors.New("selected subtitle track index is invalid")
	}
	want, err := h.desiredSubtitleFromFileV3(ctx, source, index)
	if err != nil {
		return false, err
	}
	targetIndex := -1
	if want != nil {
		if targetIndex, err = h.resolveDesiredSubtitleV3(ctx, *want, target); err != nil {
			return false, err
		}
	}
	if targetIndex < 0 {
		// No equivalent on the file we are actually going to play. Subtitles
		// are an enhancement; refusing the start over one is disproportionate,
		// and it is what made a missing track on the next episode surface as a
		// dead screen the viewer had to replay out of. Clear the selection —
		// the planner then starts with subtitles off — and report it.
		request.SubtitleTrackIndex = nil
		request.SubtitleTrackID = ""
		return true, nil
	}
	request.SubtitleTrackIndex = &targetIndex
	request.SubtitleTrackID = playback.TrackIDV3(target.ID, "subtitle", targetIndex)
	return false, nil
}

// subtitleVariantIndexV3 returns the combined index of the one deliverable
// external or embedded subtitle in file with the given language and forced/SDH
// flags, whatever its format, or -1. Several such tracks (main dialog and
// commentary, say) are narrowed by title; a match that stays ambiguous is not
// treated as the same selection.
// displayedSubtitleTitleV3 is the title the subtitle inventory shows a
// viewer: the stored title, else the container's embedded one.
func displayedSubtitleTitleV3(title, embeddedTitle string) string {
	if strings.TrimSpace(title) != "" {
		return title
	}
	return embeddedTitle
}

func subtitleVariantIndexV3(file *models.MediaFile, language, title string, forced, hearingImpaired bool) int {
	type candidate struct {
		index int
		title string
	}
	var candidates []candidate
	for i, track := range file.ExternalSubtitles {
		// The policy burns in embedded bitmaps only and serves no external
		// bitmap sidecar, so an external candidate must be text.
		if strings.EqualFold(track.Language, language) && track.Forced == forced && track.HearingImpaired == hearingImpaired && playback.SubtitleFormatDeliverableV3(track.Format) && !playback.NeedsBurnIn(track.Format) {
			candidates = append(candidates, candidate{index: i, title: displayedSubtitleTitleV3(track.Title, track.EmbeddedTitle)})
		}
	}
	for i, track := range file.SubtitleTracks {
		if strings.EqualFold(track.Language, language) && track.Forced == forced && track.HearingImpaired == hearingImpaired && playback.SubtitleFormatDeliverableV3(track.Codec) {
			candidates = append(candidates, candidate{index: len(file.ExternalSubtitles) + i, title: displayedSubtitleTitleV3(track.Title, track.EmbeddedTitle)})
		}
	}
	if len(candidates) == 1 {
		return candidates[0].index
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return -1
	}
	match := -1
	for _, c := range candidates {
		if strings.EqualFold(strings.TrimSpace(c.title), title) {
			if match >= 0 {
				return -1
			}
			match = c.index
		}
	}
	return match
}

// sessionStartErrorV3 maps an admission refusal onto a client-visible terminal.
//
// The per-account caps do not share capacity_unavailable with the node-capacity
// refusals: the server has room, this account has used its allowance, and the
// viewer has to act rather than wait. Native clients show the message as
// written, so it must make sense to a viewer who has never heard of a
// transcode. Paused sessions count toward both caps, so the message names them.
// Both stay retryable: once the other session ends, a fresh playback attempt
// succeeds. The same playback_attempt_id replays this stored terminal.
func sessionStartErrorV3(err error) *transportErrorV3 {
	switch {
	case errors.Is(err, playback.ErrTooManyStreams):
		return &transportErrorV3{reason: "stream_limit_reached", message: "Your account is already playing as many videos at once as it's allowed to. Stop anything else playing or paused on your account, then try again.", retryable: true}
	case errors.Is(err, playback.ErrTooManyTranscodes):
		return &transportErrorV3{reason: transcodeLimitReachedReasonV3, message: "This video needs to be converted to play on this device, but your account is already converting as many videos as it's allowed to. Stop anything else playing or paused on your account, then try again. Videos that don't need converting will still play.", retryable: true}
	case errors.Is(err, playback.ErrAudioTranscodingDisabled):
		return &transportErrorV3{reason: audioTranscodingDisabledReasonV3, message: playback.TerminalAudioTranscodingDisabledMessageV3}
	case errors.Is(err, playback.ErrTranscodingDisabled):
		return &transportErrorV3{reason: transcodingDisabledReasonV3, message: "The selected server adaptation is disabled."}
	case errors.Is(err, playback.ErrPlaybackNotAllowed):
		return &transportErrorV3{reason: "policy_denied", message: "Playback is denied by server policy."}
	default:
		transient := pgfault.Transient(err)
		return &transportErrorV3{reason: "internal_error", message: "Failed to start the playback session.", retryable: transient, dependencyUnavailable: transient, cause: err}
	}
}

// startRefusalSubjectV3 is what a refused start's row records about the ask:
// the client that made it and the catalog item it was for. The rest of the row
// comes from the start request and the refusal itself.
type startRefusalSubjectV3 struct {
	client            playback.ClientInfo
	mediaItemID       string
	settingsDependent bool
}

// startRefusalWriteTimeout bounds a refusal row's insert, which runs on the
// request path of a start that is already refused.
const startRefusalWriteTimeout = time.Second

// recordStartRefusalV3 stores one row for a start the server refused after it
// saved the attempt. The insert runs on its own short context and can only be
// lost: a failure logs and counts, and never changes the start's answer.
func (h *PlaybackHandler) recordStartRefusalV3(ctx context.Context, userID int, profileID string, req playback.StartRequestV3, requestedFileID, effectiveFileID int, subject startRefusalSubjectV3, reason string) {
	fileID := effectiveFileID
	if fileID == 0 {
		fileID = requestedFileID
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), startRefusalWriteTimeout)
	defer cancel()
	err := h.PlanStoreV3.RecordStartRefusal(ctx, playback.StartRefusalV3{
		UserID:            userID,
		ProfileID:         profileID,
		MediaItemID:       subject.mediaItemID,
		SettingsDependent: subject.settingsDependent,
		MediaFileID:       fileID,
		Reason:            reason,
		ClientName:        subject.client.Name,
		ClientVersion:     subject.client.Version,
		ClientBuild:       subject.client.Build,
		DevicePlatform:    subject.client.DevicePlatform,
		DeviceModel:       req.ClientPlaybackContext.Device.Model,
	})
	if err != nil {
		slog.WarnContext(ctx, "playback start refusal write failed", "error", err, "reason", reason, "playback_attempt_id", req.PlaybackAttemptID)
		playback.RecordEvidenceLost(playback.EvidenceLostRefusalWriteFailed)
	}
}

func (h *PlaybackHandler) persistTerminalStartDecisionV3(ctx context.Context, userID int, profileID string, req playback.StartRequestV3, requestDigests playbackStartRequestDigestsV3, requestedFileID, effectiveFileID int, subject startRefusalSubjectV3, response playback.DecisionResponseV3) (playback.DecisionResponseV3, error) {
	record := playback.AttemptRecordV3{
		PlaybackAttemptID:    req.PlaybackAttemptID,
		UserID:               userID,
		ProfileID:            profileID,
		RequestedMediaFileID: requestedFileID,
		EffectiveMediaFileID: effectiveFileID,
		NormalizedRequest:    req,
		ServerBitrateCapKbps: serverBitrateCapV3(ctx),
		StartResponse:        response,
		RequestDigest:        requestDigests.current,
		ExpiresAt:            time.Now().Add(playback.MaxTokenTTL),
	}
	if err := h.PlanStoreV3.SaveAttempt(ctx, record); err == nil {
		// Only the request whose own save stored the refusal records it; a
		// replay below, or a lost race, belongs to the first request.
		if response.Terminal != nil {
			h.recordStartRefusalV3(ctx, userID, profileID, req, requestedFileID, effectiveFileID, subject, response.Terminal.Reason)
		}
		return response, nil
	} else if !errors.Is(err, playback.ErrPlaybackAttemptExistsV3) && !errors.Is(err, playback.ErrIdempotencyKeyReusedV3) {
		return playback.DecisionResponseV3{}, err
	}

	existing, err := h.PlanStoreV3.GetAttemptByPlaybackAttemptID(ctx, req.PlaybackAttemptID)
	if err != nil {
		return playback.DecisionResponseV3{}, err
	}
	if existing.UserID != userID || existing.ProfileID != profileID ||
		existing.RequestedMediaFileID != requestedFileID || !requestDigests.matches(existing.RequestDigest) {
		return playback.DecisionResponseV3{}, playback.ErrIdempotencyKeyReusedV3
	}
	// A publication failure can leave a durable attempt whose session was
	// aborted. A terminal-save collision must not resurrect that playable plan.
	if existing.SessionID != "" {
		if _, err := h.sessionMgr.GetSession(existing.SessionID); err != nil {
			return playback.NewTerminalResponseV3(terminalSessionExpiredV3, "The playback session for this attempt has ended.", true), nil //nolint:nilerr // Expiration is a successful terminal protocol response.
		}
	}
	return h.gateReplayV3(ctx, userID, decisionResponseFromAttemptV3(existing))
}

func (h *PlaybackHandler) startFailureDecisionV3(ctx context.Context, userID int, profileID string, req playback.StartRequestV3, requestDigests playbackStartRequestDigestsV3, requestedFileID, effectiveFileID int, subject startRefusalSubjectV3, failure *transportErrorV3) (playback.DecisionResponseV3, error) {
	response := playback.NewTerminalResponseV3(failure.reason, failure.message, failure.retryable)
	return h.persistTerminalStartDecisionV3(ctx, userID, profileID, req, requestDigests, requestedFileID, effectiveFileID, subject, response)
}

// refuseStartV3 answers a start that failed: the 503 for a failure whose cause
// is a dependency that is temporarily down, with no decision stored, or else the
// stored terminal decision.
func (h *PlaybackHandler) refuseStartV3(ctx context.Context, userID int, profileID string, req playback.StartRequestV3, requestDigests playbackStartRequestDigestsV3, requestedFileID, effectiveFileID int, subject startRefusalSubjectV3, failure *transportErrorV3) (playback.DecisionResponseV3, error) {
	if failure.dependencyUnavailable {
		return playback.DecisionResponseV3{}, dependencyUnavailableErrorV3(failure.message)
	}
	if failure.attemptPersisted {
		// The start's own attempt row is already saved, so the terminal save
		// below collides with it and records nothing; the refusal is written
		// here, with the transport's reason and not the replayed
		// session_expired.
		h.recordStartRefusalV3(ctx, userID, profileID, req, requestedFileID, effectiveFileID, subject, failure.reason)
	}
	response, err := h.startFailureDecisionV3(ctx, userID, profileID, req, requestDigests, requestedFileID, effectiveFileID, subject, failure)
	if err != nil {
		return playback.DecisionResponseV3{}, playbackPersistenceOperationError(err)
	}
	return response, nil
}

func decisionResponseFromAttemptV3(record *playback.AttemptRecordV3) playback.DecisionResponseV3 {
	if record == nil {
		return playback.DecisionResponseV3{}
	}
	if record.StartResponse.Outcome != "" || record.StartResponse.Terminal != nil || record.StartResponse.PlaybackPlan != nil {
		return normalizeDecisionResponseV3(record.StartResponse)
	}
	plan := record.CurrentPlan
	if plan.AppliedQuirks == nil {
		plan.AppliedQuirks = []playback.AppliedQuirkV3{}
	}
	if plan.RuntimeCorrections == nil {
		plan.RuntimeCorrections = []string{}
	}
	return normalizeDecisionResponseV3(playback.DecisionResponseV3{ProtocolVersion: playback.ProtocolV3, ServerFeatures: playback.ServerFeaturesV3(), Outcome: playback.OutcomePlayableV3, SessionID: record.SessionID, PlaybackPlan: &plan})
}

func normalizeDecisionResponseV3(response playback.DecisionResponseV3) playback.DecisionResponseV3 {
	if response.ServerFeatures == nil {
		response.ServerFeatures = playback.ServerFeaturesV3()
	}
	if response.PlaybackPlan == nil {
		return response
	}
	plan := response.PlaybackPlan
	if plan.Stream.Headers == nil {
		plan.Stream.Headers = map[string]string{}
	}
	if plan.Transformations == nil {
		plan.Transformations = []playback.TransformationV3{}
	}
	if plan.AppliedQuirks == nil {
		plan.AppliedQuirks = []playback.AppliedQuirkV3{}
	}
	if plan.RuntimeCorrections == nil {
		plan.RuntimeCorrections = []string{}
	}
	if plan.AvailableQualities == nil {
		plan.AvailableQualities = []playback.AvailableQualityV3{}
	}
	if plan.DegradationWarnings == nil {
		plan.DegradationWarnings = []playback.DegradationWarningV3{}
	}
	if plan.Subtitle.Inventory == nil {
		plan.Subtitle.Inventory = []playback.SubtitleInventoryItemV3{}
	}
	return response
}

func completedReplanResponseMatchesAttemptV3(raw json.RawMessage, record *playback.AttemptRecordV3) bool {
	if record == nil {
		return false
	}
	var response playback.DecisionResponseV3
	if len(raw) == 0 || json.Unmarshal(raw, &response) != nil {
		return false
	}
	if response.PlaybackPlan == nil {
		// Terminal responses deliberately leave the attempt plan untouched. Their
		// freshness is carried by CurrentReplanRequestID (and its DB trigger).
		return response.Terminal != nil
	}
	if response.SessionID != record.SessionID || response.PlaybackPlan.SessionID != record.SessionID {
		return false
	}
	candidate, candidateErr := json.Marshal(response.PlaybackPlan)
	current, currentErr := json.Marshal(record.CurrentPlan)
	return candidateErr == nil && currentErr == nil && bytes.Equal(candidate, current)
}

func appliedQuirkIDsV3(plan *playback.PlanV3) []string {
	if plan == nil {
		return nil
	}
	result := make([]string, 0, len(plan.AppliedQuirks))
	for _, quirk := range plan.AppliedQuirks {
		result = append(result, quirk.ID)
	}
	return result
}

func appliedQuirkRevisionV3(plan *playback.PlanV3) string {
	if plan == nil || len(plan.AppliedQuirks) == 0 {
		return ""
	}
	return plan.AppliedQuirks[0].RegistryRevision
}

func floatOrZeroHandlerV3(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func intOrZeroHandlerV3(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}
func firstNonEmptyHandlerV3(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
func subtitleMIMEV3(format string) string {
	switch strings.ToLower(format) {
	case "ass", "ssa":
		return "text/x-ssa"
	case "srt", "subrip":
		return "application/x-subrip"
	case "pgs", subtitleFormatSUP, subtitleCodecPGSFFmpegV3:
		return "application/octet-stream"
	default:
		return subtitleMIMEVTTV3
	}
}

// forceSubtitleExtensionV3 replaces the URL's sidecar extension. It also drops
// original=1, which only means something on a .srt URL.
func forceSubtitleExtensionV3(rawURL, extension string) string {
	pathPart, query, hasQuery := strings.Cut(rawURL, "?")
	if extension != playback.SubtitleExtSRTV3 {
		query = strings.Join(slices.DeleteFunc(strings.Split(query, "&"), func(field string) bool {
			return field == playback.SubtitleOriginalParamV3+"=1"
		}), "&")
		hasQuery = query != ""
	}
	if slash := strings.LastIndex(pathPart, "/"); slash >= 0 {
		if dot := strings.LastIndex(pathPart[slash+1:], "."); dot >= 0 {
			pathPart = pathPart[:slash+1+dot] + extension
		} else {
			pathPart += extension
		}
	}
	if hasQuery {
		return pathPart + "?" + query
	}
	return pathPart
}

func remuxDVModeForPlanV3(plan *playback.PlanV3) playback.RemuxDVMode {
	if plan == nil {
		return ""
	}
	for _, transformation := range plan.Transformations {
		if transformation.Name == playback.TransformationServerDV7HDR10V3 {
			return playback.RemuxDVStripToHDR10V3
		}
	}
	if plan.Source.DVProfile == 0 {
		return ""
	}
	if plan.Source.DVProfile == 7 {
		// Without the strip transformation a P7 remux would drop the
		// enhancement layer and leave dangling RPUs. A P7 plan claiming Dolby
		// Vision is a client-side transform of the original bytes or the
		// server's HLS-only 8.1 conversion, so any progressive remux attempt
		// against this session must still be rejected.
		return playback.RemuxDVRejectP7V3
	}
	if plan.Claims.Video.DolbyVision {
		return playback.RemuxDVPreserveV3
	}
	return ""
}

// videoBitstreamFilterForPlanV3 returns the copy-mode filter chain a plan's
// server-run DV7 strip needs. It is the current chain whatever recipe version
// the plan names: executors validate that version against what they advertise
// before starting, and a node that predates the chain rejects it, so a plan
// frozen at an older recipe fails rather than copying Dolby Vision unstripped.
func videoBitstreamFilterForPlanV3(plan *playback.PlanV3) string {
	if plan == nil {
		return ""
	}
	for _, transformation := range plan.Transformations {
		if transformation.Executor == playback.ExecutorServerV3 && transformation.Name == playback.TransformationServerDV7HDR10V3 {
			return playback.DV7ToHDR10BitstreamFilter
		}
		if transformation.Executor == playback.ExecutorServerV3 && transformation.Name == playback.TransformationServerDV7DV81V3 {
			return playback.DV7ToDV81BitstreamFilter
		}
	}
	return ""
}

const playbackVideoCodecHEVC = "hevc"

// videoSampleEntryForPlanV3 also serves MPEG-TS copy plans, which publish no
// sample entry: the derived dvh1 for preserved Dolby Vision brings
// `-strict unofficial`, under which FFmpeg's MPEG-TS muxer writes the DOVI
// video stream descriptor. The tag itself has no effect on MPEG-TS.
func videoSampleEntryForPlanV3(plan *playback.PlanV3) string {
	if plan == nil {
		return ""
	}
	if plan.Delivery == playback.DeliveryTranscodeHLSV3 && plan.EffectiveRecipe.VideoCodec == playbackVideoCodecHEVC && plan.EffectiveRecipe.VideoSampleEntry == playback.VideoSampleEntryHVC1 {
		return playback.VideoSampleEntryHVC1
	}
	if plan.Delivery != playback.DeliveryRemuxHLSV3 {
		return ""
	}
	if plan.EffectiveRecipe.VideoSampleEntry != "" {
		return plan.EffectiveRecipe.VideoSampleEntry
	}
	for _, transformation := range plan.Transformations {
		if transformation.Name == playback.TransformationServerDV7HDR10V3 || transformation.Name == playback.TransformationServerDV7DV81V3 {
			return playback.VideoSampleEntryHVC1
		}
	}
	if plan.EffectiveRecipe.DynamicRange == playback.DynamicRangeDolbyVisionV3 &&
		(plan.Source.DVProfile == 5 || plan.Source.DVProfile == 8) {
		return playback.VideoSampleEntryDVH1
	}
	return ""
}

// copyHLSVideoRangeV3 is the VIDEO-RANGE an HLS copy remux's subtitle
// rendition variant names, from the source video track the copy keeps. Other
// plans name none.
func copyHLSVideoRangeV3(file *models.MediaFile, result playback.PlannerResultV3, videoCodec string) string {
	if !result.SubtitleRendition || videoCodec != "copy" || file == nil || len(file.VideoTracks) == 0 {
		return ""
	}
	return playback.CopyHLSVideoRange(file.VideoTracks[0].ColorTransfer, videoBitstreamFilterForPlanV3(result.Plan), videoSampleEntryForPlanV3(result.Plan))
}

// lazyDVRPUStrippableV3 defers (and memoizes) the per-source RPU probe so the
// planner only shells out to ffmpeg when a Dolby Vision strip route is
// genuinely on the table; every other start never touches it.
//
// The probe belongs to planning, not to the transport: the plan's HDR10 promise
// and the durable session's RemuxDVMode are both derived from the strip
// decision and are re-read by the restart and audio-switch paths, so
// suppressing the filter downstream would leave those claims describing a
// stream the server is no longer producing.
func (h *PlaybackHandler) lazyDVRPUStrippableV3(ctx context.Context, file *models.MediaFile) func() bool {
	if file == nil || strings.TrimSpace(file.FilePath) == "" {
		return nil
	}
	var once sync.Once
	strippable := true
	return func() bool {
		once.Do(func() {
			strippable = playback.DVRPUStrippable(ctx, h.playbackConfig().FFmpegPath, file.FilePath)
		})
		return strippable
	}
}

func configureHLSTimelineV3(plan *playback.PlanV3, videoCodec string, segmentDuration int, durationSeconds float64) (float64, int) {
	if plan == nil {
		return 0, 0
	}
	requested := plan.Timeline.SourceStartSeconds
	seek := alignedSeekSeconds(requested, segmentDuration, videoCodec)
	startSegment := computeStartSegment(seek, segmentDuration)
	plan.Timeline.SourceStartSeconds = requested
	usesGrowingManifest := !playback.CanGenerateSyntheticManifest(durationSeconds, segmentDuration)
	if usesGrowingManifest {
		// Encoded streams seek to the preceding segment boundary. Preserve the
		// requested sub-segment offset so playback still begins at the exact
		// requested source position. Copy remuxes are configured separately with
		// their probed keyframe origin.
		plan.Timeline.PlayerStartSeconds = max(0, requested-seek)
		plan.Timeline.StreamOriginSeconds = seek
		plan.Timeline.TimelineOffsetSeconds = seek
		windowStart := seek
		plan.Timeline.SeekWindowStartSeconds = &windowStart
		// This transport is served from FFmpeg's live, still-growing playlist
		// (see BuildPlaybackManifest), so the seekable extent is whatever has
		// been produced so far — a value this plan cannot know and could not
		// keep current if it did. Publishing the media runtime here instead
		// made the window look *complete*, which clients read as proof that
		// any target inside it is locally seekable; they then native-seek past
		// the produced head instead of asking for a reanchor. Leaving the end
		// open marks the window incomplete, which with can_seek_anywhere=false
		// routes every seek back through the server.
		//
		// The media runtime is published on source.duration_seconds, which is
		// a fact about the file rather than a claim about this transport.
		plan.Timeline.SeekWindowEndSeconds = nil
		plan.Timeline.CanSeekAnywhere = false
		plan.Timeline.SeekRestoration = "source_position"
	} else {
		plan.Timeline.PlayerStartSeconds = requested
		plan.Timeline.StreamOriginSeconds = 0
		plan.Timeline.TimelineOffsetSeconds = 0
		plan.Timeline.SeekWindowStartSeconds = nil
		plan.Timeline.SeekWindowEndSeconds = nil
		plan.Timeline.CanSeekAnywhere = durationSeconds > 0
		plan.Timeline.SeekRestoration = seekRestorationPlayerV3
	}
	return seek, startSegment
}

const (
	throughputLogKeyV3  = "throughput_kbps"
	headroomLogKeyV3    = "headroom_kbps"
	cleanPlayedLogKeyV3 = "clean_played_ms"
)

// playbackThroughputKbpsV3 reads a plan summary's throughput_kbps: the rate
// its media arrived at, kept as a lower bound on the connection's speed. A
// value outside the probe's own bounds, which are bandwidth_estimate_kbps's,
// is not a measurement, and a kept one could not be sent as an estimate.
func playbackThroughputKbpsV3(diagnostics map[string]string) (int, bool) {
	return playbackBoundedKbpsV3(diagnostics, throughputLogKeyV3)
}

// playbackHeadroomKbpsV3 reads a plan summary's headroom_kbps: conservative
// post-stall link headroom used to lift a learned limit or stale slow probe.
func playbackHeadroomKbpsV3(diagnostics map[string]string) (int, bool) {
	return playbackBoundedKbpsV3(diagnostics, headroomLogKeyV3)
}

func playbackBoundedKbpsV3(diagnostics map[string]string, key string) (int, bool) {
	kbps, err := strconv.Atoi(diagnostics[key])
	if err != nil || kbps < 100 || kbps > 1_000_000 {
		return 0, false
	}
	return kbps, true
}

// playbackCleanPlayedV3 reads a plan summary's continuous post-stall playing
// time in milliseconds, bounded to 24 hours.
func playbackCleanPlayedV3(diagnostics map[string]string) (time.Duration, bool) {
	ms, err := strconv.Atoi(diagnostics[cleanPlayedLogKeyV3])
	if err != nil || ms < int(connectionstore.RecoveryMinCleanPlayed/time.Millisecond) || ms > 86_400_000 {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

// planSummaryConnectionUpdateTimeout bounds the synchronous playback_connections
// update on plan_summary so back-to-back next-episode starts see the cleared
// limit or sample immediately without blocking on a slow store.
const planSummaryConnectionUpdateTimeout = 500 * time.Millisecond

// planSummaryRecoveryLiveMaxIdle is how long an unstopped, unpaused attempt may
// go without progress/replan activity before a plan_summary recovery update is
// treated as delayed/stale. Active clients report progress every ~10 seconds.
const planSummaryRecoveryLiveMaxIdle = 60 * time.Second

// recoveryEndBoundV3 validates that a plan_summary's post-stall recovery
// evidence belongs to a trusted, single-entry plan and returns the latest
// server timestamp at which that plan could still have been playing (or the
// zero time when the live, active current plan is still playing now).
//
// Anchoring the clean-interval cutoff to this server bound prevents a delayed
// or retried summary from clearing a learned limit or speed probe recorded
// after the summarized playback ended, paused, or was superseded by a replan.
func recoveryEndBoundV3(planIdentity *playback.AttemptPlanIdentityV3, planID string, cleanPlayed time.Duration, now time.Time) (time.Time, bool) {
	if planIdentity == nil || !planIdentity.Trusted || len(planIdentity.Entries) != 1 {
		return time.Time{}, false
	}
	if planIdentity.Stopped && planIdentity.SessionID != "" &&
		endReasonForStop(planIdentity.SessionID, planIdentity.StopID) == PlaybackEndExpired {
		return time.Time{}, false
	}
	var endAt time.Time
	capEnd := func(t *time.Time) {
		if t != nil && (endAt.IsZero() || t.Before(endAt)) {
			endAt = *t
		}
	}
	if planIdentity.CurrentPlanID != "" && planID != planIdentity.CurrentPlanID && planIdentity.SupersededAt == nil {
		return time.Time{}, false
	}
	// A plan_id adopted again after a replan replaced it is ambiguous: the
	// first replacement bounds every adoption of it, never later than the
	// summarized playback ended.
	capEnd(planIdentity.SupersededAt)
	capEnd(planIdentity.StoppedAt)
	capEnd(planIdentity.PausedAt)
	if endAt.IsZero() {
		if !planIdentity.UpdatedAt.IsZero() && now.Sub(planIdentity.UpdatedAt) > planSummaryRecoveryLiveMaxIdle {
			return time.Time{}, false
		}
	}
	effectiveEnd := endAt
	if effectiveEnd.IsZero() {
		effectiveEnd = now
	}
	if !planIdentity.CreatedAt.IsZero() && effectiveEnd.Sub(planIdentity.CreatedAt)+5*time.Second < cleanPlayed {
		return time.Time{}, false
	}
	return endAt, true
}

// preparePlanSummaryRecoveryV3 validates any post-stall recovery evidence on
// record against planIdentity and captures the server-anchored clean-interval
// end time so both synchronous application and queued retry evaluate against
// the exact same boundary.
func (h *PlaybackHandler) preparePlanSummaryRecoveryV3(ctx context.Context, record *playback.RouteEventRecordV3, planIdentity *playback.AttemptPlanIdentityV3) {
	if h == nil || record == nil || record.ConnectionDeviceID == "" || record.ConnectionKey == "" {
		return
	}
	headroom, hasHeadroom := playbackHeadroomKbpsV3(record.Diagnostics)
	cleanPlayed, hasClean := playbackCleanPlayedV3(record.Diagnostics)
	if !hasHeadroom || !hasClean {
		return
	}
	now := time.Now().UTC()
	if planIdentity != nil && !planIdentity.ReadAt.IsZero() {
		now = planIdentity.ReadAt
	} else if !record.ReceivedAt.IsZero() {
		now = record.ReceivedAt
	}
	cleanEndAt, ok := recoveryEndBoundV3(planIdentity, record.PlanID, cleanPlayed, now)
	if !ok {
		return
	}
	if cleanEndAt.IsZero() && planIdentity != nil && !planIdentity.ReadAt.IsZero() {
		cleanEndAt = planIdentity.ReadAt
	}
	record.RecoveryHeadroomKbps = headroom
	record.RecoveryCleanPlayed = cleanPlayed
	record.RecoveryTargetKbps = h.bandwidthProbeTargetKbps(ctx)
	record.RecoveryCleanEndAt = cleanEndAt
}

// applyPlanSummaryConnectionUpdatesV3 synchronously applies a plan summary's
// sustained playback sample and post-stall recovery evidence before returning
// 202. Recovery requires trusted single-entry plan attribution on every
// deployment so an unverified or multi-transport plan cannot clear a limit.
func (h *PlaybackHandler) applyPlanSummaryConnectionUpdatesV3(ctx context.Context, record *playback.RouteEventRecordV3, planIdentity *playback.AttemptPlanIdentityV3) {
	if h == nil || h.Connections == nil || record == nil || record.ConnectionDeviceID == "" || record.ConnectionKey == "" {
		return
	}
	updateCtx, cancel := context.WithTimeout(ctx, planSummaryConnectionUpdateTimeout)
	defer cancel()
	if kbps, ok := playbackThroughputKbpsV3(record.Diagnostics); ok {
		if err := h.Connections.ReportSample(updateCtx, record.UserID, record.ConnectionDeviceID, record.ConnectionKey, kbps, record.SampleLifetime, record.ObservedAt); err != nil {
			slog.WarnContext(ctx, "playback connection sample write failed", "error", err)
		} else {
			record.SampleApplied = true
		}
	}
	if record.RecoveryHeadroomKbps == 0 {
		h.preparePlanSummaryRecoveryV3(ctx, record, planIdentity)
	}
	if record.RecoveryHeadroomKbps == 0 {
		return
	}
	if err := h.Connections.ReportPlaybackRecovery(updateCtx, record.UserID, record.ConnectionDeviceID, record.ConnectionKey, record.RecoveryHeadroomKbps, record.RecoveryCleanPlayed, record.RecoveryTargetKbps, record.RecoveryCleanEndAt); err != nil {
		slog.WarnContext(ctx, "playback connection recovery write failed", "error", err)
	} else {
		record.RecoveryApplied = true
	}
}

var diagnosticKeysV3 = map[string]struct{}{
	"played_ms": {}, "stall_count": {}, "stall_total_ms": {}, "stall_longest_ms": {}, "delivered_kbps": {}, "buffering_mode": {}, "buffering_action": {}, throughputLogKeyV3: {}, headroomLogKeyV3: {}, cleanPlayedLogKeyV3: {},
	"decoder_name": {}, "decoder_init_ms": {}, "first_frame_ms": {},
	"device_model": {}, "requested_quality": {}, "effective_quality": {},
	"pcm_recovery": {}, "retry_outcome": {}, "replan_request_id": {},
	"video_mime": {}, "video_codecs": {}, "video_width": {}, "video_height": {},
	"color_transfer": {}, "color_range": {},
	"error_code": {}, "error_code_name": {}, "error_cause": {},
	"transformation_name": {}, "transformation_version": {}, "transformation_stage": {},
	"input_dv_profile": {}, "output_dv_profile": {}, "rpu_converted_count": {},
	"rpu_failed_count": {}, "el_nal_dropped_count": {}, "sample_count": {},
	"transform_buffer_peak_bytes": {}, "requested_media_file_id": {}, "effective_media_file_id": {},
	"audio_output_mode": {}, "audio_mime": {}, "audio_channels": {}, "audio_decoder_name": {},
	"correction_id": {}, "correction_stage": {},
	"network_transport": {}, "network_metered": {}, "network_validated": {},
	bandwidthEstimateLogKeyV3: {}, linkDownstreamLogKeyV3: {},
	"target_source_position_seconds": {}, "reason": {}, playback.StallBasisKey: {},
}

func validRouteEventV3(event playback.RouteEventV3) bool {
	if event.ProtocolVersion != playback.ProtocolV3 || len(event.PlaybackAttemptID) < 8 || len(event.PlaybackAttemptID) > 128 || len(event.OutputContextID) > 128 || len(event.SessionID) > 128 || len(event.PlanID) > 128 || len(event.PlanAttemptID) > 128 || len(event.PlanAttemptKey) > 128 || len(event.FailureClassification) > 64 || len(event.FallbackReason) > 64 || len(event.AppliedQuirkIDs) > 16 || len(event.QuirkRegistryRevision) > 128 || len(event.Diagnostics) > 32 {
		return false
	}
	for _, id := range event.AppliedQuirkIDs {
		if len(id) == 0 || len(id) > 128 {
			return false
		}
	}
	return playback.ValidRouteEventNameV3(event.Event)
}
func sanitizeDiagnosticsV3(values map[string]string) map[string]string {
	// Iterate the approved keys, not the client map: map iteration order is
	// random, so a count-limited walk over client keys would keep an
	// arbitrary subset and drop different diagnostics on identical retries.
	result := make(map[string]string)
	for key := range diagnosticKeysV3 {
		value, ok := values[key]
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) > 256 {
			value = value[:256]
		}
		result[key] = value
	}
	return result
}

// containsStringExactV3 compares attempt keys byte-for-byte: they are
// case-sensitive FNV hex digests, so case-folding would treat distinct keys
// as equal.
func containsStringExactV3(values []string, wanted string) bool {
	wanted = strings.TrimSpace(wanted)
	for _, value := range values {
		if strings.TrimSpace(value) == wanted {
			return true
		}
	}
	return false
}

func optionalIntEqualV3(left, right *int) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func optionalFloatEqualV3(left, right *float64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// LocalTransformationAvailableV3 reports whether this API node's cached
// FFmpeg registry can run the named transformation. Theme conversions use it
// to decide whether the API-executed route is legal.
func (h *PlaybackHandler) LocalTransformationAvailableV3(ctx context.Context, name string) bool {
	if h == nil {
		return false
	}
	registry := h.transformationRegistryV3(ctx)
	return registry != nil && registry.Available(name)
}
