package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/models"
)

// onDemandTestTracks are three on-demand renditions, the second selected.
func onDemandTestTracks() []SubtitleRenditionTrack {
	return []SubtitleRenditionTrack{
		{StreamIndex: 2, TrackNumber: 3, Name: "English", Language: "eng"},
		{StreamIndex: 3, TrackNumber: 4, Name: "English (Forced)", Language: "en", Forced: true, Default: true},
		{StreamIndex: 4, TrackNumber: 7, Name: "Track \"7\""},
	}
}

func TestOnDemandSubtitleRenditionPlaylists(t *testing.T) {
	t.Run("long names from existing recipes", func(t *testing.T) {
		opts := subtitleRenditionTestOpts(t.TempDir())
		opts.SubtitleRenditionTracks = onDemandTestTracks()[:2]
		name := strings.Repeat("x", 512)
		opts.SubtitleRenditionTracks[0].Name = name
		opts.SubtitleRenditionTracks[1].Name = name + " (2)"
		master := string(subtitleRenditionMultivariantPlaylist(opts, ""))
		for _, track := range opts.SubtitleRenditionTracks {
			if !strings.Contains(master, `NAME="`+track.Name+`"`) {
				t.Fatal("playlist changed a name carried by an existing recipe")
			}
		}
	})
	for _, copyRemux := range []bool{false, true} {
		t.Run(fmt.Sprintf("copy=%v", copyRemux), func(t *testing.T) {
			dir := t.TempDir()
			opts := subtitleRenditionTestOpts(dir)
			opts.SubtitleTrackIndex = -1
			opts.SubtitleRenditionTracks = onDemandTestTracks()
			if copyRemux {
				opts = copyRemuxRenditionOpts(dir, false)
				opts.SubtitleRenditionTracks = onDemandTestTracks()
				writeCopyRemuxPlaylist(t, dir, opts, 0, []float64{4, 4, 4.5}, true)
			}
			session := &TranscodeSession{outputDir: dir, opts: opts}

			master, err := session.BuildPlaybackManifest("segment/", "st=token")
			if err != nil {
				t.Fatal(err)
			}
			text := string(master)
			for _, want := range []string{
				`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="en",DEFAULT=NO,AUTOSELECT=YES,FORCED=NO,URI="master.m3u8?silo_rendition=subtitles&silo_track=3&st=token"` + "\n",
				`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English (Forced)",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,FORCED=YES,URI="master.m3u8?silo_rendition=subtitles&silo_track=4&st=token"` + "\n",
				`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="Track '7'",DEFAULT=NO,AUTOSELECT=YES,FORCED=NO,URI="master.m3u8?silo_rendition=subtitles&silo_track=7&st=token"` + "\n",
				`SUBTITLES="subs"`,
				"master.m3u8?silo_rendition=video&st=token\n",
			} {
				if !strings.Contains(text, want) {
					t.Fatalf("multivariant playlist lacks %q:\n%s", want, text)
				}
			}
			if strings.Index(text, "silo_track=3") > strings.Index(text, "silo_track=4") || strings.Index(text, "silo_track=4") > strings.Index(text, "silo_track=7") {
				t.Fatalf("renditions out of inventory order:\n%s", text)
			}

			// Subtitles off: no rendition is the default.
			off := opts
			off.SubtitleRenditionTracks = onDemandTestTracks()
			off.SubtitleRenditionTracks[1].Default = false
			if text := string(subtitleRenditionMultivariantPlaylist(off, "")); strings.Contains(text, "DEFAULT=YES") {
				t.Fatalf("no track selected, yet a default rendition:\n%s", text)
			}

			track, err := session.BuildPlaybackManifest("segment/", "silo_rendition=subtitles&silo_track=4&st=token")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(track), "segment/sub_4_00000.vtt?st=token") || !strings.Contains(string(track), "segment/sub_4_00002.vtt") ||
				strings.Contains(string(track), "sub_00000") || strings.Contains(string(track), "#EXT-X-MAP") || strings.Contains(string(track), "silo_track") {
				t.Fatalf("track playlist:\n%s", track)
			}
			for _, rendition := range []string{"subtitles", "subtitles&silo_track=5", "subtitles&silo_track=x", "subtitles_4"} {
				if _, err := session.BuildPlaybackManifest("segment/", "silo_rendition="+rendition); !errors.Is(err, ErrSubtitleRenditionNotFound) {
					t.Fatalf("%s: err = %v, want ErrSubtitleRenditionNotFound", rendition, err)
				}
			}
			if body, err := session.SubtitleSegmentVTT(t.Context(), 0); !errors.Is(err, ErrSegmentNotFound) || body != nil {
				t.Fatalf("pipeline segment of an on-demand session = %q, %v", body, err)
			}
			if body, err := session.subtitleTrackSegmentVTT(t.Context(), 5, 0); !errors.Is(err, ErrSegmentNotFound) || body != nil {
				t.Fatalf("segment of an unlisted track = %q, %v", body, err)
			}
		})
	}
}

// onDemandRealCue is a cue of the real on-demand sources, on each track's own
// clock before any shift.
type onDemandRealCue struct {
	from, to float64
	text     string
}

// None of these straddles a seek generation's start (20 s), where the
// pipeline rendition, which demuxes from the seek point, drops a cue that is
// already showing.
var onDemandRealCues = [2][]onDemandRealCue{
	{{1, 2.5, "Early A"}, {5, 7.2, "Boundary A"}, {21, 25, "Across A"}, {28, 29.5, "Late A"}},
	{{3, 4, "Uno B"}, {9.5, 12.5, "Dos B"}, {23, 23.8, "Tres B"}, {26, 29.9, "Final B"}},
}

// onDemandRealSources writes a 30 s H.264 Matroska source with two SubRip
// tracks, and a copy whose video starts 4 s after its other tracks, 3 s into
// the container's clock.
func onDemandRealSources(ctx context.Context, t *testing.T, ffmpeg string) (base, shifted string) {
	t.Helper()
	run := func(args ...string) []byte {
		t.Helper()
		output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg: %v\n%s", err, output)
		}
		return output
	}
	if !strings.Contains(string(run("-hide_banner", "-encoders")), "libx264") {
		t.Skip("libx264 is unavailable")
	}
	work := t.TempDir()
	var inputs []string
	for track, cues := range onDemandRealCues {
		var srt strings.Builder
		for i, cue := range cues {
			at := func(seconds float64) string {
				ms := int(math.Round(seconds * 1000))
				return fmt.Sprintf("00:00:%02d,%03d", ms/1000, ms%1000)
			}
			fmt.Fprintf(&srt, "%d\n%s --> %s\n%s\n\n", i+1, at(cue.from), at(cue.to), cue.text)
		}
		path := filepath.Join(work, fmt.Sprintf("track%d.srt", track))
		if err := os.WriteFile(path, []byte(srt.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, "-i", path)
	}
	base = filepath.Join(work, "base.mkv")
	args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000"}
	args = append(args, inputs...)
	run(append(args, "-t", "30", "-map", "0", "-map", "1", "-map", "2", "-map", "3",
		"-c:v", "libx264", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0",
		"-c:a", "aac", "-c:s", "srt", "-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=spa", base)...)
	shifted = filepath.Join(work, "video-after-subtitles.mkv")
	run("-v", "error", "-itsoffset", "7", "-i", base, "-itsoffset", "3", "-i", base,
		"-map", "0:v", "-map", "1:a", "-map", "1:s", "-c", "copy", shifted)
	return base, shifted
}

