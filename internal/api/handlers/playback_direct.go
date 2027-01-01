package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
)

// directPolicyDirectOnlyV3 is the connection path of a device that takes media
// over the direct path or its local route and never over a regular origin.
const directPolicyDirectOnlyV3 = "direct_only"

// mediaHostV3 is the host that serves a plan's media bytes: the API server or
// a media proxy.
type mediaHostV3 uint8

const (
	mediaHostAPI mediaHostV3 = iota
	mediaHostProxy
)

type directRequestKeyV3 struct{}

// directRequestV3 is one native playback request's direct-transport state: the
// transport the request asked for and the device's enrollment, captured before
// planning. Everything the planner does with it afterwards is a field read, so
// it is safe under the planner lock.
type directRequestV3 struct {
	requested string
	enrolled  bool
	device    directconn.DeviceDirect
	// unreadable is set when the device's state could not be read. Whether the
	// device is direct_only is then unknown, so the request leaves every proxy
	// out and the API host serves its media.
	unreadable bool
	// noProxy is set on a seek of a session that plays over the direct path:
	// the seek replays the stream of that session, so it takes no proxy origin
	// whatever the device's policy says.
	noProxy bool
}

func directRequestFromContext(ctx context.Context) *directRequestV3 {
	d, _ := ctx.Value(directRequestKeyV3{}).(*directRequestV3)
	return d
}

// media is the state the proxy predicates and URL builders take. A nil request
// is a device with no direct enrollment. A device whose state is unreadable
// is treated as direct_only: it never gets a regular proxy URL.
func (d *directRequestV3) media() nodepool.DirectMedia {
	if d == nil {
		return nodepool.DirectMedia{}
	}
	return nodepool.DirectMedia{
		Requested:  d.requested == playback.MediaTransportDirectV3,
		DirectOnly: d.noProxy || d.unreadable || (d.enrolled && d.device.Policy == directPolicyDirectOnlyV3),
	}
}

// withoutProxyV3 is ctx for a request that takes no proxy origin: the route
// rule leaves every proxy-egress shape out, as it does for a direct_only
// device. The request's direct state is otherwise the one on ctx.
func withoutProxyV3(ctx context.Context) context.Context {
	d := &directRequestV3{}
	if current := directRequestFromContext(ctx); current != nil {
		copied := *current
		d = &copied
	}
	d.noProxy = true
	return context.WithValue(ctx, directRequestKeyV3{}, d)
}

// apiDirect reports whether the API host serves this request's media over the
// direct path: the request asked for direct and the API host's path to the
// device is live.
func (d *directRequestV3) apiDirect() bool {
	return d != nil && d.requested == playback.MediaTransportDirectV3 && d.enrolled && d.device.APIReady
}

// directMediaFromContext is the proxy predicate and builder input for the
// request on ctx.
func directMediaFromContext(ctx context.Context) nodepool.DirectMedia {
	return directRequestFromContext(ctx).media()
}

// loadDirectDeviceV3 reads one device's direct state with one call. A device
// that is not enrolled, and every device while direct connections are off or no
// DirectState is wired, answers ok=false and plans as a regular one. A state
// that cannot be read answers ok=false with the error. await, for a request that
// asks for the direct transport, lets the read wait briefly for the API host to
// confirm the device's path (DirectState.AwaitDevice).
func (h *PlaybackHandler) loadDirectDeviceV3(ctx context.Context, userID int, device string, await bool) (directconn.DeviceDirect, bool, error) {
	if device == "" || userID <= 0 || h.DirectState == nil {
		return directconn.DeviceDirect{}, false, nil
	}
	read := h.DirectState.Device
	if await {
		read = h.DirectState.AwaitDevice
	}
	state, ok, err := read(ctx, userID, device)
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "direct connection state unavailable; the API host serves the media", logComponentKey, playbackLogValueV3, "error", err)
		}
		return directconn.DeviceDirect{}, false, err //nolint:wrapcheck // Callers only test it.
	}
	return state, ok, nil
}

