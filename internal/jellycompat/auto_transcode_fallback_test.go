package jellycompat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// compatNVDECRejection is what FFmpeg prints when the card has no decoder for
// the source, as a GTX 970 does for HEVC.
const compatNVDECRejection = "[hevc @ 0x1] Hardware is lacking required capabilities"

// writeCompatFFmpegFailingOn writes a fake FFmpeg that exits before its first
// manifest when a transcode's arguments contain failPattern and otherwise
// writes a playable manifest and keeps running. Every transcode is logged.
func writeCompatFFmpegFailingOn(t *testing.T, failPattern string) (ffmpegPath, logPath string) {
	t.Helper()
	return writeCompatFFmpegFailingWith(t, failPattern, "intentional hardware failure")
}

// writeCompatFFmpegFailingWith is writeCompatFFmpegFailingOn with the stderr
// line the failing attempt prints.
func writeCompatFFmpegFailingWith(t *testing.T, failPattern, stderr string) (ffmpegPath, logPath string) {
	t.Helper()
	dir := t.TempDir()
	ffmpegPath = filepath.Join(dir, "fake-ffmpeg.sh")
	logPath = filepath.Join(dir, "invocations.log")
	script := "#!/bin/sh\n" +
		"last=\"\"\n" +
		"for arg in \"$@\"; do last=\"$arg\"; done\n" +
		"case \"$last\" in *.m3u8) ;; *) exit 0 ;; esac\n" +
		"printf '%s\\n' \"$*\" >> \"" + logPath + "\"\n" +
		"case \"$*\" in *'" + failPattern + "'*) echo '" + stderr + "' >&2; exit 1 ;; esac\n" +
		"out=\"$(dirname \"$last\")\"; mkdir -p \"$out\"\n" +
		"printf x > \"$out/init.mp4\"; printf x > \"$out/seg_0.m4s\"; " +
		"printf x > \"$out/seg_1.m4s\"; printf x > \"$out/seg_2.m4s\"\n" +
		"printf '#EXTM3U\\n#EXT-X-VERSION:7\\n#EXT-X-TARGETDURATION:2\\n" +
		"#EXT-X-MEDIA-SEQUENCE:0\\n#EXT-X-MAP:URI=\"init.mp4\"\\n" +
		"#EXTINF:2.0,\\nseg_0.m4s\\n#EXTINF:2.0,\\nseg_1.m4s\\n" +
		"#EXTINF:2.0,\\nseg_2.m4s\\n' > \"$last\"\n" +
		"exec sleep 30\n"
	if err := os.WriteFile(ffmpegPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return ffmpegPath, logPath
}

func readCompatFFmpegInvocations(t *testing.T, logPath string) []string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// newAutoCompatLocalHandler builds a local compat handler whose hw_accel=auto
// resolves to NVENC, which the test host cannot probe.
func newAutoCompatLocalHandler(t *testing.T, ffmpegPath string) (*PlaybackHandler, PlaybackMediaSource) {
	t.Helper()
	version := testCompatVersion()
	source := testCompatSource(NewResourceIDCodec(), version)
	filePath := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(filePath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	playbackStore := NewPlaybackSessionStore(time.Hour, nil)
	playbackStore.Put(PlaybackSession{ID: "play-1", MediaSources: []PlaybackMediaSource{source}})
	handler := &PlaybackHandler{
		playbackStore: playbackStore,
		sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
			"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode},
		}},
		fileResolver: testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: filePath}},
		TranscodeDir: t.TempDir(),
		FFmpegPath:   ffmpegPath,
		HWAccel:      "auto",
		tm:           keyedTranscodeManager(),
	}
	handler.compatAutoTranscodePipeline = func(_ context.Context, opts playback.TranscodeOpts) *playback.AutoTranscodePipeline {
		if opts.HWAccel != "auto" {
			t.Errorf("pipeline built from HWAccel %q, want auto", opts.HWAccel)
		}
		opts.HWAccel = "nvenc"
		return playback.NewResolvedAutoTranscodePipelineForTest(opts)
	}
	return handler, source
}

