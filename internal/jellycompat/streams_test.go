package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// withCompatSession attaches a compat session carrying tok to req, so the
// ActiveEncodings ownership guard (CompatToken == session.Token) is satisfied.
func withCompatSession(req *http.Request, tok string) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: tok}))
}

func writeMatchingToneMapFFprobe(t *testing.T, ffmpegPath string, track models.VideoTrack) {
	t.Helper()
	stream := map[string]any{
		"index":               0,
		"codec_name":          track.Codec,
		"codec_type":          "video",
		"profile":             track.Profile,
		"level":               track.Level,
		"width":               track.Width,
		"height":              track.Height,
		"avg_frame_rate":      track.FrameRate,
		"pix_fmt":             track.PixelFormat,
		"bits_per_raw_sample": track.BitDepth,
		"color_range":         track.ColorRange,
		"color_primaries":     track.ColorPrimaries,
		"color_transfer":      track.ColorTransfer,
		"color_space":         track.ColorSpace,
	}
	if track.DVConfigPresent {
		sideData := map[string]any{
			"side_data_type":   "DOVI configuration record",
			"dv_profile":       track.DVProfile,
			"dv_level":         track.DVLevel,
			"bl_present_flag":  boolInt(track.DVBLPresent),
			"rpu_present_flag": boolInt(track.DVRPUPresent),
			"el_present_flag":  boolInt(track.DVELPresent),
		}
		if track.DVBLCompatIDPresent {
			sideData["dv_bl_signal_compatibility_id"] = track.DVBLCompatID
		}
		stream["side_data_list"] = []any{sideData}
	}
	output, err := json.Marshal(map[string]any{"streams": []any{stream}})
	if err != nil {
		t.Fatal(err)
	}
	probePath := mediaprobe.FFprobePathFromFFmpeg(ffmpegPath)
	script := "#!/bin/sh\ncase \"$*\" in *format=format_name*) echo matroska,webm; exit 0;; esac\n" +
		"printf '%s' '" + strings.ReplaceAll(string(output), "'", "'\\''") + "'\n"
	if err := os.WriteFile(probePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func writeCompatAudioRecipeFFmpeg(t *testing.T, supportsV2 bool, output string) (ffmpegPath, probeMarker, executionMarker string) {
	t.Helper()
	dir := t.TempDir()
	ffmpegPath = filepath.Join(dir, "ffmpeg")
	probeMarker = filepath.Join(dir, "audio-v2-probed")
	executionMarker = filepath.Join(dir, "media-executed")
	smokeResult := "exit 1"
	if supportsV2 {
		smokeResult = "exit 0"
	}
	execute := "exec sleep 30"
	if output != "" {
		execute = fmt.Sprintf("printf '%%s' %q", output)
	}
	script := fmt.Sprintf(`#!/bin/sh
case "$2" in
  -bsfs) exit 0;;
  -encoders) printf ' A....D aac AAC\n'; exit 0;;
esac
case " $* " in
  *" -f lavfi "*) touch %q; %s;;
esac
touch %q
%s
`, probeMarker, smokeResult, executionMarker, execute)
	if err := os.WriteFile(ffmpegPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write audio recipe FFmpeg: %v", err)
	}
	return ffmpegPath, probeMarker, executionMarker
}

func TestEnsureTranscodeSessionDoesNotHoldLifecycleLockWhileWaitingForManifest(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(mediaPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(mediaPath)
	if err != nil {
		t.Fatal(err)
	}
	startedMarker := filepath.Join(dir, "ffmpeg-started")
	ffmpegPath := filepath.Join(dir, "ffmpeg")
	ffmpegScript := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    -filters) printf ' .S. zscale V->V\\n .S. tonemapx V->V\\n .S. sidedata V->V\\n'; exit 0;;\n" +
		"    -encoders) printf 'libx264\\n'; exit 0;;\n" +
		"  esac\n" +
		"done\n" +
		"eval \"last=\\\"\\${$#}\\\"\"\n" +
		"if [ \"$last\" = '-' ]; then exit 0; fi\n" +
		"touch " + startedMarker + "\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
		t.Fatal(err)
	}

	modifiedAt := info.ModTime()
	probeUpdatedAt := time.Now().UTC()
	file := &models.MediaFile{
		ID: 42, FilePath: mediaPath, FileSize: info.Size(), FileModifiedAt: &modifiedAt, FileHash: "hash", ProbeUpdatedAt: &probeUpdatedAt, HDR: true,
		VideoTracks: []models.VideoTrack{{
			Codec: "hevc", Profile: "Main 10", Width: 1920, Height: 1080, BitDepth: 10, PixelFormat: "yuv420p10le",
			VideoRange: "HDR10", ColorRange: "tv", ColorPrimaries: "bt2020", ColorTransfer: "smpte2084", ColorSpace: "bt2020nc",
		}},
	}
	writeMatchingToneMapFFprobe(t, ffmpegPath, file.VideoTracks[0])
	version := testCompatVersion()
	source := testCompatSource(NewResourceIDCodec(), version)
	playbackStore := NewPlaybackSessionStore(time.Hour, nil)
	playbackStore.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode", MediaSources: []PlaybackMediaSource{source}})
	handler := &PlaybackHandler{
		playbackStore: playbackStore,
		sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
			"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: file.ID, PlayMethod: playback.PlayTranscode},
		}},
		fileResolver: testCompatFileResolver{file: file},
		SettingsRepo: stubSettingsReader{values: map[string]string{config.PlaybackTranscodeSoftwareToneMapSettingKey: "true"}},
		TranscodeDir: dir,
		FFmpegPath:   ffmpegPath,
		HWAccel:      playback.HWAccelNone,
		tm:           keyedTranscodeManager(),
	}

	type ensureResult struct {
		session *playback.TranscodeSession
		err     error
	}
	firstResult := make(chan ensureResult, 1)
	go func() {
		session, ensureErr := handler.ensureTranscodeSession(context.Background(), "play-1", "upstream-1", source)
		firstResult <- ensureResult{session: session, err: ensureErr}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, statErr := os.Stat(startedMarker); statErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake FFmpeg did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	secondResult := make(chan ensureResult, 1)
	go func() {
		session, ensureErr := handler.ensureTranscodeSession(context.Background(), "play-1", "upstream-1", source)
		secondResult <- ensureResult{session: session, err: ensureErr}
	}()
	var second ensureResult
	select {
	case second = <-secondResult:
	case <-time.After(time.Second):
		writeCompatStartupManifest(t, filepath.Join(dir, "upstream-1"))
		first := <-firstResult
		<-secondResult
		if first.session != nil {
			handler.tm.CloseTranscodeSession("upstream-1", "")
		}
		t.Fatal("concurrent manifest request blocked behind the lifecycle lock")
	}
	if second.err != nil || second.session == nil {
		t.Fatalf("concurrent ensure result = session %p, error %v", second.session, second.err)
	}

	writeCompatStartupManifest(t, filepath.Join(dir, "upstream-1"))
	first := <-firstResult
	if first.err != nil || first.session == nil {
		t.Fatalf("initial ensure result = session %p, error %v", first.session, first.err)
	}
	if first.session != second.session {
		t.Fatalf("concurrent ensure returned a different transcode session: first=%p second=%p", first.session, second.session)
	}
	handler.tm.CloseTranscodeSession("upstream-1", "")
}