// newDirectRequestV3 captures the device's direct state for a request that
// asked for the given transport. Every native request reads it, a seek
// included: the route rule in playback_route_v3.go needs it before any route is
// compiled. With await, a request that asks for direct may wait briefly for the
// API host to confirm the path. A start chooses its transport from that
// observation. A replan waits earlier, outside its locks (see
// awaitDirectPathV3); the probe redirect reads no path and does not wait.
func (h *PlaybackHandler) newDirectRequestV3(ctx context.Context, userID int, device, requested string, await bool) *directRequestV3 {
	if requested != playback.MediaTransportDirectV3 {
		requested = playback.MediaTransportRegularV3
	}
	d := &directRequestV3{requested: requested}
	var err error
	d.device, d.enrolled, err = h.loadDirectDeviceV3(ctx, userID, connectionDeviceV3(device), await && requested == playback.MediaTransportDirectV3)
	d.unreadable = err != nil
	return d
}

type directDeviceV3 struct {
	userID int
	device string
}

// Closing ready publishes the wait function to retries. The function only
// checks path evidence. Each replan reads its own policy under the locks.
type directPreflightV3 struct {
	ready chan struct{}
	wait  func(context.Context)
	retry bool // the lookup lost its caller before it could give an answer
}

// joinDirectPreflightV3 bounds preliminary reads separately from replan
// slots. A saturated handler can still join a lookup that is in flight.
func (h *PlaybackHandler) joinDirectPreflightV3(key directDeviceV3) (*directPreflightV3, bool) {
	h.v3ReplanMu.Lock()
	defer h.v3ReplanMu.Unlock()
	if p := h.v3DirectPreflights[key]; p != nil {
		return p, false
	}
	if h.v3DirectLookups >= maxConcurrentReplansV3 {
		return nil, false
	}
	if h.v3DirectPreflights == nil {
		h.v3DirectPreflights = make(map[directDeviceV3]*directPreflightV3)
	}
	p := &directPreflightV3{ready: make(chan struct{})}
	h.v3DirectPreflights[key] = p
	h.v3DirectLookups++
	return p, true
}

// The speculative read gets at most one path polling interval. Reserve
// at least half a short request's remaining time for normal admission.
const directLookupBudgetV3 = 100 * time.Millisecond

// Concurrent replans share a preliminary read. If its caller leaves, a
// surviving request can take over within its original lookup budget.
func (h *PlaybackHandler) awaitDirectPathV3(ctx context.Context, userID int) {
	device, _ := ctx.Value(playbackConnectionDeviceContextKey{}).(string)
	device = connectionDeviceV3(device)
	if device == "" || userID <= 0 || h.DirectState == nil || ctx.Err() != nil {
		return
	}
	budget := directLookupBudgetV3
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	lookup, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	key := directDeviceV3{userID, device}
	for lookup.Err() == nil {
		p, first := h.joinDirectPreflightV3(key)
		if p == nil {
			return
		}
		if first {
			h.runDirectPreflightV3(ctx, lookup, key, p)
			return
		}
		select {
		case <-lookup.Done():
			return
		case <-p.ready:
		}
		if !p.retry {
			if p.wait != nil && lookup.Err() == nil {
				p.wait(ctx)
			}
			return
		}
	}
}

// Release the read slot as soon as the store answers. Keep the preflight
// registered during the path wait so retries can share the answer.
func (h *PlaybackHandler) prepareDirectPathWaitV3(lookup context.Context, key directDeviceV3) func(context.Context) {
	defer func() {
		h.v3ReplanMu.Lock()
		h.v3DirectLookups--
		h.v3ReplanMu.Unlock()
	}()
	return h.DirectState.PreparePathWait(lookup, key.userID, key.device)
}