// subtitleTrackNumbers reads the source's subtitle track numbers in order.
func subtitleTrackNumbers(t *testing.T, path string) []uint64 {
	t.Helper()
	idx, err := embeddedsub.ReadIndex(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	var numbers []uint64
	for _, track := range idx.Tracks {
		numbers = append(numbers, track.Number)
	}
	return numbers
}

// TestOnDemandSubtitleSegmentsDoNotWaitForTheStream serves segments of a live
// encode its FFmpeg has not reached, which the pipeline rendition could only
// answer empty, and segments of an earlier generation and of no generation.
func TestOnDemandSubtitleSegmentsDoNotWaitForTheStream(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	base, _ := onDemandRealSources(ctx, t, ffmpeg)
	numbers := subtitleTrackNumbers(t, base)
	dir := t.TempDir()
	opts := TranscodeOpts{
		InputPath: base, OutputDir: dir, FFmpegPath: ffmpeg, SourceVideoCodec: "h264", TargetCodecVideo: transcodeCodecH264, TargetCodecAudio: "aac",
		SegmentDuration: 2, TotalDuration: 30, SubtitleTrackIndex: 0, SubtitleCodec: "subrip", SubtitleRendition: true,
		SubtitleRenditionTracks: []SubtitleRenditionTrack{{TrackNumber: numbers[0], Name: "A", Default: true}, {TrackNumber: numbers[1], Name: "B"}},
	}
	// A generation of segments 0-3, then a seek generation from segment 10
	// that is running and has produced nothing yet. Both origins are known,
	// as once their first segments were seen.
	session := &TranscodeSession{outputDir: dir, opts: opts, running: true, subtitleSpans: []subtitleCueSpan{
		{file: subtitleCueFileName(0), start: 0, end: 3, origin: 0, originKnown: true},
		{file: subtitleCueFileName(1), start: 10, end: -1, startTime: 20, origin: 20, originKnown: true},
	}}

	started := time.Now()
	ahead, err := session.subtitleTrackSegmentVTT(ctx, numbers[0], 11) // [22, 24)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ahead), "00:21.000 --> 00:25.000\nAcross A") || time.Since(started) > 20*time.Second {
		t.Fatalf("segment ahead of the stream after %v:\n%s", time.Since(started), ahead)
	}
	if !strings.HasPrefix(string(ahead), fmt.Sprintf("WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:%d\n", HLSMPEGTSTimestampOffset90k)) {
		t.Fatalf("timestamp map:\n%s", ahead)
	}
	if other, err := session.subtitleTrackSegmentVTT(ctx, numbers[1], 11); err != nil || !strings.Contains(string(other), "Tres B") || strings.Contains(string(other), "Across A") {
		t.Fatalf("the other track's segment = %q, %v", other, err)
	}
	if early, err := session.subtitleTrackSegmentVTT(ctx, numbers[1], 1); err != nil || !strings.Contains(string(early), "Uno B") {
		t.Fatalf("earlier generation's segment = %q, %v", early, err)
	}

	// No generation covers segment 6, so it waits for the restart its video
	// request starts; with none coming it answers empty.
	session.mu.Lock()
	session.running = false
	session.mu.Unlock()
	if gap, err := session.subtitleTrackSegmentVTT(ctx, numbers[1], 6); err != nil || strings.Contains(string(gap), " --> ") {
		t.Fatalf("segment of no generation = %q, %v", gap, err)
	}
}

// TestCueIndexedSubtitleTracksFallsBackWithoutCues reads a Matroska file
// written to a pipe, which has no Cues, and the same streams written to a
// file, which does.
func TestCueIndexedSubtitleTracksFallsBackWithoutCues(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	base, _ := onDemandRealSources(ctx, t, ffmpeg)
	numbers := subtitleTrackNumbers(t, base)
	readable, err := CueIndexedSubtitleTracks(ctx, base)
	info, statErr := os.Stat(base)
	if err != nil || statErr != nil || !readable.Tracks[numbers[0]] || !readable.Tracks[numbers[1]] ||
		readable.Source != (SubtitleRenditionSource{Size: info.Size(), ModTimeUnixNano: info.ModTime().UnixNano()}) {
		t.Fatalf("cued file: %+v, %v", readable, err)
	}

	piped := filepath.Join(t.TempDir(), "piped.mkv")
	out, err := os.Create(piped)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", base, "-map", "0", "-c", "copy", "-f", "matroska", "pipe:1")
	var stderr strings.Builder
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, stderr.String())
	}
	_ = out.Close()
	readable, err = CueIndexedSubtitleTracks(ctx, piped)
	if err != nil || len(readable.Tracks) != 0 {
		t.Fatalf("file without cues: %v, %v", readable, err)
	}

	// A segment of such a file, were it ever asked for, answers empty
	// instead of failing the player.
	opts := TranscodeOpts{InputPath: piped, OutputDir: t.TempDir(), FFmpegPath: ffmpeg, TargetCodecVideo: transcodeCodecH264,
		SegmentDuration: 2, TotalDuration: 30, SubtitleRendition: true, SubtitleTrackIndex: -1,
		SubtitleRenditionTracks: []SubtitleRenditionTrack{{TrackNumber: numbers[0], Name: "A"}}}
	session := &TranscodeSession{outputDir: opts.OutputDir, opts: opts, subtitleSpans: []subtitleCueSpan{
		{file: subtitleCueFileName(0), start: 0, end: 14, originKnown: true},
	}}
	if body, err := session.subtitleTrackSegmentVTT(ctx, numbers[0], 0); err != nil || strings.Contains(string(body), " --> ") || !strings.HasPrefix(string(body), "WEBVTT\n") {
		t.Fatalf("segment without cues = %q, %v", body, err)
	}
}

