package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// directOnlyContextV3 is ctx carrying the direct state of an enrolled
// direct_only device that asked for the direct transport.
func directOnlyContextV3(ctx context.Context) context.Context {
	return context.WithValue(ctx, directRequestKeyV3{}, &directRequestV3{
		requested: playback.MediaTransportDirectV3, enrolled: true,
		device: directconn.DeviceDirect{Policy: directPolicyDirectOnlyV3},
	})
}

// proxyOnlyRoutingV3 sets every workload's egress to proxy_only.
func proxyOnlyRoutingV3(handler *PlaybackHandler) {
	previous := handler.PlaybackConfig
	handler.PlaybackConfig = func() config.PlaybackConfig {
		var cfg config.PlaybackConfig
		if previous != nil {
			cfg = previous()
		}
		cfg.Routing = config.DefaultPlaybackRoutingPolicy()
		cfg.Routing.DirectPlayEgress = config.PlaybackEgressProxyOnly
		cfg.Routing.RemuxEgress = config.PlaybackEgressProxyOnly
		cfg.Routing.VideoTranscodeEgress = config.PlaybackEgressProxyOnly
		return cfg
	}
}

// directReplanRequestV3 is a replan of plan in the attempt f started.
func directReplanRequestV3(f *directStartV3, plan *playback.PlanV3, operation playback.ReplanOperationV3, id, transport string) playback.ReplanRequestV3 {
	return playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: operation,
		PlaybackAttemptID: f.request.PlaybackAttemptID, ReplanRequestID: id + "-request",
		FailedPlanID: plan.PlanID, PlanAttemptID: id + "-attempt", PlanAttemptKey: plan.PlanAttemptKey,
		AttemptCount: 1, PositionSeconds: 321, QualityPreference: f.request.QualityPreference, SelectedTracks: plan.SelectedTracks,
		MediaTransport: transport, ClientFeatures: f.request.ClientFeatures, Capabilities: f.request.Capabilities,
		ClientPlaybackContext: f.request.ClientPlaybackContext,
	}
}

// A seek reanchor of a direct_only session started on the API host's direct
// path must not move the media to a proxy. The pool's proxy is healthy and
// the policy is the default prefer_proxy, so only the direct_only rule keeps
// the seek on the API host, and the seek is served from it: a refusal would
// pass a test that only asks for no proxy.
func TestDirectOnlySeekReanchorNeverMovesToAProxy(t *testing.T) {
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: directPolicyDirectOnlyV3, APIReady: true, ConnectionKey: "direct:path-1", PathGeneration: 3}}
	f := newDirectStartV3(t, state, 1)
	// The proxy answers the liveness probe, so only the direct rule can keep
	// the seek off it.
	f.handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
	started, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: err=%v", err)
	}
	plan := started.PlaybackPlan
	if !strings.HasPrefix(plan.Stream.URL, "/") || plan.MediaTransport != playback.MediaTransportDirectV3 {
		t.Fatalf("fixture: start plan origin %q over %q, want the API host's direct path", urlOriginV3(plan.Stream.URL), plan.MediaTransport)
	}
	request := directReplanRequestV3(f, plan, playback.ReplanOperationSeekReanchorV3, "direct-only-seek", playback.MediaTransportDirectV3)
	request.ClientFeatures = nil
	replanned, err := f.handler.ReplanPlaybackV2(newAuthorizedPlaybackContext(), f.caller, started.SessionID, PlaybackReplanCommand{Request: request, Digest: "direct-only-seek-digest"})
	if err != nil {
		t.Fatalf("seek reanchor: %v", err)
	}
	if replanned.Terminal != nil {
		t.Fatalf("seek reanchor refused with %q, want the API host's path", replanned.Terminal.Reason)
	}
	got := replanned.PlaybackPlan
	if got == nil {
		t.Fatal("seek reanchor returned neither a plan nor a refusal")
	}
	if !strings.HasPrefix(got.Stream.URL, "/") {
		t.Fatalf("seek reanchor of a direct_only session moved its media to origin %q, labeled %q; want the API host's own path", urlOriginV3(got.Stream.URL), got.MediaTransport)
	}
}

// seekAfterStartV3 replays the frozen recipe of the started plan at a new
// position, on the transport the plan used.
func seekAfterStartV3(t *testing.T, f *directStartV3, started playback.DecisionResponseV3, id string) playback.DecisionResponseV3 {
	t.Helper()
	request := directReplanRequestV3(f, started.PlaybackPlan, playback.ReplanOperationSeekReanchorV3, id, started.PlaybackPlan.MediaTransport)
	request.ClientFeatures = nil
	replanned, err := f.handler.ReplanPlaybackV2(newAuthorizedPlaybackContext(), f.caller, started.SessionID, PlaybackReplanCommand{Request: request, Digest: id + "-digest"})
	if err != nil {
		t.Fatalf("seek reanchor: %v", err)
	}
	return replanned
}

// A seek of a session on the direct path replays a stream whose connection
// the session's attribution describes, so it never goes through a proxy: the
// route it plans leaves proxies out, and the API host serves it. The proxy that
// joins the pool after the start, under the default prefer_proxy policy, is
// what would take a seek planned like a regular session.
func TestSeekReanchorOfADirectSessionStaysOnTheAPIHost(t *testing.T) {
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic", APIReady: true, ConnectionKey: "direct:path-1", PathGeneration: 3}}
	f := newDirectStartV3(t, state, 0)
	f.handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
	started, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: err=%v", err)
	}
	if plan := started.PlaybackPlan; !strings.HasPrefix(plan.Stream.URL, "/") || plan.MediaTransport != playback.MediaTransportDirectV3 {
		t.Fatalf("fixture: start origin %q over %q, want the API host's direct path", urlOriginV3(plan.Stream.URL), plan.MediaTransport)
	}
	f.planner.proxies = directProxiesV3(1)

	replanned := seekAfterStartV3(t, f, started, "direct-session-seek")

	if replanned.Terminal != nil || replanned.PlaybackPlan == nil {
		t.Fatalf("seek of a direct session: plan %v, terminal %+v; want a plan from the API host", replanned.PlaybackPlan != nil, replanned.Terminal)
	}
	if got := replanned.PlaybackPlan; !strings.HasPrefix(got.Stream.URL, "/") || got.MediaTransport != playback.MediaTransportDirectV3 {
		t.Fatalf("seek of a direct session moved its media to origin %q over %q; want the API host's direct path", urlOriginV3(got.Stream.URL), got.MediaTransport)
	}
}