// Publish a usable wait immediately. If the lookup is canceled, remove
// its entry before waking retries so only one can take over. Neither the
// lookup nor the path wait holds a session lock or replan slot.
func (h *PlaybackHandler) runDirectPreflightV3(ctx, lookup context.Context, key directDeviceV3, p *directPreflightV3) {
	defer func() {
		h.v3ReplanMu.Lock()
		delete(h.v3DirectPreflights, key)
		h.v3ReplanMu.Unlock()
		if p.wait == nil {
			close(p.ready)
		}
	}()
	wait := h.prepareDirectPathWaitV3(lookup, key)
	if lookup.Err() != nil {
		p.retry = true
		return
	}
	if wait != nil {
		p.wait = wait
		close(p.ready)
		wait(ctx)
	}
}

// withDirectRequestV3 records the request's direct state on ctx. The device is
// the one the caller named in X-Silo-Device-Id. await is newDirectRequestV3's.
func (h *PlaybackHandler) withDirectRequestV3(ctx context.Context, userID int, requested string, await bool) context.Context {
	return attachDirectRequestV3(ctx, h.readDirectRequestV3(ctx, userID, requested, await))
}

// readDirectRequestV3 reads the direct state withDirectRequestV3 records,
// without recording it.
func (h *PlaybackHandler) readDirectRequestV3(ctx context.Context, userID int, requested string, await bool) *directRequestV3 {
	if retry := keyRetryFromContext(ctx); retry != nil && retry.direct != nil {
		// The request runs again (see keyRetryV3) on the state its first run read.
		return retry.direct
	}
	device, _ := ctx.Value(playbackConnectionDeviceContextKey{}).(string)
	return h.newDirectRequestV3(ctx, userID, device, requested, await)
}

// attachDirectRequestV3 records d on ctx, and on a key retry's first run keeps
// it for the rerun.
func attachDirectRequestV3(ctx context.Context, d *directRequestV3) context.Context {
	if retry := keyRetryFromContext(ctx); retry != nil && retry.direct == nil {
		retry.direct = d
	}
	return context.WithValue(ctx, directRequestKeyV3{}, d)
}

// withDirectProbeV3 is withDirectRequestV3 for the bandwidth probe, which
// names its device and transport itself.
func (h *PlaybackHandler) withDirectProbeV3(ctx context.Context, userID int, device, requested string) context.Context {
	return context.WithValue(ctx, directRequestKeyV3{}, h.newDirectRequestV3(ctx, userID, device, requested, false))
}

// connectionKeyV3 is key(host) for the request on ctx: the device's direct key
// when the host is the API host and the request is assigned direct, and the
// regular key for every other host. The regular key never reads the direct
// path.
func (h *PlaybackHandler) connectionKeyV3(ctx context.Context, host mediaHostV3) string {
	if d := directRequestFromContext(ctx); host == mediaHostAPI && d.apiDirect() {
		key, _ := connectionstore.Key(ctx, h.JWTSecret, connectionstore.ClassDirect, d.device.ConnectionKey)
		return key
	}
	key, _ := connectionstore.Key(ctx, h.JWTSecret, connectionstore.ClassRegular, "")
	return key
}

// attributedConnectionKeyV3 is the key a session's readings belong to. A plan
// on the direct path reads under the API path record's key, and only while the
// record's generation is the one the plan stored: a reading from an earlier
// path belongs to a connection that no longer exists, so it has no key. Every
// other plan reads under the regular key of this request.
func (h *PlaybackHandler) attributedConnectionKeyV3(ctx context.Context, d *directRequestV3, transport string, generation uint64) string {
	if transport != playback.MediaTransportDirectV3 {
		key, _ := connectionstore.Key(ctx, h.JWTSecret, connectionstore.ClassRegular, "")
		return key
	}
	if d == nil || !d.enrolled || d.device.ConnectionKey == "" || d.device.PathGeneration == 0 || d.device.PathGeneration != generation {
		return ""
	}
	key, _ := connectionstore.Key(ctx, h.JWTSecret, connectionstore.ClassDirect, d.device.ConnectionKey)
	return key
}