func writeCompatStartupManifest(t *testing.T, outputDir string) {
	t.Helper()
	for _, name := range []string{"seg_00000.m4s", "seg_00001.m4s", "seg_00002.m4s"} {
		if err := os.WriteFile(filepath.Join(outputDir, name), []byte("segment"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	manifest := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXTINF:2,\nseg_00000.m4s\n#EXTINF:2,\nseg_00001.m4s\n#EXTINF:2,\nseg_00002.m4s\n"
	if err := os.WriteFile(filepath.Join(outputDir, "stream.m3u8"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateCompatCopyVideoMasterManifestMatchesJellyfinForProfile5(t *testing.T) {
	source := PlaybackMediaSource{
		ID: "source-1",
		Version: catalog.FileVersion{
			Bitrate: 18_000,
			VideoTracks: []models.VideoTrack{{
				Codec: "hevc", Profile: "Main 10", Level: 153,
				DVProfile: 5, DVLevel: 6, VideoRangeType: compatRangeDOVI,
			}},
			AudioTracks: []models.AudioTrack{{Codec: compatTargetAudioCodec, Default: true}},
		},
		HLSRemux: true,
	}

	got := string(generateCompatCopyVideoMasterManifest(source, "item-1", "play-1", ""))
	if !strings.Contains(got, `CODECS="hvc1.2.4.L153.B0,mp4a.40.2"`) {
		t.Fatalf("Profile 5 master is missing Jellyfin's base codec declaration:\n%s", got)
	}
	if strings.Contains(got, "SUPPLEMENTAL-CODECS") {
		t.Fatalf("Profile 5 master must match Jellyfin 10.11 and omit a compatible-base-layer supplemental codec:\n%s", got)
	}
}

func TestRewriteManifest_PreservesPlaybackAndMediaSourceIDs(t *testing.T) {
	manifest := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-MAP:URI=\"init.mp4\"",
		"#EXTINF:2.000000,",
		"seg_00000.m4s",
		"#EXTINF:2.000000,",
		"stream.m3u8",
		"",
	}, "\n")

	got := string(rewriteManifest([]byte(manifest), "item-1", "play-1", "source-1", ""))

	if !strings.Contains(got, "#EXT-X-MAP:URI=\"/Videos/item-1/hls/play-1/init.mp4?MediaSourceId=source-1&PlaySessionId=play-1\"") {
		t.Fatalf("expected init segment to include media and playback session ids, got:\n%s", got)
	}
	if !strings.Contains(got, "/Videos/item-1/hls/play-1/seg_00000.m4s?MediaSourceId=source-1&PlaySessionId=play-1") {
		t.Fatalf("expected media segment to include media and playback session ids, got:\n%s", got)
	}
	if !strings.Contains(got, "/Videos/item-1/hls/play-1/stream.m3u8?MediaSourceId=source-1&PlaySessionId=play-1") {
		t.Fatalf("expected nested manifest to include media and playback session ids, got:\n%s", got)
	}

	audioV2 := string(rewriteManifest([]byte(manifest), "item-1", "play-1", "source-1", compatAudioV2PathSegment))
	for _, want := range []string{
		`#EXT-X-MAP:URI="/Videos/item-1/audio-v2/hls/play-1/init.mp4?MediaSourceId=source-1&PlaySessionId=play-1"`,
		"/Videos/item-1/audio-v2/hls/play-1/seg_00000.m4s?MediaSourceId=source-1&PlaySessionId=play-1",
		"/Videos/item-1/audio-v2/hls/play-1/stream.m3u8?MediaSourceId=source-1&PlaySessionId=play-1",
	} {
		if !strings.Contains(audioV2, want) {
			t.Fatalf("v2 manifest missing %q:\n%s", want, audioV2)
		}
	}

	remuxV1 := string(rewriteManifest([]byte(manifest), "item-1", "play-1", "source-1", compatRemuxV1PathSegment))
	for _, want := range []string{
		`#EXT-X-MAP:URI="/Videos/item-1/remux-v1/hls/play-1/init.mp4?MediaSourceId=source-1&PlaySessionId=play-1"`,
		"/Videos/item-1/remux-v1/hls/play-1/seg_00000.m4s?MediaSourceId=source-1&PlaySessionId=play-1",
	} {
		if !strings.Contains(remuxV1, want) {
			t.Fatalf("remux-v1 manifest missing %q:\n%s", want, remuxV1)
		}
	}
}

// slotFreeingSessionManager frees a slot just before a fresh session starts,
// as when another transcode ends on this server at that moment.
type slotFreeingSessionManager struct {
	*playback.SessionManager
	beforeStart func()
}

func (m *slotFreeingSessionManager) StartSessionWithContext(ctx context.Context, userID int, profileID string, fileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error) {
	if m.beforeStart != nil {
		m.beforeStart()
		m.beforeStart = nil
	}
	return m.SessionManager.StartSessionWithContext(ctx, userID, profileID, fileID, method, transcodeAudio)
}

// A transcode play whose recipe was never saved must not come back as a
// direct-play session that skips the user's transcode limit, and a refused
// rebuild must keep the play's upstream session id.
func TestEnsureUpstreamPlayback_TranscodeWithoutRecipeCountsAsTranscode(t *testing.T) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID:                 "ps-1",
		CompatToken:        "tok",
		UpstreamSessionID:  "lost-upstream",
		UpstreamPlayMethod: "transcode",
	})
	mgr := playback.NewSessionManager(0, 1)
	other, err := mgr.StartSession(7, "profile-1", 41, playback.PlayTranscode, false)
	if err != nil {
		t.Fatal(err)
	}
	tm := keyedTranscodeManager()
	tm.Sessions = mgr
	sessions := &slotFreeingSessionManager{SessionManager: mgr, beforeStart: func() { _ = mgr.StopSession(other.ID) }}
	h := &PlaybackHandler{playbackStore: store, sessionMgr: sessions, tm: tm}
	compatSession := &Session{Token: "tok", StreamAppUserID: 7, ProfileID: "profile-1"}

	_, err = h.ensureUpstreamPlayback(t.Context(), compatSession, "ps-1", PlaybackMediaSource{FileID: 42}, "transcode")
	if !errors.Is(err, playback.ErrTooManyTranscodes) {
		t.Fatalf("over the limit: error = %v, want %v", err, playback.ErrTooManyTranscodes)
	}
	if row, _ := store.Get("ps-1"); row.UpstreamSessionID != "lost-upstream" {
		t.Fatalf("over the limit: play upstream = %q, want lost-upstream kept", row.UpstreamSessionID)
	}

	// Under the limit the play keeps its session, which counts as a transcode.
	_ = mgr.StopSession(other.ID)
	got, err := h.ensureUpstreamPlayback(t.Context(), compatSession, "ps-1", PlaybackMediaSource{FileID: 42}, "transcode")
	if err != nil {
		t.Fatalf("under the limit: %v", err)
	}
	rebuilt, err := mgr.GetSession("lost-upstream")
	if got.UpstreamSessionID != "lost-upstream" || err != nil || rebuilt.PlayMethod != playback.PlayTranscode {
		t.Fatalf("play upstream = %q, rebuilt session = %+v (%v); want lost-upstream rebuilt as a transcode", got.UpstreamSessionID, rebuilt, err)
	}
}

// newActiveEncodingsHandler builds a PlaybackHandler literal directly (not
// NewPlaybackHandler, which touches the filesystem) with a transcode manager
// wired — teardown calls tm.CloseTranscodeSession and would nil-panic otherwise.
func newActiveEncodingsHandler(mgr *testCompatSessionManager) (*PlaybackHandler, *PlaybackSessionStore) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	h := &PlaybackHandler{
		playbackStore: store,
		sessionMgr:    mgr,
		tm:            keyedTranscodeManager(),
	}
	return h, store
}