// When the operator's policy leaves a direct session's seek no route but a
// proxy, the seek ends in the same final refusal a start gets, and the session
// keeps the plan it has.
func TestSeekReanchorOfADirectSessionWithNoLegalAPIRouteIsRefusedFinally(t *testing.T) {
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic", APIReady: true, ConnectionKey: "direct:path-1", PathGeneration: 3}}
	f := newDirectStartV3(t, state, 0)
	f.handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
	started, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: err=%v", err)
	}
	f.planner.proxies = directProxiesV3(1)
	proxyOnlyRoutingV3(f.handler)

	replanned := seekAfterStartV3(t, f, started, "direct-session-seek-proxy-only")

	if replanned.Terminal == nil || replanned.Terminal.Reason != "routing_policy_unsatisfied" || replanned.Terminal.Retryable {
		t.Fatalf("seek with only a proxy route: plan %v, terminal %+v; want the final routing_policy_unsatisfied", replanned.PlaybackPlan != nil, replanned.Terminal)
	}
	record, err := f.handler.PlanStoreV3.GetAttempt(newAuthorizedPlaybackContext(), started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if got := record.CurrentPlan.Stream.URL; got != started.PlaybackPlan.Stream.URL {
		t.Fatalf("refused seek changed the stored plan's origin to %q, want %q kept", urlOriginV3(got), urlOriginV3(started.PlaybackPlan.Stream.URL))
	}
}

// A regular session seeks as it always did: a proxy that has left the pool
// does not stop the seek, whether another proxy or the API host takes it.
func TestSeekReanchorOfARegularSessionStillSeeksOffADeadProxy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		proxies   int
		remaining int
	}{
		{name: "another proxy takes it", proxies: 2, remaining: 1},
		{name: "the API host takes it", proxies: 1, remaining: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic"}}
			f := newDirectStartV3(t, state, tc.proxies)
			f.request.MediaTransport = playback.MediaTransportRegularV3
			f.handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
			started, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("start: err=%v", err)
			}
			if !strings.HasPrefix(started.PlaybackPlan.Stream.URL, f.planner.proxies[0].URL) {
				t.Fatalf("fixture: start origin %q, want the first proxy", urlOriginV3(started.PlaybackPlan.Stream.URL))
			}
			f.planner.proxies = f.planner.proxies[len(f.planner.proxies)-tc.remaining:]

			replanned := seekAfterStartV3(t, f, started, "regular-session-seek")

			if replanned.Terminal != nil || replanned.PlaybackPlan == nil {
				t.Fatalf("seek of a regular session off a dead proxy: plan %v, terminal %+v; want a plan", replanned.PlaybackPlan != nil, replanned.Terminal)
			}
		})
	}
}

// A device enrolled direct_only has no legal route when the operator pins
// every egress to proxies: no proxy can serve it and the API host may not. That
// is a final policy refusal, not retryable capacity loss, so the client stops
// and shows why. A device that takes a proxy still gets one.
func TestKnownDirectOnlyDeviceUnderProxyOnlyIsRefusedFinally(t *testing.T) {
	control := newDirectStartV3(t, &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic"}}, 1)
	control.request.MediaTransport = playback.MediaTransportRegularV3
	proxyOnlyRoutingV3(control.handler)
	if plan := control.start(t); !strings.HasPrefix(plan.Stream.URL, control.planner.proxies[0].URL) {
		t.Fatalf("fixture: automatic device origin %q, want the proxy", urlOriginV3(plan.Stream.URL))
	}

	f := newDirectStartV3(t, &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: directPolicyDirectOnlyV3}}, 1)
	f.request.MediaTransport = playback.MediaTransportRegularV3
	proxyOnlyRoutingV3(f.handler)
	response, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if err != nil || response.Terminal == nil {
		t.Fatalf("start: err=%v terminal=%+v; want a terminal refusal", err, response.Terminal)
	}
	if response.Terminal.Reason != "routing_policy_unsatisfied" || response.Terminal.Retryable {
		t.Fatalf("terminal %q retryable=%t; want routing_policy_unsatisfied, not retryable", response.Terminal.Reason, response.Terminal.Retryable)
	}
}

// When the proxy goes away after the first preview, a direct start falls back
// to the API host (TestDirectStartPassesUseMediaHostKeyDB). It must do the
// same when the proxy goes away after the second, pinned preview: the
// configured prefer_proxy fallback still holds at commit.
func TestDirectStartKeepsTheFallbackWhenTheProxyGoesAfterThePinnedPreview(t *testing.T) {
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic", APIReady: true, ConnectionKey: "direct:path-1", PathGeneration: 3}}
	f := newDirectStartV3(t, state, 1)
	// Proxy selections 1 and 2 are the two previews; every later one, the
	// commit's included, finds the proxy gone.
	f.planner.proxyLostAfter = 2
	response, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	f.planner.mu.Lock()
	proxyPlans := f.planner.proxyPlans
	f.planner.mu.Unlock()
	if proxyPlans < 3 {
		t.Fatalf("fixture: %d proxy selections, want the two previews and the commit", proxyPlans)
	}
	// The commit stays pinned to the proxy class the second pass planned for.
	// When it loses its proxy, the start plans once more under no connection
	// key and commits that plan under the operator's own policy: a fourth
	// selection. A commit left unpinned would run once and serve the second
	// pass's plan, made under the proxy's regular key, from the API host.
	if proxyPlans != 4 {
		t.Fatalf("%d proxy selections, want 4: two previews, the pinned commit, and the retry under no key", proxyPlans)
	}
	if err != nil || response.PlaybackPlan == nil {
		reason := ""
		if response.Terminal != nil {
			reason = response.Terminal.Reason
		}
		t.Fatalf("start with the proxy gone after the pinned preview: err=%v terminal=%q; want a plan on the API host, as when the proxy goes after the first preview", err, reason)
	}
	if got := response.PlaybackPlan.Stream.URL; !strings.HasPrefix(got, "/") {
		t.Fatalf("stream URL origin %q, want the API host's path", urlOriginV3(got))
	}
}

// rewriteStoredAttributionV3 rewrites the stored attempt of sessionID as an
// older server would leave it: with no plan attribution when missing is set,
// otherwise after a replan that moved the row's current replan request ID and
// left the attribution behind it.
func rewriteStoredAttributionV3(t *testing.T, handler *PlaybackHandler, sessionID string, missing bool) {
	t.Helper()
	store, ok := handler.PlanStoreV3.(*playback.MemoryPlanStoreV3)
	if !ok {
		t.Fatalf("fixture: plan store %T, want the memory store", handler.PlanStoreV3)
	}
	record, err := store.GetAttempt(context.Background(), sessionID)
	if err != nil || record.PlanAttribution == nil {
		t.Fatalf("fixture: stored attempt err=%v, want one with a plan attribution", err)
	}
	if missing {
		record.PlanAttribution = nil
	} else {
		record.CurrentReplanRequestID = "replan-by-an-older-server"
	}
	store.ReplaceAttempt(context.Background(), *record)
}