// sessionConnectionKeyV3 is the key the readings of the live session belong to,
// for the request on ctx. A session this replica does not hold has no key.
func (h *PlaybackHandler) sessionConnectionKeyV3(ctx context.Context, sessionID string) string {
	session, err := h.sessionMgr.GetSession(sessionID)
	if err != nil {
		return ""
	}
	return h.attributedConnectionKeyV3(ctx, directRequestFromContext(ctx), session.MediaTransport, session.PathGeneration)
}

// sampleConnectionKeyV3 is the key a plan summary's throughput sample belongs
// to, decided by the transport the reported plan was served on. identity is the
// plan read of the summary's attempt (GetAttemptPlanIdentity). Without a direct
// state every plan is regular, so the request's regular key stands. Otherwise
// the stored attribution decides, and only an attribution that names the plan
// once: no trusted value, a plan the value does not hold, and a plan served on
// two transports (or at two path generations) have no key. A regular entry reads
// under the request's regular key. A direct entry reads under the device's
// direct key while this replica sees the device's path at the generation the
// entry names, and under no key once the path has been replaced.
func (h *PlaybackHandler) sampleConnectionKeyV3(ctx context.Context, userID int, device string, identity *playback.AttemptPlanIdentityV3) string {
	if h.DirectState == nil {
		key, _ := connectionstore.Key(ctx, h.JWTSecret, connectionstore.ClassRegular, "")
		return key
	}
	if identity == nil || !identity.Trusted || len(identity.Entries) != 1 {
		return ""
	}
	entry := identity.Entries[0]
	if entry.MediaTransport != playback.MediaTransportDirectV3 {
		key, _ := connectionstore.Key(ctx, h.JWTSecret, connectionstore.ClassRegular, "")
		return key
	}
	d := &directRequestV3{}
	d.device, d.enrolled, _ = h.loadDirectDeviceV3(ctx, userID, device, false)
	return h.attributedConnectionKeyV3(ctx, d, entry.MediaTransport, entry.PathGeneration)
}

// gateReplayV3 is the check a replayed decision passes before it is returned:
// a decision the device may no longer use is replaced by a terminal that sends
// the client to a new attempt. Only the primary stream URL is read. A terminal
// and a relative URL (served by this API host) pass with no device read. An
// absolute http or https URL is served by a proxy: it passes while direct
// connections are off or the device's policy allows a proxy, and is replaced by
// replacement_required, retryable, once the device is direct_only. A device
// state that cannot be read is a 503 with Retry-After, unlike a new request,
// which plans as direct_only: sending every device to a new attempt during a
// store outage would leave each one's live session holding its stream slot,
// while the retry replays the stored decision once the state reads again. The
// gate writes no row, stops no session and revokes no URL: a stream that is
// already playing continues.
func (h *PlaybackHandler) gateReplayV3(ctx context.Context, userID int, decision playback.DecisionResponseV3) (playback.DecisionResponseV3, error) {
	if !proxyServedDecisionV3(decision) {
		return decision, nil
	}
	device, _ := ctx.Value(playbackConnectionDeviceContextKey{}).(string)
	state, ok, err := h.loadDirectDeviceV3(ctx, userID, connectionDeviceV3(device), false)
	if err != nil {
		return playback.DecisionResponseV3{}, dependencyUnavailableErrorV3("The device's connection state is temporarily unavailable.")
	}
	if ok && state.Policy == directPolicyDirectOnlyV3 {
		return playback.NewTerminalResponseV3(terminalReplacementRequiredV3, terminalReplacementRequiredMessageV3, true), nil
	}
	return decision, nil
}

// proxyServedDecisionV3 reports whether a decision's primary stream URL is a
// proxy's: absolute. The API host's own URLs, such as /stream/... and
// /playback/transcode/.../master.m3u8, are relative.
func proxyServedDecisionV3(decision playback.DecisionResponseV3) bool {
	if decision.Terminal != nil || decision.PlaybackPlan == nil {
		return false
	}
	url := decision.PlaybackPlan.Stream.URL
	return strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://")
}

