package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/playback"
)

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
		if _, _, err := store.StopAttempt(ctx, started.SessionID, adminStopID(started.SessionID), nil, playback.StopMetadata{}); err != nil {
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