// testRenditionSource is the source version planner tests' indexes describe.
var testRenditionSource = SubtitleRenditionSource{Size: 1 << 30, ModTimeUnixNano: 1_800_000_000_000_000_000}

// indexedV3 answers PlannerInputV3.CueIndexedSubtitleTracks with tracks
// readable in testRenditionSource.
func indexedV3(tracks ...uint64) func() *CueIndexedSubtitles {
	readable := map[uint64]bool{}
	for _, track := range tracks {
		readable[track] = true
	}
	return func() *CueIndexedSubtitles {
		return &CueIndexedSubtitles{Tracks: readable, Source: testRenditionSource}
	}
}

// onDemandPlannerInputV3 plans an HLS transcode of a file with an external
// subtitle and four embedded tracks, for a client with every rendition
// feature: English SubRip, a forced English SubRip, PGS, and ASS. The forced
// track is selected.
func onDemandPlannerInputV3(t *testing.T) PlannerInputV3 {
	t.Helper()
	input := subtitleRenditionPlannerInputV3(t, "subrip", SubtitleFidelityCompatibleV3)
	file := input.EffectiveFile
	file.ExternalSubtitles = []models.ExternalSubtitle{{Path: "/media/movie.fr.srt", Language: "fr", Format: "srt"}}
	file.SubtitleTracks = []models.SubtitleTrack{
		{Index: 2, ContainerTrackID: "3", Codec: "subrip", Language: "eng", Title: "English"},
		{Index: 3, ContainerTrackID: "4", Codec: "subrip", Language: "eng", Title: "English", Forced: true},
		{Index: 4, ContainerTrackID: "5", Codec: "hdmv_pgs_subtitle", Language: "eng"},
		{Index: 5, ContainerTrackID: "6", Codec: "ass", Language: "jpn", Title: "Signs"},
	}
	index := 2
	input.Request.SubtitleTrackIndex = &index
	input.Request.SubtitleTrackID = TrackIDV3(file.ID, "subtitle", index)
	input.Request.ClientFeatures = append(input.Request.ClientFeatures, FeatureHLSSubtitleRenditionsAllV3)
	input.OnDemandSubtitleRenditionsExecutable = func() bool { return true }
	input.CueIndexedSubtitleTracks = indexedV3(3, 4, 5, 6)
	return input
}

func TestPlanPlaybackV3ListsEveryEmbeddedTextTrackAsARendition(t *testing.T) {
	input := onDemandPlannerInputV3(t)
	result := PlanPlaybackV3(input)
	if result.Plan == nil || result.Plan.Delivery != DeliveryTranscodeHLSV3 {
		t.Fatalf("want a transcode, got %s", ExplainPlannerResultV3(result))
	}
	wantTracks := []SubtitleRenditionTrack{
		{StreamIndex: 2, TrackNumber: 3, Codec: "subrip", Name: "English", Language: "eng"},
		{StreamIndex: 3, TrackNumber: 4, Codec: "subrip", Name: "English (2)", Language: "eng", Forced: true, Default: true},
		{StreamIndex: 5, TrackNumber: 6, Codec: "ass", Name: "Signs", Language: "jpn"},
	}
	if !result.SubtitleRendition || !slices.Equal(result.SubtitleRenditionTracks, wantTracks) || result.SubtitleRenditionSource != testRenditionSource {
		t.Fatalf("rendition tracks = %+v from %+v (rendition %v)", result.SubtitleRenditionTracks, result.SubtitleRenditionSource, result.SubtitleRendition)
	}
	wantRows := map[int]*SubtitleInventoryHLSRenditionV3{
		1: {GroupID: "subs", Name: "English", Index: 1},
		2: {GroupID: "subs", Name: "English (2)", Index: 2},
		4: {GroupID: "subs", Name: "Signs", Index: 3},
	}
	for _, item := range result.Plan.Subtitle.Inventory {
		want := wantRows[item.CombinedIndex]
		if (item.HLSRendition == nil) != (want == nil) || want != nil && *item.HLSRendition != *want {
			t.Fatalf("row %d hls_rendition = %+v, want %+v", item.CombinedIndex, item.HLSRendition, want)
		}
	}
	subtitle := result.Plan.Subtitle
	wantSelected := HLSSubtitleRenditionV3{GroupID: "subs", Name: "English (2)", Format: "vtt", MIMEType: "text/vtt", Index: 2}
	if subtitle.HLSRendition == nil || *subtitle.HLSRendition != wantSelected || subtitle.Artifact != nil || subtitle.Mode != SubtitleRenderV3 {
		t.Fatalf("subtitle decision = %#v", subtitle)
	}
	recipe := FreezeExecutableRecipeV3(result)
	if restored := recipe.PlannerResult(result.Plan); recipe.Version != executableRecipeVersionRenditionTracksV3 || !recipe.ValidFor(*result.Plan) ||
		!slices.Equal(restored.SubtitleRenditionTracks, wantTracks) || restored.SubtitleRenditionSource != testRenditionSource {
		t.Fatalf("frozen recipe = %#v", recipe)
	}
	older := recipe
	older.Version = executableRecipeVersionCopyMPEGTSV3
	if older.Valid() {
		t.Fatal("a version 5 recipe must not carry on-demand renditions")
	}
}

func TestPlanPlaybackV3ListsARepeatedTrackNumberOnce(t *testing.T) {
	input := onDemandPlannerInputV3(t)
	input.EffectiveFile.SubtitleTracks[3].ContainerTrackID = "3"
	result := PlanPlaybackV3(input)
	if result.Plan == nil || len(result.SubtitleRenditionTracks) != 2 || result.SubtitleRenditionTracks[0].StreamIndex != 2 ||
		result.SubtitleRenditionTracks[1].StreamIndex != 3 ||
		!FreezeExecutableRecipeV3(result).ValidFor(*result.Plan) {
		t.Fatalf("renditions = %+v", result.SubtitleRenditionTracks)
	}
}