// planAttributionEntryV3 is the attribution entry of a plan the prepared
// transport serves: its transport and, for a direct plan, the path generation,
// both settled by attributeTransportV3 before the commit. A request with no
// direct state leaves the transport empty, which is regular.
func planAttributionEntryV3(plan *playback.PlanV3, transport preparedTransportV3) playback.PlanAttributionEntryV3 {
	entry := playback.PlanAttributionEntryV3{PlanID: plan.PlanID, MediaTransport: playback.MediaTransportRegularV3}
	if transport.mediaTransport == playback.MediaTransportDirectV3 {
		entry.MediaTransport, entry.PathGeneration = playback.MediaTransportDirectV3, transport.pathGeneration
	}
	return entry
}

// attributeTransportV3 records on the plan and the prepared transport which
// transport the committed route carries the media over: direct when the API
// host serves a request assigned direct, regular otherwise. A reused
// transport keeps the attribution of the session it belongs to. A request with
// no direct state publishes nothing.
func attributeTransportV3(ctx context.Context, plan *playback.PlanV3, transport *preparedTransportV3, reused *playback.Session) {
	d := directRequestFromContext(ctx)
	if d == nil || plan == nil {
		return
	}
	if reused != nil {
		transport.mediaTransport, transport.pathGeneration = reused.MediaTransport, reused.PathGeneration
	} else {
		transport.mediaTransport, transport.pathGeneration = d.mediaTransportFor(transport.routingEgress)
	}
	if transport.mediaTransport == "" {
		transport.mediaTransport = playback.MediaTransportRegularV3
	}
	plan.MediaTransport = transport.mediaTransport
}

// mediaTransportFor is the transport, and for direct the path generation, a
// route with this egress carries the request's media over: direct when the
// API host serves a request assigned direct, regular otherwise.
func (d *directRequestV3) mediaTransportFor(egress noderouting.Egress) (string, uint64) {
	if egress != noderouting.EgressProxy && d.apiDirect() {
		return playback.MediaTransportDirectV3, d.device.PathGeneration
	}
	return playback.MediaTransportRegularV3, 0
}

// keyPassV3 is one planning pass under one connection key.
type keyPassV3 struct {
	// read is the key whose reading and learned limit the pass plans under;
	// empty plans under none.
	read string
	// record is the key a clear or an observed rebuffer is written under, and
	// writes says whether this pass writes at all. Only the first pass writes:
	// the request's own observations are recorded once. A clear also removes
	// the limit of clearAlso, the key of the other host class the start may
	// serve from.
	record    string
	clearAlso string
	writes    bool
	unkeyed   bool
}

// pinProxyEgressV3 returns r with the egress of every workload the operator
// leaves open to a proxy pinned to proxy_only, so a route preview cannot leave
// the host class the pass planned for. A workload set to api_only stays
// api_only: the pin narrows the operator's policy and never widens it.
func pinProxyEgressV3(h *PlaybackHandler, r *http.Request) *http.Request {
	policy := h.playbackRoutingPolicyForContextV3(r.Context())
	for _, egress := range []*config.PlaybackEgressPreference{&policy.DirectPlayEgress, &policy.RemuxEgress, &policy.VideoTranscodeEgress} {
		if *egress != config.PlaybackEgressAPIOnly {
			*egress = config.PlaybackEgressProxyOnly
		}
	}
	return r.WithContext(withPlaybackRoutingPolicySnapshotV3(r.Context(), policy))
}

