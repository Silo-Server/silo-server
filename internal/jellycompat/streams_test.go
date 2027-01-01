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
	"testing/synctest"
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

func TestCompatEnsureTranscodeManifestPropagatesCleanupErrorAndRecovers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	writeFakeVTTools := func(t *testing.T) (ffmpegPath, argsLog string) {
		t.Helper()
		binDir := t.TempDir()
		ffmpegPath = filepath.Join(binDir, "ffmpeg")
		ffprobePath := filepath.Join(binDir, "ffprobe")
		argsLog = filepath.Join(binDir, "args.log")

		ffprobeScript := "#!/bin/sh\n" +
			"printf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
		if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ffmpegScript := "#!/bin/sh\n" +
			"for arg in \"$@\"; do\n" +
			"  case \"$arg\" in\n" +
			"    -h) exit 0;;\n" +
			"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
			"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
			"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
			"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
			"  esac\n" +
			"done\n" +
			"printf '%s\\n' \"$*\" >> " + argsLog + "\n" +
			"exit 0\n"
		if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
			t.Fatal(err)
		}
		return ffmpegPath, argsLog
	}

	modes := []struct {
		name string
		perm os.FileMode
	}{
		{name: "0500_remove_denied", perm: 0o500},
		{name: "0300_readdir_denied", perm: 0o300},
	}

	for _, mode := range modes {
		t.Run("sdr_anamorphic_"+mode.name, func(t *testing.T) {
			transcodeDir := t.TempDir()
			mediaPath := filepath.Join(t.TempDir(), "anamorphic.mkv")
			if err := os.WriteFile(mediaPath, []byte("media"), 0o644); err != nil {
				t.Fatal(err)
			}
			ffmpegPath, argsLog := writeFakeVTTools(t)

			const (
				playSessionID     = "play-vt-cleanup"
				upstreamSessionID = "upstream-vt-cleanup"
			)
			outDir := filepath.Join(transcodeDir, upstreamSessionID)
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

			for _, name := range []string{"seg_00003.ts", "seg_00004.ts", "seg_00005.ts", "stream.m3u8"} {
				if err := os.WriteFile(filepath.Join(outDir, name), []byte("stale-no-sar"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			version := testCompatVersion()
			version.Duration = 120
			version.VideoTracks = []models.VideoTrack{{
				Codec: "h264", Profile: "High 10", BitDepth: 10,
				Width: 720, Height: 576, AspectRatio: "16:9",
			}}
			source := testCompatSource(NewResourceIDCodec(), version)
			source.TargetVideoCodec = "h264"
			source.TargetResolution = "480p"
			source.TargetBitrateKbps = 2000

			file := &models.MediaFile{
				ID:          version.FileID,
				FilePath:    mediaPath,
				VideoTracks: version.VideoTracks,
				AudioTracks: version.AudioTracks,
			}

			card := playback.NewRecipeCard(7, "profile-1", file.ID, "", playback.TranscodeOpts{
				SessionID:              upstreamSessionID,
				InputPath:              mediaPath,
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
				AudioTrackIndex:        compatAudioTrackIndexOrDefault(source),
				RequireAudioTrack:      compatRequiresAudioTrack(source),
				SourceAudioChannels:    compatHLSRecipeSourceAudioChannels(source),
				SegmentDuration:        2,
				StartSegmentNumber:     3,
				SeekSeconds:            6.0,
			})
			store := NewPlaybackSessionStore(time.Hour, nil)
			store.Put(PlaybackSession{
				ID:                 playSessionID,
				CompatToken:        "tok",
				UpstreamSessionID:  upstreamSessionID,
				UpstreamPlayMethod: "transcode",
				MediaSources:       []PlaybackMediaSource{source},
				Recipe:             &card,
			})
			sessionMgr := &testCompatSessionManager{sessions: map[string]*playback.Session{
				upstreamSessionID: {
					ID: upstreamSessionID, UserID: 7, ProfileID: "profile-1",
					MediaFileID: file.ID, PlayMethod: playback.PlayTranscode,
				},
			}}
			tm := keyedTranscodeManager()
			tm.Config = func() playback.TranscodeRuntimeConfig {
				return playback.TranscodeRuntimeConfig{
					TranscodeDir: transcodeDir,
					FFmpegPath:   ffmpegPath,
					HWAccel:      "videotoolbox",
				}
			}
			t.Cleanup(func() { tm.CloseTranscodeSession(upstreamSessionID, "") })

			handler := &PlaybackHandler{
				playbackStore: store,
				sessionMgr:    sessionMgr,
				fileResolver:  testCompatFileResolver{file: file},
				TranscodeDir:  transcodeDir,
				FFmpegPath:    ffmpegPath,
				HWAccel:       "videotoolbox",
				tm:            tm,
			}
			compatSession := &Session{Token: "tok", StreamAppUserID: 7, ProfileID: "profile-1"}

			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}

			// Cleanup failure on ordinary SDR reconstruction must propagate
			// without falling through to a fresh StartTranscode or tearing down
			// the play session needed for retry.
			_, err := handler.ensureTranscodeManifest(context.Background(), compatSession, playSessionID, source)
			if !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
				t.Fatalf("ensureTranscodeManifest under %o error = %v, want ErrTranscodeCleanupFailed", mode.perm, err)
			}
			if got := tm.GetTranscodeSession(upstreamSessionID); got != nil {
				t.Fatalf("published transcode runtime %v despite cleanup error under %o", got, mode.perm)
			}
			if logged, readErr := os.ReadFile(argsLog); readErr == nil && strings.TrimSpace(string(logged)) != "" {
				t.Fatalf("fell through to fresh ffmpeg start despite cleanup error: %s", string(logged))
			}
			if ps, ok := store.Get(playSessionID); !ok || ps.Recipe == nil {
				t.Fatalf("play session/recipe was torn down on retryable cleanup error: ok=%v recipe=%v", ok, ps.Recipe)
			}

			// Restore permissions and retry the manifest: reconstruction must
			// purge stale segment 4 and keep it absent after a matching restart
			// at segment 2 while preserving compatible segments.
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			if _, err := handler.ensureTranscodeManifest(context.Background(), compatSession, playSessionID, source); err != nil {
				t.Fatalf("retry ensureTranscodeManifest after restore: %v", err)
			}
			rebuilt := tm.GetTranscodeSession(upstreamSessionID)
			if rebuilt == nil {
				t.Fatal("expected reconstructed transcode session after retry")
			}
			<-rebuilt.Done()

			if lease, openErr := playback.OpenSegmentWithRecovery(context.Background(), rebuilt, "seg_00004.ts", playback.SegmentRecoveryOptions{
				SessionID: upstreamSessionID,
			}); !errors.Is(openErr, playback.ErrSegmentNotFound) {
				if lease != nil {
					_ = lease.Close()
				}
				t.Fatalf("post-recovery OpenSegmentWithRecovery(seg_00004.ts) = %v, want ErrSegmentNotFound", openErr)
			}

			if err := os.WriteFile(filepath.Join(outDir, "seg_00010.ts"), []byte("verified-64-45"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := rebuilt.Restart(context.Background(), 4.0, 2); err != nil {
				t.Fatalf("rebuilt.Restart(2) error: %v", err)
			}
			<-rebuilt.Done()

			if lease, openErr := playback.OpenSegmentWithRecovery(context.Background(), rebuilt, "seg_00004.ts", playback.SegmentRecoveryOptions{
				SessionID: upstreamSessionID,
			}); !errors.Is(openErr, playback.ErrSegmentNotFound) {
				if lease != nil {
					_ = lease.Close()
				}
				t.Fatalf("post-restart OpenSegmentWithRecovery(seg_00004.ts) = %v, want ErrSegmentNotFound", openErr)
			}
			if lease, openErr := playback.OpenSegmentWithRecovery(context.Background(), rebuilt, "seg_00010.ts", playback.SegmentRecoveryOptions{
				SessionID: upstreamSessionID,
			}); openErr != nil {
				t.Fatalf("compatible seg_00010.ts lost after matching restart: %v", openErr)
			} else {
				_ = lease.Close()
			}

			logged, err := os.ReadFile(argsLog)
			if err != nil {
				t.Fatalf("read args log: %v", err)
			}
			if !strings.Contains(string(logged), "-bsf:v h264_metadata=sample_aspect_ratio=64/45") {
				t.Fatalf("reconstructed ffmpeg invocations missing 64/45 SAR BSF: %s", string(logged))
			}
		})
	}

	t.Run("unrelated_sdr_reconstruction_failure_still_falls_back_to_fresh_start", func(t *testing.T) {
		transcodeDir := t.TempDir()
		mediaPath := filepath.Join(t.TempDir(), "square.mkv")
		if err := os.WriteFile(mediaPath, []byte("media"), 0o644); err != nil {
			t.Fatal(err)
		}
		ffmpegPath, _ := writeFakeVTTools(t)

		const (
			playSessionID     = "play-sdr-fallback"
			upstreamSessionID = "upstream-sdr-fallback"
		)
		version := testCompatVersion()
		version.Duration = 120
		source := testCompatSource(NewResourceIDCodec(), version)
		source.TargetVideoCodec = "h264"
		source.TargetResolution = "480p"
		source.TargetBitrateKbps = 2000

		file := &models.MediaFile{
			ID:          version.FileID,
			FilePath:    mediaPath,
			VideoTracks: version.VideoTracks,
			AudioTracks: version.AudioTracks,
		}

		// Saved SDR recipe fails reconstruction with a non-cleanup error
		// (missing ffmpeg path in tm.Config) so ordinary SDR must still fall
		// through to a fresh StartTranscode using handler.FFmpegPath.
		card := playback.NewRecipeCard(7, "profile-1", file.ID, "", playback.TranscodeOpts{
			SessionID:           upstreamSessionID,
			InputPath:           mediaPath,
			TargetCodecVideo:    "h264",
			TargetCodecAudio:    "aac",
			TargetResolution:    "480p",
			TargetBitrateKbps:   2000,
			AudioTrackIndex:     compatAudioTrackIndexOrDefault(source),
			RequireAudioTrack:   compatRequiresAudioTrack(source),
			SourceAudioChannels: compatHLSRecipeSourceAudioChannels(source),
			SegmentDuration:     2,
		})

		store := NewPlaybackSessionStore(time.Hour, nil)
		store.Put(PlaybackSession{
			ID:                 playSessionID,
			CompatToken:        "tok",
			UpstreamSessionID:  upstreamSessionID,
			UpstreamPlayMethod: "transcode",
			MediaSources:       []PlaybackMediaSource{source},
			Recipe:             &card,
		})
		tm := keyedTranscodeManager()
		tm.Config = func() playback.TranscodeRuntimeConfig {
			return playback.TranscodeRuntimeConfig{
				TranscodeDir: transcodeDir,
				FFmpegPath:   filepath.Join(t.TempDir(), "missing-ffmpeg"),
				HWAccel:      playback.HWAccelNone,
			}
		}
		t.Cleanup(func() { tm.CloseTranscodeSession(upstreamSessionID, "") })

		handler := &PlaybackHandler{
			playbackStore: store,
			sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
				upstreamSessionID: {
					ID: upstreamSessionID, UserID: 7, ProfileID: "profile-1",
					MediaFileID: file.ID, PlayMethod: playback.PlayTranscode,
				},
			}},
			fileResolver: testCompatFileResolver{file: file},
			TranscodeDir: transcodeDir,
			FFmpegPath:   ffmpegPath,
			HWAccel:      playback.HWAccelNone,
			tm:           tm,
		}

		session, err := handler.ensureTranscodeSession(context.Background(), playSessionID, upstreamSessionID, source)
		if err != nil || session == nil {
			t.Fatalf("unrelated SDR fallback got (%v, %v), want fresh transcode session", session, err)
		}
		<-session.Done()
	})

	for _, mode := range modes {
		t.Run("unknown_duration_real_manifest_preserves_play_"+mode.name, func(t *testing.T) {
			transcodeDir := t.TempDir()
			mediaPath := filepath.Join(t.TempDir(), "anamorphic.mkv")
			if err := os.WriteFile(mediaPath, []byte("media"), 0o644); err != nil {
				t.Fatal(err)
			}
			binDir := t.TempDir()
			ffmpegPath := filepath.Join(binDir, "ffmpeg")
			ffprobePath := filepath.Join(binDir, "ffprobe")
			probeEntered := filepath.Join(binDir, "probe-entered")
			probeRelease := filepath.Join(binDir, "probe-release")

			// Fake ffmpeg writes a valid manifest + segment when invoked for a
			// real encode so playlist-only recovery succeeds without any manual
			// Restart() or manual file writes.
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
				"printf 'clean-64-45' > \"$dir/$seg\"\n" +
				"printf '#EXTM3U\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:%s\\n#EXTINF:2,\\n%s\\n' \"$start_num\" \"$seg\" > \"$last\"\n" +
				"exit 0\n"
			if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
				t.Fatal(err)
			}

			// Gated ffprobe pauses on the first invocation while probeRelease
			// does not exist so we can observe an active orientation probe
			// during a restart deterministically.
			ffprobeScript := "#!/bin/sh\n" +
				"if [ ! -f " + probeRelease + " ]; then\n" +
				"  touch " + probeEntered + "\n" +
				"  while [ ! -f " + probeRelease + " ]; do sleep 0.01; done\n" +
				"fi\n" +
				"printf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"

			const (
				playSessionID     = "play-vt-manifest"
				upstreamSessionID = "upstream-vt-manifest"
			)
			outDir := filepath.Join(transcodeDir, upstreamSessionID)
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = os.WriteFile(probeRelease, []byte("go"), 0o644)
				_ = os.Chmod(outDir, 0o700)
			})

			version := testCompatVersion()
			version.Duration = 0 // unknown duration uses real on-disk manifest
			version.VideoTracks = []models.VideoTrack{{
				Codec: "h264", Profile: "High 10", BitDepth: 10,
				Width: 720, Height: 576, AspectRatio: "16:9",
			}}
			source := testCompatSource(NewResourceIDCodec(), version)
			source.TargetVideoCodec = "h264"
			source.TargetResolution = "480p"
			source.TargetBitrateKbps = 2000

			opts := playback.TranscodeOpts{
				FFmpegPath:             ffmpegPath,
				InputPath:              mediaPath,
				OutputDir:              outDir,
				SessionID:              upstreamSessionID,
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
				AudioTrackIndex:        compatAudioTrackIndexOrDefault(source),
				RequireAudioTrack:      compatRequiresAudioTrack(source),
				SourceAudioChannels:    compatHLSRecipeSourceAudioChannels(source),
				SegmentDuration:        2,
				TotalDuration:          0,
				StartSegmentNumber:     3,
				HWAccel:                "videotoolbox",
			}
			// Initial start without ffprobe produces uncertain orientation.
			liveSession, err := playback.StartTranscode(context.Background(), opts)
			if err != nil {
				t.Fatalf("StartTranscode() error: %v", err)
			}
			<-liveSession.Done()

			staleManifest := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:11\n#EXTINF:2,\nseg_00011.ts\n"
			if err := os.WriteFile(filepath.Join(outDir, "seg_00011.ts"), []byte("stale-no-sar"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outDir, "stream.m3u8"), []byte(staleManifest), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}

			card := playback.NewRecipeCard(7, "profile-1", version.FileID, "", opts)
			store := NewPlaybackSessionStore(time.Hour, nil)
			store.Put(PlaybackSession{
				ID:                 playSessionID,
				CompatToken:        "tok",
				UpstreamSessionID:  upstreamSessionID,
				UpstreamPlayMethod: "transcode",
				MediaSources:       []PlaybackMediaSource{source},
				Recipe:             &card,
			})
			tm := keyedTranscodeManager()
			tm.RegisterTranscodeSession(upstreamSessionID, liveSession)
			t.Cleanup(func() { tm.CloseTranscodeSession(upstreamSessionID, "") })

			handler := &PlaybackHandler{
				playbackStore: store,
				sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
					upstreamSessionID: {
						ID: upstreamSessionID, UserID: 7, ProfileID: "profile-1",
						MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode,
					},
				}},
				TranscodeDir: transcodeDir,
				FFmpegPath:   ffmpegPath,
				HWAccel:      "videotoolbox",
				tm:           tm,
			}
			compatSession := &Session{Token: "tok", StreamAppUserID: 7, ProfileID: "profile-1"}

			// Start an incompatible restart and hold it inside the orientation
			// probe. A playlist request arriving during that active restart
			// must get ErrManifestRestartInProgress (503) and preserve the play.
			restartErrCh := make(chan error, 1)
			go func() {
				restartErrCh <- liveSession.Restart(context.Background(), 20.0, 10)
			}()
			deadline := time.Now().Add(2 * time.Second)
			for {
				if _, statErr := os.Stat(probeEntered); statErr == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("orientation probe did not start")
				}
				waitTimer := time.NewTimer(10 * time.Millisecond)
				<-waitTimer.C
				waitTimer.Stop()
			}

			duringManifest, duringErr := handler.ensureTranscodeManifest(context.Background(), compatSession, playSessionID, source)
			if !errors.Is(duringErr, playback.ErrManifestRestartInProgress) {
				t.Errorf("ensureTranscodeManifest during active restart under %o = (%q, %v), want ErrManifestRestartInProgress", mode.perm, string(duringManifest), duringErr)
			}
			if ps, ok := store.Get(playSessionID); !ok || ps.Recipe == nil {
				t.Errorf("play session/recipe torn down during active restart under %o: ok=%v recipe=%v", mode.perm, ok, ps.Recipe)
			}
			duringRec := httptest.NewRecorder()
			writeCompatTranscodeError(duringRec, duringErr)
			if duringRec.Code != http.StatusServiceUnavailable {
				t.Errorf("writeCompatTranscodeError(active restart) status = %d, want 503", duringRec.Code)
			}

			// Release the probe so the restart hits the failing cleanup.
			if err := os.WriteFile(probeRelease, []byte("go"), 0o644); err != nil {
				t.Fatal(err)
			}
			if restartErr := <-restartErrCh; !errors.Is(restartErr, playback.ErrTranscodeCleanupFailed) {
				t.Fatalf("Restart under %o = %v, want ErrTranscodeCleanupFailed", mode.perm, restartErr)
			}
			if t.Failed() {
				t.FailNow()
			}

			// While permissions stay restricted, playlist retries fail with
			// ErrTranscodeCleanupFailed (503), never advertise blocked
			// seg_00011.ts, and preserve play state for retry.
			manifest, err := handler.ensureTranscodeManifest(context.Background(), compatSession, playSessionID, source)
			if !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
				t.Fatalf("ensureTranscodeManifest under %o = (%q, %v), want ErrTranscodeCleanupFailed", mode.perm, string(manifest), err)
			}
			if ps, ok := store.Get(playSessionID); !ok || ps.Recipe == nil {
				t.Fatalf("play session/recipe torn down on real-manifest cleanup error: ok=%v recipe=%v", ok, ps.Recipe)
			}
			rec := httptest.NewRecorder()
			writeCompatTranscodeError(rec, err)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("writeCompatTranscodeError status = %d, want 503", rec.Code)
			}

			// Restore 0700 and issue playlist-only retries with NO manual
			// Restart() and NO manual manifest writes: RecoverCleanupLocked
			// must purge stale seg_00011.ts and recover on the playlist alone.
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			for attempt := 1; attempt <= 3; attempt++ {
				gotManifest, retryErr := handler.ensureTranscodeManifest(context.Background(), compatSession, playSessionID, source)
				if retryErr != nil {
					t.Fatalf("playlist-only retry %d after 0700 restore failed: %v", attempt, retryErr)
				}
				if !strings.Contains(string(gotManifest), "seg_00010.ts") || strings.Contains(string(gotManifest), "seg_00011.ts") {
					t.Fatalf("playlist-only retry %d manifest = %q, want seg_00010.ts without seg_00011.ts", attempt, string(gotManifest))
				}
			}
			if _, statErr := os.Stat(filepath.Join(outDir, "seg_00011.ts")); !os.IsNotExist(statErr) {
				t.Fatalf("stale seg_00011.ts survived playlist-only recovery, stat err = %v", statErr)
			}
		})
	}
}

