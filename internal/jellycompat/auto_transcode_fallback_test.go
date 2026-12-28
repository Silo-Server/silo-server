package jellycompat

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	for _, route := range []string{"auto", "software tone map", "seek during tone map"} {
		t.Run(route, func(t *testing.T) {
			bin := t.TempDir()
			encoder := `#!/bin/sh
set -e
case " $* " in *" -f hls "*) ;; *) exit 0 ;; esac
case " $* " in
  *" -start_number 3 "*)
    touch "$0.seek"
    while [ ! -e "$0.release" ]; do sleep 0.02; done
    cp "$0.playlist" seg_00003.ts
    exit 0 ;;
esac
case "$*" in
  *"[aout]"*) touch "$0.padded" ;;
  *) touch "$0.plain" ;;
esac
cp "$0.playlist" seg_00000.ts
cp "$0.playlist" seg_00001.ts
cp "$0.playlist" stream.m3u8
`
			probe := `#!/bin/sh
case "$*" in
*compact*)
	if [ -e "$0.release" ]; then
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
			if route != "auto" {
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