// A failure recovery that moves the media between the direct path and the
// regular one retries the recipe that was playing: the path failed, not the
// recipe (client rule 9 in docs/direct-connections-api.md). An Automatic
// client leaves the direct path after a 421, and a client whose local route
// went away moves a regular plan onto the direct path. The failed key stays
// eligible even when the client lists it as attempted. A move onto the direct
// path counts only when the replacement cannot run on the path that failed,
// and once for a plan in an attempt: while the direct path is down, when a
// proxy served the failed plan and may serve the next, or when the plan
// already ran over the direct path, even one whose generation has since
// changed, the recipe is excluded as after any failure, so a recipe that fails
// on its own is not passed between the paths at every recovery. An attempt
// whose plan attribution is missing or not current, as on a row an older
// server wrote, cannot show where the plan ran, so its recipe is excluded too.
func TestRecoveryAcrossTheDirectPath(t *testing.T) {
	const direct, regular = playback.MediaTransportDirectV3, playback.MediaTransportRegularV3
	for _, tc := range []struct {
		name     string
		policy   string
		pathLive bool
		proxies  int
		// before, when set, is the transport the attempt starts on; a first
		// recovery then moves the plan to from, and the device's direct path
		// then gets a new generation, as when a path flaps.
		before string
		// attribution, when set, rewrites the stored attempt before the tested
		// recovery: "missing" drops its plan attribution and "stale" leaves it
		// behind the row's current replan request ID.
		attribution string
		from, to    string
		wantKept    bool
	}{
		{name: "automatic client leaves the direct path", policy: "automatic", pathLive: true, from: direct, to: regular, wantKept: true},
		{name: "direct_only client moves onto the direct path", policy: directPolicyDirectOnlyV3, pathLive: true, from: regular, to: direct, wantKept: true},
		{name: "direct path down", policy: directPolicyDirectOnlyV3, from: regular, to: direct},
		{name: "a proxy served the failed plan", policy: "automatic", pathLive: true, proxies: 1, from: regular, to: direct},
		{name: "the plan already ran over the direct path", policy: "automatic", pathLive: true, before: direct, from: regular, to: direct},
		{name: "plan attribution missing", policy: directPolicyDirectOnlyV3, pathLive: true, attribution: "missing", from: regular, to: direct},
		{name: "plan attribution stale", policy: directPolicyDirectOnlyV3, pathLive: true, attribution: "stale", from: regular, to: direct},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: tc.policy, APIReady: tc.pathLive}}
			if tc.pathLive {
				state.device.ConnectionKey, state.device.PathGeneration = "direct:path-1", 3
			}
			f := newDirectStartV3(t, state, tc.proxies)
			f.request.MediaTransport = cmp.Or(tc.before, tc.from)
			// The proxy answers, so no recovery here is a node recovery.
			f.handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
			started, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
			if err != nil || started.PlaybackPlan == nil {
				t.Fatalf("start: err=%v", err)
			}
			output := f.request.ClientPlaybackContext.Output.OutputContextID
			recoverTo := func(plan *playback.PlanV3, id, transport string, attempt int) playback.DecisionResponseV3 {
				t.Helper()
				key := playback.PlanAttemptKeyV3(*plan, output, nil)
				request := directReplanRequestV3(f, plan, playback.ReplanOperationFailureRecoveryV3, id, transport)
				request.PositionSeconds = float64(30 * attempt)
				request.AttemptCount = attempt
				request.PlanAttemptKey = key
				request.AttemptedPlanKeys = []string{key}
				request.Failure = playback.FailureV3{Classification: "network_error"}
				replanned, err := f.handler.ReplanPlaybackV2(newAuthorizedPlaybackContext(), f.caller, started.SessionID, PlaybackReplanCommand{Request: request, Digest: id + "-digest"})
				if err != nil {
					t.Fatalf("recovery %s: %v", id, err)
				}
				return replanned
			}
			plan, attempt := started.PlaybackPlan, 1
			if tc.before != "" {
				moved := recoverTo(plan, "path-move", tc.from, attempt)
				if moved.PlaybackPlan == nil || playback.PlanAttemptKeyV3(*moved.PlaybackPlan, output, nil) != playback.PlanAttemptKeyV3(*plan, output, nil) {
					t.Fatalf("fixture: the first recovery from %s to %s did not keep the recipe", tc.before, tc.from)
				}
				plan, attempt = moved.PlaybackPlan, attempt+1
				state.mu.Lock()
				state.device.ConnectionKey, state.device.PathGeneration = "direct:path-2", 4
				state.mu.Unlock()
			}
			if tc.attribution != "" {
				rewriteStoredAttributionV3(t, f.handler, started.SessionID, tc.attribution == "missing")
			}
			if onProxy := strings.HasPrefix(plan.Stream.URL, "http"); plan.MediaTransport != tc.from || onProxy != (tc.proxies > 0) {
				t.Fatalf("fixture: plan on %q from origin %q, want %q from the proxy = %v", plan.MediaTransport, urlOriginV3(plan.Stream.URL), tc.from, tc.proxies > 0)
			}
			replanned := recoverTo(plan, "path-recovery", tc.to, attempt)
			got := replanned.PlaybackPlan
			kept := got != nil && playback.PlanAttemptKeyV3(*got, output, nil) == playback.PlanAttemptKeyV3(*plan, output, nil) && got.EffectiveMediaFileID == plan.EffectiveMediaFileID
			if kept != tc.wantKept {
				outcome := "a terminal"
				if got != nil {
					outcome = fmt.Sprintf("%s of file %d", got.Delivery, got.EffectiveMediaFileID)
				} else if replanned.Terminal != nil {
					outcome = replanned.Terminal.Reason
				}
				t.Fatalf("recovery from %s to %s planned %s; failed %s of file %d kept = %v, want %v",
					tc.from, tc.to, outcome, plan.Delivery, plan.EffectiveMediaFileID, kept, tc.wantKept)
			}
			if kept && got.MediaTransport != tc.to {
				t.Fatalf("recovery media_transport %q, want %q", got.MediaTransport, tc.to)
			}
		})
	}
}