func TestEnsureTranscodeManifestPreservesPendingCleanupThroughExitMonitor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}

	modes := []struct {
		name string
		perm os.FileMode
	}{
		{name: "dir_0500", perm: 0o500},
		{name: "dir_0300", perm: 0o300},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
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
				"printf '#EXTM3U\\n#EXT-X-VERSION:3\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:%s\\n#EXTINF:2.0,\\n%s\\n' \"$start_num\" \"$seg\" > \"$dir/stream.m3u8\"\n" +
				"exit 0\n"

			if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
				t.Fatal(err)
			}

			mediaPath := filepath.Join(t.TempDir(), "high10.mkv")
			if err := os.WriteFile(mediaPath, []byte("fixture"), 0o644); err != nil {
				t.Fatal(err)
			}

			transcodeDir := t.TempDir()
			const playSessionID = "play-monitor-pending"
			upstreamSessionID := "upstream-monitor-pending-" + mode.name
			outDir := filepath.Join(transcodeDir, upstreamSessionID)
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

			version := catalog.FileVersion{
				FileID:   540,
				FilePath: mediaPath,
				Duration: 0, // unknown duration uses real on-disk manifest
				VideoTracks: []models.VideoTrack{{
					Codec:       "h264",
					Profile:     "High 10",
					BitDepth:    10,
					Width:       720,
					Height:      576,
					AspectRatio: "16:9",
				}},
			}
			source := PlaybackMediaSource{ID: "src-540", FileID: version.FileID, Version: version}
			opts := playback.TranscodeOpts{
				FFmpegPath:             ffmpegPath,
				InputPath:              mediaPath,
				OutputDir:              outDir,
				SessionID:              upstreamSessionID,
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
				TotalDuration:          0,
				StartSegmentNumber:     3,
				HWAccel:                "videotoolbox",
			}

			// First generation starts at segment 3 with uncertain orientation
			// (no ffprobe binary yet).
			liveSession, err := playback.StartTranscode(context.Background(), opts)
			if err != nil {
				t.Fatalf("StartTranscode() error: %v", err)
			}
			<-liveSession.Done()
			if err := os.Remove(launchLog); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outDir, "seg_00011.ts"), []byte("stale-no-sar"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(outDir, mode.perm); err != nil {
				t.Fatalf("chmod %o: %v", mode.perm, err)
			}

			sessions := playback.NewSessionManager(0, 0)
			sessions.RegisterReconstructed(&playback.Session{
				ID: upstreamSessionID, UserID: 7, ProfileID: "profile-1",
				MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode,
				BasePlayMethod: playback.PlayTranscode, IsJellyfinCompat: true,
			})
			card := playback.NewRecipeCard(7, "profile-1", version.FileID, "", opts)
			store := NewPlaybackSessionStore(time.Hour, nil)
			store.Put(PlaybackSession{
				ID:                 playSessionID,
				CompatToken:        "tok",
				UpstreamSessionID:  upstreamSessionID,
				UpstreamPlayMethod: "transcode",
				MediaSources:       []PlaybackMediaSource{source},
				Recipe:             &card,
			})
			handler := NewPlaybackHandler(nil, nil, nil, nil, store, sessions, nil, nil)
			handler.TranscodeDir = transcodeDir
			handler.FFmpegPath = ffmpegPath
			handler.HWAccel = "videotoolbox"
			handler.tm.RegisterTranscodeSession(upstreamSessionID, liveSession)
			t.Cleanup(func() {
				_ = os.Chmod(outDir, 0o700)
				handler.tm.CloseTranscodeSession(upstreamSessionID, "")
			})

			// Incompatible restart to segment 10 fails cleanup under restricted dir.
			if err := liveSession.Restart(context.Background(), 20.0, 10); !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
				t.Fatalf("Restart(10) under %o = %v, want ErrTranscodeCleanupFailed", mode.perm, err)
			}

			// Production exit monitor runs past its 2s delay and must preserve
			// the pending-cleanup session instead of dropping it to card start 3.
			synctest.Test(t, func(t *testing.T) {
				handler.tm.MonitorLocalTranscodeExit(upstreamSessionID, liveSession)
				time.Sleep(3 * time.Second) //nolint:forbidigo // synctest advances virtual time past the monitor's two-second delay
				synctest.Wait()
			})
			if got := handler.tm.GetTranscodeSession(upstreamSessionID); got != liveSession {
				t.Fatalf("MonitorLocalTranscodeExit dropped pending-cleanup session under %o", mode.perm)
			}

			compatSession := &Session{Token: "tok", StreamAppUserID: 7, ProfileID: "profile-1"}

			// Restore permissions, then verify an already-canceled playlist
			// retry does not launch FFmpeg and preserves the play.
			if err := os.Chmod(outDir, 0o700); err != nil {
				t.Fatalf("restore chmod 0700: %v", err)
			}
			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			if _, err := handler.ensureTranscodeManifest(canceledCtx, compatSession, playSessionID, source); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled ensureTranscodeManifest = %v, want context.Canceled", err)
			}
			if data, err := os.ReadFile(launchLog); !os.IsNotExist(err) {
				t.Fatalf("canceled playlist retry launched FFmpeg: %q (err=%v)", string(data), err)
			}
			if ps, ok := store.Get(playSessionID); !ok || ps.Recipe == nil {
				t.Fatalf("canceled playlist retry tore down play session: ok=%v recipe=%v", ok, ps.Recipe)
			}

			// Delayed playlist-only retry recovers at pending segment 10 (not
			// recipe card start 3) and purges stale seg_00011.ts.
			gotManifest, err := handler.ensureTranscodeManifest(context.Background(), compatSession, playSessionID, source)
			if err != nil {
				t.Fatalf("delayed playlist-only retry failed: %v", err)
			}
			if !strings.Contains(string(gotManifest), "seg_00010.ts") ||
				strings.Contains(string(gotManifest), "seg_00003.ts") ||
				strings.Contains(string(gotManifest), "seg_00011.ts") {
				t.Fatalf("delayed playlist manifest = %q, want seg_00010.ts (not card start seg_00003.ts or stale seg_00011.ts)", string(gotManifest))
			}
			if _, statErr := os.Stat(filepath.Join(outDir, "seg_00011.ts")); !os.IsNotExist(statErr) {
				t.Fatalf("stale seg_00011.ts survived delayed recovery, stat err = %v", statErr)
			}
		})
	}

	t.Run("abandoned_pending_cleanup_expires_via_session_manager", func(t *testing.T) {
		binDir := t.TempDir()
		ffmpegPath := filepath.Join(binDir, "ffmpeg")
		ffprobePath := filepath.Join(binDir, "ffprobe")
		ffprobeScript := "#!/bin/sh\nprintf '{\"streams\":[{\"width\":720,\"height\":576}],\"frames\":[{}]}\\n'\n"
		ffmpegScript := "#!/bin/sh\n" +
			"for arg in \"$@\"; do\n" +
			"  case \"$arg\" in\n" +
			"    -h) exit 0;;\n" +
			"    -hwaccels) printf 'Hardware acceleration methods:\\nvideotoolbox\\n'; exit 0;;\n" +
			"    -encoders) printf ' V..... h264_videotoolbox\\n V..... libx264\\n'; exit 0;;\n" +
			"    -filters) printf ' ... scale V->V\\n'; exit 0;;\n" +
			"    null) printf 'Output #0, null, to pipe:\\n  Stream #0:0: Video: wrapped_avframe, yuv420p10le(progressive), 600x480 [SAR 64:45 DAR 16:9], q=2-31\\n' >&2; exit 0;;\n" +
			"  esac\n" +
			"done\n" +
			"exit 0\n"
		if err := os.WriteFile(ffmpegPath, []byte(ffmpegScript), 0o755); err != nil {
			t.Fatal(err)
		}
		mediaPath := filepath.Join(t.TempDir(), "high10.mkv")
		if err := os.WriteFile(mediaPath, []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
		transcodeDir := t.TempDir()
		const upstreamID = "upstream-abandoned-pending"
		outDir := filepath.Join(transcodeDir, upstreamID)
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(outDir, 0o700) })

		opts := playback.TranscodeOpts{
			FFmpegPath:             ffmpegPath,
			InputPath:              mediaPath,
			OutputDir:              outDir,
			SessionID:              upstreamID,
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
			TotalDuration:          40000,
			StartSegmentNumber:     3,
			HWAccel:                "videotoolbox",
		}
		liveSession, err := playback.StartTranscode(context.Background(), opts)
		if err != nil {
			t.Fatalf("StartTranscode() error: %v", err)
		}
		<-liveSession.Done()
		if err := os.WriteFile(filepath.Join(outDir, "seg_00011.ts"), []byte("stale-no-sar"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ffprobePath, []byte(ffprobeScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(outDir, 0o500); err != nil {
			t.Fatalf("chmod 0500: %v", err)
		}

		sessions := playback.NewSessionManager(0, 0)
		sessions.RegisterReconstructed(&playback.Session{
			ID: upstreamID, UserID: 7, ProfileID: "profile-1",
			MediaFileID: 540, PlayMethod: playback.PlayTranscode,
			BasePlayMethod: playback.PlayTranscode, IsJellyfinCompat: true,
		})
		store := NewPlaybackSessionStore(time.Hour, nil)
		store.Put(PlaybackSession{
			ID: "play-abandoned-pending", CompatToken: "tok",
			UpstreamSessionID: upstreamID, UpstreamPlayMethod: "transcode",
		})
		handler := NewPlaybackHandler(nil, nil, nil, nil, store, sessions, nil, nil)
		handler.TranscodeDir = transcodeDir
		handler.tm.RegisterTranscodeSession(upstreamID, liveSession)
		t.Cleanup(func() {
			_ = os.Chmod(outDir, 0o700)
			handler.tm.CloseTranscodeSession(upstreamID, "")
		})

		if err := liveSession.Restart(context.Background(), 20.0, 10); !errors.Is(err, playback.ErrTranscodeCleanupFailed) {
			t.Fatalf("Restart(10) under 0500 = %v, want ErrTranscodeCleanupFailed", err)
		}
		if !liveSession.NeedsCleanupRecovery() {
			t.Fatal("NeedsCleanupRecovery() = false before session expiration")
		}

		// Even while permissions remain 0500 and cleanup is still pending,
		// expiring the upstream session removes and closes the transcode.
		sessions.CleanExpired(0)
		deadline := time.Now().Add(2 * time.Second)
		for handler.tm.GetTranscodeSession(upstreamID) != nil {
			if time.Now().After(deadline) {
				t.Fatal("expired upstream session did not close pending-cleanup transcode")
			}
			waitTimer := time.NewTimer(10 * time.Millisecond)
			<-waitTimer.C
			waitTimer.Stop()
		}
	})
}
