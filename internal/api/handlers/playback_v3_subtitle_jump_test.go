package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/nodesource/nodesourcetest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// A request that turns a subtitle on can also move the viewer (#7050). The
// running HLS copy is kept only when it holds the new position. The local
// FFmpeg lists six seconds; node is what a transcode node's output-bound read
// answers, and an empty body is a node that no longer runs the transport.
func TestSubtitleChangeKeepsTheStreamOnlyWhereItReaches(t *testing.T) {
	const local = "local"
	for _, tc := range []struct {
		name            string
		node            string
		start, position float64
		kept            bool
	}{
		{"subtitle only", local, 0, 4, true},
		// The client rounds the position it resumed at, and the playlist does
		// not list it yet.
		{"subtitle only right after a resume", local, 2386.27, 2386.3, true},
		{"jump forward", local, 0, 1201.7, false},
		{"jump back before the start", local, 2386.27, 1000, false},
		{"node: subtitle only", `{"output_bound":false,"produced":{"start_seconds":0,"end_seconds":6}}`, 0, 4, true},
		{"node: jump forward", `{"output_bound":false,"produced":{"start_seconds":0,"end_seconds":6}}`, 0, 1201.7, false},
		{"node: subtitle only after segments were deleted", `{"output_bound":false,"produced":{"start_seconds":0,"end_seconds":1500,"available_from_seconds":900}}`, 0, 1400, true},
		{"node: jump back to deleted segments", `{"output_bound":false,"produced":{"start_seconds":0,"end_seconds":1500,"available_from_seconds":900}}`, 0, 300, false},
		{"node: too old to say", `{"output_bound":false}`, 0, 4, false},
		{"node: transport gone", "", 0, 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var node *atomic.Value
			if tc.node != local {
				node = new(atomic.Value)
				node.Store(tc.node)
			}
			play := startSubtitleJumpPlay(t, node, tc.start)
			if kept := play.changeSubtitle(t, 0, tc.position); kept != tc.kept {
				t.Errorf("kept the stream = %t, want %t", kept, tc.kept)
			}
		})
	}
}

// A kept stream's plan starts at the viewer's position, which says nothing
// about the stream: a node that rebuilt the transport lists its first seconds
// again, and the next subtitle change must notice.
func TestKeptStreamIsCheckedOnEverySubtitleChange(t *testing.T) {
	node := new(atomic.Value)
	node.Store(`{"output_bound":false,"produced":{"start_seconds":0,"end_seconds":1250}}`)
	play := startSubtitleJumpPlay(t, node, 0)
	if !play.changeSubtitle(t, 0, 1200) {
		t.Fatal("a listed position started a new stream")
	}
	node.Store(`{"output_bound":false,"produced":{"start_seconds":0,"end_seconds":6}}`)
	if play.changeSubtitle(t, 1, 1200) {
		t.Error("kept a rebuilt stream that lists six seconds for a viewer at 1200")
	}
}

// subtitleJumpPlay is an HLS remux that started without a subtitle.
type subtitleJumpPlay struct {
	handler   *PlaybackHandler
	start     playback.StartRequestV3
	fileID    int
	sessionID string
	plan      *playback.PlanV3
	replans   int
}

// startSubtitleJumpPlay starts the play on this server, or on a transcode node
// that answers the output-bound read with what node holds.
func startSubtitleJumpPlay(t *testing.T, node *atomic.Value, position float64) *subtitleJumpPlay {
	t.Helper()
	file := v3HandlerFixtureFile(t)
	file.Container = "mkv"
	file.FilePath = writePlaybackTestMediaFile(t, "movie.mkv")
	file.SubtitleTracks = []models.SubtitleTrack{{Index: 2, Codec: "subrip", Language: "eng"}, {Index: 3, Codec: "subrip", Language: "spa"}}
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: file})
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.PlaybackConfig = playbackTestConfig(writeSeekedCopyFFmpeg(t), t.TempDir())
	// The keyframe a resume starts on is ten seconds before its position.
	handler.copySeekAnchor = func(_ context.Context, _, _ string, requested float64, segmentDuration int) (float64, int, error) {
		origin := max(0, requested-10)
		return origin, computeStartSegment(origin, segmentDuration), nil
	}
	if node != nil {
		useCopyNodeV3(t, handler, node)
	}

	start := v3HandlerStartRequest()
	start.StartPosition = &position
	start.ClientFeatures = append(start.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3)
	start.ClientPlaybackContext.Deliveries = map[string]playback.DeliveryCapabilityV3{playback.DeliveryClassHLSV3: {
		Enabled: true, SupportedOnDevice: true, Containers: []string{"hls"},
		VideoCodecs: []string{"h264"}, AudioDecodeCodecs: []string{"aac"},
		Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true},
		Features:  []string{playback.FeatureHLSTransportMarkerV3},
	}}
	started := startPlayableDecisionV2(t, handler, marshalV3StartRequest(t, start))
	t.Cleanup(func() { handler.tm.CloseTranscodeSession(started.SessionID, "") })
	plan := started.PlaybackPlan
	if plan.Delivery != playback.DeliveryRemuxHLSV3 || plan.SelectedTracks.Subtitle != nil {
		t.Fatalf("start = %s with subtitle %+v, want an HLS remux without one", plan.Delivery, plan.SelectedTracks.Subtitle)
	}
	if node == nil {
		if _, err := handler.tm.GetTranscodeSession(started.SessionID).WaitForManifestContext(t.Context(), playback.ManifestStartupTimeout); err != nil {
			t.Fatal(err)
		}
	}
	return &subtitleJumpPlay{handler: handler, start: start, fileID: file.ID, sessionID: started.SessionID, plan: plan}
}