// Under proxy_only, a device whose enrollment cannot be read gets no proxy, so
// its start cannot be served. That refusal is a temporary dependency failure,
// not exhausted proxy capacity: docs/architecture/api-contract.md maps a
// failed store read to 503, and an operator must be able to tell it from a
// full proxy pool. The same start with a readable store reaches the proxy.
func TestUnreadableDeviceUnderProxyOnlyIsADependencyFailure(t *testing.T) {
	healthy := newDirectStartV3(t, &directStateV3{}, 1)
	healthy.request.MediaTransport = playback.MediaTransportRegularV3
	proxyOnlyRoutingV3(healthy.handler)
	if plan := healthy.start(t); !strings.HasPrefix(plan.Stream.URL, healthy.planner.proxies[0].URL) {
		t.Fatalf("fixture: readable never-enrolled device origin %q, want the proxy", urlOriginV3(plan.Stream.URL))
	}

	f := newDirectStartV3(t, &directStateV3{err: errors.New("store unavailable")}, 1)
	f.request.MediaTransport = playback.MediaTransportRegularV3
	proxyOnlyRoutingV3(f.handler)
	response, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if response.Terminal != nil {
		t.Fatalf("start with an unreadable enrollment store under proxy_only: terminal %q; want a 503 dependency_unavailable and no stored decision", response.Terminal.Reason)
	}
	operationErr, ok := errors.AsType[*PlaybackOperationError](err)
	if !ok || operationErr.Status != http.StatusServiceUnavailable || operationErr.Code != "dependency_unavailable" {
		t.Fatalf("start with an unreadable enrollment store under proxy_only: err=%v; want a 503 dependency_unavailable", err)
	}
}

// A direct_only device reaches no proxy, so on a worker_only deployment a
// progressive remux has no route it can take, and the remux must escalate to
// HLS exactly as it does when the pool holds no proxy
// (TestEscalateRefusedProgressiveRemuxV3StillEscalatesWithoutAnyProxyOrigin).
// The same fixture without the direct_only state keeps the progressive remux
// (TestEscalateRefusedProgressiveRemuxV3SkipsEscalationWhenOriginsHaveAProxy).
func TestEscalateRefusedProgressiveRemuxV3IgnoresProxiesADirectOnlyDeviceCannotUse(t *testing.T) {
	handler, input, result := escalationFixtureV3(t, true)
	handler.NodePlanner.(*recordingNodePlannerV3).plan.ProxyNode = &nodepool.Node{URL: "http://proxy-1"}
	handler.ProxyGrantStore = &recordingRecipeCardStoreV3{}

	escalated, transportErr := handler.escalateRefusedProgressiveRemuxV3(directOnlyContextV3(context.Background()), authorizedOriginsModeV3(), func() playback.PlannerInputV3 { return input }, result)
	if transportErr != nil {
		t.Fatalf("escalation error = %#v", transportErr)
	}
	if escalated.Plan == nil || escalated.Plan.Delivery != playback.DeliveryRemuxHLSV3 {
		delivery := playback.DeliveryV3("")
		if escalated.Plan != nil {
			delivery = escalated.Plan.Delivery
		}
		t.Fatalf("direct_only device kept delivery %q on a worker_only deployment whose only proxy it cannot use; want %q", delivery, playback.DeliveryRemuxHLSV3)
	}
}

// The pin of a second planning pass keeps the committed route on the proxy
// class, but a workload the operator set to api_only stays api_only: the pin
// may narrow the operator's policy, never widen it.
func TestPinProxyEgressKeepsAnOperatorAPIOnlyWorkload(t *testing.T) {
	handler := NewPlaybackHandler(playback.NewSessionManager(0, 0))
	policy := config.DefaultPlaybackRoutingPolicy()
	policy.VideoTranscodeEgress = config.PlaybackEgressAPIOnly
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(withPlaybackRoutingPolicySnapshotV3(context.Background(), policy))
	pinned := handler.playbackRoutingPolicyForContextV3(pinProxyEgressV3(handler, r).Context())
	if pinned.DirectPlayEgress != config.PlaybackEgressProxyOnly {
		t.Fatalf("fixture: pinned direct play egress %q, want proxy_only", pinned.DirectPlayEgress)
	}
	if pinned.VideoTranscodeEgress != config.PlaybackEgressAPIOnly {
		t.Fatalf("pinned video transcode egress %q, want the operator's api_only kept", pinned.VideoTranscodeEgress)
	}
}

// A probe receipt names the path the probe request arrived on. When the
// device's path was replaced between the request's arrival (generation 5 on
// the request) and the receipt (generation 6 in the direct state), the receipt
// must not certify the replacement path.
func TestProbeConnectionReceiptRefusesAPathReplacedSinceTheRequestArrived(t *testing.T) {
	const user, device = 7, "tv-1"
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic", APIReady: true, ConnectionKey: "direct:api-path-2", PathGeneration: 6}}
	h := &PlaybackHandler{JWTSecret: receiptSecretV3, DirectState: state}
	arrived := &netaccess.DirectPath{HostID: "api", PeerKey: "nodekey:peer", UserID: user, DeviceID: device, Class: "direct", PathGeneration: 5}
	receipt := h.ProbeConnectionReceipt(netaccess.WithPath(context.Background(), netaccess.Path{Direct: arrived}), user, device)
	if receipt == "" {
		return
	}
	claims, err := streamtoken.Verify(receipt, receiptSecretV3)
	if err != nil {
		t.Fatalf("receipt does not verify: %v", err)
	}
	t.Fatalf("a request that arrived on path generation 5 got a %s receipt for generation %d", claims.ConnectionClass, claims.PathGeneration)
}

// Progressive-remux planning counts only executors the request can reach. A
// direct_only device reaches no proxy, so a remux transformation that only a
// proxy advertises is not available to plan for it; otherwise the planner picks
// a progressive remux whose every route the direct_only rule then removes.
func TestProgressiveRemuxPlanningLeavesOutProxyExecutorsForDirectOnly(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: []playback.TransformationV3{{
			Name: playback.TransformationAudioToAACV3, Executor: playback.ExecutorServerV3,
			RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3,
		}}})
	}))
	t.Cleanup(proxy.Close)
	// The API host defines the conversion but cannot run it.
	local := playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{{
		Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3,
	}})
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.NodePlanner = enumeratingNodePlannerV3{proxyURLs: []string{proxy.URL}}
	useDefaultRoutingV3(handler)

	if !handler.progressiveRemuxPlanningRegistryWithInputsV3(t.Context(), local, true).Available(playback.TransformationAudioToAACV3) {
		t.Fatal("fixture: the proxy's audio conversion is not available to a regular request")
	}
	if handler.progressiveRemuxPlanningRegistryWithInputsV3(directOnlyContextV3(t.Context()), local, true).Available(playback.TransformationAudioToAACV3) {
		t.Fatal("a direct_only request plans with an audio conversion only a proxy it cannot use advertises")
	}
}

