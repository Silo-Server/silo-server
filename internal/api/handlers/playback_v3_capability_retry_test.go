package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// A capability lookup overtaken by an invalidation was handing the caller the
// pre-invalidation report, and that caller goes on to pick transformations and
// a tone-map executor from it — possibly hardware the newer report says is
// gone. It re-probes instead.
func TestLookupRemoteCapabilitiesRefetchesWhenOvertakenMidFlight(t *testing.T) {
	handler := newKeyedPlaybackHandler(nil)
	var fetches atomic.Int32

	// Captured after the server exists; the cache is keyed by the URL the lookup
	// was given, which is not the Host header the node sees.
	var nodeURL string
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempt := fetches.Add(1)
		if attempt == 1 {
			// The health sweep notices the node changed while this first read is
			// still in flight. The counter is bumped directly rather than through
			// RefreshNodeCapabilitiesV3, which would also start a background
			// re-probe and make the fetch count say nothing about this lookup.
			handler.v3NodeCapabilitiesMu.Lock()
			if handler.v3NodeCapabilityInvalidations == nil {
				handler.v3NodeCapabilityInvalidations = make(map[string]uint64)
			}
			handler.v3NodeCapabilityInvalidations[nodeURL]++
			handler.v3NodeCapabilitiesMu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resolved":       "qsv",
			"render_devices": []string{"/dev/dri/renderD128"},
			"transformations": []map[string]any{
				{"name": "hdr_to_sdr_tone_map", "executor": "qsv", "recipe_version": "v3"},
			},
		})
	}))
	t.Cleanup(node.Close)
	nodeURL = node.URL

	if _, err := handler.lookupRemoteCapabilitiesV3(context.Background(), nodeauth.TargetTranscode, nodeURL, false); err != nil {
		t.Fatalf("lookupRemoteCapabilitiesV3: %v", err)
	}
	if got := fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want the overtaken read repeated exactly once", got)
	}
}

// An acceleration change makes a node's inventory wrong and its next capability
// matrix cold — which is exactly when the read is slowest. Dropping the learned
// budget along with the inventory sent the refresh that invalidation triggers
// back to the 120s fallback, short of what a two-device node legitimately asks
// for, so planning lost its inventory precisely after the invalidation.
func TestRefreshNodeCapabilitiesKeepsTheLearnedProbeBudget(t *testing.T) {
	handler := newKeyedPlaybackHandler(nil)

	// The invalidation under test also starts a background re-probe, and a
	// local node answers it in well under a millisecond. Left free, that probe
	// refills the cache between the invalidation and the check that it was
	// emptied whenever the test goroutine is descheduled in between — which a
	// loaded package run does routinely. The node holds the second read until
	// the assertions have run, so the cache state they inspect is the
	// invalidation's, not the scheduler's.
	var fetches atomic.Int32
	reprobeStarted := make(chan struct{})
	releaseReprobe := make(chan struct{})
	advertised := playback.CapabilityRequestTimeout(tonemap.BackendQSV, "/dev/dri/renderD128") + 15*time.Second
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fetches.Add(1) == 2 {
			close(reprobeStarted)
			<-releaseReprobe
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resolved":                 "qsv",
			"probe_request_timeout_ms": advertised.Milliseconds(),
		})
	}))
	t.Cleanup(node.Close)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseReprobe) }) }
	// Registered after node.Close so it runs first: Close waits for the held
	// request, and a failed assertion must not turn into a hang.
	t.Cleanup(release)

	if _, err := handler.lookupRemoteCapabilitiesV3(context.Background(), nodeauth.TargetTranscode, node.URL, false); err != nil {
		t.Fatalf("lookupRemoteCapabilitiesV3: %v", err)
	}
	learned := handler.remoteToneMapProbeTimeoutV3(node.URL)
	if learned != advertised {
		t.Fatalf("learned budget = %v, want the advertised %v", learned, advertised)
	}

	handler.RefreshNodeCapabilitiesV3(node.URL)
	select {
	case <-reprobeStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("invalidation did not start the background re-probe it owes")
	}

	if got := handler.remoteToneMapProbeTimeoutV3(node.URL); got != learned {
		t.Fatalf("budget after invalidation = %v, want the learned %v — the refresh it triggers is sized from this",
			got, learned)
	}
	// The inventory itself is still discarded; only the budget survives. With
	// the re-probe held at the node, an entry here can only be the one the
	// invalidation should have removed.
	handler.v3NodeCapabilitiesMu.Lock()
	_, cached := handler.v3NodeCapabilities[transcodeCapabilityKey(node.URL)]
	handler.v3NodeCapabilitiesMu.Unlock()
	if cached {
		t.Fatal("invalidation left the inventory cached")
	}

	// Let the re-probe finish and refill the cache before the node goes away,
	// so the background goroutine does not outlive the test that started it.
	release()
	waitForCachedNodeCapabilitiesV3(t, handler, node.URL)
}