// selectMediaHostV3 names the host the route resolver would serve result's
// media from, without keeping the reservation it takes. False when no route
// resolves.
func (h *PlaybackHandler) selectMediaHostV3(r *http.Request, mode mediaAuthModeV3, result playback.PlannerResultV3) (mediaHostV3, bool) {
	if result.Plan == nil || result.Terminal != nil {
		return mediaHostAPI, false
	}
	probeID := "route-probe-" + uuid.NewString()
	if releaser, ok := h.NodePlanner.(sessionReservationReleaserV3); ok {
		defer releaser.ReleaseSession(probeID)
	}
	policy := h.playbackRoutingPolicyForContextV3(r.Context())
	var decision noderouting.Decision
	switch result.Plan.Delivery {
	case playback.DeliveryTranscodeHLSV3, playback.DeliveryRemuxHLSV3:
		proxyAllowed := mode.proxyEgress || (!mode.headerAuth && h.JWTSecret != "")
		decision = h.resolveHLSRouteWithPolicyV3(r.Context(), &playback.Session{ID: probeID}, result, policy, proxyAllowed, nil, nil)
	default:
		var routeErr *transportErrorV3
		decision, routeErr = h.resolveIdentityRouteV3(r, probeID, result, mode, policy, nil)
		if routeErr != nil {
			return mediaHostAPI, false
		}
	}
	if !decision.Selected() {
		return mediaHostAPI, false
	}
	if decision.Shape.Egress == noderouting.EgressProxy {
		return mediaHostProxy, true
	}
	return mediaHostAPI, true
}

// keyRetryV3 is the state one start or replan shares across its two runs. A
// start that planned under the proxy's regular key and previewed that proxy
// pinned has its commit pinned too (see planUnderKeysV3); if the commit finds the
// proxy gone, the whole request runs again with unkeyed set, which plans once
// under no key and commits under the operator's own policy.
type keyRetryV3 struct {
	pinned  bool
	unkeyed bool
	// After a refused HLS copy, plan the original under its own host's key
	// without changing the client's preferences for later replans.
	ignoreClientCache bool
	// The conversion of the requested file that a direct version was to
	// replace, set once no such version could start. From then on the request
	// plans the requested file under its route's key, without recording the
	// observations again. Only a lower original within that route's budget can
	// replace it (see planLowerVersions).
	replacedConversion *alternateCandidateV3
	// failedRoutes are the routes of other versions tried in the conversion's
	// place that could not start. No later plan of the request uses them.
	failedRoutes map[versionRouteV3]struct{}
	// conversionRefusal is why the conversion itself could not start.
	conversionRefusal *transportErrorV3
	// budgetKbps is the lowest bandwidth budget the request planned under. A
	// search after that refusal keeps to it, even when the client's cap or
	// estimate allows more: a plan under no key (see planUnderKeysV3) can serve
	// a version that was found under the proxy's budget.
	budgetKbps int
	// A lost proxy can change the route, but the same source is still
	// unavailable on workers that refused it during the pinned commit.
	refusedFileID int
	refusedNodes  map[string]struct{}
	refusal       *transportErrorV3
	// direct is the device's direct state the first run read; the second run
	// uses the same snapshot without another wait or lookup.
	direct *directRequestV3
}

type keyRetryKeyV3 struct{}

var errPinnedRouteLostV3 = errors.New("the pinned proxy route was lost at commit")

func withKeyRetryV3(ctx context.Context) (context.Context, *keyRetryV3) {
	retry := &keyRetryV3{}
	return context.WithValue(ctx, keyRetryKeyV3{}, retry), retry
}

func keyRetryFromContext(ctx context.Context) *keyRetryV3 {
	retry, _ := ctx.Value(keyRetryKeyV3{}).(*keyRetryV3)
	return retry
}

// lost reports whether failure ends a pinned commit that has not run again: the
// route decision that selected nothing, after the plan was made for a proxy.
func (k *keyRetryV3) lost(failure *transportErrorV3) bool {
	return k != nil && k.pinned && !k.unkeyed && failure != nil && failure.routeRefusal
}

// keepsConversion reports whether the request was started again for the
// requested file, after no direct version could replace its conversion.
func (k *keyRetryV3) keepsConversion() bool {
	return k != nil && k.replacedConversion != nil
}

