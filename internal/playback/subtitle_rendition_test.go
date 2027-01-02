package playback

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

func subtitleRenditionTestOpts(dir string) TranscodeOpts {
	return TranscodeOpts{
		InputPath: "/media/movie.mkv", OutputDir: dir, TargetCodecVideo: "h264", TargetCodecAudio: "aac",
		HWAccel: HWAccelNone, SegmentDuration: 2, TotalDuration: 60,
		SubtitleTrackIndex: 3, SubtitleCodec: "subrip", SubtitleRendition: true,
	}
}

// fakeSubtitleFFprobe installs an ffmpeg/ffprobe pair whose ffprobe counts its
// runs and reports the given first video PTS, or fails when pts is empty.
// When gated, it writes to the FIFO "started" and then reads "release" before
// answering, so a test can act while an observation is in flight.
func fakeSubtitleFFprobe(t *testing.T, pts string, gated bool) (ffmpegPath, dir string) {
	t.Helper()
	dir = t.TempDir()
	script := "#!/bin/sh\necho run >> " + filepath.Join(dir, "runs") + "\n"
	if gated {
		for _, fifo := range []string{"started", "release"} {
			if err := syscall.Mkfifo(filepath.Join(dir, fifo), 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
		}
		script += "echo started > " + filepath.Join(dir, "started") + "\nread _ < " + filepath.Join(dir, "release") + "\n"
	}
	if pts == "" {
		script += "exit 1\n"
	} else {
		script += "cat >/dev/null\necho '{\"packets\":[{\"pts_time\":\"" + pts + "\"}]}'\n"
	}
	for name, body := range map[string]string{"ffmpeg": "#!/bin/sh\nexit 1\n", "ffprobe": script} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "ffmpeg"), dir
}

func fakeSubtitleFFprobeRuns(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "runs"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "run")
}

// A subtitle segment follows its video segment. One past the window the
// running FFmpeg is about to write waits for its cues, rather than answering
// an empty document the player keeps, when its video request would wait as
// part of the player's prefetch, as it does behind a waiting request. One
// with no video request near it doesn't read FFmpeg's playlist for that on
// each poll, and one FFmpeg has passed is never part of a prefetch.
func TestSubtitleSegmentFollowsVideoPrefetch(t *testing.T) {
	dir := t.TempDir()
	producedRun(0, 11, time.Second, 0)(t, dir, time.Now())
	session := &TranscodeSession{
		outputDir:     dir,
		running:       true,
		opts:          TranscodeOpts{TargetCodecVideo: "h264", SegmentDuration: 2},
		subtitleSpans: []subtitleCueSpan{{file: subtitleCueFileName(0), start: 0, end: -1}},
	}
	if _, _, _, imminent := session.subtitleSegmentSource(16); imminent {
		t.Fatal("segment 16 is imminent with no video request near it")
	}
	if allocs := testing.AllocsPerRun(10, func() { session.videoPrefetchWaits(16) }); allocs != 0 {
		t.Fatalf("checking segment 16 with no video request near it read the playlist (%v allocs)", allocs)
	}
	t.Cleanup(session.awaitSegment(15))
	if _, _, _, imminent := session.subtitleSegmentSource(16); !imminent {
		t.Fatal("segment 16 is not imminent while its video request would wait behind 15")
	}
	t.Cleanup(session.awaitSegment(9))
	if waits, _ := session.videoPrefetchWaits(10); waits {
		t.Fatal("segment 10, behind FFmpeg's head 11, counts as a prefetch")
	}

	// If a slow prefetch stalls, the video can restart on the grid after
	// the player already fetched its subtitles. Keep cues at that boundary.
	producedRun(0, 11, 2*time.Second, 7*time.Second)(t, dir, time.Now())
	t.Cleanup(session.awaitSegment(12))
	if !session.segmentNeedsRestart(session.opts, session.subtitleSpans[0], 14) {
		t.Fatal("subtitle segment 14 would omit cues at the restart boundary")
	}
	// The video request waits for that slow encoder rather than restart it,
	// so its subtitle segment waits too instead of answering empty.
	t.Cleanup(session.awaitSegment(15))
	if d := session.SegmentRecoveryDecision(16, time.Now()); !d.Wait {
		t.Fatalf("video segment 16 restarts a slow encoder: %+v", d)
	}
	if _, _, _, imminent := session.subtitleSegmentSource(16); !imminent {
		t.Fatal("segment 16 is not imminent while its video request waits for a slow encoder")
	}
}