// learned_limit=clear deletes the limit of the connection that serves the
// start. A direct start that a proxy serves plans under the regular key, so
// the regular connection's limit is the one cleared; the next Auto start on any
// regular route must not apply it again.
func TestDirectStartClearRemovesTheServingConnectionsLimitDB(t *testing.T) {
	f, _, _ := directLimitsV3(t, 1)
	f.request.LearnedLimit = playback.LearnedLimitClearV3
	plan := f.startAuto(t)
	if !strings.HasPrefix(plan.Stream.URL, f.planner.proxies[0].URL) || plan.MediaTransport != playback.MediaTransportRegularV3 {
		t.Fatalf("fixture: plan origin %q over %q, want the proxy and a regular transport", urlOriginV3(plan.Stream.URL), plan.MediaTransport)
	}
	remote := clientip.SetContext(context.Background(), "203.0.113.7")
	regularKey, _ := connectionstore.Key(remote, f.handler.JWTSecret, connectionstore.ClassRegular, "")
	limit, err := f.handler.Connections.Get(t.Context(), f.caller.UserID, "tv-1", regularKey)
	if err != nil {
		t.Fatal(err)
	}
	if limit != nil {
		t.Fatalf("learned_limit=clear on a start the proxy served left the regular connection's limit of %d kbps", limit.Kbps)
	}
}

// A proxy sourceRefused recovery retries the same plan through the API origin.
// The replan is then served by the API host over the direct path, so it plans
// under the direct key's limit, not the limit of the proxy it left.
func TestSourceRefusedRecoveryPlansUnderTheServingHostsKeyDB(t *testing.T) {
	f, _, directLimit := directLimitsV3(t, 1)
	// The refusing proxy still answers, so the preview can select it again.
	f.handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
	started, err := f.startAutoResponse()
	if err != nil || started.PlaybackPlan == nil || !strings.HasPrefix(started.PlaybackPlan.Stream.URL, f.planner.proxies[0].URL) {
		t.Fatalf("fixture: start err=%v, want a plan on the proxy", err)
	}
	plan := started.PlaybackPlan
	request := directReplanRequestV3(f, plan, playback.ReplanOperationFailureRecoveryV3, "source-refused", playback.MediaTransportDirectV3)
	request.PositionSeconds = 30
	request.Failure = playback.FailureV3{Classification: "sourceRefused"}
	ctx := apimw.SetClaims(newAuthorizedPlaybackContext(), &auth.Claims{UserID: f.caller.UserID, Role: "user", TokenType: auth.TokenTypeAccess})
	ctx = clientip.SetContext(ctx, "203.0.113.7")
	replanned, err := f.handler.ReplanPlaybackV2(ctx, f.caller, started.SessionID, PlaybackReplanCommand{Request: request, Digest: "source-refused-digest"})
	if err != nil || replanned.PlaybackPlan == nil {
		t.Fatalf("recovery: err=%v", err)
	}
	got := replanned.PlaybackPlan
	if !strings.HasPrefix(got.Stream.URL, "/") || got.MediaTransport != playback.MediaTransportDirectV3 {
		t.Fatalf("fixture: recovery origin %q over %q, want the API host's direct path", urlOriginV3(got.Stream.URL), got.MediaTransport)
	}
	if got.BandwidthLimit == nil || got.BandwidthLimit.Kbps != directLimit {
		t.Fatalf("a recovery served over the direct path carries limit %+v, want the direct key's %d kbps", got.BandwidthLimit, directLimit)
	}
}

// A worker that refused the mount gets one start. This start then plays on
// another executor or ends in a retryable refusal, even if it loses its proxy.
func TestDirectStartAfterMountRefusal(t *testing.T) {
	for _, tc := range []struct {
		name           string
		loseProxy      bool
		softwareStatus int
		wantPrefix     string
	}{
		{"lost proxy", true, http.StatusAccepted, "/"},
		{"healthy proxy", false, http.StatusAccepted, testLANProxyURL},
		{"no other worker", false, 0, ""},
		{"lost proxy and preflight rejection", true, http.StatusUnprocessableEntity, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := startAfterWorkerRefusal(t, tc.loseProxy, tc.softwareStatus, false, nodepool.SourceAccessLocal)
			if tc.wantPrefix == "" {
				if response.Terminal == nil || response.Terminal.Reason != transcodeStartFailedReasonV3 || !response.Terminal.Retryable {
					t.Fatalf("want retryable worker refusal, got %+v", response.Terminal)
				}
			} else if response.PlaybackPlan == nil || !strings.HasPrefix(response.PlaybackPlan.Stream.URL, tc.wantPrefix) {
				t.Fatalf("want prefix %q, got plan=%+v terminal=%+v", tc.wantPrefix, response.PlaybackPlan, response.Terminal)
			}
		})
	}
}

// A worker reading from the core can stage a text track on the next
// attempt after a temporary read failure. There is no other executor. Its
// untagged 409 keeps the retry even while the core still records the worker
// as reading its own mount, as during a source access change.
func TestDirectStartRetriesRelayedSubtitleStaging(t *testing.T) {
	for _, recorded := range []string{nodepool.SourceAccessCore, nodepool.SourceAccessLocal} {
		t.Run(recorded, func(t *testing.T) {
			response := startAfterWorkerRefusal(t, false, 0, true, recorded)
			if response.PlaybackPlan == nil || response.PlaybackPlan.Subtitle.Mode != playback.SubtitleBurnInV3 {
				t.Fatalf("want a playable burn-in after retry, got plan=%+v terminal=%+v", response.PlaybackPlan, response.Terminal)
			}
		})
	}
}