// planLowerVersions says which lower originals a request started again may
// play instead of the conversion. The conversion comes before a second one:
// after a version failed to start, the search waits until the conversion was
// refused too. It is then the last resort, and takes any version that keeps
// what the viewer selected. Another audio language needs a track that the
// server chose, and a refusal that isn't about converting audio.
func (k *keyRetryV3) planLowerVersions(p *planningV3) {
	if !k.keepsConversion() || len(k.failedRoutes) > 0 && k.conversionRefusal == nil {
		return
	}
	p.sameTracksAs = k.replacedConversion
	p.lastResort = k.conversionRefusal != nil
	p.lowestBudget = p.lastResort
	p.otherAudioLanguage = p.lastResort && p.serverAudio && k.conversionRefusal.reason != audioTranscodingDisabledReasonV3
}

// versionRouteV3 is one way to play a version: a delivery with an audio track.
// Preparing it already tries every host its request may use. The original file
// is served whole, so that route is the same for all its tracks.
type versionRouteV3 struct {
	fileID     int
	delivery   playback.DeliveryV3
	audioIndex int
	// pinned marks a route that only failed on the proxy its commit was pinned
	// to, while the operator's policy also lets the API host serve it.
	pinned bool
}

func versionRouteOfV3(plan *playback.PlanV3, audioIndex int) versionRouteV3 {
	if plan.Delivery == playback.DeliveryOriginalHTTPV3 {
		audioIndex = -1
	}
	return versionRouteV3{fileID: plan.EffectiveMediaFileID, delivery: plan.Delivery, audioIndex: audioIndex}
}

// versionFailed records that the plans of another version, tried in place of
// conversion, could not start with the audio track at audioIndex. policy is the
// operator's, without the pin. False when all of them had failed before, so
// trying again would get no further.
func (k *keyRetryV3) versionFailed(conversion *alternateCandidateV3, policy config.PlaybackRoutingPolicy, audioIndex int, plans ...*playback.PlanV3) bool {
	if conversion != nil {
		k.replacedConversion = conversion
	}
	if k.failedRoutes == nil {
		k.failedRoutes = make(map[versionRouteV3]struct{})
	}
	known := len(k.failedRoutes)
	for _, plan := range plans {
		route, egress := versionRouteOfV3(plan, audioIndex), policy.RemuxEgress
		if plan.Delivery == playback.DeliveryOriginalHTTPV3 {
			egress = policy.DirectPlayEgress
		}
		route.pinned = k.pinned && egress != config.PlaybackEgressProxyOnly
		k.failedRoutes[route] = struct{}{}
	}
	return len(k.failedRoutes) > known
}

// routeFailed reports whether route can't start in this run. One that only
// failed on a pinned proxy can, once the request runs under no key.
func (k *keyRetryV3) routeFailed(route versionRouteV3) bool {
	_, failed := k.failedRoutes[route]
	if !failed && !k.unkeyed {
		route.pinned = true
		_, failed = k.failedRoutes[route]
	}
	return failed
}

// apiHostLeft reports whether the last resort can still try a version on the
// API host that failed on a pinned proxy.
func (k *keyRetryV3) apiHostLeft() bool {
	if k.conversionRefusal == nil {
		return false
	}
	for route := range k.failedRoutes {
		if route.pinned {
			return true
		}
	}
	return false
}

// noteBudget remembers the budget of req as a pass plans it.
func (k *keyRetryV3) noteBudget(req playback.StartRequestV3) {
	if budget := bufferedVersionBudgetV3(req); k != nil && budget > 0 && (k.budgetKbps == 0 || budget < k.budgetKbps) {
		k.budgetKbps = budget
	}
}

// versionTried reports whether a route of fileID failed already.
func (k *keyRetryV3) versionTried(fileID int) bool {
	if k == nil {
		return false
	}
	for route := range k.failedRoutes {
		if route.fileID == fileID {
			return true
		}
	}
	return false
}