// A finished encoder can leave the monitor reading the tail of the movie.
// The probe keeps making progress, so its stall timer cannot rescue startup.
func TestCompatRegisteredStartupRetriesPendingAudio(t *testing.T) {
	old := compatManifestStartupTimeout
	compatManifestStartupTimeout = 3 * time.Second
	t.Cleanup(func() { compatManifestStartupTimeout = old })
	for _, route := range []string{"auto", "software tone map", "seek during tone map", "audio switch", "switch during dropped restart"} {
		t.Run(route, func(t *testing.T) {
			bin := t.TempDir()
			inPlace := route == "switch during dropped restart"
			if inPlace {
				t.Setenv("DROP_COMMENTARY", "yes")
			}
			encoder := `#!/bin/sh
set -e
case " $* " in *" -f hls "*) ;; *) exit 0 ;; esac
if [ "$DROP_COMMENTARY" = yes ]; then
	case "$*" in
	  *"[1:a:1]"*) touch "$0.dropped"; exit 1 ;;
	  *"[1:a:0]"*|*" -map 0:a:0"*) touch "$0.main" ;;
	esac
fi
case " $* " in
  *" -start_number 3 "*)
    touch "$0.seek"
    while [ ! -e "$0.release" ]; do sleep 0.02; done
    dd if="$0.playlist" of=seg_00003.ts
    exit 0 ;;
esac
case "$*" in
  *"[aout]"*) touch "$0.padded" ;;
  *) touch "$0.plain" ;;
esac
dd if="$0.playlist" of=seg_00000.ts
dd if="$0.playlist" of=seg_00001.ts
dd if="$0.playlist" of=stream.m3u8.tmp
mv stream.m3u8.tmp stream.m3u8
`
			probe := `#!/bin/sh
case "$*" in
*compact*)
	if [ -e "$0.release" ] || [ "$DROP_COMMENTARY" = yes ]; then
		echo "packet|stream_index=0|pts_time=3600|duration_time=0.04"
		exit 0
	fi
	touch "$0.checking"
	while true; do
		echo "packet|stream_index=0|pts_time=12|duration_time=0.04"
		sleep 0.1
	done ;;
esac
echo '{"format":{"start_time":"0"},"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","profile":"Main 10","width":1920,"height":1080,"pix_fmt":"yuv420p10le","color_range":"tv","color_primaries":"bt2020","color_transfer":"smpte2084","color_space":"bt2020nc"},{"index":1,"codec_type":"audio"},{"index":2,"codec_type":"audio"}],"packets":[{},{},{},{},{},{},{},{},{"stream_index":0,"pts_time":"3600"}]}'
`
			playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n#EXTINF:2,\nseg_00001.ts\n#EXT-X-ENDLIST\n"
			for name, data := range map[string]string{"ffmpeg": encoder, "ffprobe": probe, "ffmpeg.playlist": playlist} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(data), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(bin, "ffmpeg")
			h, source := newAutoCompatLocalHandler(t, path)
			if route == "software tone map" || route == "seek during tone map" {
				h, _, _, _, source = newManifestToneMapFailoverHandler(t, "", true)
				h.HWAccel, h.FFmpegPath, h.TranscodeDir = playback.HWAccelNone, path, t.TempDir()
				h.compatToneMapProbe = func(context.Context, string, string, string) (tonemap.ProbeResult, error) {
					return tonemap.ProbeResult{Capabilities: tonemap.Capabilities{testPQSoftwareToneMap}}, nil
				}
			}
			defer func() {
				if live := h.tm.GetTranscodeSession("upstream-1"); live != nil {
					h.tm.CloseTranscodeSessionIf("upstream-1", live, "")
				}
			}()
			if route == "seek during tone map" {
				checkCompatSeekDuringStartup(t, h, source, bin)
				return
			}
			if route == "audio switch" || inPlace {
				checkCompatSwitchDuringRetry(t, h, source, inPlace)
				return
			}
			s, err := h.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
			for _, name := range []string{"ffmpeg.padded", "ffprobe.checking", "ffmpeg.plain"} {
				if _, statErr := os.Stat(filepath.Join(bin, name)); statErr != nil {
					t.Errorf("missing %s: %v", name, statErr)
				}
			}
			if err != nil || s == nil || h.tm.GetTranscodeSession("upstream-1") != s {
				t.Fatalf("expected the registered unpadded generation, got %v", err)
			}
			lease, err := s.OpenSegment("seg_00000.ts")
			if err != nil {
				t.Fatal(err)
			}
			_ = lease.Close()
		})
	}
}

// Block the replacement launch or an in-place restart after its command
// has been built for the commentary track.
type compatRetryGate struct {
	playback.FFmpegLogSink
	inPlace          bool
	starts           atomic.Int32
	entered, release chan struct{}
}

func (g *compatRetryGate) WriteEvent(ctx context.Context, _ string, _ playback.FFmpegLogAttrs, message string) {
	if g.inPlace && message == "ffmpeg process restart" && g.starts.Add(1) == 1 ||
		!g.inPlace && message == "ffmpeg process starting" && g.starts.Add(1) == 2 {
		close(g.entered)
		select {
		case <-g.release:
		case <-ctx.Done():
		}
	}
}

type compatSwitchStore struct {
	CompatPlaybackStore
	gate    *compatRetryGate
	release func()
}

func (s *compatSwitchStore) Get(id string) (*PlaybackSession, bool) {
	ps, ok := s.CompatPlaybackStore.Get(id)
	// The progress report has read the play with the old encoder detached.
	select {
	case <-s.gate.entered:
		s.release()
	default:
	}
	return ps, ok
}

type compatAudioUpdate struct {
	*testCompatSessionManager
	afterUpdate func()
}

func (m *compatAudioUpdate) UpdateAudioTrack(id string, track int, method playback.PlayMethod) error {
	err := m.testCompatSessionManager.UpdateAudioTrack(id, track, method)
	if f := m.afterUpdate; f != nil {
		m.afterUpdate = nil
		f()
	}
	return err
}