// startAfterWorkerRefusal starts playback where the hardware worker, which
// the core records with recordedAccess, refuses its first start: with an
// untagged 409 for subtitleStaging, otherwise with its mount's tagged 409, or
// 503 when it also loses the proxy.
func startAfterWorkerRefusal(t *testing.T, loseProxy bool, softwareStatus int, subtitleStaging bool, recordedAccess string) playback.DecisionResponseV3 {
	t.Helper()
	f := newDirectStartV3(t, &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic", APIReady: true, ConnectionKey: "direct:path-1", PathGeneration: 3}}, 1)
	file := stableToneMapTransportFileV3(t)
	video := &file.VideoTracks[0]
	video.Width = 1920
	video.Height = 1080
	file.Resolution = "1080p"
	video.VideoRange = "HDR10"
	video.VideoRangeType = "HDR10"
	video.DVProfile = 0
	video.DVBLCompatID = 0
	video.DVConfigPresent = false
	video.DVBLCompatIDPresent = false
	video.DVBLPresent = false
	video.DVRPUPresent = false
	if subtitleStaging {
		file.SubtitleTracks = []models.SubtitleTrack{{Index: 0, Codec: "ass"}}
		f.request.SubtitleTrackIndex = new(0)
	}
	f.handler.fileResolver = mapPlaybackFileResolver{files: map[int]*models.MediaFile{file.ID: file}}
	f.handler.FileVersionFetcher = nil
	f.request.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true, VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"}}
	f.handler.NodeKeys = nodeauthtest.SameKey("test-secret")
	f.handler.PlaybackConfig = func() config.PlaybackConfig {
		return config.PlaybackConfig{TranscodeEnabled: true, HWAccel: playback.HWAccelNone, Routing: config.DefaultPlaybackRoutingPolicy()}
	}
	f.handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{config.PlaybackTranscodeSoftwareToneMapSettingKey: "true", config.PlaybackTranscodeHardwareToneMapSettingKey: "true"}}
	f.handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
	registry := playback.NewTransformationRegistryV3([]playback.TransformationSpecV3{
		{Name: playback.TransformationVideoToH264V3, RecipeVersion: playback.TransformationVideoToH264RecipeVersionV3, Available: true},
		{Name: playback.TransformationAudioToAACV3, RecipeVersion: playback.TransformationAudioToAACRecipeVersionV3, Available: true},
		{Name: playback.TransformationHDRToSDRToneMapV3, RecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3, Available: true},
	})
	presetLocalRegistryV3(f.handler, registry.OnlyAdvertised(nil))
	f.handler.v3ToneMapProbe = func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
		return tonemap.ProbeResult{}, nil
	}
	proxies := nodepool.NewProxyPool()
	proxies.SetNodes([]*nodepool.Node{{ID: 41, URL: testLANProxyURL, Enabled: true, Healthy: true}})
	var refusals atomic.Int32
	refuse := func(w http.ResponseWriter) {
		refusals.Add(1)
		switch {
		case loseProxy:
			proxies.SetNodes(nil)
			w.Header().Set(transcodenode.SourceErrorHeader, transcodenode.MountUnresponsiveCode)
			w.WriteHeader(http.StatusServiceUnavailable)
		case subtitleStaging:
			w.WriteHeader(http.StatusConflict)
		default:
			w.Header().Set(transcodenode.SourceErrorHeader, transcodenode.MountMismatchCode)
			w.WriteHeader(http.StatusConflict)
		}
	}
	worker := func(hardware bool) *httptest.Server {
		caps := tonemap.Capabilities{{Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}}}
		if hardware {
			caps = append(caps, tonemap.Capability{Mode: tonemap.ModeHardware, Backend: tonemap.BackendNVENC, Filter: tonemap.HardwareFilterCUDA, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ}})
		}
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/hw-capabilities":
				writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: registry.Advertised(), ToneMapCapabilities: caps})
			case "/transcode/start":
				if hardware && (!subtitleStaging || refusals.Load() == 0) {
					refuse(w)
					return
				}
				if softwareStatus == http.StatusUnprocessableEntity {
					w.Header().Set(transcodenode.ToneMapExecutionErrorHeader, transcodenode.ToneMapSourcePreflightRejectedCode)
					w.WriteHeader(softwareStatus)
					return
				}
				writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{ThrottleSeconds: playback.DefaultTranscodeThrottleSeconds, ToneMapMode: tonemap.ModeSoftware})
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		t.Cleanup(node.Close)
		return node
	}
	transcodes := nodepooltest.NewTranscodePool()
	nodes := []*nodepool.Node{{ID: 1, URL: worker(true).URL, SourceAccess: recordedAccess, Enabled: true, Healthy: true}}
	if softwareStatus != 0 {
		nodes = append(nodes, &nodepool.Node{ID: 2, URL: worker(false).URL, Enabled: true, Healthy: true})
	} else {
		proxyOnlyRoutingV3(f.handler)
	}
	transcodes.SetNodes(nodes)
	f.handler.NodePlanner = nodepool.NewPlanner(proxies, transcodes)
	response, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if err != nil {
		t.Fatal(err)
	}
	if refusals.Load() != 1 {
		t.Fatalf("mount refusals = %d, want one", refusals.Load())
	}
	return response
}

// A device's engine counts its path to the API host as direct before the host
// does, so a start that asks for direct can find the host's path not ready yet.
// The start reads the device through AwaitDevice, which waits for the host to
// confirm a path the device already confirms, and plans on what it then reads:
// the direct path. So does a replan that asks for direct. A start that asks for
// regular, a seek re-anchor, which keeps its session's transport, and the probe
// redirect, which reads no path, never wait.
func TestDirectStartPlansOnThePathTheReadWaitedFor(t *testing.T) {
	settled := directconn.DeviceDirect{Policy: directPolicyDirectOnlyV3, APIReady: true, ConnectionKey: "direct:path-1", PathGeneration: 3}
	state := &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: directPolicyDirectOnlyV3}, settled: &settled}
	f := newDirectStartV3(t, state, 0)
	started, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: err=%v", err)
	}
	if got := started.PlaybackPlan.MediaTransport; got != playback.MediaTransportDirectV3 {
		t.Fatalf("direct start whose path settled during the read: media_transport %q, want direct", got)
	}
	waited := func() bool {
		state.mu.Lock()
		defer state.mu.Unlock()
		return state.settled == nil
	}
	notReady := directconn.DeviceDirect{Policy: directPolicyDirectOnlyV3}
	recovered := settled
	state.mu.Lock()
	state.device, state.settled = notReady, &recovered
	state.mu.Unlock()
	request := directReplanRequestV3(f, started.PlaybackPlan, playback.ReplanOperationOutputChangeV3, "direct-output-change", playback.MediaTransportDirectV3)
	cmd := PlaybackReplanCommand{Request: request, Digest: "direct-output-change-digest"}
	replanned, err := f.handler.ReplanPlaybackV2(newAuthorizedPlaybackContext(), f.caller, started.SessionID, cmd)
	if err != nil || replanned.PlaybackPlan == nil || replanned.PlaybackPlan.MediaTransport != playback.MediaTransportDirectV3 {
		t.Fatalf("direct replan whose path settled during the read: err=%v plan %+v; want a direct plan", err, replanned.PlaybackPlan != nil)
	}
	again := settled
	state.mu.Lock()
	state.settled = &again
	state.mu.Unlock()
	if _, err := f.handler.ReplanPlaybackV2(newAuthorizedPlaybackContext(), f.caller, started.SessionID, cmd); err != nil || waited() {
		t.Fatalf("a completed replan should replay without waiting: %v", err)
	}
	seekAfterStartV3(t, f, started, "direct-seek")
	if waited() {
		t.Fatal("a seek re-anchor read the device through the wait")
	}
	if _, err := f.handler.PlaybackProbeRedirect(newAuthorizedPlaybackContext(), f.caller.UserID, 1<<20, f.caller.ConnectionDeviceID, playback.MediaTransportDirectV3); err != nil {
		t.Fatalf("probe redirect: %v", err)
	}
	if waited() {
		t.Fatal("the probe redirect read the device through the wait")
	}

	regular := newDirectStartV3(t, &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: directPolicyDirectOnlyV3}, settled: &settled}, 0)
	regular.request.MediaTransport = playback.MediaTransportRegularV3
	regular.start(t)
	regular.state.mu.Lock()
	regularWaited := regular.state.settled == nil
	regular.state.mu.Unlock()
	if regularWaited {
		t.Fatal("a start that asked for regular read the device through the wait")
	}
}

