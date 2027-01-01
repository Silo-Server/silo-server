package transcodenode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// testNodeKey is the test node's own key (SILO_NODE_KEY), which verifies the
// requests the core signs to it. It is not the shared secret.
const testNodeKey = "snk1_1_dGVzdC1ub2RlLWtleS10ZXN0LW5vZGUta2V5LXRlc3Q"

type recordingSessionTracker struct {
	mu      sync.Mutex
	tracked []nodesessions.SessionInfo
	removed []string
}

func (t *recordingSessionTracker) Track(_ context.Context, info nodesessions.SessionInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.tracked = append(t.tracked, info)
}

func (t *recordingSessionTracker) Remove(_ context.Context, sessionID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.removed = append(t.removed, sessionID)
}

func (*recordingSessionTracker) Cleanup(context.Context) {}

// newTestServer builds a transcode Server on a test configuration, whose
// opener opens the path a job's grant names. The tracker is left nil: the
// guard-rejection cases never reach the spawn/track path.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := &config.Config{}
	cfg.Playback.TranscodeDir = t.TempDir()
	cfg.Download.ArtifactDir = filepath.Join(cfg.Playback.TranscodeDir, downloadprepare.ArtifactDirectoryName)
	return &Server{
		watcher:                   newTestRuntime(cfg),
		nodeKey:                   testNodeKey,
		opener:                    &pathSources{},
		transcodeDir:              cfg.Playback.TranscodeDir,
		artifactRoot:              filepath.Join(cfg.Playback.TranscodeDir, downloadprepare.ArtifactDirectoryName),
		sessions:                  make(map[string]*playback.TranscodeSession),
		progressiveRemuxes:        make(map[string]progressiveRemuxRequest),
		stoppedProgressiveRemuxes: make(map[string]time.Time),
		lastAccess:                make(map[string]time.Time),
	}
}

func nodeToneMapTrack() models.VideoTrack {
	return models.VideoTrack{
		Codec: "hevc", Profile: "Main 10", BitDepth: 10, PixelFormat: "yuv420p10le",
		ColorRange: "tv", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
	}
}