// A read that fails for want of time or resources answers 404 for the player
// to retry. A track or file the read can never give, here a source replaced
// since the plan read it, answers an empty segment so the player plays on.
func TestOnDemandSegmentFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	base, _ := onDemandRealSources(ctx, t, ffmpeg)
	numbers := subtitleTrackNumbers(t, base)
	info, err := os.Stat(base)
	if err != nil {
		t.Fatal(err)
	}
	session := func(ffmpegPath string, source SubtitleRenditionSource) *TranscodeSession {
		opts := TranscodeOpts{
			InputPath: base, OutputDir: t.TempDir(), FFmpegPath: ffmpegPath, TargetCodecVideo: transcodeCodecH264,
			SegmentDuration: 2, TotalDuration: 30, SubtitleRendition: true, SubtitleTrackIndex: -1,
			SubtitleRenditionTracks: []SubtitleRenditionTrack{{TrackNumber: numbers[0], Name: "A"}}, SubtitleRenditionSource: source,
		}
		return &TranscodeSession{outputDir: opts.OutputDir, opts: opts, subtitleSpans: []subtitleCueSpan{
			{file: subtitleCueFileName(0), start: 0, end: 14, originKnown: true},
		}}
	}
	planned := SubtitleRenditionSource{Size: info.Size(), ModTimeUnixNano: info.ModTime().UnixNano()}

	// Segment 0 holds "Early A"; the converter can't run.
	rr := httptest.NewRecorder()
	session(filepath.Join(t.TempDir(), "missing-ffmpeg"), planned).ServeSubtitleSegment(rr,
		httptest.NewRequest(http.MethodGet, "/segment/sub_0.vtt", nil), fmt.Sprintf("sub_%d_00000.vtt", numbers[0]))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("failed conversion = %d %q, want 404", rr.Code, rr.Body.String())
	}

	// Versions compare at microseconds, as every check across hosts does.
	replaced := planned
	replaced.ModTimeUnixNano += int64(time.Microsecond)
	body, err := session(ffmpeg, replaced).subtitleTrackSegmentVTT(ctx, numbers[0], 0)
	if err != nil || strings.Contains(string(body), " --> ") || !strings.HasPrefix(string(body), "WEBVTT\n") {
		t.Fatalf("segment of a replaced source = %q, %v", body, err)
	}
	if body, err := session(ffmpeg, planned).subtitleTrackSegmentVTT(ctx, numbers[0], 0); err != nil || !strings.Contains(string(body), "Early A") {
		t.Fatalf("segment of the planned source = %q, %v", body, err)
	}

	// A segment whose window's packets exceed the read's budget answers an
	// empty segment, as a track the file can't give does.
	previousCues, previousMax := renditionCues, renditionWindowMaxBytes
	renditionCues, renditionWindowMaxBytes = newRenditionCueCache(renditionCueCacheBytes, renditionLoads), 1
	body, err = session(ffmpeg, planned).subtitleTrackSegmentVTT(ctx, numbers[0], 0)
	renditionCues, renditionWindowMaxBytes = previousCues, previousMax
	if err != nil || strings.Contains(string(body), " --> ") || !strings.HasPrefix(string(body), "WEBVTT\n") {
		t.Fatalf("segment over its read budget = %q, %v", body, err)
	}

	// A conversion that yields no cue from the window's packets answers an
	// empty segment and isn't kept: the next request converts them again.
	quiet := t.TempDir()
	if err := os.WriteFile(filepath.Join(quiet, "ffmpeg"), []byte("#!/bin/sh\ncat >/dev/null\nprintf 'WEBVTT\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}
	if err := os.Symlink(ffprobe, filepath.Join(quiet, "ffprobe")); err != nil {
		t.Fatal(err)
	}
	previousCues = renditionCues
	renditionCues = newRenditionCueCache(renditionCueCacheBytes, renditionLoads)
	body, err = session(filepath.Join(quiet, "ffmpeg"), planned).subtitleTrackSegmentVTT(ctx, numbers[0], 0)
	if err != nil || strings.Contains(string(body), " --> ") {
		renditionCues = previousCues
		t.Fatalf("segment of a quiet conversion = %q, %v", body, err)
	}
	body, err = session(ffmpeg, planned).subtitleTrackSegmentVTT(ctx, numbers[0], 0)
	renditionCues = previousCues
	if err != nil || !strings.Contains(string(body), "Early A") {
		t.Fatalf("segment after a quiet conversion = %q, %v", body, err)
	}

	// A segment past the encode's grid (15 segments of 2 s) is not read,
	// however long the live span runs.
	live := session(ffmpeg, planned)
	live.subtitleSpans[0].end = -1
	if body, err := live.subtitleTrackSegmentVTT(ctx, numbers[0], 15); !errors.Is(err, ErrSegmentNotFound) {
		t.Fatalf("segment past the grid = %q, %v, want ErrSegmentNotFound", body, err)
	}
}

// A window's read stops once every request waiting on it has given up, and a
// miss past the cache's limit on running reads is refused rather than queued.
func TestRenditionCueCacheStopsAbandonedReads(t *testing.T) {
	c := newRenditionCueCache(1<<20, 1)
	key := renditionCueKey{path: "/media/a.mkv", track: 3, to: time.Minute}
	stopped := make(chan struct{})
	read := func(ctx context.Context) ([]byte, error) {
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}
	first, cancelFirst := context.WithCancel(t.Context())
	second, cancelSecond := context.WithCancel(t.Context())
	defer cancelSecond()
	errs := make(chan error, 2)
	go func() { _, err := c.get(first, key, read); errs <- err }()
	waitForCondition(t, func() bool { return loadWaiters(c, key) == 1 }, func() {})
	go func() { _, err := c.get(second, key, read); errs <- err }()
	waitForCondition(t, func() bool { return loadWaiters(c, key) == 2 }, func() {})

	if _, err := c.get(t.Context(), renditionCueKey{path: "/media/b.mkv"}, read); !errors.Is(err, errRenditionLoadsBusy) {
		t.Fatalf("a second window's miss: err = %v, want errRenditionLoadsBusy", err)
	}
	cancelFirst()
	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Fatalf("first request: err = %v", err)
	}
	select {
	case <-stopped:
		t.Fatal("the read stopped while a request still waited on it")
	default:
	}
	cancelSecond()
	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Fatalf("second request: err = %v", err)
	}
	<-stopped
}

func loadWaiters(c *renditionCueCache, key renditionCueKey) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if load := c.loading[key]; load != nil {
		return load.waiters
	}
	return 0
}

// keptWindowsV3 stands in for kept tracks (keptsub): it keeps a track the
// way keptsub does, the whole track read through the source's index and
// written with embeddedsub.WriteKept, and cuts windows from that copy the way
// keptsub's Window does.
type keptWindowsV3 struct {
	EmbeddedSubtitleSource
	dir     string
	start   time.Duration
	windows atomic.Int32
}

