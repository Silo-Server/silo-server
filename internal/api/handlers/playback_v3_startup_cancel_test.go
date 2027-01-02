package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// The local software path starts FFmpeg directly. Leave two seconds for
// the second real process to publish its files under race instrumentation.
// Both launches must still finish before the ten-second stall detector.
func TestPrepareLocalTransportV3RetriesPendingAudioWithoutAuto(t *testing.T) {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	handler.localManifestTimeoutV3 = 6 * time.Second
	bin := t.TempDir()
	// The probe sees video past the end of the audio. Both encoders write
	// the startup window, but the padded one never reports audio coverage.
	probe := `#!/bin/sh
case "$*" in *compact*) exec sleep 30 ;; esac
echo '{"format":{"start_time":"0"},"streams":[{"index":0,"codec_type":"video"},{"index":1,"codec_type":"audio"}],"packets":[{},{},{},{},{},{},{},{},{"stream_index":0,"pts_time":"3600"}]}'
`
	// Write the playlist before renaming it, like the HLS muxer. A file
	// copied with cp can block the first manifest read for several seconds.
	encoder := `#!/bin/sh
set -e
case " $* " in
  *" -f hls "*) ;;
  *) exit 0 ;;
esac
case "$*" in
  *"[aout]"*) touch "$0.padded" ;;
  *) touch "$0.plain" ;;
esac
cp "$0.playlist" seg_00000.ts
cp "$0.playlist" seg_00001.ts
dd if="$0.playlist" of=stream.m3u8.tmp
mv stream.m3u8.tmp stream.m3u8
exec sleep 30
`
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n#EXTINF:2,\nseg_00001.ts\n"
	for name, data := range map[string]string{"ffmpeg": encoder, "ffprobe": probe, "ffmpeg.playlist": playlist} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	handler.PlaybackConfig = playbackTestConfig(filepath.Join(bin, "ffmpeg"), t.TempDir())
	handler.autoTranscodePipelineV3 = func(ctx context.Context, opts playback.TranscodeOpts) *playback.AutoTranscodePipeline {
		opts.HWAccel = playback.HWAccelNone
		return playback.NewAutoTranscodePipeline(ctx, opts)
	}
	result := playback.PlannerResultV3{
		Plan:       &playback.PlanV3{PlanID: "plan:pending-audio", Delivery: playback.DeliveryTranscodeHLSV3},
		PlayMethod: playback.PlayTranscode, TargetVideoCodec: "h264", TargetAudioCodec: "aac", TargetResolution: "720p",
		SubtitleTrackIndex: -1, SubtitleTransportTrackIndex: -1,
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	session := &playback.Session{ID: "pending-audio", UserID: 7, ProfileID: "profile-1"}
	transport, failure := handler.prepareLocalTransportV3(req, session, v3HandlerFixtureFile(t), result, preparedTimelineV3{}, mediaAuthModeV3{})
	if failure != nil {
		t.Fatalf("local startup failed: %v", failure.cause)
	}
	defer transport.rollback()
	for _, name := range []string{"ffmpeg.padded", "ffmpeg.plain"} {
		if _, err := os.Stat(filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// A padded encoder exits before readiness and the directory changes before
// the background restart. A generic retry would play the replacement movie.
func TestPrepareLocalTransportV3RejectsChangedMovieAfterDroppedStart(t *testing.T) {
	for _, tc := range []struct{ backend, swap string }{
		{"software", "padded"}, {"auto", "padded"},
		{"software", "unpadded"}, {"auto", "unpadded"},
		{"software", "pending"},
	} {
		t.Run(tc.backend+"/"+tc.swap, func(t *testing.T) {
			handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
			handler.localManifestTimeoutV3 = 6 * time.Second
			bin := t.TempDir()
			file := v3HandlerFixtureFile(t)
			root := t.TempDir()
			t.Setenv("MOVIES", root)
			t.Setenv("SWAP_AT", tc.swap)
			for _, dir := range []string{"media", "replacement"} {
				if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, dir, "movie.mp4"), []byte(dir), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			file.FilePath = filepath.Join(root, "media", "movie.mp4")
			probe := `#!/bin/sh
if [ -d "$MOVIES/original" ]; then echo '{}'; exit 0; fi
echo '{"format":{"start_time":"0"},"streams":[{"index":0,"codec_type":"video"},{"index":1,"codec_type":"audio"}],"packets":[{},{},{},{},{},{},{},{},{"stream_index":0,"pts_time":"3600"}]}'
`
			encoder := `#!/bin/sh
set -e
case " $* " in *" -f hls "*) ;; *) exit 0 ;; esac
case "$*" in
*"[aout]"*)
	if [ "$SWAP_AT" = pending ]; then
		cp "$0.playlist" seg_00000.ts
		dd if="$0.playlist" of=stream.m3u8.tmp
		mv stream.m3u8.tmp stream.m3u8
		exec sleep 30
	fi
	if [ "$SWAP_AT" = unpadded ]; then exit 1; fi ;;
esac
if [ ! -d "$MOVIES/original" ]; then
	mv "$MOVIES/media" "$MOVIES/original"
	mv "$MOVIES/replacement" "$MOVIES/media"
	touch "$0.swapped"
	exit 1
fi
touch "$0.replaced"
cp "$0.playlist" seg_00000.ts
dd if="$0.playlist" of=stream.m3u8.tmp
mv stream.m3u8.tmp stream.m3u8
`
			playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n#EXT-X-ENDLIST\n"
			for name, data := range map[string]string{"ffmpeg": encoder, "ffprobe": probe, "ffmpeg.playlist": playlist} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(data), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			handler.PlaybackConfig = playbackTestConfig(filepath.Join(bin, "ffmpeg"), t.TempDir())
			handler.autoTranscodePipelineV3 = func(ctx context.Context, opts playback.TranscodeOpts) *playback.AutoTranscodePipeline {
				if tc.backend == "auto" {
					opts.HWAccel = "nvenc" // simulated by the script
					return playback.NewResolvedAutoTranscodePipelineForTest(opts)
				}
				opts.HWAccel = playback.HWAccelNone
				return playback.NewAutoTranscodePipeline(ctx, opts)
			}
			result := playback.PlannerResultV3{
				Plan:       &playback.PlanV3{PlanID: "plan:dropped", Delivery: playback.DeliveryTranscodeHLSV3},
				PlayMethod: playback.PlayTranscode, TargetVideoCodec: "h264", TargetAudioCodec: "aac", TargetResolution: "720p",
				SubtitleTrackIndex: -1, SubtitleTransportTrackIndex: -1,
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
			session := &playback.Session{ID: "dropped", UserID: 7, ProfileID: "profile-1"}
			transport, failure := handler.prepareLocalTransportV3(req, session, file, result, preparedTimelineV3{}, mediaAuthModeV3{})
			if failure == nil {
				transport.rollback()
				t.Fatal("startup served the replacement movie")
			}
			if _, err := os.Stat(filepath.Join(bin, "ffmpeg.swapped")); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(bin, "ffmpeg.replaced")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("started an encoder for the replacement movie")
			}
			var stage *playback.TranscodeStartupError
			if !errors.As(failure.cause, &stage) || !stage.RetryUnsafe || failure.retryable {
				t.Fatalf("expected a terminal source mismatch, got %v", failure.cause)
			}
		})
	}
}

// A departed request must not hold the session lifecycle lock for the rest of
// ManifestStartupTimeout while FFmpeg works toward a manifest nobody will read.
func TestStartReadyLocalPlaybackTransportStopsWaitingWhenRequestEnds(t *testing.T) {
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
	opts := playback.TranscodeOpts{
		InputPath:          "/media/slow.mkv",
		OutputDir:          t.TempDir(),
		SessionID:          "departed-startup",
		TargetCodecVideo:   "h264",
		TargetCodecAudio:   "aac",
		SegmentDuration:    2,
		FFmpegPath:         writePlaybackTestFFmpegNeverReady(t),
		HWAccel:            "none",
		AudioTrackIndex:    -1,
		SubtitleTrackIndex: -1,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	begin := time.Now()
	ts, failure := handler.startReadyLocalPlaybackTransportV3(ctx, opts)
	if elapsed := time.Since(begin); elapsed > 10*time.Second {
		t.Fatalf("startup waited %v after the request ended", elapsed)
	}
	if ts != nil || failure == nil || failure.failedToStart {
		t.Fatalf("startup = (%v, %+v), want a readiness failure", ts, failure)
	}
	if !errors.Is(failure.cause, context.Canceled) {
		t.Fatalf("failure cause = %v, want context.Canceled", failure.cause)
	}
}