// TestHandleDeleteActiveEncodings_StopsTranscodeAndDeletesSession verifies the
// happy path: the upstream session is stopped and the compat play session is
// removed from the store, returning 204.
func TestHandleDeleteActiveEncodings_StopsTranscodeAndDeletesSession(t *testing.T) {
	mgr := &testCompatSessionManager{sessions: map[string]*playback.Session{"upstream-1": {ID: "upstream-1"}}}
	h, store := newActiveEncodingsHandler(mgr)
	recipeStore := &stubRecipeNodeStore{cards: map[string]playback.RecipeCard{
		"upstream-1": {SessionID: "upstream-1"},
	}}
	h.RecipeNodeStore = recipeStore
	store.Put(PlaybackSession{ID: "ps-1", UpstreamSessionID: "upstream-1", CompatToken: "tok"})

	req := withCompatSession(httptest.NewRequest("DELETE", "/Videos/ActiveEncodings?DeviceId=dev1&playSessionId=ps-1", nil), "tok")
	rec := httptest.NewRecorder()
	h.HandleDeleteActiveEncodings(rec, req)

	if rec.Code != 204 {
		t.Fatalf("status = %d, body = %s; want 204", rec.Code, rec.Body.String())
	}
	if _, ok := store.Get("ps-1"); ok {
		t.Fatal("play session should be deleted")
	}
	if _, ok := recipeStore.Get("upstream-1"); ok {
		t.Fatal("node recipe should be deleted on deliberate teardown")
	}
	if len(mgr.stopCalls) != 1 || mgr.stopCalls[0] != "upstream-1" {
		t.Fatalf("expected StopSession(upstream-1); got %v", mgr.stopCalls)
	}
}