func (k *keptWindowsV3) Window(ctx context.Context, path string, ref EmbeddedSubtitleRef, from, to time.Duration) (*SubtitlePacketInput, error) {
	number, err := strconv.ParseUint(ref.ContainerTrackID, 10, 64)
	if err != nil {
		return nil, err
	}
	kept := filepath.Join(k.dir, ref.ContainerTrackID+".mks")
	if _, err := os.Stat(kept); err != nil {
		if err := keepTrackV3(ctx, path, number, kept); err != nil {
			return nil, err
		}
	}
	idx, err := embeddedsub.ReadIndex(ctx, kept)
	if err != nil {
		return nil, err
	}
	track := &idx.Tracks[0]
	res, err := embeddedsub.ReadPackets(ctx, kept, idx, track.Number, from+k.start, to+k.start, embeddedsub.ReadOptions{})
	if err != nil {
		return nil, err
	}
	k.windows.Add(1)
	return &SubtitlePacketInput{Index: idx, Track: track, Packets: res.Packets, SourceStartTime: k.start}, nil
}

// keepTrackV3 writes track number of path, read whole through its index, as a
// kept stream at kept.
func keepTrackV3(ctx context.Context, path string, number uint64, kept string) error {
	idx, err := embeddedsub.ReadIndex(ctx, path)
	if err != nil {
		return err
	}
	track, _ := idx.Track(number)
	whole, err := embeddedsub.ReadPackets(ctx, path, idx, number, embeddedsub.WholeFrom, embeddedsub.WholeTo, embeddedsub.ReadOptions{})
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := embeddedsub.WriteKept(&buf, idx, track, whole.Packets); err != nil {
		return err
	}
	return os.WriteFile(kept, buf.Bytes(), 0o644)
}