func writeNodeToneMapFFprobe(t *testing.T, ffmpegPath string, track models.VideoTrack) {
	t.Helper()
	stream := map[string]any{
		"index": 0, "codec_name": track.Codec, "codec_type": "video", "profile": track.Profile,
		"level": track.Level, "width": track.Width, "height": track.Height, "avg_frame_rate": track.FrameRate,
		"pix_fmt": track.PixelFormat, "bits_per_raw_sample": track.BitDepth, "color_range": track.ColorRange,
		"color_primaries": track.ColorPrimaries, "color_transfer": track.ColorTransfer, "color_space": track.ColorSpace,
	}
	output, err := json.Marshal(map[string]any{"streams": []any{stream}})
	if err != nil {
		t.Fatal(err)
	}
	probePath := mediaprobe.FFprobePathFromFFmpeg(ffmpegPath)
	script := "#!/bin/sh\nprintf '%s' '" + strings.ReplaceAll(string(output), "'", "'\\''") + "'\n"
	if err := os.WriteFile(probePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// useFakeFFmpeg installs script as the server's FFmpeg binary and returns its
// path.
func useFakeFFmpeg(t *testing.T, server *Server, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	server.watcher.Config().Playback.FFmpegPath = path
	return path
}

// toneMapFFmpegScript is a fake FFmpeg that advertises software tone mapping,
// passes its smoke encode, and otherwise runs body.
func toneMapFFmpegScript(body string) string {
	return "#!/bin/sh\n" +
		"case \" $* \" in\n" +
		"  *\" -filters \"*) printf ' T.. zscale V->V scale\\n T.. tonemapx V->V tone-map\\n T.. sidedata V->V metadata\\n'; exit 0;;\n" +
		"  *\" -encoders \"*) printf ' V..... libx264 H.264\\n'; exit 0;;\n" +
		"  *\" -f null \"*) exit 0;;\n" +
		"esac\n" + body
}

// useToneMapFFmpeg installs toneMapFFmpegScript(body) with software encoding
// and an FFprobe that reports nodeToneMapTrack.
func useToneMapFFmpeg(t *testing.T, server *Server, body string) {
	t.Helper()
	ffmpegPath := useFakeFFmpeg(t, server, toneMapFFmpegScript(body))
	server.watcher.Config().Playback.HWAccel = playback.HWAccelNone
	writeNodeToneMapFFprobe(t, ffmpegPath, nodeToneMapTrack())
}

// nodeToneMapRevision is the source revision of a size-byte file whose only
// video track is nodeToneMapTrack.
func nodeToneMapRevision(size int64) tonemap.SourceRevision {
	return tonemap.RevisionForFile(&models.MediaFile{ID: 1, FileSize: size, VideoTracks: []models.VideoTrack{nodeToneMapTrack()}})
}

// toneMapPrepareRequest is a software tone-mapped H.264 download of inputPath.
func toneMapPrepareRequest(artifactID, inputPath string, revision tonemap.SourceRevision) downloadprepare.Request {
	return downloadprepare.Request{
		ArtifactID: artifactID, InputPath: inputPath,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", AudioTrackIndex: -1,
		ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapMode: tonemap.ModeSoftware,
		ToneMapSourceKind: tonemap.SourcePQ, ToneMapRecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: revision,
	}
}

// writeNodeSource writes content as a media source and returns its path and
// size.
func writeNodeSource(t *testing.T, content string) (string, int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.mkv")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, int64(len(content))
}

// writeArtifact writes content as the artifact file name under the server's
// artifact root and returns its path.
func writeArtifact(t *testing.T, server *Server, name, content string) string {
	t.Helper()
	if err := os.MkdirAll(server.artifactRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(server.artifactRoot, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// jsonRequest posts body to path. A start or preparation request without a
// source grant is granted its input path, which the test server's opener
// opens as the source.
func jsonRequest(t *testing.T, path string, body any) *http.Request {
	t.Helper()
	switch request := body.(type) {
	case TranscodeStartRequest:
		if request.SourceGrant == "" {
			request.SourceGrant = request.InputPath
		}
		body = request
	case downloadprepare.Request:
		if request.SourceGrant == "" {
			request.SourceGrant = request.InputPath
		}
		body = request
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
}

func postStartRequest(t *testing.T, server *Server, body any) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.handleStart(recorder, jsonRequest(t, "/transcode/start", body))
	return recorder
}

func postPrepare(t *testing.T, server *Server, body any) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.handleDownloadPrepare(recorder, jsonRequest(t, "/downloads/prepare", body))
	return recorder
}

// startRegisteredSession starts request, requires 202, and returns the
// response with the session it registered. The session is closed on cleanup.
func startRegisteredSession(t *testing.T, server *Server, request TranscodeStartRequest) (*httptest.ResponseRecorder, *playback.TranscodeSession) {
	t.Helper()
	recorder := postStartRequest(t, server, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (body %s)", recorder.Code, recorder.Body.String())
	}
	server.mu.RLock()
	session := server.sessions[request.SessionID]
	server.mu.RUnlock()
	if session == nil {
		t.Fatal("session was not registered")
	}
	t.Cleanup(func() { _ = session.CloseProcess() })
	return recorder, session
}

// progressiveRemuxClaims is a stream token for a progressive remux that node 11
// executes.
func progressiveRemuxClaims(sessionID, mediaPath, transportID string) streamtoken.Claims {
	return streamtoken.Claims{
		SessionID: sessionID, MediaPath: mediaPath, PlayMethod: string(playback.PlayRemux),
		TranscodeNode: "http://node", TranscodeTransportID: transportID,
		RoutingWorkload: string(noderouting.WorkloadRemux), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: 11, RoutingEgress: string(noderouting.EgressProxy),
	}
}

// remuxRequest is a progressive remux request for the claims' transport, and
// makes server's core resolve that transport to the claims' recipe with a
// grant for its media path.
func remuxRequest(t *testing.T, server *Server, method string, claims streamtoken.Claims) *http.Request {
	t.Helper()
	coreOf(server).resolve(claims.TranscodeTransportID, resolutionOf(playback.RecipeCardFromClaims(&claims)))
	request := withNodeRouteParams(httptest.NewRequest(method, "/remux/"+claims.TranscodeTransportID, nil),
		map[string]string{"session_id": claims.TranscodeTransportID})
	request.Header.Set("X-Silo-Stream-Token", "relay-forwarded-token")
	return request
}

func stopRequest(id string) *http.Request {
	return withNodeRouteParams(httptest.NewRequest(http.MethodDelete, "/transcode/"+id, nil), map[string]string{"session_id": id})
}

func withNodeRouteParams(req *http.Request, values map[string]string) *http.Request {
	routeCtx := chi.NewRouteContext()
	for key, value := range values {
		routeCtx.URLParams.Add(key, value)
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
}

func TestHandleDownloadPreparePublishesToneMapReceiptAndStatusAttestation(t *testing.T) {
	server := newTestServer(t)
	inputPath, size := writeNodeSource(t, "source")
	useToneMapFFmpeg(t, server, "for last; do :; done\nprintf artifact > \"$last\"\n")
	revision := nodeToneMapRevision(size)
	prepareRequest := toneMapPrepareRequest("artifact-tone-map", inputPath, revision)

	recorder := postPrepare(t, server, prepareRequest)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	want := downloadprepare.Result{
		ArtifactID:                       "artifact-tone-map",
		FileSize:                         int64(len("artifact")),
		ToneMapRecipeVersion:             playback.TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapMode:                      tonemap.ModeSoftware,
		ToneMapSourceRevisionFingerprint: revision.Fingerprint(),
		ExecutionFingerprint:             prepareRequest.ExecutionFingerprint(),
	}
	var result downloadprepare.Result
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result != want {
		t.Fatalf("prepare result = %+v, want %+v", result, want)
	}
	outputPath := filepath.Join(server.artifactRoot, "artifact-tone-map.mp4")
	receiptBytes, err := os.ReadFile(outputPath + ".receipt.json")
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var receipt downloadprepare.Result
	if err := json.Unmarshal(receiptBytes, &receipt); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	if receipt != want {
		t.Fatalf("stored receipt = %+v, want %+v", receipt, want)
	}
	if _, err := os.Stat(outputPath + ".receipt.json.part"); !os.IsNotExist(err) {
		t.Fatalf("receipt partial remains after publication: %v", err)
	}

	head := httptest.NewRequest(http.MethodHead, "/downloads/artifacts/artifact-tone-map", nil)
	nodeauthtest.Sign(t, head, testNodeKey)
	headRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(headRecorder, head)
	if headRecorder.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, body = %s", headRecorder.Code, headRecorder.Body.String())
	}
	if got := headRecorder.Header().Get("X-Silo-Tone-Map-Recipe-Version"); got != want.ToneMapRecipeVersion {
		t.Fatalf("recipe header = %q, want %q", got, want.ToneMapRecipeVersion)
	}
	if got := headRecorder.Header().Get("X-Silo-Tone-Map-Mode"); got != string(want.ToneMapMode) {
		t.Fatalf("mode header = %q, want %q", got, want.ToneMapMode)
	}
	if got := headRecorder.Header().Get("X-Silo-Tone-Map-Source-Revision-Fingerprint"); got != want.ToneMapSourceRevisionFingerprint {
		t.Fatalf("source revision header = %q, want %q", got, want.ToneMapSourceRevisionFingerprint)
	}
}

func TestHandleDownloadPrepareReexecutesValidRecipeAfterMissingOrMismatchedReceipt(t *testing.T) {
	for _, test := range []struct {
		name          string
		writeMismatch bool
	}{
		{name: "missing receipt"},
		{name: "mismatched receipt", writeMismatch: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer(t)
			inputPath, size := writeNodeSource(t, "source")
			useToneMapFFmpeg(t, server, "for last; do :; done\nprintf newbytes > \"$last\"\n")
			outputPath := writeArtifact(t, server, "artifact-reexecute.mp4", "oldbytes")
			if test.writeMismatch {
				if err := writeDownloadArtifactReceipt(outputPath, downloadprepare.Result{
					ArtifactID: "artifact-reexecute", FileSize: int64(len("oldbytes")),
					ToneMapRecipeVersion: "stale", ToneMapMode: tonemap.ModeSoftware,
					ToneMapSourceRevisionFingerprint: "wrong",
				}); err != nil {
					t.Fatal(err)
				}
			}
			revision := nodeToneMapRevision(size)
			request := toneMapPrepareRequest("artifact-reexecute", inputPath, revision)
			recorder := postPrepare(t, server, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
			}
			if got, err := os.ReadFile(outputPath); err != nil || string(got) != "newbytes" {
				t.Fatalf("artifact = %q, %v; want re-executed bytes", got, err)
			}
			receipt, err := readDownloadArtifactReceipt(outputPath)
			if err != nil || receipt.ToneMapRecipeVersion != request.ToneMapRecipeVersion ||
				receipt.ToneMapMode != request.ToneMapMode || receipt.ToneMapSourceRevisionFingerprint != revision.Fingerprint() {
				t.Fatalf("replacement receipt = %+v, %v", receipt, err)
			}
		})
	}
}

func TestHandleDownloadPrepareConcurrentSameArtifactPublishesOnce(t *testing.T) {
	server := newTestServer(t)
	inputPath, size := writeNodeSource(t, "source")
	counterPath := filepath.Join(t.TempDir(), "prepare-count")
	useToneMapFFmpeg(t, server, fmt.Sprintf("printf x >> %q\n", counterPath)+
		"sleep 0.1\n"+
		"for last; do :; done\n"+
		"printf newbytes > \"$last\"\n")
	request := toneMapPrepareRequest("artifact-concurrent", inputPath, nodeToneMapRevision(size))
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		prepare := jsonRequest(t, "/downloads/prepare", request)
		go func() {
			<-start
			recorder := httptest.NewRecorder()
			server.handleDownloadPrepare(recorder, prepare)
			results <- recorder
		}()
	}
	close(start)
	for range 2 {
		recorder := <-results
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
	}
	if count, err := os.ReadFile(counterPath); err != nil || string(count) != "x" {
		t.Fatalf("prepare executions = %q, %v; want one", count, err)
	}
}

// Requests the node cannot execute as written are refused with 400 before
// anything runs.
func TestHandleStartAndPrepareRejectInvalidRequests(t *testing.T) {
	for _, test := range []struct {
		name        string
		prepare     bool
		refuseGrant bool
		artifactDir string // relative to the transcode root; empty keeps the default
		body        any
	}{
		{name: "start with unversioned source audio recipe", body: TranscodeStartRequest{
			SessionID: "unversioned-downmix", InputPath: "/media/movie.mkv",
			SourceAudioChannels: 6,
		}},
		{name: "start with unversioned copy fMP4 recipe", body: TranscodeStartRequest{
			SessionID: "unversioned-copy", InputPath: "/media/movie.mkv",
			TargetCodecVideo: "copy",
		}},
		{name: "start with session id outside the transcode root", body: TranscodeStartRequest{
			SessionID: "../sibling", InputPath: "/media/movie.mkv",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		}},
		{name: "start with session id naming the transcode root", body: TranscodeStartRequest{
			SessionID: ".", InputPath: "/media/movie.mkv",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		}},
		{name: "start with session id naming the prepared-download store", body: TranscodeStartRequest{
			SessionID: downloadprepare.ArtifactDirectoryName, InputPath: "/media/movie.mkv",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		}},
		{name: "start with session id naming the prepared-download store in another case", body: TranscodeStartRequest{
			SessionID: "Download-Artifacts", InputPath: "/media/movie.mkv",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		}},
		{name: "start with session id naming a configured prepared-download store", artifactDir: "prepared/store",
			body: TranscodeStartRequest{
				SessionID: "prepared", InputPath: "/media/movie.mkv",
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
			}},
		{name: "start without a source grant",
			body: json.RawMessage(`{"session_id":"no-grant","input_path":"/media/movie.mkv"}`)},
		{name: "start with a grant the core refuses", refuseGrant: true, body: TranscodeStartRequest{
			SessionID: "refused-grant", InputPath: "/media/movie.mkv",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
		}},
		{name: "prepare without a source grant", prepare: true,
			body: json.RawMessage(`{"artifact_id":"artifact-no-grant","input_path":"/media/movie.mkv"}`)},
		{name: "prepare with partial stereo downmix recipe", prepare: true, body: downloadprepare.Request{
			ArtifactID: "artifact-unversioned-downmix", InputPath: "/media/movie.mkv",
			TargetCodecAudio: "aac", SourceAudioChannels: 6,
		}},
		{name: "prepare with invalid artifact id", prepare: true, body: downloadprepare.Request{
			ArtifactID: "../artifact-2", InputPath: "/media/movie.mkv",
			TargetCodecVideo: "h264", TargetCodecAudio: "aac",
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newTestServer(t)
			if test.refuseGrant {
				sourcesOf(server).refuse("/media/movie.mkv", &nodesource.StatusError{Op: "open", Status: http.StatusForbidden})
			}
			if test.artifactDir != "" {
				server.artifactRoot = filepath.Join(server.transcodeDir, test.artifactDir)
			}
			post := postStartRequest
			if test.prepare {
				post = postPrepare
			}
			if recorder := post(t, server, test.body); recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestHandleStartAttestsRecipeVersions(t *testing.T) {
	for _, test := range []struct {
		name    string
		request TranscodeStartRequest
		receipt func(TranscodeStartResponse) string
		want    string
	}{
		{
			name: "stereo downmix",
			request: TranscodeStartRequest{
				SessionID: "attested-downmix", InputPath: "/media/movie.mkv",
				SourceAudioChannels: 6, AudioRecipeVersion: playback.TransformationAudioToAACRecipeVersionV3,
				TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetAudioChannels: 2, SegmentDuration: 2,
			},
			receipt: func(response TranscodeStartResponse) string { return response.AudioRecipeVersion },
			want:    playback.TransformationAudioToAACRecipeVersionV3,
		},
		{
			name: "copy fMP4",
			request: TranscodeStartRequest{
				SessionID: "attested-copy", InputPath: "/media/movie.mkv",
				SourceVideoCodec: "hevc", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
				CopyFMP4RecipeVersion: playback.CopyFMP4RecipeVersion, SegmentDuration: 2,
			},
			receipt: func(response TranscodeStartResponse) string { return response.CopyFMP4RecipeVersion },
			want:    playback.CopyFMP4RecipeVersion,
		},
		{
			// Without the echo the API refuses the node rather than publish
			// fMP4 under a plan that promises MPEG-TS.
			name: "copy MPEG-TS",
			request: TranscodeStartRequest{
				SessionID: "attested-copy-ts", InputPath: "/media/movie.mkv",
				SourceVideoCodec: "hevc", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
				CopyFMP4RecipeVersion: playback.CopyFMP4RecipeVersion, CopyVideoMPEGTS: true, SegmentDuration: 2,
			},
			receipt: func(response TranscodeStartResponse) string { return strconv.FormatBool(response.CopyVideoMPEGTS) },
			want:    "true",
		},
		{
			name: "copied AAC into fMP4",
			request: TranscodeStartRequest{
				SessionID: "attested-copy-aac", InputPath: "/media/movie.ts",
				SourceVideoCodec: "h264", TargetCodecVideo: "copy", TargetCodecAudio: "copy", CopyAudioCodec: "aac",
				CopyFMP4RecipeVersion: playback.CopyFMP4RecipeVersion, SegmentDuration: 2,
			},
			receipt: func(response TranscodeStartResponse) string { return response.CopyAudioCodec },
			want:    "aac",
		},
		{
			// The echo says the node understood the request; the source has
			// no keyframe index, so the node keeps FFmpeg's playlist and
			// says so (#4044).
			name: "keyframe playlist the node can't plan",
			request: TranscodeStartRequest{
				SessionID: "attested-unplanned", InputPath: "/media/movie.mkv",
				SourceVideoCodec: "h264", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
				CopyFMP4RecipeVersion: playback.CopyFMP4RecipeVersion, KeyframePlaylist: true,
				SegmentDuration: 2, TotalDuration: 60,
			},
			receipt: func(response TranscodeStartResponse) string {
				return fmt.Sprintf("keyframe_playlist=%t keyframe_planned=%t", response.KeyframePlaylist, response.KeyframePlanned)
			},
			want: "keyframe_playlist=true keyframe_planned=false",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newLoopingFFmpegServer(t)
			// The session is registered and closed by the helper.
			recorder, _ := startRegisteredSession(t, server, test.request)
			var response TranscodeStartResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if got := test.receipt(response); got != test.want {
				t.Fatalf("recipe receipt = %q, want %q", got, test.want)
			}
		})
	}
}

func TestDownloadArtifactRoutesServeRangeAndDeleteNodeLocalFile(t *testing.T) {
	server := newTestServer(t)
	if _, protected := server.activeSessionIDs()[downloadprepare.ArtifactDirectoryName]; !protected {
		t.Fatal("artifact directory is not protected from the orphan transcode sweep")
	}
	path := writeArtifact(t, server, "artifact-range.mp4", "0123456789")
	if err := os.WriteFile(path+".receipt.json", []byte(`{"artifact_id":"artifact-range"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/downloads/artifacts/artifact-range", nil)
	nodeauthtest.Sign(t, req, testNodeKey)
	req.Header.Set("Range", "bytes=3-6")
	rr := httptest.NewRecorder()
	server.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "3456" {
		t.Fatalf("GET status=%d body=%q", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Content-Range"); got != "bytes 3-6/10" {
		t.Fatalf("Content-Range = %q", got)
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/downloads/artifacts/artifact-range", nil)
	nodeauthtest.Sign(t, deleteReq, testNodeKey)
	deleteRR := httptest.NewRecorder()
	server.Handler().ServeHTTP(deleteRR, deleteReq)
	if deleteRR.Code != http.StatusNoContent {
		t.Fatalf("DELETE status=%d body=%s", deleteRR.Code, deleteRR.Body.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("artifact still exists: %v", err)
	}
	if _, err := os.Stat(path + ".receipt.json"); !os.IsNotExist(err) {
		t.Fatalf("artifact receipt still exists: %v", err)
	}
}

// The core decides every progressive remux; the node answers its refusals as
// it answered the same conditions when it checked the token itself, and
// starts nothing. A transport this process stopped is refused before the core
// is asked.
func TestHandleProgressiveRemuxAnswersCoreRefusals(t *testing.T) {
	for _, test := range []struct {
		err  error
		want int
	}{
		{refusal(http.StatusForbidden, nodecontrol.ResolveInvalidToken), http.StatusUnauthorized},
		{refusal(http.StatusForbidden, nodecontrol.ResolveWrongRoute), http.StatusServiceUnavailable},
		{refusal(http.StatusGone, nodecontrol.ResolveDenied), http.StatusGone},
		{refusal(http.StatusGone, nodecontrol.ResolveStopped), http.StatusGone},
		{refusal(http.StatusGone, nodecontrol.ResolveSourceChanged), http.StatusBadRequest},
		{refusal(http.StatusNotFound, nodecontrol.ResolveNotFound), http.StatusNotFound},
		{&nodecontrol.StatusError{Path: nodecontrol.PathResolve, Status: http.StatusServiceUnavailable}, http.StatusServiceUnavailable},
		{errors.New("connection refused"), http.StatusServiceUnavailable},
	} {
		server := newTestServer(t)
		claims := progressiveRemuxClaims("playback-1", "/media/movie.mkv", "transport-1")
		request := remuxRequest(t, server, http.MethodGet, claims)
		coreOf(server).refuse("transport-1", test.err)
		rr := httptest.NewRecorder()

		server.handleRemux(rr, request)

		if rr.Code != test.want {
			t.Fatalf("%v: status = %d, want %d (body %s)", test.err, rr.Code, test.want, rr.Body.String())
		}
		if got := server.activeJobs.Load(); got != 0 || len(sourcesOf(server).opened) != 0 {
			t.Fatalf("%v: active jobs = %d, sources opened = %d, want neither", test.err, got, len(sourcesOf(server).opened))
		}
	}

	server := newTestServer(t)
	claims := progressiveRemuxClaims("playback-1", "/media/movie.mkv", "transport-1")
	server.stoppedProgressiveRemuxes["transport-1"] = time.Now().Add(time.Hour)
	rr := httptest.NewRecorder()
	server.handleRemux(rr, remuxRequest(t, server, http.MethodGet, claims))
	if rr.Code != http.StatusGone || len(coreOf(server).resolveCalls()) != 0 {
		t.Fatalf("stopped transport: status = %d after %d resolve calls, want 410 before any", rr.Code, len(coreOf(server).resolveCalls()))
	}
}

func TestHandleStopCancelsProgressiveRemux(t *testing.T) {
	server := newTestServer(t)
	tracker := &recordingSessionTracker{}
	server.tracker = tracker
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	releaseHandler := make(chan struct{})
	server.activeJobs.Add(1)
	server.progressiveRemuxes["transport-1"] = progressiveRemuxRequest{
		id: 1, playbackSessionID: "playback-1", cancel: cancel, done: done,
	}
	req := stopRequest("transport-1")
	rr := httptest.NewRecorder()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), time.Second)
	defer cancelWait()
	go func() {
		<-ctx.Done()
		<-releaseHandler
		server.activeJobs.Add(-1)
		server.mu.Lock()
		delete(server.progressiveRemuxes, "transport-1")
		server.mu.Unlock()
		close(done)
	}()
	stopDone := make(chan struct{})
	go func() {
		server.handleStop(rr, req)
		close(stopDone)
	}()

	select {
	case <-ctx.Done():
	case <-waitCtx.Done():
		t.Fatal("progressive remux was not canceled")
	}
	server.mu.RLock()
	_, retained := server.progressiveRemuxes["transport-1"]
	server.mu.RUnlock()
	if !retained {
		t.Fatal("stop discarded the progressive remux completion handle before its handler exited")
	}
	select {
	case <-stopDone:
		t.Fatal("stop returned before the progressive remux handler exited")
	default:
	}
	close(releaseHandler)
	select {
	case <-stopDone:
	case <-waitCtx.Done():
		t.Fatal("stop did not return after the progressive remux handler exited")
	}
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if got := server.activeJobs.Load(); got != 0 {
		t.Fatalf("active jobs after stop = %d, want 0", got)
	}
	// A running remux is tracked under the viewer's playback session id.
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.removed) != 1 || tracker.removed[0] != "playback-1" {
		t.Fatalf("removed sessions = %v, want playback session %q", tracker.removed, "playback-1")
	}
}

// A force reload asks the core to revoke this node's recipes before it tears
// its sessions down, under the reload gate. A revocation the core refuses
// fails the reload, which the operator retries; the sessions go regardless.
func TestForceReloadRevokesThroughTheCoreFirst(t *testing.T) {
	for _, revokeErr := range []error{nil, &nodecontrol.StatusError{Path: nodecontrol.PathRevokeRecipes, Status: http.StatusServiceUnavailable}} {
		server := newTestServer(t)
		session := &playback.TranscodeSession{}
		server.sessions["live"] = session
		server.activeJobs.Store(1)
		core := &revokeCheckingCore{server: server, err: revokeErr}
		server.core = core
		rr := httptest.NewRecorder()

		server.handleForceReload(rr, httptest.NewRequest(http.MethodPost, "/admin/force-reload", nil))

		want := http.StatusNoContent
		if revokeErr != nil {
			want = http.StatusInternalServerError
		}
		if rr.Code != want || !core.sawLiveSession {
			t.Fatalf("revoke error %v: status = %d (want %d), revoked while the session was live = %v",
				revokeErr, rr.Code, want, core.sawLiveSession)
		}
		if server.hostsSession("live") {
			t.Fatalf("revoke error %v: the force reload left the session running", revokeErr)
		}
	}
}

// revokeCheckingCore records whether the node still ran its session when it
// asked for the revocation.
type revokeCheckingCore struct {
	fakeCore
	server         *Server
	err            error
	sawLiveSession bool
}

func (c *revokeCheckingCore) RevokeRecipes(context.Context) error {
	c.server.mu.RLock()
	c.sawLiveSession = len(c.server.sessions) > 0
	c.server.mu.RUnlock()
	return c.err
}

func requestWithToken(sessionID, token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/transcode/"+sessionID+"/master.m3u8", nil)
	if token != "" {
		r.Header.Set("X-Silo-Stream-Token", token)
	}
	return r
}

// A client that negotiated hls_variable_substitution_v1 gets EXT-X-DEFINE in
// the playlists the node builds itself from its first fetch, and the same bytes
// after a restart rebuilds the session from its recipe.
func TestNodePlaylistsKeepTheSubstitutionOptInAcrossARestart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request TranscodeStartRequest
	}{
		{name: "encoded transcode, synthetic VOD", request: TranscodeStartRequest{
			InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
		}},
		{name: "copy remux, keyframe playlist", request: TranscodeStartRequest{
			// A relayed source has no local revision, so the plan record
			// below is accepted without an indexed media file.
			InputPath:        "http://127.0.0.1:1/src/" + strings.Repeat("0", 32),
			SourceVideoCodec: "h264", TargetCodecVideo: "copy", TargetCodecAudio: "copy",
			CopyFMP4RecipeVersion: playback.CopyFMP4RecipeVersion, KeyframePlaylist: true,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const sid = "substituting-session"
			const segments = 300
			server := newLoopingFFmpegServer(t)
			request := tc.request
			request.SessionID, request.SegmentDuration, request.TotalDuration = sid, 2, 2*segments
			request.HLSVariableSubstitution = true
			if request.KeyframePlaylist {
				record := map[string]any{"planned": true, "input_start": 0,
					"durations": slices.Repeat([]float64{2}, segments)}
				keys, first := make([]float64, segments), make([]int, segments)
				for i := range segments {
					keys[i], first[i] = float64(2*i), i
				}
				record["keyframes"], record["first_key"] = keys, first
				data, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				dir := server.sessionOutputDir(sid)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "keyframe-plan.json"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			manifest := func() string {
				t.Helper()
				req := requestWithToken(sid, "")
				req.URL.RawQuery = "token=" + strings.Repeat("a", 1000)
				rec := httptest.NewRecorder()
				server.handleManifest(rec, withNodeRouteParams(req, map[string]string{"session_id": sid}))
				if rec.Code != http.StatusOK {
					t.Fatalf("manifest = %d %s", rec.Code, rec.Body)
				}
				return rec.Body.String()
			}

			_, session := startRegisteredSession(t, server, request)
			if session.Opts().KeyframePlanned != request.KeyframePlaylist {
				t.Fatalf("keyframe planned = %v, want %v", session.Opts().KeyframePlanned, request.KeyframePlaylist)
			}
			fresh := manifest()

			// The API records the negotiated opt-in in the recipe itself.
			card := playback.NewRecipeCard(7, "profile-1", 42, "", session.Opts())
			card.HLSVariableSubstitution = true
			server.mu.Lock()
			server.forgetSessionLocked(sid)
			server.mu.Unlock()
			_ = session.CloseProcess()
			coreOf(server).resolve(sid, resolutionOf(card))
			rebuilt := manifest()
			server.mu.RLock()
			restarted := server.sessions[sid]
			server.mu.RUnlock()
			if restarted == nil || restarted == session {
				t.Fatal("the manifest request did not rebuild the session")
			}
			t.Cleanup(func() { _ = restarted.CloseProcess() })

			if !strings.Contains(fresh, "#EXT-X-DEFINE:") || strings.Count(fresh, "?{$silo_query}\n") != segments {
				t.Fatalf("fresh start repeats the query on its URIs despite the opt-in:\n%.300s", fresh)
			}
			if fresh != rebuilt {
				t.Fatalf("playlist changed across the restart:\nfresh: %.300s\nrebuilt: %.300s", fresh, rebuilt)
			}
		})
	}
}

// nativeTransportCard is the shape central stores for a header-authenticated
// remote transcode: the recipe is keyed by the plan-scoped TRANSPORT id the node
// serves it under, which is not the playback session id.
func nativeTransportCard(sessionID, transportID string) *playback.RecipeCard {
	return &playback.RecipeCard{
		SessionID:            sessionID,
		TranscodeTransportID: transportID,
		PlayMethod:           playback.PlayTranscode,
		InputPath:            "/media/movie.mkv",
		TargetCodecVideo:     "h264",
		TargetCodecAudio:     "aac",
		SegmentDuration:      2,
	}
}

// A lost session rebuilds from the recipe the core resolves for the transport
// id in the URL, with the relay's stream token passed through unread, and
// reads the source the core grants. The rebuilt session is filed under the
// playback identity the core named, from the start the core named.
func TestReconstructLostRebuildsFromTheCoresResolution(t *testing.T) {
	const sessionID = "sess-tokenless-1"
	const transportID = sessionID + "-plan1234-abcd1234"

	s := newLoopingFFmpegServer(t)
	tracker := &recordingSessionTracker{}
	s.tracker = tracker
	resolution := resolutionOf(*nativeTransportCard(sessionID, transportID))
	resolution.SourceGrant = "/media/granted.mkv"
	resolution.StartedAt, resolution.StartedAtSource = time.Unix(1_700_000_000, 0), string(streamtoken.StartedAtSourceClaim)
	coreOf(s).resolve(transportID, resolution)
	request := requestWithToken(transportID, "relay-token")

	session, err := s.reconstructLost(request, transportID, 5)
	if err != nil || session == nil {
		t.Fatalf("reconstructLost() = %v, %v; a node restart would lose this session until the client replans", session, err)
	}
	defer func() { _ = session.CloseProcess() }()
	calls := coreOf(s).resolveCalls()
	if len(calls) != 1 || calls[0] != (nodecontrol.ResolveRequest{TransportID: transportID, Purpose: nodecontrol.ResolvePurposeHLS, StreamToken: "relay-token"}) {
		t.Fatalf("resolve calls = %+v, want one hls resolve carrying the relay's token", calls)
	}
	if got := session.Opts(); got.SessionID != transportID || got.StartSegmentNumber != 5 || got.InputPath != "/media/granted.mkv" {
		t.Fatalf("rebuilt session id %q, start segment %d, input %q; want the transport id, the segment the client fetches, the granted source",
			got.SessionID, got.StartSegmentNumber, got.InputPath)
	}
	if got := s.playbackSessionID(transportID); got != sessionID {
		t.Fatalf("telemetry session = %q, want the resolved playback session %q", got, sessionID)
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if len(tracker.tracked) != 1 || tracker.tracked[0].StartedAtUnixNano != resolution.StartedAt.UnixNano() ||
		tracker.tracked[0].StartedAtSource != resolution.StartedAtSource || tracker.tracked[0].AuthUserID != resolution.UserID {
		t.Fatalf("tracked = %+v, want the resolved identity and start", tracker.tracked)
	}
}

// A lost session the core will not rebuild answers as the node answered when
// it checked the token itself: denied 410, any other refusal 404, a core it
// cannot reach 503. A source the core refuses at open is not found.
func TestReconstructLostAnswersCoreRefusals(t *testing.T) {
	const transportID = "lost-transport"
	for _, test := range []struct {
		name    string
		prepare func(*Server)
		want    int
	}{
		{"denied", func(s *Server) { coreOf(s).refuse(transportID, refusal(http.StatusGone, nodecontrol.ResolveDenied)) }, http.StatusGone},
		{"bound to another node", func(s *Server) {
			coreOf(s).refuse(transportID, refusal(http.StatusForbidden, nodecontrol.ResolveWrongRoute))
		}, http.StatusNotFound},
		{"no recipe", func(s *Server) { coreOf(s) }, http.StatusNotFound},
		{"core unavailable", func(s *Server) {
			coreOf(s).refuse(transportID, &nodecontrol.StatusError{Path: nodecontrol.PathResolve, Status: http.StatusServiceUnavailable})
		}, http.StatusServiceUnavailable},
		{"core unreachable", func(s *Server) { coreOf(s).refuse(transportID, errors.New("connection refused")) }, http.StatusServiceUnavailable},
		{"source refused", func(s *Server) {
			coreOf(s).resolve(transportID, resolutionOf(*nativeTransportCard("viewer", transportID)))
			sourcesOf(s).refuse("/media/movie.mkv", &nodesource.StatusError{Op: "open", Status: http.StatusGone})
		}, http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestServer(t)
			test.prepare(s)
			rr := httptest.NewRecorder()
			s.handleManifest(rr, withNodeRouteParams(requestWithToken(transportID, ""), map[string]string{"session_id": transportID}))
			if rr.Code != test.want {
				t.Fatalf("status = %d, want %d (body %s)", rr.Code, test.want, rr.Body.String())
			}
			if s.hostsSession(transportID) {
				t.Fatal("a refused rebuild registered a session")
			}
		})
	}
}

// Regression for #2265: a stop kills the job, and a segment request for the
// same transport that was already in flight reaches the node right after. The
// node must answer it 410 without asking the core, which could still resolve
// the job from the request's stream token, and would encode for nobody until
// the idle reaper. A node that lost the job some other way (a restart) must
// still rebuild it.
func TestHandleStop_LateSegmentDoesNotRebuildStoppedTranscode(t *testing.T) {
	const sessionID = "sess-late-segment"
	const transportID = sessionID + "-plan1234-abcd1234"

	ffmpegPath := filepath.Join(t.TempDir(), "looping-ffmpeg.sh")
	if err := os.WriteFile(ffmpegPath, []byte("#!/bin/sh\nwhile :; do sleep 0.1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolution := resolutionOf(*nativeTransportCard(sessionID, transportID))
	newNode := func() *Server {
		s := newTestServer(t)
		s.tracker = nodesessions.NewLocalTracker()
		s.watcher.Config().Playback.FFmpegPath = ffmpegPath
		coreOf(s).resolve(transportID, resolution)
		return s
	}
	segmentRequest := func() *http.Request {
		const name = "seg_00005.ts"
		r := httptest.NewRequest(http.MethodGet, "/transcode/"+transportID+"/segment/"+name, nil)
		r.Header.Set("X-Silo-Stream-Token", "relay-token")
		return withNodeRouteParams(r, map[string]string{"session_id": transportID, "name": name})
	}
	registered := func(s *Server) *playback.TranscodeSession {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.sessions[transportID]
	}

	s := newNode()
	running, err := s.reconstructLost(requestWithToken(transportID, "relay-token"), transportID, 5)
	if err != nil || running == nil {
		t.Fatalf("set up running job: session = %v, err = %v", running, err)
	}

	stop := withNodeRouteParams(httptest.NewRequest(http.MethodDelete, "/transcode/"+transportID, nil), map[string]string{"session_id": transportID})
	stopRec := httptest.NewRecorder()
	s.handleStop(stopRec, stop)
	if stopRec.Code != http.StatusNoContent {
		t.Fatalf("stop status = %d, want %d", stopRec.Code, http.StatusNoContent)
	}

	resolvesBefore := len(coreOf(s).resolveCalls())
	late := httptest.NewRecorder()
	s.handleSegment(late, segmentRequest())
	if late.Code != http.StatusGone {
		t.Fatalf("late segment status = %d, want %d (body %q)", late.Code, http.StatusGone, late.Body.String())
	}
	if got := len(coreOf(s).resolveCalls()); got != resolvesBefore {
		t.Fatalf("late segment asked the core %d times, want the stop fence to answer first", got-resolvesBefore)
	}
	if got := registered(s); got != nil {
		_ = got.CloseProcess()
		t.Fatal("late segment rebuilt the stopped transcode")
	}

	// A request that found no job while the stop held the lifecycle lock reaches
	// spawnReconstruct past the early check; the fence must hold there too.
	if got, err := s.spawnReconstruct(segmentRequest(), transportID, 5, resolution); got != nil || !errors.Is(err, errTranscodeStopped) {
		if got != nil {
			_ = got.CloseProcess()
		}
		t.Fatalf("spawnReconstruct after stop = (%v, %v), want (nil, errTranscodeStopped)", got, err)
	}

	// A replacement process has no record of the stop and still recovers the
	// client's session through the core.
	restarted := newNode()
	rebuilt, err := restarted.reconstructLost(segmentRequest(), transportID, 5)
	if err != nil || rebuilt == nil {
		t.Fatalf("restarted node did not rebuild the session: session = %v, err = %v", rebuilt, err)
	}

	// A release moves the transport to another node under the same id. A
	// replica whose copy still names this node must still be able to rebuild it.
	release := withNodeRouteParams(httptest.NewRequest(http.MethodDelete, "/transcode/"+transportID+"?fence=0", nil), map[string]string{"session_id": transportID})
	releaseRec := httptest.NewRecorder()
	restarted.handleStop(releaseRec, release)
	if releaseRec.Code != http.StatusNoContent {
		t.Fatalf("release status = %d, want %d", releaseRec.Code, http.StatusNoContent)
	}
	rebuilt, err = restarted.reconstructLost(segmentRequest(), transportID, 5)
	if err != nil || rebuilt == nil {
		t.Fatalf("released transport was not rebuilt: session = %v, err = %v", rebuilt, err)
	}
	_ = rebuilt.CloseProcess()
}

func TestSpawnReconstructRejectsSessionIDOutsideTranscodeRoot(t *testing.T) {
	server := newTestServer(t)
	logPath := filepath.Join(t.TempDir(), "invocations.log")
	useFakeFFmpeg(t, server, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+logPath+"\nexit 1\n")

	const sessionID = ".."
	card := *nativeTransportCard(sessionID, sessionID)
	session, err := server.spawnReconstruct(httptest.NewRequest(http.MethodGet, "/", nil), sessionID, -1, resolutionOf(card))
	if session != nil {
		_ = session.Close()
		t.Fatal("reconstruct registered a session outside the transcode root")
	}
	if err != nil {
		t.Fatalf("spawnReconstruct err = %v, want nil", err)
	}
	if _, statErr := os.Stat(logPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ffmpeg ran for a rejected session id (stat err %v)", statErr)
	}
}

// A rebuild reuses the lost session's output directory, which still holds the
// manifest and segments the previous process wrote. A hardware start that
// dies at startup must not be taken as ready from those: it gets the software
// retry, and when that fails too nothing is registered (#4099).
func TestSpawnReconstructIgnoresThePreviousProcessManifest(t *testing.T) {
	server := newTestServer(t)
	logPath := filepath.Join(t.TempDir(), "invocations.log")
	useFakeFFmpeg(t, server, "#!/bin/sh\n"+
		"printf '%s\\n' \"$*\" >> "+logPath+"\n"+
		"case \"$*\" in\n"+
		"  *-hwaccels*) echo videotoolbox; exit 0 ;;\n"+
		"  *-encoders*) echo ' V..... h264_videotoolbox x'; exit 0 ;;\n"+
		"  *videotoolbox*'-f null'*) exit 0 ;;\n"+
		"  *) exit 1 ;;\n"+
		"esac\n")
	server.watcher.Config().Playback.HWAccel = tonemap.BackendVideoToolbox

	const sessionID = "reconstruct-old-manifest"
	outputDir := server.sessionOutputDir(sessionID)
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var manifest strings.Builder
	manifest.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := range 6 {
		name := "segment" + strconv.Itoa(i) + ".ts"
		manifest.WriteString("#EXTINF:2.000000,\n" + name + "\n")
		if err := os.WriteFile(filepath.Join(outputDir, name), []byte("old segment"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outputDir, "stream.m3u8"), []byte(manifest.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	card := playback.NewRecipeCard(7, "profile-1", 42, "", playback.TranscodeOpts{
		SessionID: sessionID, InputPath: "/media/movie.mkv",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "720p", TargetBitrateKbps: 2000,
		SegmentDuration: 2,
	})
	session, err := server.spawnReconstruct(httptest.NewRequest(http.MethodGet, "/", nil), sessionID, -1, resolutionOf(card))
	if session != nil {
		// Its process already exited; report it rather than close it.
		t.Fatal("a rebuild whose processes both died returned a session, ready from the previous manifest")
	}
	if err == nil {
		t.Fatal("a rebuild whose processes both died returned no error")
	}
	server.mu.RLock()
	_, registered := server.sessions[sessionID]
	server.mu.RUnlock()
	if registered {
		t.Fatal("the dead rebuild was registered")
	}
	logData, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if got := strings.Count(string(logData), "-f hls"); got != 2 {
		t.Fatalf("real transcode attempts = %d, want hardware plus the software retry:\n%s", got, logData)
	}
}

func TestShutdownDrainsSessionsAndRejectsNewStarts(t *testing.T) {
	server := newTestServer(t)
	for _, id := range []string{"one", "two"} {
		dir := server.sessionOutputDir(id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		server.sessions[id] = playback.NewTranscodeSessionForTest(dir)
		server.activeJobs.Add(1)
	}

	if err := server.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := server.activeJobs.Load(); got != 0 {
		t.Fatalf("active jobs = %d, want 0", got)
	}
	server.mu.RLock()
	remaining := len(server.sessions)
	server.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("remaining sessions = %d, want 0", remaining)
	}
	for _, id := range []string{"one", "two"} {
		if _, err := os.Stat(server.sessionOutputDir(id)); !os.IsNotExist(err) {
			t.Fatalf("session directory %q still exists (err=%v)", id, err)
		}
	}

	rr := postStartRequest(t, server, TranscodeStartRequest{SessionID: "late", InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", SegmentDuration: 2})
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("late start status = %d, want %d", rr.Code, http.StatusServiceUnavailable)
	}
}

// A source the core withdraws ends the session reading it: the process stops
// and nothing is served from it again.
func TestWithdrawnSourceEndsItsSession(t *testing.T) {
	const transportID = "withdrawn-transport"
	server := newTestServer(t)
	useFakeFFmpeg(t, server, "#!/bin/sh\nwhile :; do sleep 0.1; done\n")
	coreOf(server).resolve(transportID, resolutionOf(*nativeTransportCard("viewer", transportID)))
	session, err := server.reconstructLost(requestWithToken(transportID, "relay-token"), transportID, 5)
	if err != nil || session == nil {
		t.Fatalf("set up running job: session = %v, err = %v", session, err)
	}
	t.Cleanup(func() { _ = session.CloseProcess() })
	opened := sourcesOf(server).opened
	if len(opened) != 1 {
		t.Fatalf("sources opened = %d, want 1", len(opened))
	}

	opened[0].cancel(&nodesource.StatusError{Op: "renew", Status: http.StatusGone})

	select {
	case <-session.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the process still runs after the core withdrew its source")
	}
	if server.hostsSession(transportID) {
		t.Fatal("the node still serves a session whose source was withdrawn")
	}
}

func TestTranscodeNodeCleanupErrorReturns503(t *testing.T) {
	t.Run("writeReconstructFailure", func(t *testing.T) {
		cleanupRec := httptest.NewRecorder()
		writeReconstructFailure(cleanupRec, fmt.Errorf("%w: permission denied", playback.ErrTranscodeCleanupFailed))
		if cleanupRec.Code != http.StatusServiceUnavailable {
			t.Fatalf("writeReconstructFailure(cleanup) status = %d, want 503", cleanupRec.Code)
		}

		unrelatedRec := httptest.NewRecorder()
		writeReconstructFailure(unrelatedRec, errors.New("unrelated failure"))
		if unrelatedRec.Code != http.StatusNotFound {
			t.Fatalf("writeReconstructFailure(unrelated) status = %d, want 404", unrelatedRec.Code)
		}
	})

	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	binDir := t.TempDir()
	ffmpegPath := filepath.Join(binDir, "ffmpeg")
	ffprobePath := filepath.Join(binDir, "ffprobe")
	ffprobeScript := "#!/bin/sh\nprintf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
	ffmpegScript := "#!/bin/sh\n" +
		"start_num=0\n" +
		"prev=''\n" +
		"last=''\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    -h) exit 0;;\n" +
		"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
		"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
		"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
		"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
		"  esac\n" +
		"  if [ \"$prev\" = \"-start_number\" ]; then start_num=\"$arg\"; fi\n" +
		"  prev=\"$arg\"\n" +
		"  last=\"$arg\"\n" +
		"done\n" +
		"dir=$(dirname \"$last\")\n" +
		"seg=$(printf 'seg_%05d.ts' \"$start_num\")\n" +
		"printf 'clean-64-45' > \"$dir/$seg\" 2>/dev/null || true\n" +
		"printf '#EXTM3U\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:%s\\n#EXTINF:2,\\n%s\\n' \"$start_num\" \"$seg\" > \"$last\" 2>/dev/null || true\n" +
		"exit 0\n"
	if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaPath := filepath.Join(t.TempDir(), "anamorphic.mkv")
	if err := os.WriteFile(mediaPath, []byte("media"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []struct {
		name     string
		perm     os.FileMode
		manifest bool
	}{
		{name: "handleSegment_0500_remove_denied", perm: 0o500},
		{name: "handleSegment_0300_readdir_denied", perm: 0o300},
		{name: "handleManifest_pending_seek", perm: 0o500, manifest: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			_ = os.Remove(ffprobePath)
			const transportID = "node-vt-cleanup"
			s := newTestServer(t)
			s.watcher.Config().Playback.FFmpegPath = ffmpegPath
			s.watcher.Config().Playback.HWAccel = "videotoolbox"

			outDir := s.sessionOutputDir(transportID)
			opts := playback.TranscodeOpts{
				FFmpegPath:             ffmpegPath,
				InputPath:              mediaPath,
				OutputDir:              outDir,
				SessionID:              transportID,
				SourceVideoCodec:       "h264",
				SourceVideoProfile:     "High 10",
				SourceVideoBitDepth:    10,
				SourceVideoProgressive: true,
				SourceVideoWidth:       720,
				SourceVideoHeight:      576,
				SourceVideoAspectRatio: "16:9",
				TargetCodecVideo:       "h264",
				TargetCodecAudio:       "aac",
				TargetResolution:       "480p",
				TargetBitrateKbps:      2000,
				SegmentDuration:        2,
				TotalDuration:          120,
				StartSegmentNumber:     3,
				HWAccel:                "videotoolbox",
			}
			if mode.manifest {
				opts.TotalDuration = 0 // Read FFmpeg's actual playlist, not a synthetic VOD timeline.
			}
			session, err := playback.StartTranscode(context.Background(), opts)
			if err != nil {
				t.Fatalf("StartTranscode() error: %v", err)
			}
			<-session.Done()
			t.Cleanup(func() {
				_ = os.Chmod(outDir, 0o700)
				_ = session.Close()
			})

			if err := os.WriteFile(filepath.Join(outDir, "seg_00004.ts"), []byte("stale-no-sar"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}

			s.mu.Lock()
			s.sessions[transportID] = session
			s.mu.Unlock()

			if mode.manifest {
				if err := session.Restart(t.Context(), 20, 10); !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
					t.Fatalf("seek error = %v, want pending cleanup", err)
				}
				manifest := func() *httptest.ResponseRecorder {
					rec := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodGet, "/transcode/"+transportID+"/master.m3u8", nil)
					s.handleManifest(rec, withNodeRouteParams(req, map[string]string{"session_id": transportID}))
					return rec
				}
				if rec := manifest(); rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("blocked manifest status = %d body=%q, want 503", rec.Code, rec.Body.String())
				}
				if err := os.Chmod(outDir, 0o700); err != nil {
					t.Fatal(err)
				}
				rec := manifest()
				body := rec.Body.String()
				if rec.Code != http.StatusOK || !strings.Contains(body, "seg_00010.ts") || strings.Contains(body, "seg_00003.ts") {
					t.Fatalf("recovered manifest status = %d body=%q, want 200 at pending segment 10", rec.Code, body)
				}
				if _, err := os.Stat(filepath.Join(outDir, "seg_00004.ts")); !os.IsNotExist(err) {
					t.Fatalf("stale segment survived playlist recovery: %v", err)
				}
				return
			}

			// Exercise a missing segment without seeding a cleanup failure.
			segReq := withNodeRouteParams(
				httptest.NewRequest(http.MethodGet, "/transcode/"+transportID+"/segment/seg_00002.ts", nil),
				map[string]string{"session_id": transportID, "name": "seg_00002.ts"},
			)
			rec := httptest.NewRecorder()
			s.handleSegment(rec, segReq)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("node initial handleSegment under %o status = %d body=%q, want 503", mode.perm, rec.Code, rec.Body.String())
			}
			if mode.perm == 0o300 {
				staleReq := withNodeRouteParams(
					httptest.NewRequest(http.MethodGet, "/transcode/"+transportID+"/segment/seg_00004.ts", nil),
					map[string]string{"session_id": transportID, "name": "seg_00004.ts"},
				)
				staleRec := httptest.NewRecorder()
				s.handleSegment(staleRec, staleReq)
				if staleRec.Code != http.StatusServiceUnavailable {
					t.Fatalf("node initial stale handleSegment under 0300 status = %d body=%q, want 503", staleRec.Code, staleRec.Body.String())
				}
			}

			// Restore permissions and verify direct segment retry recovers
			// cleanly without manual Restart(), purging stale seg_00004.ts.
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			okReq := withNodeRouteParams(
				httptest.NewRequest(http.MethodGet, "/transcode/"+transportID+"/segment/seg_00002.ts", nil),
				map[string]string{"session_id": transportID, "name": "seg_00002.ts"},
			)
			okRec := httptest.NewRecorder()
			s.handleSegment(okRec, okReq)
			if okRec.Code != http.StatusOK {
				t.Fatalf("post-recovery node handleSegment status = %d body=%q, want 200", okRec.Code, okRec.Body.String())
			}
			if _, statErr := os.Stat(filepath.Join(outDir, "seg_00004.ts")); !os.IsNotExist(statErr) {
				t.Fatalf("stale seg_00004.ts survived node recovery under %o, stat err = %v", mode.perm, statErr)
			}
		})
	}
}

func TestNodeRecoverCleanupLockedRespectsCancellationAndIdleReap(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	binDir := t.TempDir()
	ffmpegPath := filepath.Join(binDir, "ffmpeg")
	ffprobePath := filepath.Join(binDir, "ffprobe")
	launchLog := filepath.Join(binDir, "launches.log")

	ffprobeScript := "#!/bin/sh\nprintf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
	ffmpegScript := "#!/bin/sh\n" +
		"start_num=0\n" +
		"prev=''\n" +
		"last=''\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    -h) exit 0;;\n" +
		"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
		"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
		"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
		"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
		"  esac\n" +
		"  if [ \"$prev\" = \"-start_number\" ]; then start_num=\"$arg\"; fi\n" +
		"  prev=\"$arg\"\n" +
		"  last=\"$arg\"\n" +
		"done\n" +
		"printf 'launch:%s\\n' \"$start_num\" >> \"" + launchLog + "\"\n" +
		"dir=$(dirname \"$last\")\n" +
		"seg=$(printf 'seg_%05d.ts' \"$start_num\")\n" +
		"printf 'clean-%s' \"$start_num\" > \"$dir/$seg\"\n" +
		"exit 0\n"

	if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
		t.Fatal(err)
	}

	mediaPath := filepath.Join(t.TempDir(), "high10.mkv")
	if err := os.WriteFile(mediaPath, []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t)
	s.watcher.Config().Playback.FFmpegPath = ffmpegPath
	s.watcher.Config().Playback.HWAccel = "videotoolbox"
	const transportID = "node-cancel-and-reap"
	outDir := s.sessionOutputDir(transportID)
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

	opts := playback.TranscodeOpts{
		FFmpegPath:             ffmpegPath,
		InputPath:              mediaPath,
		OutputDir:              outDir,
		SessionID:              transportID,
		SourceVideoCodec:       "h264",
		SourceVideoProfile:     "High 10",
		SourceVideoBitDepth:    10,
		SourceVideoProgressive: true,
		SourceVideoWidth:       720,
		SourceVideoHeight:      576,
		SourceVideoAspectRatio: "16:9",
		TargetCodecVideo:       "h264",
		TargetCodecAudio:       "aac",
		TargetResolution:       "480p",
		TargetBitrateKbps:      2000,
		SegmentDuration:        2,
		TotalDuration:          120,
		StartSegmentNumber:     3,
		HWAccel:                "videotoolbox",
	}
	session, err := playback.StartTranscode(context.Background(), opts)
	if err != nil {
		t.Fatalf("StartTranscode() error: %v", err)
	}
	<-session.Done()
	t.Cleanup(func() {
		_ = os.Chmod(outDir, 0o700)
		_ = session.Close()
	})

	if err := os.Remove(launchLog); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "seg_00004.ts"), []byte("stale-no-sar"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	if err := session.Restart(context.Background(), 20.0, 10); !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
		t.Fatalf("Restart(10) under 0500 = %v, want ErrTranscodeCleanupFailed", err)
	}
	if err := os.Chmod(outDir, 0o700); err != nil {
		t.Fatalf("restore chmod 0700: %v", err)
	}

	s.mu.Lock()
	s.sessions[transportID] = session
	s.lastAccess[transportID] = time.Now()
	s.mu.Unlock()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.recoverCleanupLocked(canceledCtx, transportID, session); !errors.Is(err, context.Canceled) {
		t.Fatalf("recoverCleanupLocked(canceled) = %v, want context.Canceled", err)
	}

	errCh := make(chan error, 1)
	func() {
		unlock := s.lockSessionLifecycle(transportID)
		defer unlock()
		waitCtx, cancelWait := context.WithCancel(t.Context())
		defer cancelWait()
		go func() {
			errCh <- s.recoverCleanupLocked(waitCtx, transportID, session)
		}()

		// Our reference keeps the lock alive. The second reference means
		// recovery passed its first cancellation check and reached the lock.
		poll := time.NewTicker(time.Millisecond)
		defer poll.Stop()
		deadline := time.After(2 * time.Second)
		for {
			s.lifecycleMu.Lock()
			refs := s.lifecycleLocks[transportID].refs
			s.lifecycleMu.Unlock()
			if refs == 2 {
				return
			}
			select {
			case <-poll.C:
			case <-deadline:
				t.Fatalf("lifecycle references = %d, want 2", refs)
			}
		}
	}()

	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("recoverCleanupLocked(canceled while waiting on lock) = %v, want context.Canceled", err)
	}
	if data, err := os.ReadFile(launchLog); !os.IsNotExist(err) {
		t.Fatalf("canceled node cleanup retry launched FFmpeg: %q (err=%v)", string(data), err)
	}
	if !session.NeedsCleanupRecovery() {
		t.Fatal("NeedsCleanupRecovery() = false after canceled node retries, want true")
	}

	// Bounded eventual expiration: an idle pending-cleanup session on the node
	// is reaped once lastAccess ages past sessionIdleTTL.
	s.mu.Lock()
	s.lastAccess[transportID] = time.Now().Add(-sessionIdleTTL - time.Minute)
	s.mu.Unlock()
	s.reapIdleSessions(sessionIdleTTL)

	s.mu.RLock()
	_, stillRegistered := s.sessions[transportID]
	s.mu.RUnlock()
	if stillRegistered {
		t.Fatal("idle pending-cleanup session survived reapIdleSessions")
	}
}