// TestHandleDeleteActiveEncodings_ForeignPlaySessionNotTornDown proves the
// ownership guard: a caller whose token differs from the play session's
// CompatToken gets a uniform 204 no-op and does NOT tear down the foreign
// session (no cross-session IDOR teardown).
func TestHandleDeleteActiveEncodings_ForeignPlaySessionNotTornDown(t *testing.T) {
	mgr := &testCompatSessionManager{sessions: map[string]*playback.Session{"upstream-1": {ID: "upstream-1"}}}
	h, store := newActiveEncodingsHandler(mgr)
	store.Put(PlaybackSession{ID: "ps-1", UpstreamSessionID: "upstream-1", CompatToken: "owner"})

	req := withCompatSession(httptest.NewRequest("DELETE", "/Videos/ActiveEncodings?PlaySessionId=ps-1", nil), "attacker")
	rec := httptest.NewRecorder()
	h.HandleDeleteActiveEncodings(rec, req)

	if rec.Code != 204 {
		t.Fatalf("status = %d, body = %s; want 204", rec.Code, rec.Body.String())
	}
	if _, ok := store.Get("ps-1"); !ok {
		t.Fatal("foreign play session must not be torn down")
	}
	if len(mgr.stopCalls) != 0 {
		t.Fatalf("expected no StopSession calls; got %v", mgr.stopCalls)
	}
}