// A segment read from the track's kept copy is byte-for-byte the one read
// through the source's index, on an encode's clock and a copy's, from a
// source whose clock starts at zero and one that starts later.
func TestOnDemandSegmentsReadFromKeptTracksMatchTheSource(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	if _, err := exec.LookPath(ffprobePathFromFFmpeg(ffmpeg)); err != nil {
		t.Skip("ffprobe is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	base, shifted := onDemandRealSources(ctx, t, ffmpeg)
	previous := renditionCues
	t.Cleanup(func() {
		renditionCues = previous
		SetRenditionKeptTracks(nil)
	})
	for _, src := range []struct{ name, path string }{{"zero", base}, {"video-after-subtitles", shifted}} {
		numbers := subtitleTrackNumbers(t, src.path)
		// Like keptsub, keep the source's start time for every window of its tracks.
		start, err := SubtitleSourceStartTime(ctx, ffmpeg, src.path)
		if err != nil {
			t.Fatal(err)
		}
		for _, video := range []string{transcodeCodecH264, "copy"} {
			t.Run(src.name+"/"+video, func(t *testing.T) {
				opts := TranscodeOpts{
					InputPath: src.path, MediaFileID: 42, OutputDir: t.TempDir(), FFmpegPath: ffmpeg, SourceVideoCodec: "h264",
					TargetCodecVideo: video, TargetCodecAudio: "aac", SegmentDuration: 2, TotalDuration: 30,
					SubtitleRendition: true, SubtitleTrackIndex: -1, SubtitleRenditionTracks: []SubtitleRenditionTrack{
						{StreamIndex: 2, TrackNumber: numbers[0], Codec: "subrip", Name: "A"},
						{StreamIndex: 3, TrackNumber: numbers[1], Codec: "subrip", Name: "B"},
					},
				}
				// An observed MPEG-TS origin, so the epoch is chosen too. A copy
				// places its segments by its keyframe plan.
				session := &TranscodeSession{outputDir: opts.OutputDir, opts: opts, subtitleSpans: []subtitleCueSpan{
					{file: subtitleCueFileName(0), start: 0, end: 14, origin: 0, originKnown: true},
				}}
				if video == "copy" {
					session.copyPlan = &copySegmentPlan{durations: slices.Repeat([]float64{2}, 15)}
				}
				segments := func(kept EmbeddedSubtitleSource) map[string]string {
					renditionCues = newRenditionCueCache(renditionCueCacheBytes, renditionLoads)
					SetRenditionKeptTracks(kept)
					got := map[string]string{}
					for _, number := range numbers {
						for segment := range 15 {
							body, err := session.subtitleTrackSegmentVTT(ctx, number, segment)
							if err != nil {
								t.Fatal(err)
							}
							got[fmt.Sprintf("%d/%d", number, segment)] = string(body)
						}
					}
					return got
				}
				direct := segments(nil)
				kept := &keptWindowsV3{dir: t.TempDir(), start: start}
				fromKept := segments(kept)
				if kept.windows.Load() == 0 {
					t.Fatal("no window was read from the kept track")
				}
				cues := 0
				for key, want := range direct {
					if fromKept[key] != want {
						t.Fatalf("segment %s from the kept track:\n%s\nfrom the source:\n%s", key, fromKept[key], want)
					}
					cues += strings.Count(want, " --> ")
				}
				if cues == 0 {
					t.Fatal("no segment carried a cue")
				}
			})
		}
	}
}

// MP4 text tracks encode the gap before a cue as a nonempty, two-byte
// clearing sample. Real FFmpeg verifies that the header-only window is
// valid and cached, and that its later text cue still converts. The cue is
// past the first segment's whole block, which is what is converted.
func TestOnDemandEmptyMP4WindowIsCached(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	srt, path := filepath.Join(dir, "late.srt"), filepath.Join(dir, "source.mp4")
	if err := os.WriteFile(srt, []byte("1\n00:00:42,000 --> 00:00:43,000\nlater\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=16x16:rate=1",
		"-i", srt, "-map", "0:v", "-map", "1:0", "-t", "45", "-c:v", "mpeg4", "-c:s", "mov_text", path).CombinedOutput(); err != nil {
		t.Fatalf("make source: %v: %s", err, out)
	}
	idx, err := embeddedsub.ReadIndex(t.Context(), path)
	if err != nil || len(idx.Tracks) != 1 {
		t.Fatalf("source index: %+v, %v", idx, err)
	}
	number := idx.Tracks[0].Number
	res, err := embeddedsub.ReadPackets(t.Context(), path, idx, number, 0, renditionBlock+renditionBlockOverlap, embeddedsub.ReadOptions{})
	if err != nil || len(res.Packets) != 1 || !bytes.Equal(res.Packets[0].Data, []byte{0, 0}) {
		t.Fatalf("gap samples: %+v, %v", res, err)
	}
	opts := TranscodeOpts{
		InputPath: path, FFmpegPath: ffmpeg, TargetCodecVideo: transcodeCodecH264, TotalDuration: 45, SegmentDuration: 2,
		SubtitleRenditionSource: SubtitleRenditionSource{Size: idx.Size, ModTimeUnixNano: idx.ModTime.UnixNano()},
	}
	for i := range 2 {
		if i == 1 {
			// A hit must not start another conversion.
			opts.FFmpegPath = filepath.Join(dir, "missing-ffmpeg")
		}
		data, err := readOnDemandCues(t.Context(), opts, number, 0, subtitleCueSpan{}, &subtitleCueWindow{duration: 2})
		if err != nil || string(bytes.TrimSpace(data)) != "WEBVTT" {
			t.Fatalf("legitimate empty window: %q, %v", data, err)
		}
	}
	opts.FFmpegPath = ffmpeg
	data, err := readOnDemandCues(t.Context(), opts, number, 21, subtitleCueSpan{}, &subtitleCueWindow{offset: 42, duration: 2})
	if err != nil || !bytes.Contains(data, []byte("later")) {
		t.Fatalf("later text window: %q, %v", data, err)
	}
}

// Segments a few seconds long share one conversion per block, which gives each
// the bytes its own window's conversion does, a cue across a block's edge
// included. A block over the read's budget leaves its segments to their own
// windows. Real FFmpeg, about 30 short runs, shows both the count and the bytes.
func TestOnDemandSegmentsShareBlockConversions(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	const segments = 40
	dir := t.TempDir()
	var srt strings.Builder
	for i := range 19 {
		// One every 4 s, 2.5 s long: the one at 29 s runs across 30 s.
		at := 4*i + 1
		fmt.Fprintf(&srt, "%d\n00:%02d:%02d,000 --> 00:%02d:%02d,500\nCue %d\n\n", i+1, at/60, at%60, (at+2)/60, (at+2)%60, i)
	}
	srtPath, path := filepath.Join(dir, "cues.srt"), filepath.Join(dir, "source.mkv")
	if err := os.WriteFile(srtPath, []byte(srt.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=16x16:rate=1", "-i", srtPath,
		"-map", "0:v", "-map", "1:0", "-t", "80", "-c:v", "mpeg4", "-c:s", "srt", path).CombinedOutput(); err != nil {
		t.Fatalf("make source: %v: %s", err, out)
	}
	// Every start of the wrapper adds a line to its log.
	counting, starts := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "starts")
	script := fmt.Sprintf("#!/bin/sh\necho >>'%s'\nexec '%s' \"$@\"\n", starts, ffmpeg)
	if err := os.WriteFile(counting, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	number := subtitleTrackNumbers(t, path)[0]
	session := &TranscodeSession{outputDir: dir, opts: TranscodeOpts{
		InputPath: path, OutputDir: dir, FFmpegPath: counting, TargetCodecVideo: transcodeCodecH264, SegmentDuration: 2, TotalDuration: 2 * segments,
		SubtitleRendition: true, SubtitleTrackIndex: -1, SubtitleRenditionTracks: []SubtitleRenditionTrack{{TrackNumber: number, Name: "A"}},
	}, subtitleSpans: []subtitleCueSpan{{file: subtitleCueFileName(0), start: 0, end: segments - 1}}}

	previousCues, previousMax, previousWait := renditionCues, renditionWindowMaxBytes, renditionBlockWait
	t.Cleanup(func() {
		renditionCues, renditionWindowMaxBytes, renditionBlockWait = previousCues, previousMax, previousWait
	})
	renditionBlockWait = time.Minute // a stalled runner mustn't split a block
	read := func(maxBytes int64) (bodies [segments]string, conversions int) {
		renditionCues, renditionWindowMaxBytes = newRenditionCueCache(renditionCueCacheBytes, renditionLoads), maxBytes
		if err := os.WriteFile(starts, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for i := range bodies {
			body, err := session.subtitleTrackSegmentVTT(t.Context(), number, i)
			if err != nil {
				t.Fatal(err)
			}
			bodies[i] = string(body)
		}
		log, err := os.ReadFile(starts)
		if err != nil {
			t.Fatal(err)
		}
		return bodies, bytes.Count(log, []byte("\n"))
	}

	shared, conversions := read(previousMax)
	// Blocks start at 0, 30 and 60 s, and the last segment, open to the end
	// of the track, has its own window.
	if conversions > 4 {
		t.Errorf("%d conversions for %d segments, want at most 4", conversions, segments)
	}
	for _, i := range []int{14, 15} {
		if !strings.Contains(shared[i], "00:29.000 --> 00:31.500\nCue 7") {
			t.Errorf("segment %d lacks the cue across the block's edge:\n%s", i, shared[i])
		}
	}
	// Room for a segment's cue or two, not for a block's.
	alone, conversions := read(6 << 10)
	if conversions < 19 {
		t.Errorf("%d conversions with blocks over the read's budget, want one for every segment with a cue", conversions)
	}
	if shared != alone {
		t.Errorf("segments cut from blocks differ from their own windows' conversions:\n%q\n%q", shared, alone)
	}
}

// renditionTestSession writes packets as a Matroska file of the one track,
// edited by patch, and returns a session of 2 s segments over it.
func renditionTestSession(t *testing.T, track embeddedsub.Track, packets []embeddedsub.Packet, patch func([]byte) []byte) *TranscodeSession {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	var file bytes.Buffer
	idx := &embeddedsub.Index{Container: embeddedsub.ContainerMatroska, TimestampScale: int64(time.Millisecond)}
	if err := embeddedsub.WriteKept(&file, idx, &track, packets); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "source.mkv")
	if err := os.WriteFile(path, patch(file.Bytes()), 0o600); err != nil {
		t.Fatal(err)
	}
	previousCues, previousWait, previousLimit := renditionCues, renditionBlockWait, renditionBlockMaxPackets
	t.Cleanup(func() {
		renditionCues, renditionBlockWait, renditionBlockMaxPackets = previousCues, previousWait, previousLimit
	})
	renditionCues, renditionBlockWait = newRenditionCueCache(renditionCueCacheBytes, renditionLoads), time.Minute
	return &TranscodeSession{outputDir: dir, opts: TranscodeOpts{
		InputPath: path, OutputDir: dir, FFmpegPath: ffmpeg, TargetCodecVideo: transcodeCodecH264, SegmentDuration: 2, TotalDuration: 80,
		SubtitleRendition: true, SubtitleTrackIndex: -1, SubtitleRenditionTracks: []SubtitleRenditionTrack{{TrackNumber: subtitleTrackNumbers(t, path)[0], Name: "A"}},
	}, subtitleSpans: []subtitleCueSpan{{file: subtitleCueFileName(0), start: 0, end: 39}}}
}

// renditionTestSegment returns a segment, or the error it fails with.
func renditionTestSegment(t *testing.T, s *TranscodeSession, segment int) string {
	t.Helper()
	body, err := s.subtitleTrackSegmentVTT(t.Context(), s.opts.SubtitleRenditionTracks[0].TrackNumber, segment)
	if err != nil {
		return err.Error()
	}
	return string(body)
}

func renditionTestCue(at, lasts int, text string) embeddedsub.Packet {
	return embeddedsub.Packet{PTS: time.Duration(at) * time.Second, Duration: time.Duration(lasts) * time.Second, Data: []byte(text)}
}

// Tracks whose blocks convert to something their segments' own windows don't.
// A longer window finds a packet that shows longer than its cue says from
// further away, and FFmpeg gives one without a duration the track's default.
// It leaves out a cue that isn't UTF-8, failing only when nothing else is left,
// skips from a WebM WebVTT cue without text past the ones after it, and moves
// one out of time order. Each segment is what its own window converts to.
func TestOnDemandSegmentsKeepTheirOwnWindowsWhenBlocksDiffer(t *testing.T) {
	srt := embeddedsub.Track{CodecID: "S_TEXT/UTF8", Enabled: true}
	defaulted := srt
	defaulted.DefaultDuration = 5 * time.Second
	const cueDuration, blockDuration, void = 0xB2, 0x9B, 0xEC
	// patch replaces the one element id that holds from, a 2-byte value.
	patch := func(id byte, from uint16, with ...byte) func([]byte) []byte {
		return func(file []byte) []byte {
			element := []byte{id, 0x82, byte(from >> 8), byte(from)}
			if n := bytes.Count(file, element); n != 1 {
				t.Fatalf("%d elements to patch, want 1", n)
			}
			return bytes.Replace(file, element, with, 1)
		}
	}
	for _, tc := range []struct {
		name    string
		track   embeddedsub.Track
		packets []embeddedsub.Packet
		patch   func([]byte) []byte
		shows   int // a segment with a cue
	}{
		{"cue without text", embeddedsub.Track{CodecID: "D_WEBVTT/SUBTITLES", Enabled: true}, []embeddedsub.Packet{
			renditionTestCue(2, 2, "\n\nfirst"), renditionTestCue(8, 2, "id\nline:0\n"),
			renditionTestCue(12, 2, "\n\nthird"), renditionTestCue(16, 2, "\n\nfourth"), renditionTestCue(28, 2, "\n\nfifth"),
		}, bytes.Clone, 6},
		{"cue without its duration", srt, []embeddedsub.Packet{
			renditionTestCue(10, 60, "sign"), renditionTestCue(42, 2, "later"),
		}, patch(cueDuration, 60_000, void, 0x82, 0, 0), 21},
		{"cue shorter than its block", srt, []embeddedsub.Packet{
			renditionTestCue(1, 2, "first"), renditionTestCue(31, 60, "sign"),
		}, patch(cueDuration, 60_000, cueDuration, 0x82, 0x03, 0xE8), 15},
		{"track's default duration", defaulted, []embeddedsub.Packet{
			renditionTestCue(1, 2, "first"), renditionTestCue(12, 1, "short"), renditionTestCue(20, 2, "third"),
		}, patch(blockDuration, 1000, void, 0x82, 0, 0), 6},
		{"cue that isn't UTF-8", srt, []embeddedsub.Packet{
			renditionTestCue(2, 2, "first"), renditionTestCue(8, 2, "caf\xe9"), renditionTestCue(12, 2, "third"),
		}, bytes.Clone, 6},
		{"cue that isn't UTF-8 and one of a blank", srt, []embeddedsub.Packet{
			renditionTestCue(2, 2, "\u00a0"), renditionTestCue(8, 2, "caf\xe9"), renditionTestCue(12, 2, "third"),
		}, bytes.Clone, 6},
		{"cues out of order", srt, []embeddedsub.Packet{
			renditionTestCue(12, 2, "first"), renditionTestCue(2, 2, "second"), renditionTestCue(20, 2, "third"),
		}, bytes.Clone, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := renditionTestSession(t, tc.track, tc.packets, tc.patch)
			var shared, own [35]string
			for i := range shared {
				shared[i] = renditionTestSegment(t, session, i)
			}
			renditionCues, renditionBlockMaxPackets = newRenditionCueCache(renditionCueCacheBytes, renditionLoads), 0
			for i := range own {
				own[i] = renditionTestSegment(t, session, i)
				if shared[i] != own[i] {
					t.Errorf("segment %d:\n%q\nits own window:\n%q", i, shared[i], own[i])
				}
			}
			if !strings.Contains(own[tc.shows], " --> ") {
				t.Errorf("segment %d shows no cue: %q", tc.shows, own[tc.shows])
			}
		})
	}
}

// stalledWindows stands in for kept tracks whose windows don't come until the
// read is stopped.
type stalledWindows struct {
	EmbeddedSubtitleSource
	started, stopped chan struct{}
}

func (w *stalledWindows) Window(ctx context.Context, _ string, _ EmbeddedSubtitleRef, _, _ time.Duration) (*SubtitlePacketInput, error) {
	w.started <- struct{}{}
	<-ctx.Done()
	w.stopped <- struct{}{}
	return nil, ctx.Err()
}

// halfReadWindows stands in for a kept track whose long windows can't be read
// from the copy: they find nothing in the source, or fail with err.
type halfReadWindows struct {
	EmbeddedSubtitleSource
	err error
}

func (w *halfReadWindows) Window(ctx context.Context, path string, _ EmbeddedSubtitleRef, from, to time.Duration) (*SubtitlePacketInput, error) {
	idx, err := embeddedsub.ReadIndex(ctx, path)
	if err != nil {
		return nil, err
	}
	in := &SubtitlePacketInput{Index: idx, Track: &idx.Tracks[0], KeptUnread: to-from > renditionBlock}
	if in.KeptUnread && w.err != nil {
		return nil, w.err
	}
	if !in.KeptUnread {
		in.Packets = []embeddedsub.Packet{renditionTestCue(2, 2, "kept")}
	}
	return in, nil
}

// A block read from the source because the kept copy couldn't be read says
// nothing about its segments, whose own windows may come from the copy.
func TestOnDemandBlockWithoutItsKeptCopyIsNotShared(t *testing.T) {
	session := renditionTestSession(t, embeddedsub.Track{CodecID: "S_TEXT/UTF8", Enabled: true}, []embeddedsub.Packet{renditionTestCue(2, 2, "source")}, bytes.Clone)
	if _, err := exec.LookPath(ffprobePathFromFFmpeg(session.opts.FFmpegPath)); err != nil {
		t.Skip("ffprobe is not installed")
	}
	session.opts.MediaFileID = 42
	session.opts.SubtitleRenditionTracks[0].Codec = "subrip"
	t.Cleanup(func() { SetRenditionKeptTracks(nil) })
	for _, err := range []error{nil, &embeddedsub.DamagedError{}} {
		renditionCues = newRenditionCueCache(renditionCueCacheBytes, renditionLoads)
		SetRenditionKeptTracks(&halfReadWindows{err: err})
		if body := renditionTestSegment(t, session, 1); !strings.Contains(body, "kept") {
			t.Errorf("segment after a block read that failed with %v = %q, want the kept copy's cue", err, body)
		}
	}
}

// MPEG-TS timestamps wrap after about 26.5 h, and the first cue read then says
// which lap a segment is in. A cue showing since over an hour earlier, which a
// block would find first, points at the lap before.
func TestOnDemandSegmentPastTheTimestampRollover(t *testing.T) {
	session := renditionTestSession(t, embeddedsub.Track{CodecID: "S_TEXT/UTF8", Enabled: true}, []embeddedsub.Packet{
		renditionTestCue(92_000, 4_001, "sign"), renditionTestCue(96_002, 2, "spoken"),
	}, bytes.Clone)
	opts := session.opts
	if _, err := exec.LookPath(ffprobePathFromFFmpeg(opts.FFmpegPath)); err != nil {
		t.Skip("ffprobe is not installed")
	}
	idx, err := embeddedsub.ReadIndex(t.Context(), opts.InputPath)
	if err != nil {
		t.Fatal(err)
	}
	start, err := renditionStarts.get(t.Context(), opts.FFmpegPath, opts.InputPath, idx)
	if err != nil {
		t.Fatal(err)
	}
	// The video's clock at 96,000 s, one lap on.
	window := subtitleCueWindow{origin: 96_000 - float64(subtitleCueClockWrap90k)/90_000, offset: 2, duration: 2, observed: true}
	cues, err := readOnDemandCues(t.Context(), opts, idx.Tracks[0].Number, 1, subtitleCueSpan{startTime: 96_000 - start.Seconds()}, &window)
	if err != nil {
		t.Fatal(err)
	}
	if body := string(subtitleSegmentDocument(opts, 1, window, cues)); !strings.Contains(body, "spoken") {
		t.Errorf("segment past the rollover = %q from %q, want its cue; the source starts at %v", body, cues, start)
	}
}

// A block's read stops and gives its slot back once every request waiting on
// it has given up, and the next request reads the block again.
func TestOnDemandBlockStopsWithItsRequests(t *testing.T) {
	session := renditionTestSession(t, embeddedsub.Track{CodecID: "S_TEXT/UTF8", Enabled: true}, []embeddedsub.Packet{renditionTestCue(2, 2, "first")}, bytes.Clone)
	if _, err := exec.LookPath(ffprobePathFromFFmpeg(session.opts.FFmpegPath)); err != nil {
		t.Skip("ffprobe is not installed")
	}
	session.opts.MediaFileID = 42
	session.opts.SubtitleRenditionTracks[0].Codec = "subrip"
	previous := renditionSlots
	renditionSlots = make(chan struct{}, 1)
	stalled := &stalledWindows{started: make(chan struct{}, 2), stopped: make(chan struct{}, 2)}
	SetRenditionKeptTracks(stalled)
	t.Cleanup(func() {
		SetRenditionKeptTracks(nil)
		renditionSlots = previous
	})
	number := session.opts.SubtitleRenditionTracks[0].TrackNumber
	ctx, cancel := context.WithCancel(t.Context())
	errs := make(chan error, 2)
	for segment := range 2 {
		go func() {
			_, err := session.subtitleTrackSegmentVTT(ctx, number, segment)
			errs <- err
		}()
	}
	<-stalled.started
	// Both segments wait on the one block before they give up.
	waitForCondition(t, func() bool {
		renditionCues.mu.Lock()
		defer renditionCues.mu.Unlock()
		for key, load := range renditionCues.loading {
			return len(renditionCues.loading) == 1 && key.block && load.waiters == 2
		}
		return false
	}, func() {})
	cancel()
	for range 2 {
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Errorf("abandoned segment: %v, want context.Canceled", err)
		}
	}
	<-stalled.stopped
	// The read holds the only slot, so the next one needs it back.
	SetRenditionKeptTracks(nil)
	if body := renditionTestSegment(t, session, 1); !strings.Contains(body, "first") {
		t.Errorf("segment after an abandoned read = %q", body)
	}
}

// A block read that is refused as busy, as one still finishing for requests that
// gave up makes the next, or that runs out of time leaves the segment its own
// window. After one ran out of time, the blocks around it aren't tried.
func TestOnDemandSegmentsReadPastAStuckBlock(t *testing.T) {
	session := renditionTestSession(t, embeddedsub.Track{CodecID: "S_TEXT/UTF8", Enabled: true}, []embeddedsub.Packet{renditionTestCue(2, 2, "first"), renditionTestCue(32, 2, "second")}, bytes.Clone)
	idx, err := embeddedsub.ReadIndex(t.Context(), session.opts.InputPath)
	if err != nil {
		t.Fatal(err)
	}
	busy := &renditionCueLoad{done: make(chan struct{}), cancel: func() {}, err: embeddedsub.ErrReadBusy}
	close(busy.done)
	key := renditionCueKey{path: session.opts.InputPath, size: idx.Size, mtime: idx.ModTime.UnixNano(), track: idx.Tracks[0].Number, to: renditionBlock + renditionBlockOverlap, block: true}
	renditionCues.loading[key] = busy
	if body := renditionTestSegment(t, session, 1); !strings.Contains(body, "first") {
		t.Errorf("segment of a busy block = %q", body)
	}

	renditionCues, renditionBlockWait = newRenditionCueCache(renditionCueCacheBytes, renditionLoads), 0
	for segment, want := range map[int]string{1: "first", 16: "second"} {
		if body := renditionTestSegment(t, session, segment); !strings.Contains(body, want) {
			t.Errorf("segment %d of a slow block = %q", segment, body)
		}
	}
	blocks := 0
	for key := range renditionCues.entries {
		if key.block && key.to != 0 {
			blocks++
		}
	}
	if blocks != 1 {
		t.Errorf("%d blocks tried on slow storage, want 1", blocks)
	}
}

// Blocks start at multiples of their length on both sides of the cue clock's
// zero.
func TestRenditionBlockStart(t *testing.T) {
	const clock = 1500 * time.Millisecond
	for _, tc := range [][2]time.Duration{{0, 0}, {29 * time.Second, 0}, {30 * time.Second, renditionBlock}, {-time.Second, -renditionBlock}, {-renditionBlock, -renditionBlock}} {
		if got := renditionBlockStart(clock+tc[0], clock, renditionBlock); got != clock+tc[1] {
			t.Errorf("block of a window at %v starts at %v, want %v", tc[0], got-clock, tc[1])
		}
	}
}