// TestSubtitleRenditionAlignsWithRealFFmpegSegments runs the transcode's own
// command line and checks the contract the player relies on: the cue output
// carries source-clock cues, and the segment X-TIMESTAMP-MAP maps them onto
// the video segments' actual timestamps after a seek restart.
// The cue file keeps the source clock, so a cue belongs in the subtitle
// segment whose video FFmpeg actually produced at that source time. That only
// equals [N*d, (N+1)*d) when the source clock starts at zero: a container can
// start later, and its video can start after its audio, in which case the
// first generation's grid follows the video while a seek's follows the
// container.
func TestSubtitleRenditionAlignsWithRealFFmpegSegments(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ffprobe := ffprobePathFromFFmpeg(ffmpeg)
	if _, err := exec.LookPath(ffprobe); err != nil {
		t.Skip("ffprobe is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	run := func(t *testing.T, binary string, args ...string) []byte {
		t.Helper()
		output, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", filepath.Base(binary), err, output)
		}
		return output
	}
	work := t.TempDir()
	srt := filepath.Join(work, "subs.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:01,000 --> 00:00:02,500\nEarly\n\n2\n00:00:21,000 --> 00:00:25,000\nAcross segments\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(work, "base.mkv")
	run(t, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-i", srt, "-t", "26",
		"-map", "0", "-map", "1", "-map", "2", "-c:v", "ffv1", "-c:a", "pcm_s16le", "-c:s", "srt", base)
	// The video starts 4 s after the audio and subtitles, which start 3 s into
	// the container's clock.
	const otherStart = 3
	source := filepath.Join(work, "video-after-audio.mkv")
	run(t, ffmpeg, "-v", "error", "-itsoffset", "7", "-i", base, "-itsoffset", strconv.Itoa(otherStart), "-i", base,
		"-map", "0:v", "-map", "1:a", "-map", "1:s", "-c", "copy", source)

	for _, generation := range []struct {
		name  string
		seek  float64
		first int
	}{
		{"start", 0, 0},
		{"seek", 20, 10},
	} {
		t.Run(generation.name, func(t *testing.T) {
			dir := t.TempDir()
			opts := TranscodeOpts{
				InputPath: source, OutputDir: dir, FFmpegPath: ffmpeg, HWAccel: HWAccelNone,
				SourceVideoCodec: "ffv1", TargetCodecVideo: transcodeCodecH264, TargetCodecAudio: "aac",
				SeekSeconds: generation.seek, StartSegmentNumber: generation.first, SegmentDuration: 2, TotalDuration: 26,
				SubtitleTrackIndex: 0, SubtitleCodec: "subrip", SubtitleRendition: true,
				subtitleCueFile: subtitleCueFileName(0),
			}
			// A cue file a dropped span left behind can carry the generation's
			// name; ffmpeg must replace the file, not stop to ask.
			if err := os.WriteFile(filepath.Join(dir, opts.subtitleCueFile), []byte("WEBVTT\n\n00:21.000 --> 00:22.000\nStale\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			run(t, ffmpeg, buildFFmpegArgs(opts)...)

			// The source time each produced video segment starts at: its first
			// video frame, less the shift the timestamp map declares.
			var starts []float64
			for segment := generation.first; ; segment++ {
				name := filepath.Join(dir, fmt.Sprintf("seg_%05d.ts", segment))
				if _, err := os.Stat(name); err != nil {
					break
				}
				var report struct {
					Packets []struct {
						PTS string `json:"pts_time"`
					} `json:"packets"`
				}
				output := run(t, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=pts_time", "-of", "json", "-i", name)
				if err := json.Unmarshal(output, &report); err != nil {
					t.Fatal(err)
				}
				first := math.Inf(1)
				for _, packet := range report.Packets {
					if pts, err := strconv.ParseFloat(packet.PTS, 64); err == nil {
						first = math.Min(first, pts)
					}
				}
				starts = append(starts, first-float64(HLSMPEGTSTimestampOffset90k)/90_000)
			}
			if len(starts) < 3 {
				t.Fatalf("produced %d segments", len(starts))
			}

			session := &TranscodeSession{outputDir: dir, opts: opts}
			session.startSubtitleSpanLocked(opts)
			cues := []struct {
				text     string
				from, to float64
			}{
				{"Early", otherStart + 1, otherStart + 2.5},
				{"Across segments", otherStart + 21, otherStart + 25},
			}
			wantMap := fmt.Sprintf("X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:%d\n", HLSMPEGTSTimestampOffset90k)
			for i, start := range starts {
				segment := generation.first + i
				end := start + 2
				if i+1 < len(starts) {
					end = starts[i+1]
				}
				document, err := session.SubtitleSegmentVTT(ctx, segment)
				if err != nil {
					t.Fatal(err)
				}
				text := string(document)
				if !strings.HasPrefix(text, "WEBVTT\n"+wantMap) || strings.Contains(text, "Stale") {
					t.Fatalf("segment %d:\n%s", segment, text)
				}
				for _, cue := range cues {
					want := cue.from < end && cue.to > start
					if got := strings.Contains(text, cue.text); got != want {
						t.Errorf("segment %d covers source [%.3f, %.3f): cue %q [%.1f, %.1f) present=%v, want %v\n%s",
							segment, start, end, cue.text, cue.from, cue.to, got, want, text)
					}
				}
			}
		})
	}
}

func subtitleRenditionPlannerInputV3(t *testing.T, codec string, fidelity SubtitleFidelityV3) PlannerInputV3 {
	t.Helper()
	file := detailedFixtureFileV3()
	file.Duration = 6480
	file.VideoTracks[0].VideoRange = "SDR"
	file.VideoTracks[0].VideoRangeType = "SDR"
	file.VideoTracks[0].ColorTransfer = "bt709"
	file.SubtitleTracks = []models.SubtitleTrack{{Index: 3, Codec: codec, Language: "eng"}}
	req := validStartRequestV3()
	req.QualityPreference = "1080p"
	req.SubtitleFidelityPreference = fidelity
	req.Capabilities.VideoDecode = []VideoDecodeCapabilityV3{{Codec: "hevc", Profiles: []string{"main 10"}, Levels: []int{153}, BitDepths: []int{10}, MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, MaxBitrateKbps: 80_000, Hardware: true}}
	hls := req.ClientPlaybackContext.Deliveries[DeliveryClassHLSV3]
	hls.Subtitles = DeliverySubtitleCapabilitiesV3{SidecarText: true, EmbeddedText: true}
	req.ClientPlaybackContext.Deliveries[DeliveryClassHLSV3] = hls
	index := 0
	req.SubtitleTrackIndex = &index
	req.SubtitleTrackID = TrackIDV3(file.ID, "subtitle", index)
	req.ClientFeatures = append(req.ClientFeatures, FeatureHLSSubtitleRenditionsV3)
	return PlannerInputV3{
		Request: req, RequestedFile: file, EffectiveFile: file, AudioTrackIndex: 0,
		Settings: PlannerSettingsV3{TranscodeEnabled: true, Allow4KTranscode: true}, Registry: testTransformationRegistryV3(),
		SubtitleRenditionExecutable: func() bool { return true },
	}
}

func TestPlanPlaybackV3CarriesEmbeddedTextAsHLSSubtitleRendition(t *testing.T) {
	input := subtitleRenditionPlannerInputV3(t, "subrip", SubtitleFidelityCompatibleV3)
	result := PlanPlaybackV3(input)
	if result.Plan == nil || result.Plan.Delivery != DeliveryTranscodeHLSV3 {
		t.Fatalf("want a transcode, got %s", ExplainPlannerResultV3(result))
	}
	want := &HLSSubtitleRenditionV3{GroupID: "subs", Name: "Subtitles", Format: "vtt", MIMEType: "text/vtt"}
	subtitle := result.Plan.Subtitle
	if !result.SubtitleRendition || subtitle.HLSRendition == nil || *subtitle.HLSRendition != *want ||
		subtitle.Artifact != nil || subtitle.Embedded != nil || subtitle.Mode != SubtitleRenderV3 || subtitle.TrackID != input.Request.SubtitleTrackID {
		t.Fatalf("subtitle decision = %#v (rendition %v)", subtitle, result.SubtitleRendition)
	}
	if result.SubtitleTransportTrackIndex != 0 || result.SubtitleBurnIn || result.Plan.Claims.Subtitles.Reason != "server_hls_subtitle_rendition" {
		t.Fatalf("recipe = %#v", result)
	}
	recipe := FreezeExecutableRecipeV3(result)
	if !recipe.SubtitleRendition || recipe.Version != executableRecipeVersionSubtitleRenditionV3 || !recipe.ValidFor(*result.Plan) ||
		!recipe.PlannerResult(result.Plan).SubtitleRendition {
		t.Fatalf("frozen recipe lost the rendition: %#v", recipe)
	}

	// A failed rendition falls back to the sidecar plan instead of exhausting
	// the route.
	retry := input
	retry.AttemptedKeys = []string{result.Plan.PlanAttemptKey}
	fallback := PlanPlaybackV3(retry)
	if fallback.Plan == nil || fallback.SubtitleRendition || fallback.Plan.Subtitle.HLSRendition != nil ||
		fallback.Plan.Delivery != DeliveryTranscodeHLSV3 || fallback.Plan.PlanAttemptKey == result.Plan.PlanAttemptKey {
		t.Fatalf("rendition retry = %s", ExplainPlannerResultV3(fallback))
	}
}

// copyRemuxRenditionOpts is a copy remux of a source whose embedded SubRip
// track 3 is carried as the rendition.
func copyRemuxRenditionOpts(dir string, mpegts bool) TranscodeOpts {
	opts := subtitleRenditionTestOpts(dir)
	opts.TargetCodecVideo, opts.SourceVideoCodec, opts.CopyVideoMPEGTS = "copy", transcodeCodecHEVC, mpegts
	opts.TotalDuration = 12.5
	return opts
}

// writeCopyRemuxPlaylist writes the playlist FFmpeg's HLS muxer keeps for a
// copy generation that started at segment first, with the given keyframe-cut
// durations, and the segment files it lists.
func writeCopyRemuxPlaylist(t *testing.T, dir string, opts TranscodeOpts, first int, durations []float64, ended bool) {
	t.Helper()
	lines := []string{"#EXTM3U", "#EXT-X-VERSION:7", "#EXT-X-TARGETDURATION:5", "#EXT-X-MEDIA-SEQUENCE:" + strconv.Itoa(first)}
	if videoUsesFMP4(opts) {
		lines = append(lines, `#EXT-X-MAP:URI="init.mp4"`)
		if err := os.WriteFile(filepath.Join(dir, hlsInitSegmentName), []byte("init"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i, d := range durations {
		name := segmentFilename(first+i, opts)
		lines = append(lines, fmt.Sprintf("#EXTINF:%.6f,", d), name)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("media"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if ended {
		lines = append(lines, "#EXT-X-ENDLIST")
	}
	if err := os.WriteFile(filepath.Join(dir, "stream.m3u8"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSubtitleOriginReadyOnFirstPollAfterSeekSegmentArrives(t *testing.T) {
	for _, codec := range []string{"h264", "copy"} {
		t.Run(codec, func(t *testing.T) {
			opts := subtitleRenditionTestOpts(t.TempDir())
			opts.TargetCodecVideo = codec
			opts.StartSegmentNumber = 1
			opts.subtitleCueFile = subtitleCueFileName(1)
			opts.SubtitleRenditionTracks = onDemandTestTracks()
			opts.FFmpegPath, _ = fakeSubtitleFFprobe(t, "12.250", false)
			session := &TranscodeSession{outputDir: opts.OutputDir, opts: opts, running: true}
			if codec == "copy" {
				session.copyPlan = evenPlan()
				session.copyGroups = newCopyGroupAssembler(opts.OutputDir, session.copyPlan)
				session.copyGroups.startRun(1, "copy", 1)
				// A planned copy can reuse segment 2 from a previous run.
				writeCopyRemuxPlaylist(t, opts.OutputDir, opts, 2, []float64{2}, false)
			}
			session.startSubtitleSpanLocked(opts)

			// The subtitle request reaches the new generation before FFmpeg
			// has published its first video segment or recorded the copy start.
			// Only a copy has segment 2 to play, and serves its cues at once,
			// without keeping an origin that lacks the new run's shift.
			window := session.subtitleSegmentWindow(t.Context(), opts.subtitleCueFile, 2)
			if window.observed != (codec == "copy") || window.origin != 2 || window.offset != 2 {
				t.Fatalf("segment 2 before the new run wrote video: %+v", window)
			}
			if codec == "copy" {
				session.copyGroups.run.anchored = true
				start := filepath.Join(opts.OutputDir, subtitleVideoStartFileName(opts.subtitleCueFile))
				if err := os.WriteFile(start, []byte("#tb 0: 1/1000\n0, -50, 0, 42, 12345, 0x12345678\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			writeCopyRemuxPlaylist(t, opts.OutputDir, opts, 1, []float64{2}, false)
			window = session.subtitleSegmentWindow(t.Context(), opts.subtitleCueFile, 1)
			if !window.observed || codec == "copy" && (window.origin != 2 || window.muxShift <= 0) {
				t.Fatalf("first poll with video did not pick up its timestamps: %+v", window)
			}
		})
	}
}

// A copy remux's subtitle segment N covers the source time of its video
// segment N, which the keyframe cut makes variable: the window comes from the
// playlist's own durations after the generation's observed first frame. An
// fMP4 mux that delayed the video declares that shift in the timestamp map.
func TestCopyRemuxSubtitleSegmentsFollowTheVideoSegments(t *testing.T) {
	cues := "WEBVTT\n\n00:41.000 --> 00:42.000\nFirst\n\n00:45.500 --> 00:46.000\nSecond\n\n00:46.500 --> 00:48.000\nAcross\n\n01:00.000 --> 01:01.000\nPast the video\n"
	for _, tc := range []struct {
		name    string
		mpegts  bool
		planned bool
		pts     string
		// videoStartMS is the generation's first video packet on the cues'
		// clock, as it records it.
		videoStartMS int
		mapLine      string
	}{
		// FFmpeg's playlist after a seek to the keyframe at 40 s; MPEG-TS
		// shifts the video 10 s from the cue clock.
		{"EVENT MPEG-TS", true, false, "50.000000", 40_000, "X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:900000\n"},
		// A keyframe plan restarts at 0; this source's video starts at
		// 39.95 s on the cues' clock, which the mux delayed to 40 s.
		{"planned fMP4", false, true, "40.000000", 39_950, "X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:4500\n"},
		// After its last read misses the video start, the origin is
		// observed without a shift rather than retried for good.
		{"planned fMP4 without a recorded video start", false, true, "40.000000", -1, "X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpegPath, fake := fakeSubtitleFFprobe(t, tc.pts, false)
			opts := copyRemuxRenditionOpts(t.TempDir(), tc.mpegts)
			opts.FFmpegPath = ffmpegPath
			opts.subtitleCueFile = subtitleCueFileName(0)
			durations := []float64{5, 2, 4}
			session := &TranscodeSession{outputDir: opts.OutputDir}
			if tc.planned {
				session.copyPlan = &copySegmentPlan{durations: durations}
				writeCopyRemuxPlaylist(t, opts.OutputDir, opts, 0, durations, true)
			} else {
				opts.StartSegmentNumber, opts.SeekSeconds, opts.StreamOriginSeconds, opts.CopySeekAnchorResolved = 10, 40.3, 40, true
				writeCopyRemuxPlaylist(t, opts.OutputDir, opts, 10, durations, true)
			}
			if err := os.WriteFile(filepath.Join(opts.OutputDir, opts.subtitleCueFile), []byte(cues), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.videoStartMS >= 0 {
				videoStart := fmt.Sprintf("#tb 0: 1/1000\n0, %d, %d, 42, 12345, 0x12345678\n", tc.videoStartMS-50, tc.videoStartMS)
				if err := os.WriteFile(filepath.Join(opts.OutputDir, subtitleVideoStartFileName(opts.subtitleCueFile)), []byte(videoStart), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			session.opts = opts
			session.startSubtitleSpanLocked(opts)
			if tc.videoStartMS < 0 {
				session.subtitleSpans[0].videoStartMisses = subtitleVideoStartReads - 1
			}

			want := [][]string{{"First"}, {"Second", "Across"}, {"Across", "Past the video"}}
			for i, texts := range want {
				segment := opts.StartSegmentNumber + i
				got, err := session.SubtitleSegmentVTT(t.Context(), segment)
				if err != nil || !strings.HasPrefix(string(got), "WEBVTT\n"+tc.mapLine) {
					t.Fatalf("segment %d (%v):\n%s", segment, err, got)
				}
				if strings.Count(string(got), "-->") != len(texts) {
					t.Errorf("segment %d carries %d cues, want %v:\n%s", segment, strings.Count(string(got), "-->"), texts, got)
				}
				for _, text := range texts {
					if !strings.Contains(string(got), text) {
						t.Errorf("segment %d lacks %q:\n%s", segment, text, got)
					}
				}
			}
			if runs := fakeSubtitleFFprobeRuns(t, fake); runs != 1 {
				t.Fatalf("ffprobe ran %d times for one generation", runs)
			}
			// A rebuilt session keeps the observed shift.
			if spans, _ := loadSubtitleSpans(opts, session.copyPlan); len(spans) != 1 || spans[0].muxShift != session.subtitleSpans[0].muxShift {
				t.Fatalf("recorded spans = %#v, want the shift %v", spans, session.subtitleSpans[0].muxShift)
			}
		})
	}
}
