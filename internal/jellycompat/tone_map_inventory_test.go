package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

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
	decision, err := handler.resolveCompatHLSRouteWithPolicy(
		context.Background(), &playback.Session{ID: "compat-capacity"}, file,
		PlaybackMediaSource{Version: catalog.FileVersion{Bitrate: file.Bitrate}}, "", nil, nil, policy,
	)
	if err != nil || !decision.Selected() || decision.Plan.TranscodeNode == nil || decision.Plan.TranscodeNode.URL != software.URL {
		t.Fatalf("decision = %+v error = %v, want software worker fallback", decision, err)
	}
}
