package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

type compatToneMapInventoryPlanner struct {
	urls []string
}

func (p compatToneMapInventoryPlanner) PlanSession(string, string, bool, int) nodepool.Plan {
	return nodepool.Plan{}
}

func (p compatToneMapInventoryPlanner) TranscodeNodeURLs() []string {
	return p.urls
}

func TestCompatToneMapVulkanTimeoutKeepsSoftwareEligible(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Silo-Tone-Map-Probe-Timeout", "hlg, pq")
		_ = json.NewEncoder(w).Encode(playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{{
			Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterSilo,
			SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
		}}})
	}))
	defer node.Close()
	settings := map[string]string{
		config.PlaybackTranscodeHardwareToneMapSettingKey: "true",
		config.PlaybackTranscodeSoftwareToneMapSettingKey: "false",
	}
	h := &PlaybackHandler{
		NodeKeys: nodeauthtest.SameKey("secret"), NodePlanner: compatToneMapInventoryPlanner{urls: []string{node.URL}},
		SettingsRepo: stubSettingsReader{values: settings},
	}
	policy := config.DefaultPlaybackRoutingPolicy()
	policy.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
	file := &models.MediaFile{HDR: true, VideoTracks: []models.VideoTrack{{
		Codec: "hevc", VideoRangeType: "HDR10", ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc", BitDepth: 10,
	}}}
	eligible := func() (func(*nodepool.Node) bool, error) {
		return h.compatTranscodeEligibility(t.Context(), file, true, 2, "", nil, policy)
	}
	if _, err := eligible(); !errors.Is(err, errToneMapCapabilityUnavailable) {
		t.Fatalf("hardware only: %v, want a temporary refusal", err)
	}
	settings[config.PlaybackTranscodeSoftwareToneMapSettingKey] = "true"
	if accepts, err := eligible(); err != nil || accepts == nil || !accepts(&nodepool.Node{URL: node.URL}) {
		t.Fatalf("software fallback was not eligible: %v", err)
	}
}

func TestCompatToneMapCapabilityInventoryFetchesNodesConcurrently(t *testing.T) {
	var active atomic.Int32
	var startedOnce sync.Once
	bothStarted := make(chan struct{})
	release := make(chan struct{})
	serve := func(w http.ResponseWriter, _ *http.Request) {
		if active.Add(1) == 2 {
			startedOnce.Do(func() { close(bothStarted) })
		}
		<-release
		_ = json.NewEncoder(w).Encode(playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{{
			Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390,
			SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
		}}})
	}
	first := httptest.NewServer(http.HandlerFunc(serve))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(serve))
	defer second.Close()

	handler := &PlaybackHandler{
		NodeKeys:    nodeauthtest.SameKey("secret"),
		NodePlanner: compatToneMapInventoryPlanner{urls: []string{first.URL, second.URL}},
	}
	requireCompatWorkerRouting(handler)
	result := make(chan tonemap.Capabilities, 1)
	go func() {
		probe, _, _ := handler.compatToneMapCapabilityInventory(context.Background(), time.Second)
		result <- probe.Capabilities
	}()
	select {
	case <-bothStarted:
		close(release)
	case <-time.After(time.Second):
		close(release)
		t.Fatal("node capability probes did not overlap")
	}
	if got := <-result; len(got) != 2 {
		t.Fatalf("aggregated capabilities = %#v, want both nodes", got)
	}
}

func TestResolveCompatHLSRouteFallsBackToSoftwareCapacity(t *testing.T) {
	newToneMapNode := func(capability tonemap.Capability) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{capability}})
		}))
	}
	hardware := newToneMapNode(tonemap.Capability{
		Mode: tonemap.ModeHardware, Backend: tonemap.BackendQSV, Filter: tonemap.HardwareFilterOpenCL,
		SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	})
	defer hardware.Close()
	software := newToneMapNode(tonemap.Capability{
		Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390,
		SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	})
	defer software.Close()

	limit := 1
	transcodes := nodepooltest.NewTranscodePool()
	transcodes.SetNodes([]*nodepool.Node{
		{URL: hardware.URL, Enabled: true, Healthy: true, ActiveJobs: 1, MaxJobs: &limit},
		{URL: software.URL, Enabled: true, Healthy: true},
	})
	handler := &PlaybackHandler{
		NodeKeys:    nodeauthtest.SameKey("secret"),
		NodePlanner: nodepool.NewPlanner(nodepool.NewProxyPool(), transcodes),
		SettingsRepo: stubSettingsReader{values: map[string]string{
			config.PlaybackTranscodeHardwareToneMapSettingKey: "true",
			config.PlaybackTranscodeSoftwareToneMapSettingKey: "true",
		}},
	}
	requireCompatWorkerRouting(handler)
	file := &models.MediaFile{
		ID: 42, FilePath: "/media/movie.mkv", Bitrate: 32_000, HDR: true,
		VideoTracks: []models.VideoTrack{{
			Codec: "hevc", VideoRangeType: "HDR10", ColorTransfer: "smpte2084",
			ColorPrimaries: "bt2020", ColorSpace: "bt2020nc", BitDepth: 10,
		}},
	}
	policy := config.DefaultPlaybackRoutingPolicy()
	policy.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
	policy.VideoTranscodeEgress = config.PlaybackEgressAPIOnly
	decision, err := handler.resolveCompatHLSRouteOnNodeWithPolicy(
		context.Background(), &playback.Session{ID: "compat-capacity"}, file,
		PlaybackMediaSource{Version: catalog.FileVersion{Bitrate: file.Bitrate}}, "", "", compatWorkerRead{}, nil, nil, policy,
	)
	if err != nil || !decision.Selected() || decision.Plan.TranscodeNode == nil || decision.Plan.TranscodeNode.URL != software.URL {
		t.Fatalf("decision = %+v error = %v, want software worker fallback", decision, err)
	}
}

