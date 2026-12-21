package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/playback"
)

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

// Closing an exited process waits for its last log event. Spend the rest
// of the hardware budget there without keeping a real process alive.
type delayedExitLogV3 struct{}

func (delayedExitLogV3) WriteLine(context.Context, string, playback.FFmpegLogAttrs, string) {}
func (delayedExitLogV3) WriteEvent(_ context.Context, _ string, attrs playback.FFmpegLogAttrs, _ string) {
	if attrs.ExitError != "" {
		time.Sleep(playback.ManifestStartupTimeout) //nolint:forbidigo // synctest advances the virtual clock during cleanup.
	}
}

func TestPrepareLocalTransportV3ExpiredSubtitleRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		ffmpeg := filepath.Join(dir, "ffmpeg")
		const script = `#!/bin/sh
case " $* " in
  *" -filters "*) echo ' ... silo_scale_cuda V->V'; exit 0;;
  *" -f null "*) exit 0;;
esac
# Even a failed FFmpeg run can leave a final playlist and a short segment.
echo segment > seg_00000.ts
printf '#EXTM3U\n#EXTINF:2,\nseg_00000.ts\n#EXT-X-ENDLIST\n' > stream.m3u8
case " $* " in
  *silo_scale_cuda=*) echo '[Parsed_silo_scale_cuda_0 @ 0x1] failed' >&2; exit 1;;
esac
`
		if err := os.WriteFile(ffmpeg, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0))
		h.PlaybackConfig = func() config.PlaybackConfig {
			return config.PlaybackConfig{FFmpegPath: ffmpeg, TranscodeDir: dir, HWAccel: "nvenc", HWDevice: "1", TranscodeEnabled: true}
		}
		h.FFmpegLogSink = delayedExitLogV3{}
		file := v3HandlerFixtureFile(t)
		file.FilePath = filepath.Join(dir, "missing.mkv")
		sess := &playback.Session{ID: "test", UserID: 7, ProfileID: "profile-1"}
		result := playback.PlannerResultV3{
			Plan:       &playback.PlanV3{PlanID: "plan:test", Delivery: playback.DeliveryTranscodeHLSV3},
			PlayMethod: playback.PlayTranscode, TargetVideoCodec: "h264", TargetAudioCodec: "aac",
			TargetResolution: "720p", SubtitleBurnIn: true, SubtitleCodec: "ass",
		}
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		transport, err := h.prepareLocalTransportV3(req, sess, file, result, preparedTimelineV3{}, mediaAuthModeV3{headerAuth: true})
		if err != nil {
			t.Fatal(err.cause)
		}
		defer transport.rollback()
		if card := transport.sessionRecipe; !card.SoftwareVideoDecode || card.HWAccel != "nvenc" {
			t.Fatalf("got CPU decode %t with %s, want CPU decode with NVENC after the hardware deadline", card.SoftwareVideoDecode, card.HWAccel)
		}
	})
}