// Progressive stream, subtitle and attachment requests resolve their play
// session by PlaySessionId or by route. When the store cannot be read and
// holds no cached copy, they answer the retryable 503, not a 404 that ends
// direct play or drops subtitles (#4067). An absent play session, or one owned
// by another token, still answers 404, and a Static=true request does not
// create a session in its place while the store is down.
func TestRouteRequestsAnswer503WhenPlaySessionStoreUnavailable(t *testing.T) {
	cold := NewDurableCompatPlaybackStore(newUnreachableCompatPool(t), time.Hour, nil)
	other := NewPlaybackSessionStore(time.Hour, nil)
	other.Put(PlaybackSession{ID: "ps-abc", CompatToken: "someone-else", RouteItemID: "itm", UpstreamSessionID: "up"})

	routes := []struct {
		name   string
		path   string
		params map[string]string
		serve  func(*PlaybackHandler, http.ResponseWriter, *http.Request)
	}{
		{"stream by play session", "/Videos/itm/stream?PlaySessionId=ps-abc", map[string]string{"id": "itm"}, (*PlaybackHandler).HandleVideoStream},
		{"stream by route", "/Videos/itm/stream", map[string]string{"id": "itm"}, (*PlaybackHandler).HandleVideoStream},
		{"static stream by play session", "/Videos/itm/stream?Static=true&PlaySessionId=ps-abc", map[string]string{"id": "itm"}, (*PlaybackHandler).HandleVideoStream},
		{"static stream without a play session", "/Videos/itm/stream?Static=true", map[string]string{"id": "itm"}, (*PlaybackHandler).HandleVideoStream},
		{"subtitle", "/Videos/itm/src/Subtitles/0/Stream.srt?PlaySessionId=ps-abc",
			map[string]string{"routeItemId": "itm", "routeMediaSourceId": "src", "index": "0", "format": "srt"}, (*PlaybackHandler).HandleSubtitleStream},
		{"attachment", "/Videos/itm/src/Attachments/0",
			map[string]string{"routeItemId": "itm", "routeMediaSourceId": "src", "index": "0"}, (*PlaybackHandler).HandleAttachment},
	}
	for _, route := range routes {
		for _, tc := range []struct {
			name     string
			store    CompatPlaybackStore
			wantCode int
		}{
			{"store unreadable", cold, http.StatusServiceUnavailable},
			{"session absent", NewPlaybackSessionStore(time.Hour, nil), http.StatusNotFound},
			{"session of another token", other, http.StatusNotFound},
		} {
			if strings.HasPrefix(route.name, "static") && tc.wantCode == http.StatusNotFound {
				continue // an absent session sends Static=true to on-the-fly creation
			}
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				handler := &PlaybackHandler{playbackStore: tc.store}
				req := httptest.NewRequest(http.MethodGet, route.path, nil)
				routeCtx := chi.NewRouteContext()
				for k, v := range route.params {
					routeCtx.URLParams.Add(k, v)
				}
				ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
				ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "compat-tok", StreamAppUserID: 1})
				rec := httptest.NewRecorder()
				route.serve(handler, rec, req.WithContext(ctx))
				if rec.Code != tc.wantCode {
					t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantCode, rec.Body.String())
				}
				if tc.wantCode == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "" {
					t.Fatal("503 carries no Retry-After")
				}
			})
		}
	}

	// An ID-less static request that two started plays match can't be bound to
	// either: that stays the 404 it was, not a retryable outage.
	t.Run("static stream without a play session/two started plays", func(t *testing.T) {
		ambiguous := NewPlaybackSessionStore(time.Hour, nil)
		for _, id := range []string{"ps-one", "ps-two"} {
			ambiguous.Put(PlaybackSession{ID: id, CompatToken: "compat-tok", RouteItemID: "itm", UpstreamSessionID: "up-" + id})
		}
		handler := &PlaybackHandler{playbackStore: ambiguous}
		req := httptest.NewRequest(http.MethodGet, "/Videos/itm/stream?Static=true", nil)
		routeCtx := chi.NewRouteContext()
		routeCtx.URLParams.Add("id", "itm")
		ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
		ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "compat-tok", StreamAppUserID: 1})
		rec := httptest.NewRecorder()
		handler.HandleVideoStream(rec, req.WithContext(ctx))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (body: %s)", rec.Code, rec.Body.String())
		}
	})
}