// plan plans input without the routes that failed. It marks those attempted on
// input, so the planner goes on to the version's next route.
func (k *keyRetryV3) plan(input *playback.PlannerInputV3) playback.PlannerResultV3 {
	if k != nil && k.ignoreClientCache {
		input.IgnoreClientCache = true
	}
	for {
		result := playback.PlanPlaybackV3(*input)
		if k == nil || result.Plan == nil || !k.routeFailed(versionRouteOfV3(result.Plan, input.AudioTrackIndex)) {
			return result
		}
		key := playback.PlanAttemptKeyV3(*result.Plan, input.Request.ClientPlaybackContext.Output.OutputContextID, nil)
		if slices.Contains(input.AttemptedKeys, key) {
			return result
		}
		input.AttemptedKeys = append(slices.Clone(input.AttemptedKeys), key)
	}
}

// planUnderKeysV3 runs plan under the connection keys of the start policy: at
// most two plans beyond the first, only for a request assigned direct on the API
// host.
//
// Pass 1 plans under key(API host) and resolves the route. When the host that
// route selects has the same key, the plan stands; every regular request ends
// here, because every host then has the regular key. Otherwise pass 2 plans
// again from the original request under the selected host's key, and a preview
// with the route's egress pinned to that host class checks that the plan still
// resolves there. A pass that fails ends the policy with that pass, so the
// caller fails the request. When the pinned route does not resolve, a last plan
// runs under no key at all and the route resolves as it would for any request.
// The commit resolves under the pinned request, so the second pass's plan, made
// under the proxy's regular key, is never served from the API host; a commit
// that finds the proxy gone ends in a route refusal, and the request runs again
// (see keyRetryV3) with that last plan under no key, committed under the
// operator's own policy as after pass 1.
func planUnderKeysV3[T any](h *PlaybackHandler, r *http.Request, record string, plan func(keyPassV3) T, resultOf func(T) playback.PlannerResultV3, modeOf func(T) mediaAuthModeV3, failed func(T) bool) (T, *http.Request) {
	retry := keyRetryFromContext(r.Context())
	if retry != nil && retry.unkeyed {
		return plan(keyPassV3{unkeyed: true}), r
	}
	apiKey := h.connectionKeyV3(r.Context(), mediaHostAPI)
	proxyKey := h.connectionKeyV3(r.Context(), mediaHostProxy)
	writes := retry == nil || !retry.keepsConversion() && !retry.ignoreClientCache
	first := plan(keyPassV3{read: apiKey, record: record, clearAlso: proxyKey, writes: writes})
	if proxyKey == apiKey {
		return first, r
	}
	host, ok := h.selectMediaHostV3(r, modeOf(first), resultOf(first))
	if !ok || host == mediaHostAPI {
		return first, r
	}
	pinned := pinProxyEgressV3(h, r)
	second := plan(keyPassV3{read: proxyKey})
	if failed(second) {
		return second, r
	}
	if host, ok := h.selectMediaHostV3(pinned, modeOf(second), resultOf(second)); ok && host == mediaHostProxy {
		if retry != nil {
			retry.pinned = true
		}
		return second, pinned
	}
	return plan(keyPassV3{unkeyed: true}), r
}

// noLegalRouteV3 is the refusal of a request that no route can serve: its
// device takes no proxy origin and the operator's policy leaves every delivery
// to proxies, so the answer does not depend on what the media needs. It is the
// final routing_policy_unsatisfied, or the 503 when the device's state could not
// be read. Policies that leave some delivery to the API host are not decided
// here; the route resolver decides them.
func (h *PlaybackHandler) noLegalRouteV3(ctx context.Context) *transportErrorV3 {
	if !directMediaFromContext(ctx).DirectOnly {
		return nil
	}
	policy := h.playbackRoutingPolicyForContextV3(ctx)
	for _, egress := range []config.PlaybackEgressPreference{policy.DirectPlayEgress, policy.RemuxEgress, policy.VideoTranscodeEgress} {
		if egress != config.PlaybackEgressProxyOnly {
			return nil
		}
	}
	return routeRefusalV3(ctx, noderouting.OutcomePolicyUnsatisfied)
}