// Concurrent lookups for one node share a single fetch. A planning lookup with
// a short deadline can be the one that starts it; when its deadline passed, the
// transport-time lookup that joined failed with that deadline too, rejecting a
// node it had the budget to validate.
func TestSharedCapabilityFetchOutlivesTheLeadersDeadline(t *testing.T) {
	handler := newKeyedPlaybackHandler(nil)
	var fetches atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fetches.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resolved": "none",
			"transformations": []map[string]any{
				{"name": "video_to_h264", "executor": "software", "recipe_version": "v3"},
			},
		})
	}))
	t.Cleanup(node.Close)

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := handler.lookupRemoteCapabilitiesV3(leaderCtx, nodeauth.TargetTranscode, node.URL, true)
		leaderErr <- err
	}()
	<-started

	joined := make(chan error, 1)
	go func() {
		_, err := handler.lookupRemoteCapabilitiesV3(context.Background(), nodeauth.TargetTranscode, node.URL, false)
		joined <- err
	}()
	// Whether the joiner reaches the shared fetch before or after the leader
	// leaves, the fetch must outlive the leader and answer the joiner.
	cancelLeader()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want its own cancellation", err)
	}
	close(release)
	if err := <-joined; err != nil {
		t.Fatalf("joined lookup failed with the leader's error: %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("fetches = %d, want the joiner served by the one shared fetch", got)
	}
	if _, err := handler.lookupRemoteCapabilitiesV3(context.Background(), nodeauth.TargetTranscode, node.URL, true); err != nil {
		t.Fatalf("planning lookup after the shared fetch = %v, want the cached report", err)
	}
}

// A Vulkan deadline doesn't invalidate a worker's successful remux check.
// Even a failed early retry must leave that check available until it expires.
func TestRemoteRemuxSurvivesVulkanRetry(t *testing.T) {
	h := newKeyedPlaybackHandler(nil)
	var requests atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) > 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-Silo-Tone-Map-Probe-Timeout", "pq")
		_ = json.NewEncoder(w).Encode(playback.HWAccelInfo{
			TransportFeatures: []string{playback.TransportFeatureProgressiveRemuxExecutionV1},
			ToneMapCapabilities: tonemap.Capabilities{{Mode: tonemap.ModeHardware, Backend: tonemap.BackendVAAPI,
				SourceKinds: []tonemap.SourceKind{tonemap.SourceSDRBT709}}},
		})
	}))
	defer node.Close()
	ctx := t.Context()
	if caps, err := h.remoteToneMapCapabilitiesV3(ctx, node.URL, tonemap.ModeHardware, tonemap.SourcePQ); err != nil || !caps.ProbePending(tonemap.PolicyHardwareOnly, tonemap.SourcePQ) {
		t.Fatalf("wanted pending PQ, got %v, %v", caps, err)
	}

	key := transcodeCapabilityKey(node.URL)
	entry := h.v3NodeCapabilities[key]
	// Age the report to the first Vulkan retry without a wall clock wait.
	entry.expiresAt = entry.expiresAt.Add(-v3NodeCapabilityErrorTTL)
	entry.toneMapRetryAt = entry.toneMapRetryAt.Add(-v3NodeCapabilityErrorTTL)
	h.v3NodeCapabilities[key] = entry
	checkRemux := func() {
		t.Helper()
		got, err := h.lookupRemoteCapabilitiesV3(ctx, nodeauth.TargetTranscode, node.URL, false)
		if err != nil || !slices.Contains(got.transportFeatures, playback.TransportFeatureProgressiveRemuxExecutionV1) {
			t.Fatalf("lost validated progressive remux: %v, %v", got.transportFeatures, err)
		}
	}
	checkRemux()
	if requests.Load() != 1 {
		t.Fatal("remux triggered the Vulkan retry")
	}
	if caps, err := h.remoteToneMapCapabilitiesV3(ctx, node.URL, tonemap.ModeHardware, tonemap.SourcePQ); err != nil || requests.Load() != 2 || !caps.Supports(tonemap.ModeHardware, tonemap.SourceSDRBT709) {
		t.Fatalf("failed Vulkan retry lost the working SDR route: %v, %v (requests %d)", caps, err, requests.Load())
	}
	checkRemux()
}

func TestPlanPlaybackV3RetriesPendingVulkanWithoutToneMapRoutes(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Silo-Tone-Map-Probe-Timeout", "pq")
		writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: remoteHLSPlanV3().Transformations})
	}))
	defer node.Close()
	h := newKeyedPlaybackHandler(nil)
	h.NodePlanner = enumeratingNodePlannerV3{urls: []string{node.URL}}
	policy := config.DefaultPlaybackRoutingPolicy()
	policy.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
	ctx := withPlaybackRoutingPolicySnapshotV3(t.Context(), policy)
	registry := playback.NewTransformationRegistryV3(nil)
	presetLocalRegistryV3(h, registry)
	file := stableToneMapTransportFileV3(t)
	req := v3HandlerStartRequest()
	req.ClientPlaybackContext.Deliveries[playback.DeliveryClassHLSV3] = playback.DeliveryCapabilityV3{
		Enabled: true, SupportedOnDevice: true, VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
	}
	result, err := h.planPlaybackWithCapabilitiesV3(ctx, playback.PlannerInputV3{
		Request: req, RequestedFile: file, EffectiveFile: file, Registry: registry,
		Settings: playback.PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true, HardwareToneMapEnabled: true},
	})
	if !errors.Is(err, context.DeadlineExceeded) || !result.ToneMapDependentRefusal() {
		t.Fatalf("pending PQ plan = %s (error %v), want a retryable refusal", playback.ExplainPlannerResultV3(result), err)
	}
}