// A token-authenticated HLS request whose play session cannot be read from
// the store answers a retryable 503, not a 404 that ends playback (#4008).
// An absent play session, or one owned by another token, still answers 404.
func TestHLSRoutesAnswer503WhenPlaySessionStoreUnavailable(t *testing.T) {
	cold := NewDurableCompatPlaybackStore(newUnreachableCompatPool(t), time.Hour, nil)
	other := NewPlaybackSessionStore(time.Hour, nil)
	other.Put(PlaybackSession{ID: "ps-abc", CompatToken: "someone-else", RouteItemID: "itm", UpstreamSessionID: "up"})

	routes := []struct {
		name   string
		path   string
		params map[string]string
		serve  func(*PlaybackHandler, http.ResponseWriter, *http.Request)
	}{
		{"master", "/Videos/itm/master.m3u8?PlaySessionId=ps-abc", map[string]string{"id": "itm"}, (*PlaybackHandler).HandleMasterManifest},
		{"playlist", "/Videos/itm/hls/ps-abc/stream.m3u8", map[string]string{"id": "itm", "playlistId": "ps-abc"}, (*PlaybackHandler).HandleHLSManifest},
		{"segment", "/Videos/itm/hls/ps-abc/seg_00000.ts", map[string]string{"id": "itm", "playlistId": "ps-abc", "segmentId": "seg_00000", "segmentContainer": "ts"}, (*PlaybackHandler).HandleHLSSegment},
	}
	for _, route := range routes {
		for _, tc := range []struct {
			name     string
			store    CompatPlaybackStore
			wantCode int
		}{
			{"store unreadable", cold, http.StatusServiceUnavailable},
			{"session absent", NewPlaybackSessionStore(time.Hour, nil), http.StatusNotFound},
			{"session of another token", other, http.StatusNotFound},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				handler := &PlaybackHandler{playbackStore: tc.store}
				req := httptest.NewRequest(http.MethodGet, route.path, nil)
				routeCtx := chi.NewRouteContext()
				for k, v := range route.params {
					routeCtx.URLParams.Add(k, v)
				}
				ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
				ctx = context.WithValue(ctx, compatSessionKey, &Session{Token: "compat-tok", StreamAppUserID: 1})
				rec := httptest.NewRecorder()
				route.serve(handler, rec, req.WithContext(ctx))
				if rec.Code != tc.wantCode {
					t.Fatalf("status = %d, want %d (body: %s)", rec.Code, tc.wantCode, rec.Body.String())
				}
				if tc.wantCode == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "" {
					t.Fatal("503 carries no Retry-After")
				}
			})
		}
	}
}