type duringDirectWait struct {
	directconn.DirectState
	run func()
}

func (s duringDirectWait) PreparePathWait(ctx context.Context, user int, device string) func(context.Context) {
	s.run()
	return s.DirectState.PreparePathWait(ctx, user, device)
}

// The stop can already be durable on another replica while this process still
// has the session. Even a completed replan must not replay a stopped stream.
func TestDirectReplanHonorsAStopDuringTheWait(t *testing.T) {
	f := newDirectStartV3(t, &directStateV3{enrolled: true, device: directconn.DeviceDirect{Policy: "automatic", APIReady: true}}, 0)
	ctx := newAuthorizedPlaybackContext()
	started, err := f.handler.StartPlaybackV2(ctx, f.caller, f.request)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: %v", err)
	}
	req := directReplanRequestV3(f, started.PlaybackPlan, playback.ReplanOperationOutputChangeV3, "stop-during-wait", playback.MediaTransportDirectV3)
	cmd := PlaybackReplanCommand{Request: req, Digest: "stop-during-wait"}
	f.handler.DirectState = duringDirectWait{f.state, func() {
		if len(f.handler.v3ReplanSlots) != 0 || len(f.handler.v3ReplanLocks) != 0 {
			t.Fatal("waiting for a path held a replan slot or lock")
		}
		// Another replica completes the same request during the wait.
		winner := newDirectStartV3(t, f.state, 0).handler
		winner.PlanStoreV3, winner.sessionMgr = f.handler.PlanStoreV3, f.handler.sessionMgr
		if got, err := winner.ReplanPlaybackV2(ctx, f.caller, started.SessionID, cmd); err != nil || got.PlaybackPlan == nil {
			t.Fatalf("concurrent replan: %v", err)
		}
		store := f.handler.PlanStoreV3.(playback.ProgressStoreV3)
		if _, _, err := store.StopAttempt(ctx, started.SessionID, adminStopID(started.SessionID), nil); err != nil {
			t.Fatal(err)
		}
	}}
	got, err := f.handler.ReplanPlaybackV2(ctx, f.caller, started.SessionID, cmd)
	if op, ok := errors.AsType[*PlaybackOperationError](err); !ok || op.Status != http.StatusGone || got.PlaybackPlan != nil {
		t.Fatalf("replay after admin stop: plan %v, error %v, want 410", got.PlaybackPlan != nil, err)
	}
}

// A canceled request queued behind a busy session must release its slot even
// if the first request has yet to release the session.
func TestDirectReplanCancellationReleasesSlotWhileSessionIsBusy(t *testing.T) {
	f := newDirectStartV3(t, &directStateV3{enrolled: true}, 0)
	started, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: %v", err)
	}
	req := directReplanRequestV3(f, started.PlaybackPlan, playback.ReplanOperationOutputChangeV3, "busy-session", playback.MediaTransportDirectV3)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(newAuthorizedPlaybackContext())
		defer cancel()
		h := f.handler
		unlock, err := h.lockReplanV3(ctx, started.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := h.ReplanPlaybackV2(ctx, f.caller, started.SessionID, PlaybackReplanCommand{Request: req, Digest: "busy-session"})
			done <- err
		}()
		synctest.Wait()
		if len(h.v3ReplanSlots) != 1 {
			t.Error("fixture did not queue behind the active replan")
		}
		cancel()
		synctest.Wait()
		if len(h.v3ReplanSlots) != 0 {
			t.Error("canceled replan retained its slot")
		}
		unlock()
		if err := <-done; err == nil || len(h.v3ReplanLocks) != 0 {
			t.Errorf("canceled replan: err %v, locks %d", err, len(h.v3ReplanLocks))
		}
	})
}

// A stale or foreign attempt must not trigger a speculative coordination read.
// The locked attempt check still owns the response.
func TestDirectReplanSkipsPreflightForAnotherProfile(t *testing.T) {
	f := newDirectStartV3(t, &directStateV3{enrolled: true}, 0)
	ctx := newAuthorizedPlaybackContext()
	started, err := f.handler.StartPlaybackV2(ctx, f.caller, f.request)
	if err != nil || started.PlaybackPlan == nil {
		t.Fatalf("start: %v", err)
	}
	req := directReplanRequestV3(f, started.PlaybackPlan, playback.ReplanOperationOutputChangeV3, "wrong-profile", playback.MediaTransportDirectV3)
	f.handler.DirectState = duringDirectWait{f.state, func() { t.Error("waited for a foreign session") }}
	other := f.caller
	other.ProfileID = "profile-2"
	ctx = apimw.SetProfileID(ctx, other.ProfileID)
	_, err = f.handler.ReplanPlaybackV2(ctx, other, started.SessionID, PlaybackReplanCommand{Request: req, Digest: "wrong-profile"})
	if op, ok := errors.AsType[*PlaybackOperationError](err); !ok || op.Status != http.StatusForbidden {
		t.Fatalf("foreign session: %v, want 403", err)
	}
}