// changeSubtitle asks for a subtitle at position and reports whether the new
// plan kept the stream. Either way the player must start at position.
func (p *subtitleJumpPlay) changeSubtitle(t *testing.T, subtitle int, position float64) bool {
	t.Helper()
	before := p.plan
	p.replans++
	after := replanPlaybackDecisionV2(t, p.handler, p.sessionID, playback.ReplanRequestV3{
		ProtocolVersion: playback.ProtocolV3, Operation: playback.ReplanOperationTrackChangeV3,
		PlaybackAttemptID: p.start.PlaybackAttemptID, ReplanRequestID: fmt.Sprintf("subtitle-jump-%04d", p.replans), FailedPlanID: before.PlanID,
		PlanAttemptID: fmt.Sprintf("subtitle-jump-attempt-%04d", p.replans), PlanAttemptKey: before.PlanAttemptKey, AttemptCount: 1, PositionSeconds: position,
		SelectedTracks: playback.SelectedTracksV3{Audio: before.SelectedTracks.Audio, Subtitle: &playback.TrackIdentityV3{ID: playback.TrackIDV3(p.fileID, "subtitle", subtitle), Index: &subtitle}},
		Capabilities:   p.start.Capabilities, ClientPlaybackContext: p.start.ClientPlaybackContext,
	}).PlaybackPlan
	if after == nil || after.SelectedTracks.Subtitle == nil {
		t.Fatalf("replan = %+v, want the subtitle on", after)
	}
	timeline := after.Timeline
	if timeline.SourceStartSeconds != position || math.Abs(timeline.StreamOriginSeconds+timeline.PlayerStartSeconds-position) > 1e-6 {
		t.Errorf("timeline = %+v, want the player to start at %v", timeline, position)
	}
	p.plan = after
	return after.Stream.URL == before.Stream.URL
}

// writeSeekedCopyFFmpeg is an FFmpeg that lists three two-second segments,
// numbered from -start_number, and stays running.
func writeSeekedCopyFFmpeg(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	script := `#!/bin/sh
case " $* " in *" -bsfs "*|*" -encoders "*|*" -filters "*|*" -f null - "*) exit 0 ;; esac
n=0 previous= playlist=
for arg in "$@"; do
  [ "$previous" = -start_number ] && n=$arg
  case "$arg" in *.m3u8) playlist=$arg ;; esac
  previous=$arg
done
[ -n "$playlist" ] || exit 0
cd "$(dirname "$playlist")" || exit 1
printf x > init.mp4
printf '#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI="init.mp4"\n' "$n" > stream.tmp
for i in 0 1 2; do
  name=$(printf 'seg_%05d.m4s' $((n + i)))
  printf x > "$name"
  printf '#EXTINF:2.0,\n%s\n' "$name" >> stream.tmp
done
mv stream.tmp "$playlist"
exec sleep 30
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// useCopyNodeV3 gives handler a transcode node for its copies that answers the
// output-bound read with outputBound, or 404 when that is empty.
func useCopyNodeV3(t *testing.T, handler *PlaybackHandler, outputBound *atomic.Value) {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/hw-capabilities":
			writeJSON(w, http.StatusOK, playback.HWAccelInfo{Transformations: remoteHLSPlanV3().Transformations})
		case r.URL.Path == "/transcode/start":
			var request transcodenode.TranscodeStartRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode remote start: %v", err)
			}
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{SessionID: request.SessionID, Status: "started",
				CopyFMP4RecipeVersion: request.CopyFMP4RecipeVersion, CopyAudioCodec: request.CopyAudioCodec, ThrottleSeconds: request.ThrottleSeconds})
		case strings.HasSuffix(r.URL.Path, "/output-bound"):
			answer := outputBound.Load().(string)
			if answer == "" {
				http.Error(w, "session not found", http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, answer)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(node.Close)
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{{ID: 1, URL: node.URL, Type: nodepool.NodeTypeTranscode, Enabled: true, Healthy: true}})
	handler.JWTSecret = "subtitle-jump-test"
	handler.NodeKeys = nodeauthtest.SameKey("subtitle-jump-test")
	handler.NodePlanner = nodepool.NewPlanner(nodepool.NewProxyPool(), pool)
	handler.SourceGrants = nodesourcetest.Granter{}
	handler.v3RouteNodeProbe = func(context.Context, string) bool { return true }
	requireWorkerRoutingV3(handler)
}