func TestHLSRemuxAdmission(t *testing.T) {
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{ID: "play", CompatToken: "tok"})
	mgr := playback.NewSessionManager(2, 1)
	h := &PlaybackHandler{playbackStore: store, sessionMgr: mgr, tm: keyedTranscodeManager()}
	cs := &Session{Token: "tok", StreamAppUserID: 7, ProfileID: "profile-1"}
	source := PlaybackMediaSource{FileID: 42, Version: subtitleSelectionVersion(), HLSRemux: true, SelectedAudioStreamIndex: intPtr(1)}
	if _, err := h.ensureUpstreamPlayback(t.Context(), cs, "play", source, "transcode"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.StartSession(7, "profile-1", 43, playback.PlayTranscode, false); err != nil {
		t.Fatalf("HLS copy consumed the only transcode slot: %v", err)
	}
	if _, err := mgr.StartSession(7, "profile-1", 44, playback.PlayDirect, false); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("third stream error = %v, want stream limit", err)
	}
}

func TestHLSRemuxAdmissionAfterRestart(t *testing.T) {
	for _, saved := range []bool{false, true} {
		store := NewPlaybackSessionStore(time.Hour, nil)
		ps := PlaybackSession{ID: "play", CompatToken: "tok", UpstreamSessionID: "lost", UpstreamPlayMethod: "transcode"}
		if saved {
			card := playback.NewRecipeCard(7, "profile-1", 42, "", playback.TranscodeOpts{SessionID: "lost", TargetCodecVideo: "copy", TargetCodecAudio: "aac"})
			ps.Recipe = &card
		}
		store.Put(ps)
		mgr := playback.NewSessionManager(0, 0)
		mgr.SetLimitProvider(func(context.Context, int) (playback.SessionLimits, error) {
			return playback.SessionLimits{TranscodingDisabled: true}, nil
		})
		tm := keyedTranscodeManager()
		tm.Sessions = mgr
		h := &PlaybackHandler{playbackStore: store, sessionMgr: mgr, tm: tm}
		cs := &Session{Token: "tok", StreamAppUserID: 7, ProfileID: "profile-1"}
		ctx := playback.WithClientInfo(t.Context(), playback.ClientInfo{IsCompat: true})
		source := PlaybackMediaSource{FileID: 42, HLSRemux: true, TranscodeAudio: true}
		_, err := h.ensureUpstreamPlayback(ctx, cs, "play", source, "transcode")
		if err != nil {
			t.Errorf("saved recipe %t: %v", saved, err)
			continue
		}
		got, err := mgr.GetSession("lost")
		if err != nil || got.PlayMethod != playback.PlayRemux || !got.TranscodeAudio {
			t.Errorf("saved recipe %t: expected audio-only conversion, got %+v (%v)", saved, got, err)
		}
	}
}