// A burst of requests must not create an unbounded number of reads before
// normal replan admission. The extra request can go straight to admission.
func TestDirectReplanBoundsPreflightReads(t *testing.T) {
	f := newDirectStartV3(t, &directStateV3{enrolled: true}, 0)
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{}, maxConcurrentReplansV3+1)
		release := make(chan struct{})
		f.handler.DirectState = duringDirectWait{f.state, func() {
			entered <- struct{}{}
			<-release
		}}
		for i := range maxConcurrentReplansV3 + 1 {
			caller := f.caller
			caller.ConnectionDeviceID = fmt.Sprintf("tv-%d", i)
			ctx := playbackCallerSessionRequest(t.Context(), caller, "busy").Context()
			go f.handler.awaitDirectPathV3(ctx, caller.UserID)
		}
		synctest.Wait()
		if n := len(entered); n != maxConcurrentReplansV3 {
			t.Errorf("simultaneous coordination reads = %d, want %d", n, maxConcurrentReplansV3)
		}
		close(release)
	})
}

type waitingDirectPathV3 struct {
	directconn.DirectState
	lookups, waits int
	release        chan struct{}
}

func (s *waitingDirectPathV3) PreparePathWait(context.Context, int, string) func(context.Context) {
	s.lookups++
	return func(context.Context) {
		s.waits++
		<-s.release
	}
}

// A path confirmation can take much longer than the lookup. A new device
// still gets a lookup, and a retry can reuse the first device's answer.
func TestDirectReplanPathWaitReleasesLookupCapacity(t *testing.T) {
	f := newDirectStartV3(t, &directStateV3{enrolled: true}, 0)
	synctest.Test(t, func(t *testing.T) {
		s := &waitingDirectPathV3{DirectState: f.state, release: make(chan struct{})}
		defer close(s.release)
		f.handler.DirectState = s
		start := func(i int) {
			caller := f.caller
			caller.ConnectionDeviceID = fmt.Sprintf("tv-%d", i)
			ctx := playbackCallerSessionRequest(t.Context(), caller, "waiting").Context()
			go f.handler.awaitDirectPathV3(ctx, caller.UserID)
			synctest.Wait() // Each caller reaches its path wait before the next starts.
		}
		for i := range maxConcurrentReplansV3 {
			start(i)
		}
		start(maxConcurrentReplansV3)
		start(0)
		if s.lookups != maxConcurrentReplansV3+1 || s.waits != maxConcurrentReplansV3+2 {
			t.Errorf("got %d lookups and %d path waits, want one lookup per device and one wait per caller", s.lookups, s.waits)
		}
	})
}

// Identical retries can both pass the initial attempt check. Only one needs
// to read the device to find out whether the host expects a path.
func TestDirectReplanRetriesSharePreflight(t *testing.T) {
	f := newDirectStartV3(t, &directStateV3{enrolled: true}, 0)
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		f.handler.DirectState = duringDirectWait{f.state, func() {
			entered <- struct{}{}
			<-release
		}}
		ctx := playbackCallerSessionRequest(t.Context(), f.caller, "retry").Context()
		done := make(chan struct{}, 2)
		for range 2 {
			go func() {
				f.handler.awaitDirectPathV3(ctx, f.caller.UserID)
				done <- struct{}{}
			}()
		}
		synctest.Wait()
		if len(entered) != 1 || len(done) != 0 {
			t.Errorf("while lookup pending: %d preliminary reads, %d early returns", len(entered), len(done))
		}
		close(release)
		<-done
		<-done
	})
}

// A store read that loses its caller returns no claim. A live retry can
// still settle the path once the store answers.
type pendingDirectLookupV3 struct {
	directconn.DirectState
	release chan struct{}
}

func (s pendingDirectLookupV3) PreparePathWait(ctx context.Context, user int, device string) func(context.Context) {
	select {
	case <-ctx.Done():
		return nil
	case <-s.release:
		return s.DirectState.PreparePathWait(ctx, user, device)
	}
}

func TestDirectReplanRetryOutlivesCanceledLookup(t *testing.T) {
	ready := directconn.DeviceDirect{APIReady: true}
	f := newDirectStartV3(t, &directStateV3{enrolled: true, settled: &ready}, 0)
	synctest.Test(t, func(t *testing.T) {
		s := pendingDirectLookupV3{f.state, make(chan struct{})}
		f.handler.DirectState = s
		ctx := playbackCallerSessionRequest(t.Context(), f.caller, "retry").Context()
		owner, cancel := context.WithCancel(ctx)
		defer cancel()
		start := func(ctx context.Context) <-chan struct{} {
			done := make(chan struct{})
			go func() {
				defer close(done)
				f.handler.awaitDirectPathV3(ctx, f.caller.UserID)
			}()
			synctest.Wait()
			return done
		}
		first := start(owner)
		retry := start(ctx)
		cancel()
		<-first
		synctest.Wait()
		close(s.release)
		<-retry
		if d, _, _ := f.state.Device(ctx, f.caller.UserID, f.caller.ConnectionDeviceID); !d.APIReady {
			t.Error("the first caller's cancellation prevented the live retry from settling the path")
		}
		if len(f.handler.v3DirectPreflights) != 0 {
			t.Error("completed requests left a preliminary lookup registered")
		}
	})
}

// A speculative read must leave time for the locked read and the decision.
// Both the caller doing the read and a retry can return to normal admission.
func TestDirectReplanSlowLookupLeavesTimeForAdmission(t *testing.T) {
	f := newDirectStartV3(t, &directStateV3{enrolled: true}, 0)
	synctest.Test(t, func(t *testing.T) {
		f.handler.DirectState = pendingDirectLookupV3{f.state, make(chan struct{})}
		ctx := playbackCallerSessionRequest(t.Context(), f.caller, "busy").Context()
		start := time.Now()
		done := make(chan time.Duration, 2)
		for _, limit := range []time.Duration{time.Second, 80 * time.Millisecond} {
			go func() {
				request, cancel := context.WithTimeout(ctx, limit)
				defer cancel()
				f.handler.awaitDirectPathV3(request, f.caller.UserID)
				if request.Err() != nil {
					t.Errorf("preliminary lookup consumed the entire %v request deadline", limit)
				}
				done <- time.Since(start)
			}()
			synctest.Wait()
		}
		for range 2 {
			if elapsed := <-done; elapsed > 100*time.Millisecond {
				t.Errorf("stalled lookup delayed admission by %v", elapsed)
			}
		}
		if len(f.handler.v3DirectPreflights) != 0 {
			t.Error("timed out lookup still registered")
		}
	})
}