func TestHandlePlaybackInfoReturnsServiceUnavailableWhenToneMapProbeIsIncomplete(t *testing.T) {
	handler, routeID := newSubtitleSelectionHandler(t)
	version := subtitleSelectionVersion()
	version.HDR = true
	version.VideoTracks = []models.VideoTrack{{
		Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10,
		VideoRangeType: "HDR10", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
	}}
	handler.content = &stubContentService{detail: &upstreamItemDetail{
		ContentID: "movie-1",
		Versions:  []catalog.FileVersion{version},
	}}
	handler.SettingsRepo = stubSettingsReader{values: map[string]string{
		config.PlaybackTranscodeSoftwareToneMapSettingKey: "true",
	}}
	handler.compatToneMapProbe = func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
		return tonemap.ProbeResult{}, context.DeadlineExceeded
	}

	request := httptest.NewRequest(http.MethodPost, "/Items/"+routeID+"/PlaybackInfo", strings.NewReader(`{"EnableDirectPlay":false,"EnableDirectStream":false}`))
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", routeID)
	request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeCtx))
	request = request.WithContext(context.WithValue(request.Context(), compatSessionKey, &Session{Token: "token-1"}))
	recorder := httptest.NewRecorder()

	handler.HandlePlaybackInfo(recorder, request)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestPlaybackInfoKeepsHEVCRetryWhenOnlyAnotherWorkerCanToneMap(t *testing.T) {
	h, content := newTwoVersionPlaybackInfoHandler(t)
	hdr := &content.detail.Versions[0]
	hdr.HDR = true
	hdr.CodecVideo, hdr.VideoTracks[0].Codec = "hevc", "hevc"
	hdr.VideoTracks[0].VideoRangeType = "HDR10"
	h.SettingsRepo = stubSettingsReader{values: map[string]string{
		config.PlaybackTranscodeHardwareToneMapSettingKey: "true",
		config.PlaybackTranscodeSoftwareToneMapSettingKey: "false",
		config.PlaybackAllowHEVCEncodingSettingKey:        "true",
	}}
	h.NodeKeys = nodeauthtest.SameKey("secret")
	requireCompatWorkerRouting(h)

	// Stored reports advertise encoders. Only a live response carries the retry.
	worker := func(stored, live playback.HWAccelInfo, pending string) *nodepool.Node {
		report, err := json.Marshal(stored)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if pending != "" {
				w.Header().Set("X-Silo-Tone-Map-Probe-Timeout", pending)
			}
			writeJSON(w, http.StatusOK, live)
		}))
		t.Cleanup(server.Close)
		return &nodepool.Node{URL: server.URL, Enabled: true, Healthy: true, Capabilities: report}
	}
	hevc := playback.HWAccelInfo{Transformations: []playback.TransformationV3{{
		Name: playback.TransformationVideoToHEVCV3, Executor: playback.ExecutorServerV3, RecipeVersion: playback.TransformationVideoToHEVCRecipeVersionV3,
	}}}
	pq := playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{{
		Mode: tonemap.ModeHardware, Backend: tonemap.BackendQSV, Filter: tonemap.HardwareFilterOpenCL, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	}}}
	other := worker(pq, pq, "")
	transcodes := nodepooltest.NewTranscodePool()
	transcodes.SetNodes([]*nodepool.Node{worker(hevc, hevc, "pq"), other})
	h.NodePlanner = nodepool.NewPlanner(nodepool.NewProxyPool(), transcodes)

	const profile = `{"EnableDirectPlay":false,"EnableDirectStream":false,"AllowVideoStreamCopy":false,
		"DeviceProfile":{"TranscodingProfiles":[{"Type":"Video","Protocol":"hls","Container":"mp4","VideoCodec":"hevc","AudioCodec":"aac"}`
	hdrID := h.codec.EncodeIntID(EncodedIDMediaSource, 42)
	if rec := servePlaybackInfo(h, hdrID, profile+`]}}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("HEVC only: status %d, want 503, got %s", rec.Code, rec.Body.String())
	}
	resp := postPlaybackInfo(t, h, hdrID, profile+`,{"Type":"Video","Protocol":"hls","Container":"ts","VideoCodec":"h264","AudioCodec":"aac"}]}}`)
	if src := resp.MediaSources[0]; src.TranscodingURL == "" || src.TranscodingContainer != "ts" {
		t.Fatalf("expected H.264 fallback, got %q with URL %q", src.TranscodingContainer, src.TranscodingURL)
	}

	// The live response can recover before the health check refreshes
	// the report that the router uses at startup.
	recovered := hevc
	recovered.ToneMapCapabilities = pq.ToneMapCapabilities
	transcodes.SetNodes([]*nodepool.Node{worker(hevc, recovered, ""), other})
	if rec := servePlaybackInfo(h, hdrID, profile+`]}}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("waiting for the stored report: status %d, want 503, got %s", rec.Code, rec.Body.String())
	}
	transcodes.SetNodes([]*nodepool.Node{worker(recovered, recovered, ""), other})
	resp = postPlaybackInfo(t, h, hdrID, profile+`]}}`)
	if src := resp.MediaSources[0]; src.TranscodingURL == "" || src.TranscodingContainer != "mp4" {
		t.Fatalf("expected HEVC after recovery, got %q with URL %q", src.TranscodingContainer, src.TranscodingURL)
	}
}
