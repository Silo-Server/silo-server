package playback

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/nodesource/nodesourcetest"
)

// A transcode node with core source access hands every consumer a relayed
// input, a loopback relay URL, instead of a library path. These tests run the
// consumers on both and require the same output, frame for frame.

// relayedTestSource is a 12-second Matroska file with H.264 (a keyframe a
// second), AAC and an ASS track with an attached font.
func relayedTestSource(t *testing.T, ffmpeg string) string {
	t.Helper()
	font := testFontFile(t)
	dir := t.TempDir()
	ass := filepath.Join(dir, "subs.ass")
	if err := os.WriteFile(ass, []byte(burnInTestASS), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "source.mkv")
	out, err := exec.Command(ffmpeg, "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12", "-i", ass,
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-bf", "2", "-c:a", "aac", "-c:s", "ass",
		"-attach", font, "-metadata:s:t", "mimetype=application/x-truetype-font", src).CombinedOutput()
	if err != nil {
		t.Skipf("ffmpeg can't make the test file (%v): %s", err, out)
	}
	return src
}

//nolint:funlen,gocyclo // One fixture through every consumer; the subtests share its relay.
func TestRelayedSourceMatchesTheFileRealFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	src := relayedTestSource(t, ffmpeg)
	core := nodesourcetest.NewCore(t, src)
	relayed := core.Open(t).Input()
	if !fspath.IsRelayed(relayed) {
		t.Fatalf("input %q is not relayed", relayed)
	}
	t.Run("HLS copy with a keyframe-planned playlist", func(t *testing.T) {
		session := func(input string) (durations []float64, segments [][]byte) {
			opts := TranscodeOpts{InputPath: input, OutputDir: filepath.Join(t.TempDir(), "out"), SessionID: "relayed-planned",
				SourceVideoCodec: "h264", TargetCodecVideo: "copy", TargetCodecAudio: "copy", SegmentDuration: 2, TotalDuration: 12,
				KeyframePlaylist: true, FFmpegPath: ffmpeg, HWAccel: HWAccelNone, SubtitleTrackIndex: -1}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			s, err := StartTranscode(ctx, opts)
			if err != nil {
				t.Fatalf("start %s: %v", fspath.RedactRelayed(input), err)
			}
			defer func() { _ = s.Close() }()
			if s.copyPlan == nil {
				t.Fatalf("%s: no keyframe plan; the index was not read", fspath.RedactRelayed(input))
			}
			select {
			case <-s.Done():
			case <-ctx.Done():
				t.Fatal("the session did not finish")
			}
			for n := range s.copyPlan.durations {
				data, err := os.ReadFile(filepath.Join(opts.OutputDir, plannedSegmentName(n)))
				if err != nil {
					t.Fatal(err)
				}
				segments = append(segments, data)
			}
			return s.copyPlan.durations, segments
		}
		wantDurations, want := session(src)
		gotDurations, got := session(relayed)
		if !slices.Equal(gotDurations, wantDurations) || len(got) != len(want) {
			t.Fatalf("relayed plan %v, the file's %v", gotDurations, wantDurations)
		}
		for n := range want {
			if !bytes.Equal(got[n], want[n]) {
				t.Fatalf("segment %d differs", n)
			}
		}
	})

	t.Run("the libass fallback is refused for a relayed source", func(t *testing.T) {
		// A plan whose codec does not match the index cannot be staged.
		unstageable := func(input string) (TranscodeOpts, error) {
			opts := burnInTestOpts(t, ffmpeg, input)
			opts.SubtitleCodec = "subrip"
			err := prepareSubtitleFilterInput(t.Context(), &opts)
			return opts, err
		}
		local, err := unstageable(src)
		if err != nil || local.subtitleFilterInputPath != filepath.Join(local.OutputDir, subtitleFilterAliasName) {
			t.Fatalf("a local source takes the fallback: %v %q", err, local.subtitleFilterInputPath)
		}
		remote, err := unstageable(relayed)
		if !errors.Is(err, ErrRelayedSubtitleBurnIn) {
			t.Fatalf("a relayed source: %v, want ErrRelayedSubtitleBurnIn", err)
		}
		if _, statErr := os.Lstat(filepath.Join(remote.OutputDir, subtitleFilterAliasName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("an alias was made for a relayed source (%v)", statErr)
		}
	})

	t.Run("a slow relayed source is not copied through the core", func(t *testing.T) {
		restoreRead, restoreCache := readStagedSubtitleTrack, stagedSubtitlePackets
		t.Cleanup(func() { readStagedSubtitleTrack, stagedSubtitlePackets = restoreRead, restoreCache })
		stagedSubtitlePackets = newStagedPacketCache(stagedPacketsMaxBytes, stagedPacketsTTL, time.Now)
		readStagedSubtitleTrack = func(_ context.Context, s stagedSubtitleSource) ([]embeddedsub.Packet, error) {
			if limit := s.slowRead(); limit != 0 {
				t.Errorf("a relayed read gives way after %v, want never", limit)
			}
			return nil, embeddedsub.ErrSlowReads
		}
		opts := burnInTestOpts(t, ffmpeg, relayed)
		if err := prepareSubtitleFilterInput(t.Context(), &opts); !errors.Is(err, ErrRelayedSubtitleBurnIn) || !errors.Is(err, embeddedsub.ErrSlowReads) {
			t.Fatalf("a slow relayed source: %v, want it refused without a copy", err)
		}
	})

	if core.Requests.Load() == 0 {
		t.Fatal("nothing was read through the core")
	}
}