func checkCompatSwitchDuringRetry(t *testing.T, h *PlaybackHandler, source PlaybackMediaSource, inPlace bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	gate := &compatRetryGate{FFmpegLogSink: playback.NewSlogFFmpegLogSink(nil, ""), inPlace: inPlace, entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(gate.release) })
	defer release()
	stop := context.AfterFunc(ctx, release)
	defer stop()
	updated := make(chan struct{})
	if inPlace {
		h.sessionMgr = &compatAudioUpdate{h.sessionMgr.(*testCompatSessionManager), func() { close(updated) }}
	} else {
		h.playbackStore = &compatSwitchStore{h.playbackStore, gate, release}
	}
	pipeline := h.compatAutoTranscodePipeline
	h.compatAutoTranscodePipeline = func(ctx context.Context, opts playback.TranscodeOpts) *playback.AutoTranscodePipeline {
		opts.FFmpegLogSink = gate
		return pipeline(ctx, opts)
	}
	h.playbackStore.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode", MediaSources: []PlaybackMediaSource{source}})
	ps, _ := h.playbackStore.Get("play-1")
	ready := make(chan error, 1)
	go func() {
		_, err := h.ensureTranscodeSession(ctx, "play-1", "upstream-1", source)
		ready <- err
	}()
	select {
	case <-gate.entered:
	case err := <-ready:
		t.Fatalf("startup ended before retry: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if registered := h.tm.GetTranscodeSession("upstream-1") != nil; registered != inPlace {
		t.Fatalf("registered during restart = %t, want %t", registered, inPlace)
	}
	result := make(chan bool, 1)
	go func() {
		_, accepted := h.applyReportedAudioSelection(ctx, ps, source.ID, len(source.Version.VideoTracks), 0)
		result <- accepted
	}()
	if inPlace {
		select {
		case <-updated:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		// A manifest sees the new selection while the encoder is still
		// restarting on the old one. It can retry without ending the play.
		current, _ := h.playbackStore.Get(ps.ID)
		live := h.tm.GetTranscodeSession(ps.UpstreamSessionID)
		if compatAudioTrackIndexOrDefault(current.MediaSources[0]) != 0 || live.Opts().AudioTrackIndex != 1 {
			t.Fatal("expected the main track to be selected during the commentary restart")
		}
		_, err := h.ensureTranscodeManifest(ctx, &Session{}, ps.ID, current.MediaSources[0])
		if _, ok := h.playbackStore.Get(ps.ID); !ok || h.tm.GetTranscodeSession(ps.UpstreamSessionID) != live {
			t.Fatalf("manifest ended the play during an audio switch: %v", err)
		}
		if !errors.Is(err, errCompatRecipeSourceMismatch) {
			t.Fatalf("expected a retryable manifest mismatch, got %v", err)
		}
		release()
	}
	var accepted bool
	select {
	case accepted = <-result:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	live := h.tm.GetTranscodeSession("upstream-1")
	current, _ := h.playbackStore.Get("play-1")
	if !accepted || live == nil || current.Recipe == nil {
		t.Fatalf("audio selection accepted=%v, live=%v, recipe=%v", accepted, live != nil, current.Recipe != nil)
	}
	if selected, track, recipe := compatAudioTrackIndexOrDefault(current.MediaSources[0]), live.Opts().AudioTrackIndex, current.Recipe.AudioTrackIndex; selected != 0 || track != 0 || recipe != 0 {
		t.Fatalf("main track requested, got selection %d, encoder %d, recipe %d", selected, track, recipe)
	}
	if inPlace {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-live.Done():
		}
		if _, err := os.Stat(h.FFmpegPath + ".main"); err != nil {
			t.Fatal("acknowledged track 0 but no encoder command selected it")
		}
	}
}

type compatPausedFileLookup struct {
	FilePathResolver
	entered, release chan struct{}
}

func (r *compatPausedFileLookup) GetByID(ctx context.Context, id int) (*models.MediaFile, error) {
	select {
	case <-r.entered:
	default:
		close(r.entered)
		select {
		case <-r.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return r.FilePathResolver.GetByID(ctx, id)
}

func TestCompatAudioSwitchBeforeLocalLaunch(t *testing.T) {
	path, logPath := writeCompatFFmpegFailingOn(t, "never")
	h, source := newAutoCompatLocalHandler(t, path)
	h.playbackStore.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode", MediaSources: []PlaybackMediaSource{source}})
	ps, _ := h.playbackStore.Get("play-1")
	t.Cleanup(func() { h.tm.CloseTranscodeSession(ps.UpstreamSessionID, "") })
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	lookup := &compatPausedFileLookup{h.fileResolver, make(chan struct{}), make(chan struct{})}
	h.fileResolver = lookup
	first := make(chan error, 1)
	go func() {
		_, err := h.ensureTranscodeManifest(ctx, &Session{}, ps.ID, source)
		first <- err
	}()
	select {
	case <-lookup.entered:
	case err := <-first:
		t.Fatalf("startup ended before file lookup: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Both encoder lookups in the progress report see no runtime.
	// Resume the old request only after the switch was acknowledged.
	current, accepted := h.applyReportedAudioSelection(ctx, ps, source.ID, len(source.Version.VideoTracks), 0)
	close(lookup.release)
	var firstErr error
	select {
	case firstErr = <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !accepted || compatAudioTrackIndexOrDefault(current.MediaSources[0]) != 0 {
		t.Fatal("main track was not accepted")
	}
	if _, err := h.ensureTranscodeManifest(ctx, &Session{}, ps.ID, current.MediaSources[0]); err != nil {
		t.Fatalf("manifest retry on track 0 failed: %v (original request: %v)", err, firstErr)
	}
	live := h.tm.GetTranscodeSession(ps.UpstreamSessionID)
	saved, ok := h.playbackStore.Get(ps.ID)
	if !errors.Is(firstErr, errCompatRecipeSourceMismatch) || live == nil || !ok || saved.Recipe == nil ||
		live.Opts().AudioTrackIndex != 0 || saved.Recipe.AudioTrackIndex != 0 {
		t.Fatalf("expected the stale request to yield and track 0 to own playback, first error: %v", firstErr)
	}
	if calls := readCompatFFmpegInvocations(t, logPath); len(calls) != 1 || !strings.Contains(calls[0], "-map 0:a:0") {
		t.Fatalf("expected only the main encoder, got %v", calls)
	}
}

func TestCompatAudioSelectionOnReconstruction(t *testing.T) {
	for _, phase := range []string{"master lookup", "master rebuild", "segment rebuild", "unchanged"} {
		t.Run(phase, func(t *testing.T) {
			checkCompatRebuildSelection(t, phase)
		})
	}
}

func newCompatSavedCommentary(t *testing.T, ctx context.Context, path string, sessions *playback.SessionManager) (*PlaybackHandler, PlaybackMediaSource, *PlaybackSession) {
	t.Helper()
	h, source := newAutoCompatLocalHandler(t, path)
	file, err := h.fileResolver.GetByID(ctx, source.FileID)
	if err != nil {
		t.Fatal(err)
	}
	sessions.RegisterReconstructed(&playback.Session{
		ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: source.FileID, AudioTrackIndex: 1,
		PlayMethod: playback.PlayTranscode, BasePlayMethod: playback.PlayTranscode, IsJellyfinCompat: true,
	})
	h.sessionMgr, h.tm.Sessions = sessions, sessions
	card := playback.NewRecipeCard(7, "profile-1", source.FileID, "", playback.TranscodeOpts{
		SessionID: "upstream-1", InputPath: file.FilePath, TargetCodecVideo: "h264", TargetCodecAudio: "aac",
		AudioTrackIndex: 1, RequireAudioTrack: true, SegmentDuration: 2, TotalDuration: 3600,
	})
	h.playbackStore.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token", RouteItemID: "item", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source}, Recipe: &card, RoutingAssignment: compatLocalVideoAPIRoutingAssignment(),
	})
	ps, _ := h.playbackStore.Get("play-1")
	t.Cleanup(func() { h.tm.CloseTranscodeSession(ps.UpstreamSessionID, "") })
	h.tm.Config = func() playback.TranscodeRuntimeConfig {
		return playback.TranscodeRuntimeConfig{FFmpegPath: path, TranscodeDir: h.TranscodeDir, HWAccel: playback.HWAccelNone}
	}
	return h, source, ps
}

func checkCompatRebuildSelection(t *testing.T, phase string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	path, logPath := writeCompatFFmpegFailingOn(t, "never")
	sessions := playback.NewSessionManager(0, 0)
	h, source, ps := newCompatSavedCommentary(t, ctx, path, sessions)
	entered, release := make(chan struct{}), make(chan struct{})
	if phase == "master lookup" {
		h.fileResolver = &compatPausedFileLookup{h.fileResolver, entered, release}
	}
	config := h.tm.Config
	h.tm.Config = func() playback.TranscodeRuntimeConfig {
		// At this point the manager already has a copy of the old card
		// but has not yet acquired the lock protecting the encoder.
		if phase == "master rebuild" || phase == "segment rebuild" {
			select {
			case <-entered:
			default:
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		}
		return config()
	}
	request := func(segment bool) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		reqCtx := context.WithValue(ctx, compatSessionKey, &Session{Token: "token", StreamAppUserID: 7, ProfileID: "profile-1"})
		if segment {
			route := chi.NewRouteContext()
			route.URLParams.Add("playlistId", ps.ID)
			route.URLParams.Add("segmentId", "seg_0")
			route.URLParams.Add("segmentContainer", "m4s")
			reqCtx = context.WithValue(reqCtx, chi.RouteCtxKey, route)
			h.HandleHLSSegment(rec, httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/Videos/item/hls/play-1/seg_0.m4s?MediaSourceId="+source.ID, nil))
		} else {
			h.HandleMasterManifest(rec, httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil))
		}
		return rec
	}
	want := 1
	if phase != "unchanged" {
		want = 0
		first := make(chan *httptest.ResponseRecorder, 1)
		go func() { first <- request(phase == "segment rebuild") }()
		select {
		case <-entered:
		case rec := <-first:
			t.Fatalf("request ended before switch: %d %s", rec.Code, rec.Body.String())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		_, accepted := h.applyReportedAudioSelection(ctx, ps, source.ID, len(source.Version.VideoTracks), 0)
		close(release)
		select {
		case rec := <-first:
			if !accepted || rec.Code != http.StatusServiceUnavailable || h.tm.GetTranscodeSession(ps.UpstreamSessionID) != nil {
				t.Errorf("accepted=%v, stale response=%d, encoder registered=%v", accepted, rec.Code, h.tm.GetTranscodeSession(ps.UpstreamSessionID) != nil)
			}
			if upstream, err := sessions.GetSession(ps.UpstreamSessionID); err != nil || upstream.AudioTrackIndex != want {
				t.Error("stale request lost the upstream selection")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if rec := request(false); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXTM3U") {
		t.Fatalf("master manifest for track %d: %d %s", want, rec.Code, rec.Body.String())
	}
	live := h.tm.GetTranscodeSession(ps.UpstreamSessionID)
	saved, ok := h.playbackStore.Get(ps.ID)
	if live == nil || !ok || saved.Recipe == nil || live.Opts().AudioTrackIndex != want || saved.Recipe.AudioTrackIndex != want ||
		live.Opts().Reconstructed != (phase == "unchanged") {
		t.Fatalf("expected live encoder and recipe for track %d, rebuilding only the unchanged selection", want)
	}
	if _, err := live.WaitForGenerationManifestContext(ctx, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if calls := readCompatFFmpegInvocations(t, logPath); len(calls) != 1 || !strings.Contains(calls[0], "-map 0:a:"+strconv.Itoa(want)) {
		t.Fatalf("expected only track %d, got %v", want, calls)
	}
}

// Fail the first write through the durable store, then let the manifest
// and rollback write to the same cache as if the database had recovered.
type compatAudioWriteFailure struct {
	*PlaybackSessionStore
	durable      *DurableCompatPlaybackStore
	beforeReturn func()
}

func (s *compatAudioWriteFailure) Update(id string, fn func(*PlaybackSession) error) error {
	if s.durable == nil {
		return s.PlaybackSessionStore.Update(id, fn)
	}
	err := s.durable.Update(id, fn)
	s.durable = nil
	s.beforeReturn()
	return err
}

func TestCompatAudioRegistrationDuringFailedWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	path, logPath := writeCompatFFmpegFailingOn(t, "never")
	h, source := newAutoCompatLocalHandler(t, path)
	durable := NewDurableCompatPlaybackStore(newUnreachableCompatPool(t), time.Hour, nil)
	durable.mem.Put(PlaybackSession{
		ID: "play-1", CompatToken: "token", RouteItemID: "item", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source}, ProgressPersistenceKnown: true,
	})
	ps, _ := durable.mem.Get("play-1")
	t.Cleanup(func() { h.tm.CloseTranscodeSession(ps.UpstreamSessionID, "") })
	manifest := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		reqCtx := context.WithValue(ctx, compatSessionKey, &Session{Token: "token", StreamAppUserID: 7, ProfileID: "profile-1"})
		h.HandleMasterManifest(rec, httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil))
		return rec
	}
	// Schedule the request after the cache mutation and before the report
	// can observe the persistence error and restore commentary.
	var during int
	h.playbackStore = &compatAudioWriteFailure{durable.mem, durable, func() {
		cached, _ := durable.mem.Get(ps.ID)
		if compatAudioTrackIndexOrDefault(cached.MediaSources[0]) != 0 {
			t.Fatal("pending switch did not publish track 0 to the cache")
		}
		during = manifest().Code
	}}
	if _, accepted := h.applyReportedAudioSelection(ctx, ps, source.ID, len(source.Version.VideoTracks), 0); accepted {
		t.Fatal("accepted failed durable write")
	}
	if during != http.StatusServiceUnavailable || h.tm.GetTranscodeSession(ps.UpstreamSessionID) != nil {
		t.Errorf("manifest during failed write returned %d, want retry without an encoder", during)
	}
	for range 2 {
		if rec := manifest(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXTM3U") {
			t.Errorf("manifest after rollback: %d %s", rec.Code, rec.Body.String())
		}
	}
	saved, ok := h.playbackStore.Get(ps.ID)
	live := h.tm.GetTranscodeSession(ps.UpstreamSessionID)
	if !ok || live == nil || saved.Recipe == nil || compatAudioTrackIndexOrDefault(saved.MediaSources[0]) != 1 ||
		live.Opts().AudioTrackIndex != 1 || saved.Recipe.AudioTrackIndex != 1 {
		t.Fatal("expected the selection, live encoder and recipe to agree on commentary")
	}
	if calls := readCompatFFmpegInvocations(t, logPath); len(calls) != 1 || !strings.Contains(calls[0], "-map 0:a:1") {
		t.Fatalf("expected only the restored commentary encoder, got %v", calls)
	}
}

// Run a manifest after the real manager has observed the missing session
// and released its mutex, before the report gets the error.
type compatLostAudioSession struct {
	*playback.SessionManager
	loseAfterUpdate bool
	onMissing       func()
}

func (m *compatLostAudioSession) observeMissing(err error) {
	if f := m.onMissing; f != nil && errors.Is(err, playback.ErrSessionNotFound) {
		m.onMissing = nil
		f()
	}
}

func (m *compatLostAudioSession) UpdateAudioTrack(id string, track int, method playback.PlayMethod) error {
	err := m.SessionManager.UpdateAudioTrack(id, track, method)
	if err == nil && m.loseAfterUpdate {
		m.loseAfterUpdate = false
		return m.StopSession(id)
	}
	m.observeMissing(err)
	return err
}

func (m *compatLostAudioSession) GetSession(id string) (*playback.Session, error) {
	s, err := m.SessionManager.GetSession(id)
	m.observeMissing(err)
	return s, err
}

func TestCompatAudioSwitchAfterNativeSessionLoss(t *testing.T) {
	for _, phase := range []string{"update", "lookup", "no manifest"} {
		t.Run(phase, func(t *testing.T) {
			checkCompatLostAudioSession(t, phase)
		})
	}
}

func checkCompatLostAudioSession(t *testing.T, phase string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	path, logPath := writeCompatFFmpegFailingOn(t, "never")
	sessions := &compatLostAudioSession{SessionManager: playback.NewSessionManager(0, 0), loseAfterUpdate: phase == "lookup"}
	h, source, ps := newCompatSavedCommentary(t, ctx, path, sessions.SessionManager)
	h.sessionMgr = sessions
	if !sessions.loseAfterUpdate {
		if err := sessions.StopSession(ps.UpstreamSessionID); err != nil {
			t.Fatal(err)
		}
	}
	manifest := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		reqCtx := context.WithValue(ctx, compatSessionKey, &Session{Token: "token", StreamAppUserID: 7, ProfileID: "profile-1"})
		h.HandleMasterManifest(rec, httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXTM3U") {
			t.Errorf("master manifest: %d %s", rec.Code, rec.Body.String())
		}
	}
	want := 0
	if phase == "no manifest" {
		want = 1
	}
	sessions.onMissing = func() {
		if want == 1 {
			return
		}
		manifest()
		if live := h.tm.GetTranscodeSession(ps.UpstreamSessionID); live == nil || live.Opts().AudioTrackIndex != 0 {
			t.Fatal("manifest did not register the main track before rollback")
		}
	}
	_, accepted := h.applyReportedAudioSelection(ctx, ps, source.ID, len(source.Version.VideoTracks), 0)
	if sessions.onMissing != nil || accepted != (want == 0) {
		t.Errorf("observed loss=%v, accepted=%v, want track %d", sessions.onMissing == nil, accepted, want)
	}
	manifest()
	manifest()
	saved, ok := h.playbackStore.Get(ps.ID)
	live := h.tm.GetTranscodeSession(ps.UpstreamSessionID)
	if !ok || live == nil || saved.Recipe == nil || compatAudioTrackIndexOrDefault(saved.MediaSources[0]) != want ||
		live.Opts().AudioTrackIndex != want || saved.Recipe.AudioTrackIndex != want {
		t.Fatalf("expected selection, encoder and recipe on track %d", want)
	}
	if _, err := live.WaitForGenerationManifestContext(ctx, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	if calls := readCompatFFmpegInvocations(t, logPath); len(calls) != 1 || !strings.Contains(calls[0], "-map 0:a:"+strconv.Itoa(want)) {
		t.Fatalf("expected one launch on track %d, got %v", want, calls)
	}
}

func TestCompatAudioSwitchDuringLocalRegistration(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		matching, cancelReport bool
		wantCommands           []int
	}{
		{"old", false, false, []int{1, 0}},
		{"old canceled", false, true, []int{1}},
		{"matching", true, false, []int{0}},
		{"matching canceled", true, true, []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkCompatAudioRegistration(t, tc.matching, tc.cancelReport, tc.wantCommands)
		})
	}
}

func checkCompatAudioRegistration(t *testing.T, matching, cancelReport bool, wantCommands []int) {
	t.Helper()
	path, logPath := writeCompatFFmpegFailingOn(t, "never")
	h, source := newAutoCompatLocalHandler(t, path)
	h.playbackStore.Put(PlaybackSession{ID: "play-1", CompatToken: "token", RouteItemID: "item", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode", MediaSources: []PlaybackMediaSource{source}})
	ps, _ := h.playbackStore.Get("play-1")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	reportCtx, cancelProgress := context.WithCancel(ctx)
	defer cancelProgress()
	manifest := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		reqCtx := context.WithValue(ctx, compatSessionKey, &Session{Token: "token", StreamAppUserID: 7, ProfileID: "profile-1"})
		h.HandleMasterManifest(rec, httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXTM3U") {
			t.Fatalf("master manifest: %d %s", rec.Code, rec.Body.String())
		}
	}
	register := manifest
	if matching {
		t.Cleanup(func() { h.tm.CloseTranscodeSession(ps.UpstreamSessionID, "") })
	} else {
		register = prepareCompatCommentary(t, ctx, h, ps, source)
	}
	// Only the report is canceled. The manifest that launched the main
	// encoder has already succeeded and owns a separate request context.
	var registered <-chan struct{}
	h.sessionMgr = &compatAudioUpdate{h.sessionMgr.(*testCompatSessionManager), func() {
		register()
		registered = h.tm.GetTranscodeSession(ps.UpstreamSessionID).Done()
		if cancelReport {
			cancelProgress()
		}
	}}
	_, accepted := h.applyReportedAudioSelection(reportCtx, ps, source.ID, len(source.Version.VideoTracks), 0)
	want := wantCommands[len(wantCommands)-1]
	live := h.tm.GetTranscodeSession(ps.UpstreamSessionID)
	current, ok := h.playbackStore.Get(ps.ID)
	if live == nil || !ok || current.Recipe == nil {
		t.Fatal("missing live encoder or recipe after registration")
	}
	if selected, track, recipe := compatAudioTrackIndexOrDefault(current.MediaSources[0]), live.Opts().AudioTrackIndex, current.Recipe.AudioTrackIndex; accepted != (want == 0) || selected != want || track != want || recipe != want {
		t.Errorf("accepted=%v, selected=%d, live=%d, recipe=%d, want track %d", accepted, selected, track, recipe, want)
	}
	if restarted := live.Done() != registered; restarted != (len(wantCommands) > 1) {
		t.Errorf("restarted=%v, wanted commands for tracks %v", restarted, wantCommands)
	}
	manifest()
	if _, err := live.WaitForGenerationManifestContext(ctx, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	calls := readCompatFFmpegInvocations(t, logPath)
	if len(calls) != len(wantCommands) {
		t.Fatalf("got %d commands, want tracks %v", len(calls), wantCommands)
	}
	for i, track := range wantCommands {
		if !strings.Contains(calls[i], "-map 0:a:"+strconv.Itoa(track)) {
			t.Fatalf("command %d did not select track %d: %s", i, track, calls[i])
		}
	}
}

func prepareCompatCommentary(t *testing.T, ctx context.Context, h *PlaybackHandler, ps *PlaybackSession, source PlaybackMediaSource) func() {
	t.Helper()
	// Prepare a real commentary encoder before the switch. A fresh launch
	// after the selection changes must now reject that stale source.
	file, err := h.fileResolver.GetByID(ctx, source.FileID)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := playback.StartTranscode(ctx, playback.TranscodeOpts{
		SessionID: ps.UpstreamSessionID, InputPath: file.FilePath, OutputDir: t.TempDir(), FFmpegPath: h.FFmpegPath,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", AudioTrackIndex: 1, RequireAudioTrack: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prepared.Close() })
	if _, err := prepared.WaitForGenerationManifestContext(ctx, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	// Publish during the upstream update, before the switch returns.
	return func() {
		unlock := h.tm.LockSessionLifecycle(ps.UpstreamSessionID)
		defer unlock()
		if !h.tm.RegisterTranscodeSession(ps.UpstreamSessionID, prepared) {
			t.Fatal("register commentary encoder")
		}
		if err := h.persistTranscodeRecipe(ctx, ps.ID, ps.UpstreamSessionID, prepared.RecipeOpts()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCompatReconstructRejectsChangedMovieAfterDroppedStart(t *testing.T) {
	for _, stage := range []string{"padded", "last software retry", "unchanged"} {
		t.Run(stage, func(t *testing.T) {
			checkCompatReconstructionFallback(t, stage)
		})
	}
}

func checkCompatReconstructionFallback(t *testing.T, stage string) {
	t.Helper()
	bin := t.TempDir()
	h, source := newAutoCompatLocalHandler(t, filepath.Join(bin, "ffmpeg"))
	file, err := h.fileResolver.GetByID(t.Context(), source.FileID)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOVIE", file.FilePath)
	t.Setenv("FAIL_AT", stage)
	encoder := `#!/bin/sh
set -e
case " $* " in *" -f hls "*) ;; *) exit 0 ;; esac
if [ "$FAIL_AT" != padded ] && [ ! -e "$0.exhausted" ]; then
	case " $* " in
	  *" -hwaccel cuda "*) echo "Hardware is lacking required capabilities" | tee /dev/stderr; exit 1 ;;
	  *" h264_nvenc "*) touch "$0.software"; exit 1 ;;
	  *"[aout]"*" libx264 "*) touch "$0.dropped"; exit 1 ;;
	  *" libx264 "*) test -e "$0.dropped"; touch "$0.exhausted" ;;
	  *) exit 2 ;;
	esac
	if [ "$FAIL_AT" = unchanged ]; then exit 1; fi
fi
if [ -e "$0.other" ] && [ "$FAIL_AT" != unchanged ]; then
	mv "$0.other" "$MOVIE"
	touch "$0.swapped"
	exit 1
fi
touch "$0.replaced"
dd if="$0.playlist" of=seg_00000.ts
dd if="$0.playlist" of=stream.m3u8.tmp
mv stream.m3u8.tmp stream.m3u8
`
	probe := `#!/bin/sh
dir=$(dirname "$0")
if [ ! -e "$dir/ffmpeg.other" ] || [ -e "$dir/ffmpeg.exhausted" ]; then echo '{}'; exit 0; fi
if [ "$FAIL_AT" != padded ] && [ ! -e "$dir/ffmpeg.software" ]; then echo '{}'; exit 0; fi
echo '{"format":{"start_time":"0"},"streams":[{"index":0,"codec_type":"video"},{"index":1,"codec_type":"audio"},{"index":2,"codec_type":"audio"}],"packets":[{},{},{},{},{},{},{},{},{"stream_index":0,"pts_time":"3600"}]}'
`
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n#EXT-X-ENDLIST\n"
	for name, data := range map[string]string{"ffmpeg": encoder, "ffprobe": probe, "ffmpeg.other": "other film", "ffmpeg.playlist": playlist} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.tm.Config = func() playback.TranscodeRuntimeConfig {
		return playback.TranscodeRuntimeConfig{FFmpegPath: h.FFmpegPath, TranscodeDir: h.TranscodeDir, HWAccel: "nvenc"}
	}
	card := playback.NewRecipeCard(7, "profile-1", source.FileID, "", playback.TranscodeOpts{
		SessionID: "upstream-1", InputPath: file.FilePath, SourceVideoCodec: "h264", TargetCodecVideo: "h264",
		TargetCodecAudio: "aac", SegmentDuration: 2, AudioTrackIndex: compatAudioTrackIndexOrDefault(source),
		RequireAudioTrack: compatRequiresAudioTrack(source), SourceAudioChannels: compatHLSRecipeSourceAudioChannels(source),
	})
	if !compatRecipeMatchesSource(&card, source) {
		t.Fatal("fixture recipe does not match source")
	}
	h.playbackStore.Put(PlaybackSession{ID: "play-1", MediaSources: []PlaybackMediaSource{source}, Recipe: &card})
	s, err := h.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if s != nil {
		h.tm.CloseTranscodeSessionIf("upstream-1", s, "")
	}
	if stage != "padded" {
		if _, statErr := os.Stat(filepath.Join(bin, "ffmpeg.exhausted")); statErr != nil {
			t.Fatalf("did not exhaust the unpadded software stage: %v, %v", statErr, err)
		}
	}
	if stage == "unchanged" {
		if s == nil || err != nil {
			t.Fatalf("fresh startup for the same movie failed: %v", err)
		}
		return
	}
	if _, statErr := os.Stat(filepath.Join(bin, "ffmpeg.swapped")); statErr != nil {
		t.Fatal(statErr)
	}
	if _, statErr := os.Stat(filepath.Join(bin, "ffmpeg.replaced")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("started fresh on a replacement movie after reconstruction failed")
	}
	if failure, ok := errors.AsType[*playback.TranscodeStartupError](err); s != nil || !ok || !failure.RetryUnsafe {
		t.Fatalf("expected terminal reconstruction error, got %v", err)
	}
}

// Hold the seek's encoder until the first generation has spent its entire
// startup budget. The pointer in the manager stays the same across a seek.
func checkCompatSeekDuringStartup(t *testing.T, h *PlaybackHandler, source PlaybackMediaSource, bin string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	type result struct {
		s   *playback.TranscodeSession
		err error
	}
	ready := make(chan result, 1)
	go func() {
		s, err := h.ensureTranscodeSession(ctx, "play-1", "upstream-1", source)
		ready <- result{s, err}
	}()
	for {
		if _, err := os.Stat(filepath.Join(bin, "ffprobe.checking")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case got := <-ready:
			t.Fatalf("startup finished before the audio check: %v", got.err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	s := h.tm.GetTranscodeSession("upstream-1")
	if s == nil {
		t.Fatal("no registered startup")
	}
	if err := h.tm.RestartSessionLocked(ctx, "upstream-1", s, 6, 3); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case got := <-ready:
		if got.err != nil || got.s != s || h.tm.GetTranscodeSession("upstream-1") != s || !s.IsRunning() {
			t.Fatalf("the first startup deadline closed the seek: %v", got.err)
		}
	}
	if _, err := os.Stat(filepath.Join(bin, "ffmpeg.seek")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ffprobe.release", "ffmpeg.release"} {
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-s.Done():
	}
	lease, err := s.OpenSegment("seg_00003.ts")
	if err != nil {
		t.Fatal(err)
	}
	_ = lease.Close()
}

// A reused output directory still holds an earlier generation's manifest and
// segments; they must not make an exited full-hardware attempt look ready.
func TestEnsureTranscodeSessionAutoIgnoresPreviousGenerationManifest(t *testing.T) {
	ffmpegPath, logPath := writeCompatFFmpegFailingOn(t, "-hwaccel cuda")
	handler, source := newAutoCompatLocalHandler(t, ffmpegPath)
	outputDir := filepath.Join(handler.TranscodeDir, "upstream-1")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for name, data := range map[string]string{
		"stream.m3u8":  "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n",
		"seg_00000.ts": "segment",
	} {
		path := filepath.Join(outputDir, name)
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	transcodeSession, err := handler.ensureTranscodeSession(context.Background(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatalf("ensureTranscodeSession: %v", err)
	}
	t.Cleanup(func() { _ = transcodeSession.Close() })
	if !transcodeSession.IsRunning() {
		t.Fatal("ensureTranscodeSession returned an exited process")
	}
	if live := handler.tm.GetTranscodeSession("upstream-1"); live != transcodeSession {
		t.Fatal("fallback session is not the registered runtime")
	}
	persisted, ok := handler.playbackStore.Get("play-1")
	if !ok || persisted.Recipe == nil || !persisted.Recipe.SoftwareVideoDecode {
		t.Fatalf("persisted recipe = %#v, want the executed CPU decode", persisted.Recipe)
	}
	if opts := transcodeSession.Opts(); opts.HWAccel != "nvenc" || !opts.SoftwareVideoDecode {
		t.Fatalf("session = %s software decode %v, want NVENC with CPU decode", opts.HWAccel, opts.SoftwareVideoDecode)
	}
	invocations := readCompatFFmpegInvocations(t, logPath)
	if len(invocations) != 2 || strings.Contains(invocations[1], "-hwaccel cuda") || !strings.Contains(invocations[1], "h264_nvenc") {
		t.Fatalf("invocations = %q, want full hardware then CPU decode with NVENC", invocations)
	}
}

// An explicit NVENC setting has no auto pipeline. On a card whose decoder
// rejects the source the start must still decode on the CPU instead of
// returning the exited process as a running transcode.
func TestEnsureTranscodeSessionExplicitNVENCRetriesRejectedDecodeOnCPU(t *testing.T) {
	ffmpegPath, logPath := writeCompatFFmpegFailingWith(t, "-hwaccel cuda", compatNVDECRejection)
	handler, source := newAutoCompatLocalHandler(t, ffmpegPath)
	handler.HWAccel = "nvenc"
	handler.compatAutoTranscodePipeline = nil

	transcodeSession, err := handler.ensureTranscodeSession(context.Background(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatalf("ensureTranscodeSession: %v", err)
	}
	t.Cleanup(func() { _ = transcodeSession.Close() })
	if _, err := transcodeSession.WaitForGenerationManifest(10 * time.Second); err != nil {
		t.Fatalf("returned session never produced a manifest: %v", err)
	}
	if live := handler.tm.GetTranscodeSession("upstream-1"); live != transcodeSession {
		t.Fatal("returned session is not the registered runtime")
	}
	invocations := readCompatFFmpegInvocations(t, logPath)
	if len(invocations) != 2 || strings.Contains(invocations[1], "-hwaccel cuda") || !strings.Contains(invocations[1], "h264_nvenc") {
		t.Fatalf("invocations = %q, want GPU decode then CPU decode with NVENC", invocations)
	}
	persisted, ok := handler.playbackStore.Get("play-1")
	if !ok || persisted.Recipe == nil || !persisted.Recipe.SoftwareVideoDecode {
		t.Fatalf("persisted recipe = %#v, want the executed CPU decode", persisted.Recipe)
	}
}
