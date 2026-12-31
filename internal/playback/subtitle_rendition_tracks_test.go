package playback

import (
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
	"strings"
	"testing"
	"testing/synctest"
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
	{{1, 2.5, `{\an8}Early A`}, {5, 7.2, "Boundary A"}, {21, 25, "Across A"}, {28, 29.5, "Late A"}},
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

	// Segment 0 holds "Early A", whose tag needs the converter, which can't run.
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

	// A segment past the encode's grid (15 segments of 2 s) is not read,
	// however long the live span runs.
	live := session(ffmpeg, planned)
	live.subtitleSpans[0].end = -1
	if body, err := live.subtitleTrackSegmentVTT(ctx, numbers[0], 15); !errors.Is(err, ErrSegmentNotFound) {
		t.Fatalf("segment past the grid = %q, %v, want ErrSegmentNotFound", body, err)
	}
}

// Windows of plain SubRip are written without FFmpeg, as FFmpeg would write
// them. One with a line FFmpeg would change, or cues it would move, is left to
// it, and fails here, where it is missing.
func TestPlainSubRipConvertsWithoutFFmpeg(t *testing.T) {
	type cue struct {
		at, lasts time.Duration
		text      string
	}
	window := func(start time.Duration, cues ...cue) *SubtitlePacketInput {
		in := &SubtitlePacketInput{
			Index: &embeddedsub.Index{Container: embeddedsub.ContainerMatroska, TimestampScale: int64(time.Millisecond)},
			Track: &embeddedsub.Track{CodecID: "S_TEXT/UTF8", Enabled: true}, SourceStartTime: start,
		}
		for _, c := range cues {
			in.Packets = append(in.Packets, embeddedsub.Packet{PTS: c.at, Duration: c.lasts, Data: []byte(c.text)})
		}
		return in
	}
	missing := filepath.Join(t.TempDir(), "missing-ffmpeg")
	plain := window(1500*time.Millisecond,
		cue{1500 * time.Millisecond, time.Second, "- Où?\r\n- 00:01, 日本語 ♪"},
		cue{time.Hour, 2 * time.Second, "<i>Two\nlines</i> and <b>bold</b>"},
		cue{time.Hour, 27 * time.Minute, "\u202bעברית\u202c"},
		cue{27*time.Hour + 1501*time.Millisecond, time.Millisecond, "Late"})
	const want = "WEBVTT\n" +
		"\n00:00.000 --> 00:01.000\n- Où?\n- 00:01, 日本語 ♪\n" +
		"\n59:58.500 --> 01:00:00.500\n<i>Two\nlines</i> and <b>bold</b>\n" +
		"\n59:58.500 --> 01:26:58.500\n\u202bעברית\u202c\n" +
		"\n27:00:00.001 --> 27:00:00.002\nLate\n"
	if got, err := convertRenditionWindow(t.Context(), plain, missing); err != nil || string(got) != want {
		t.Errorf("plain window = %q, %v, want %q", got, err, want)
	}

	second := func(text string) *SubtitlePacketInput { return window(0, cue{0, time.Second, text}) }
	ass := second("0,0,Default,,0,0,0,,Text")
	ass.Track.CodecID = "S_TEXT/ASS"
	for name, in := range map[string]*SubtitlePacketInput{
		"ASS event":         ass,
		"override tag":      window(0, cue{0, time.Second, "fine"}, cue{time.Second, time.Second, `{\an8}top`}),
		"tag left open":     second("<i>open"),
		"control character": second("a\x00b"),
		"invalid UTF-8":     second("caf\xe9"),
		"blank line":        second("a\n\nb"),
		"no duration":       window(0, cue{0, 0, "a"}),
		"before the start":  window(time.Second, cue{0, 2 * time.Second, "a"}),
		"before zero":       window(-100*time.Millisecond, cue{-90 * time.Millisecond, time.Second, "a"}),
		"out of order":      window(0, cue{2 * time.Second, time.Second, "b"}, cue{time.Second, time.Second, "a"}),
	} {
		if got, err := convertRenditionWindow(t.Context(), in, missing); err == nil {
			t.Errorf("%s: %q without FFmpeg", name, got)
		}
	}

	t.Run("as FFmpeg", func(t *testing.T) {
		ffmpeg, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Skip("ffmpeg is not installed")
		}
		if got, err := ExtractSubtitlePacketsWebVTT(t.Context(), plain, ffmpeg); err != nil || string(got) != want {
			t.Errorf("FFmpeg's conversion = %q, %v, want %q", got, err, want)
		}
	})
}

func TestRenditionCachesExpireWhenIdle(t *testing.T) {
	t.Run("cue cache", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := newRenditionCueCache(1<<20, 4)
			c.idleTime = 25 * time.Millisecond

			key := renditionCueKey{path: "/media/movie.mkv", size: 100, mtime: 1, track: 1}
			if _, err := c.get(t.Context(), key, func(context.Context) ([]byte, error) {
				return []byte("WEBVTT\n"), nil
			}); err != nil {
				t.Fatalf("get: %v", err)
			}

			time.Sleep(30 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
			synctest.Wait()
			c.mu.Lock()
			empty := len(c.entries) == 0 && c.used == 0 && c.lru.Len() == 0 && c.expiry == nil
			c.mu.Unlock()
			if !empty {
				t.Fatal("renditionCueCache did not expire entries when idle")
			}
		})
	})

	t.Run("start cache", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := newRenditionStartCache(16)
			c.idleTime = 25 * time.Millisecond
			c.probe = func(context.Context, string, string) (time.Duration, error) {
				return 2 * time.Second, nil
			}

			idx := &embeddedsub.Index{Size: 100, ModTime: time.Unix(10, 0)}
			got, err := c.get(t.Context(), "ffmpeg", "/media/movie.mkv", idx)
			if err != nil || got != 2*time.Second {
				t.Fatalf("get = %v, %v, want 2s", got, err)
			}

			time.Sleep(30 * time.Millisecond) //nolint:forbidigo // synctest fake clock.
			synctest.Wait()
			c.mu.Lock()
			empty := len(c.times) == 0 && c.expiry == nil
			c.mu.Unlock()
			if !empty {
				t.Fatal("renditionStartCache did not expire entries when idle")
			}
		})
	})
}
