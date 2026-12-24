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
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// copyFragmentTimelineManifest has three variable-length copy fragments from
// media sequence 9.
const copyFragmentTimelineManifest = "#EXTM3U\n" +
	"#EXT-X-VERSION:7\n" +
	"#EXT-X-TARGETDURATION:3\n" +
	"#EXT-X-MEDIA-SEQUENCE:9\n" +
	"#EXT-X-MAP:URI=\"init.mp4\"\n" +
	"#EXTINF:2.669000,\n" +
	"seg_00009.m4s\n" +
	"#EXTINF:1.669000,\n" +
	"seg_00010.m4s\n" +
	"#EXTINF:1.668000,\n" +
	"seg_00011.m4s\n"

// writeManifestFixture writes stream.m3u8 into dir, plus a one-byte file for
// each named segment so startupFilesReady passes.
func writeManifestFixture(t *testing.T, dir, manifest string, files ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "stream.m3u8"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func TestBuildPlaybackManifest_AdvancedCopyGenerationKeepsHistoricalRemountPosition(t *testing.T) {
	tempDir := t.TempDir()
	const producedSegments = 160
	lines := []string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-TARGETDURATION:2",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-INDEPENDENT-SEGMENTS",
		"#EXT-X-MAP:URI=\"init.mp4\"",
	}
	for i := range producedSegments {
		lines = append(lines, "#EXTINF:2.000000,", fmt.Sprintf("seg_%05d.m4s", i))
	}
	lines = append(lines, "")
	manifestPath := filepath.Join(tempDir, "stream.m3u8")
	writeManifestFixture(t, tempDir, strings.Join(lines, "\n"), "init.mp4", "seg_00000.m4s", "seg_00001.m4s")

	session := &TranscodeSession{
		outputDir: tempDir,
		opts: TranscodeOpts{
			TargetCodecVideo: "copy",
			TargetCodecAudio: "aac",
			SegmentDuration:  2,
			TotalDuration:    6_519,
		},
	}
	got, err := session.BuildPlaybackManifest("segment/", "token=test")
	if err != nil {
		t.Fatalf("BuildPlaybackManifest: %v", err)
	}
	text := string(got)
	for _, want := range []string{
		"#EXT-X-PLAYLIST-TYPE:EVENT",
		"#EXT-X-START:TIME-OFFSET=0.001,PRECISE=YES",
		"segment/seg_00025.m4s?token=test",
		"segment/seg_00159.m4s?token=test",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("advanced manifest missing %q:\n%s", want, text)
		}
	}
	timeline, err := parseManifestTimeline(got)
	if err != nil {
		t.Fatalf("parse advanced manifest: %v", err)
	}
	// A 51-second remount belongs to historical segment 25, not the produced
	// edge at segment 159. The stable origin lets Media3 apply that seek after
	// rebuilding its MediaSource instead of projecting the default to the edge.
	historical := timeline.entries[int(51/2)]
	if historical.number != 25 || historical.number >= timeline.entries[len(timeline.entries)-1].number {
		t.Fatalf("historical remount segment = %d, produced edge = %d", historical.number, timeline.entries[len(timeline.entries)-1].number)
	}

	// Manifest stabilization is a pure presentation rewrite: when FFmpeg adds
	// the next segment, cadence advances by exactly one and the same stable tags
	// remain without duplication.
	lines = append(lines[:len(lines)-1], "#EXTINF:2.000000,", "seg_00160.m4s", "")
	if err := os.WriteFile(manifestPath, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatalf("advance manifest: %v", err)
	}
	advanced, err := session.BuildPlaybackManifest("segment/", "token=test")
	if err != nil {
		t.Fatalf("BuildPlaybackManifest after cadence advance: %v", err)
	}
	advancedTimeline, err := parseManifestTimeline(advanced)
	if err != nil {
		t.Fatalf("parse advanced cadence: %v", err)
	}
	if len(advancedTimeline.entries) != len(timeline.entries)+1 || advancedTimeline.entries[len(advancedTimeline.entries)-1].number != 160 {
		t.Fatalf("advanced cadence = %d entries ending at %d", len(advancedTimeline.entries), advancedTimeline.entries[len(advancedTimeline.entries)-1].number)
	}
	if strings.Count(string(advanced), "#EXT-X-PLAYLIST-TYPE:EVENT") != 1 || strings.Count(string(advanced), "#EXT-X-START:") != 1 {
		t.Fatalf("stable tags duplicated after manifest advance:\n%s", advanced)
	}
}

// TestLongTitlePlaylistsCarryTheSignedQueryOnce renders each path that builds
// or rewrites a v3 media playlist, for a client that negotiated
// hls_variable_substitution_v1, and checks a four-hour title stays well under
// the 4 MiB a Roku player accepts while every segment URI resolves to exactly
// the URL the literal form names. The query is the size of a transcode's
// signed stream token (about 1.7 KB). A growing EVENT playlist must use the
// substituted form from its first fetch, even when the final duration is
// unknown, so its form never changes while it grows.
func TestLongTitlePlaylistsCarryTheSignedQueryOnce(t *testing.T) {
	const (
		fourHours = 4 * 60 * 60.0
		maxBytes  = 1 << 20
	)
	rawQuery := "st=" + strings.Repeat("eyJzaWQiOi", 165)
	encoded := TranscodeOpts{TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TotalDuration: fourHours, HLSVariableSubstitution: true}
	copyOpts := TranscodeOpts{TargetCodecVideo: "copy", TargetCodecAudio: "copy", SegmentDuration: 2, TotalDuration: fourHours, KeyframePlaylist: true, HLSVariableSubstitution: true}
	growing := copyOpts
	growing.TotalDuration = 0
	ext := hlsSegmentExtension(copyOpts)

	tests := []struct {
		name   string
		render func(t *testing.T) []byte
		want   []string
	}{
		{
			name: "encoded transcode, synthetic VOD",
			render: func(t *testing.T) []byte {
				return buildManifestForTest(t, &TranscodeSession{opts: encoded}, rawQuery)
			},
			want: literalSegmentURIs(7200, "segment/", ".ts", "?"+rawQuery, false),
		},
		{
			// A quote cannot sit in a definition's quoted-string value.
			name: "encoded transcode, query with a double quote",
			render: func(t *testing.T) []byte {
				return buildManifestForTest(t, &TranscodeSession{opts: encoded}, rawQuery+`&x="`)
			},
			want: literalSegmentURIs(7200, "segment/", ".ts", "?"+rawQuery+"&x=%22", false),
		},

		{
			name: "node playlist relayed by the API",
			render: func(t *testing.T) []byte {
				node := relayedNodePlaylist(t, ffmpegPlaylistFixture(7200, ext, true))
				manifest, err := AppendManifestQueryParamWithSubstitution(node, "st", strings.TrimPrefix(rawQuery, "st="))
				if err != nil {
					t.Fatal(err)
				}
				return manifest
			},
			want: literalSegmentURIs(7200, "segment/", ext, "?"+rawQuery, true),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manifest := tt.render(t)
			if len(manifest) >= maxBytes {
				t.Fatalf("playlist is %d bytes, want under %d", len(manifest), maxBytes)
			}
			if !bytes.Contains(manifest, []byte("#EXT-X-DEFINE:")) {
				t.Fatal("playlist carries no variable definition")
			}
			got := resolvePlaylistURIs(t, string(manifest))
			if len(got) != len(tt.want) {
				t.Fatalf("playlist resolves %d URIs, want %d", len(got), len(tt.want))
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("URI %d resolves to %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func realPlaylistSession(t *testing.T, opts TranscodeOpts, playlist string) *TranscodeSession {
	t.Helper()
	dir := t.TempDir()
	writeManifestFixture(t, dir, playlist)
	return &TranscodeSession{outputDir: dir, opts: opts}
}

// TestPlaylistsStayLiteralWithoutSubstitutionFeature pins the playlists the
// server builds or rewrites for a client that did not negotiate
// hls_variable_substitution_v1 (AetherEngine on Apple platforms parses them
// itself, and the webOS and Tizen AVPlay native players do not resolve
// EXT-X-DEFINE): however long the title, every URI keeps the literal query,
// byte for byte.
func TestPlaylistsStayLiteralWithoutSubstitutionFeature(t *testing.T) {
	token := strings.Repeat("eyJzaWQiOi", 165)
	opts := TranscodeOpts{TargetCodecVideo: "copy", TargetCodecAudio: "copy", SegmentDuration: 2, TotalDuration: 4 * 60 * 60}
	ext := hlsSegmentExtension(opts)

	encoded := TranscodeOpts{TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TotalDuration: 4 * 60 * 60}
	keyframeOpts := opts
	keyframeOpts.KeyframePlaylist = true
	for name, session := range map[string]*TranscodeSession{
		"encoded transcode, synthetic VOD":       {opts: encoded},
		"copy remux, complete keyframe playlist": {opts: keyframeOpts, copyPlan: &copySegmentPlan{durations: slices.Repeat([]float64{2.002}, 7200)}},
	} {
		manifest := buildManifestForTest(t, session, "st="+token)
		if bytes.Contains(manifest, []byte("#EXT-X-DEFINE")) || bytes.Contains(manifest, []byte("#EXT-X-VERSION:8")) {
			t.Fatalf("%s: playlist uses EXT-X-DEFINE without the feature", name)
		}
		if got := bytes.Count(manifest, []byte("?st="+token+"\n")); got != 7200 {
			t.Fatalf("%s: %d segment URIs carry the literal query, want 7200", name, got)
		}
	}
	fixture := ffmpegPlaylistFixture(7200, ext, true)
	literal := func(playlist, prefix, suffix string) string {
		lines := strings.Split(playlist, "\n")
		for i, line := range lines {
			switch {
			case strings.HasPrefix(line, "#EXT-X-MAP:URI=\""):
				lines[i] = `#EXT-X-MAP:URI="` + prefix + strings.TrimSuffix(strings.TrimPrefix(line, `#EXT-X-MAP:URI="`), `"`) + suffix + `"`
			case line != "" && line[0] != '#':
				lines[i] = prefix + line + suffix
			}
		}
		return strings.Join(lines, "\n")
	}

	event := buildManifestForTest(t, realPlaylistSession(t, opts, fixture), "st="+token)
	if want := literal(string(stabilizeCopyHLSRemountTimeline([]byte(fixture), opts)), "segment/", "?st="+token); string(event) != want {
		t.Fatal("copy EVENT playlist differs from the literal form")
	}
	relayed, err := AppendManifestQueryParam(relayedNodePlaylist(t, fixture), "st", token)
	if err != nil {
		t.Fatal(err)
	}
	if want := literal(fixture, "segment/", "?st="+token); string(relayed) != want {
		t.Fatal("relayed node playlist differs from the literal form")
	}
}

// literalSegmentURIs lists a playlist's URIs as the literal form names them.
func literalSegmentURIs(n int, prefix, ext, suffix string, init bool) []string {
	uris := make([]string, 0, n+1)
	if init {
		uris = append(uris, prefix+"init.mp4"+suffix)
	}
	for i := range n {
		uris = append(uris, fmt.Sprintf("%sseg_%05d%s%s", prefix, i, ext, suffix))
	}
	return uris
}

func buildManifestForTest(t *testing.T, session *TranscodeSession, rawQuery string) []byte {
	t.Helper()
	manifest, err := session.BuildPlaybackManifest("segment/", rawQuery)
	if err != nil {
		t.Fatalf("BuildPlaybackManifest: %v", err)
	}
	return manifest
}

// ffmpegPlaylistFixture is FFmpeg's fMP4 copy playlist after n segments.
func ffmpegPlaylistFixture(n int, ext string, ended bool) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-MAP:URI=\"init.mp4\"\n")
	for i := range n {
		fmt.Fprintf(&b, "#EXTINF:2.002000,\nseg_%05d%s\n", i, ext)
	}
	if ended {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return b.String()
}

// relayedNodePlaylist is what a transcode node serves the API's relay for a
// request without a query: FFmpeg's playlist under segment/.
func relayedNodePlaylist(t *testing.T, playlist string) []byte {
	t.Helper()
	manifest, err := RewriteManifestPaths([]byte(playlist), "segment/", "")
	if err != nil {
		t.Fatalf("RewriteManifestPaths: %v", err)
	}
	return manifest
}

var (
	playlistDefinePattern    = regexp.MustCompile(`^#EXT-X-DEFINE:NAME="([A-Za-z0-9_-]+)",VALUE="([^"]*)"$`)
	playlistReferencePattern = regexp.MustCompile(`\{\$([A-Za-z0-9_-]+)\}`)
	playlistMapURIPattern    = regexp.MustCompile(`URI="([^"]*)"`)
)

// resolvePlaylistURIs returns a media playlist's init and segment URIs after
// HLS variable substitution, failing on a definition that precedes protocol
// version 8, a duplicate definition, or an undefined reference.
func resolvePlaylistURIs(t *testing.T, manifest string) []string {
	t.Helper()
	version := 1
	vars := map[string]string{}
	var uris []string
	for line := range strings.SplitSeq(manifest, "\n") {
		var uri string
		switch {
		case strings.HasPrefix(line, "#EXT-X-VERSION:"):
			version, _ = strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-VERSION:"))
			continue
		case strings.HasPrefix(line, "#EXT-X-DEFINE:"):
			m := playlistDefinePattern.FindStringSubmatch(line)
			if m == nil || version < 8 {
				t.Fatalf("invalid definition %.80q at protocol version %d", line, version)
			}
			if _, dup := vars[m[1]]; dup {
				t.Fatalf("variable %q defined twice", m[1])
			}
			vars[m[1]] = m[2]
			continue
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			m := playlistMapURIPattern.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("map without URI: %q", line)
			}
			uri = m[1]
		case line == "" || line[0] == '#':
			continue
		default:
			uri = line
		}
		uris = append(uris, playlistReferencePattern.ReplaceAllStringFunc(uri, func(ref string) string {
			value, ok := vars[ref[2:len(ref)-1]]
			if !ok {
				t.Fatalf("undefined variable reference %q", ref)
			}
			return value
		}))
	}
	return uris
}

// TestLongestTitleRefusesOnlyAnOversizedQuery: a query within
// maxManifestQueryBytes still adds up to 800 MB on the longest title for a
// client that gets it on every URI, so the playlist is refused instead of
// built. The largest real query fits there, and a client that gets the query
// once through EXT-X-DEFINE is never refused for a size it doesn't receive.
func TestLongestTitleRefusesOnlyAnOversizedQuery(t *testing.T) {
	const segments = maxSyntheticManifestSegments
	oversized := "token=" + strings.Repeat("a", 16_000)
	session := &TranscodeSession{opts: TranscodeOpts{TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TotalDuration: 2 * segments}}
	if manifest, err := session.BuildPlaybackManifest("segment/", oversized); !errors.Is(err, ErrManifestQueryTooLong) {
		t.Errorf("oversized query = %d bytes, %v; want ErrManifestQueryTooLong", len(manifest), err)
	}
	// A stream token with every claim set and a 400-byte media path. Only the
	// size is worked out: the playlist itself would be 128 MB.
	if _, _, _, err := syntheticManifestQuery(segments, "st="+strings.Repeat("a", 2_500), false); err != nil {
		t.Errorf("largest real query: %v", err)
	}
	session.opts.HLSVariableSubstitution = true
	if _, err := session.BuildPlaybackManifest("segment/", oversized); err != nil {
		t.Errorf("oversized query carried once: %v", err)
	}
}

func TestBuildSourceAlignedPlaybackManifestAnchorsSeekedRealPlaylist(t *testing.T) {
	tempDir := t.TempDir()
	manifest := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:3",
		"#EXT-X-TARGETDURATION:2",
		"#EXT-X-MEDIA-SEQUENCE:8",
		"#EXTINF:2.000000,",
		"seg_00008.ts",
		"#EXTINF:2.000000,",
		"seg_00009.ts",
		"",
	}, "\n")
	writeManifestFixture(t, tempDir, manifest)

	session := &TranscodeSession{
		outputDir: tempDir,
		opts: TranscodeOpts{
			TargetCodecVideo:   "h264",
			TargetCodecAudio:   "aac",
			SegmentDuration:    2,
			TotalDuration:      1_000_000,
			SeekSeconds:        17.3,
			StartSegmentNumber: 8,
		},
	}

	got, err := session.BuildSourceAlignedPlaybackManifest("segment/", "source_timeline=1")
	if err != nil {
		t.Fatalf("BuildSourceAlignedPlaybackManifest: %v", err)
	}
	text := string(got)
	for _, want := range []string{
		"#EXT-X-VERSION:8",
		"#EXT-X-TARGETDURATION:3",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-GAP\n#EXTINF:2.162500,\nsegment/source_timeline_gap.ts?source_timeline=1",
		"segment/seg_00008.ts?source_timeline=1",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("source-aligned manifest missing %q:\n%s", want, text)
		}
	}
	if gap := strings.Index(text, "source_timeline_gap.ts"); gap < 0 || gap > strings.Index(text, "seg_00008.ts") {
		t.Fatalf("timeline gap must precede the first real segment:\n%s", text)
	}
	if count := strings.Count(text, "#EXT-X-GAP"); count != 8 {
		t.Fatalf("timeline gap count = %d, want 8:\n%s", count, text)
	}
}

func TestTranscodeSession_SegmentStartTimeUsesManifestTimeline(t *testing.T) {
	tempDir := t.TempDir()
	writeManifestFixture(t, tempDir, copyFragmentTimelineManifest)

	session := &TranscodeSession{
		outputDir: tempDir,
		opts: TranscodeOpts{
			SeekSeconds:      18.261,
			TargetCodecVideo: "copy",
		},
	}

	tests := []struct {
		segment int
		want    float64
	}{
		{segment: 9, want: 18.261},
		{segment: 10, want: 20.93},
		{segment: 11, want: 22.599},
	}

	for _, tc := range tests {
		got, ok, err := session.SegmentStartTime(tc.segment)
		if err != nil {
			t.Fatalf("SegmentStartTime(%d): %v", tc.segment, err)
		}
		if !ok {
			t.Fatalf("SegmentStartTime(%d) reported segment missing", tc.segment)
		}
		if math.Abs(got-tc.want) > 0.0001 {
			t.Fatalf("SegmentStartTime(%d) = %.6f, want %.6f", tc.segment, got, tc.want)
		}
	}

	if _, ok, err := session.SegmentStartTime(12); err != nil {
		t.Fatalf("SegmentStartTime(12): %v", err)
	} else if ok {
		t.Fatal("SegmentStartTime(12) should report missing segment")
	}
}

func TestResolveSegmentRecoveryTarget_CopyMapsActualAnchorToManifestNumber(t *testing.T) {
	tests := []struct {
		name             string
		anchorMillis     int
		wantStartSegment int
		wantOrigin       float64
	}{
		{name: "Matroska pre-roll uses preceding manifest slot", anchorMillis: 18000, wantStartSegment: 9, wantOrigin: 18},
		{name: "MP4 exact seek keeps requested manifest slot", anchorMillis: 20669, wantStartSegment: 10, wantOrigin: 20.669},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			writeManifestFixture(t, tempDir, copyFragmentTimelineManifest)
			ffmpegPath := filepath.Join(tempDir, "ffmpeg")
			probe := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '#tb 0: 1/1000'\nprintf '%%s\\n' '0, %d, %d, 41, 1024, 0x12345678'\n", tt.anchorMillis, tt.anchorMillis)
			if err := os.WriteFile(ffmpegPath, []byte(probe), 0o755); err != nil {
				t.Fatalf("write fake ffmpeg: %v", err)
			}

			session := &TranscodeSession{
				outputDir: tempDir,
				opts: TranscodeOpts{
					InputPath:              "/media/movie.mkv",
					FFmpegPath:             ffmpegPath,
					SeekSeconds:            18.261,
					StreamOriginSeconds:    18,
					CopySeekAnchorResolved: true,
					TargetCodecVideo:       "copy",
					SegmentDuration:        2,
					StartSegmentNumber:     9,
				},
			}

			target, ok, err := session.ResolveSegmentRecoveryTarget(context.Background(), 10)
			if err != nil {
				t.Fatalf("ResolveSegmentRecoveryTarget: %v", err)
			}
			if !ok {
				t.Fatal("ResolveSegmentRecoveryTarget returned ok=false")
			}
			if math.Abs(target.SeekSeconds-20.669) > 0.0001 {
				t.Fatalf("SeekSeconds = %.6f, want 20.669", target.SeekSeconds)
			}
			if target.StartSegmentNumber != tt.wantStartSegment {
				t.Fatalf("StartSegmentNumber = %d, want %d", target.StartSegmentNumber, tt.wantStartSegment)
			}
			if math.Abs(target.StreamOriginSeconds-tt.wantOrigin) > 0.0001 || !target.CopySeekAnchorResolved {
				t.Fatalf("copy anchor = %.6f resolved=%v, want %.6f resolved=true", target.StreamOriginSeconds, target.CopySeekAnchorResolved, tt.wantOrigin)
			}
		})
	}
}

func noRestart(t *testing.T, d SegmentRecoveryDecision) {
	t.Helper()
	if d.RestartOnTimeout {
		t.Fatal("RestartOnTimeout = true, want false")
	}
}

func waitsWithoutRestart(t *testing.T, d SegmentRecoveryDecision) {
	t.Helper()
	if d.WaitTimeout != 12*time.Second {
		t.Fatalf("WaitTimeout = %s, want 12s", d.WaitTimeout)
	}
	noRestart(t, d)
}

// producedRun writes FFmpeg's playlist and segments first..last, the newest
// written age before now and each interval after the one before.
func producedRun(first, last int, interval, age time.Duration) func(*testing.T, string, time.Time) {
	return func(t *testing.T, dir string, now time.Time) {
		writeManifestRange(t, dir, first, last, ".ts")
		for n := first; n <= last; n++ {
			writeSegmentFile(t, dir, fmt.Sprintf("seg_%05d.ts", n), []byte("x"), now.Add(-age-time.Duration(last-n)*interval))
		}
	}
}

var segmentRecoveryDecisionCases = []struct {
	name                 string
	setup                func(t *testing.T, dir string, now time.Time)
	codec                string
	running, restarting  bool
	lastRequestedSegment int
	startSegment         int
	// requestFrontier is the highest segment previously requested. waiting
	// lists registered requests, including the current one for duplicate checks.
	requestFrontier int
	waiting         []int
	// restartStart is where the restart under way starts FFmpeg.
	restartStart int
	request      int
	wantWait     bool
	wantReason   string
	check        func(*testing.T, SegmentRecoveryDecision)
}{
	{
		name: "waits for fresh next segment",
		setup: func(t *testing.T, dir string, now time.Time) {
			writeManifestRange(t, dir, 224, 227, ".ts")
			writeSegmentFile(t, dir, "seg_00224.ts", []byte("x"), now.Add(-2*time.Second))
			writeSegmentFile(t, dir, "seg_00225.ts", []byte("x"), now.Add(-time.Second))
			writeSegmentFile(t, dir, "seg_00226.ts", nil, now)
		},
		running: true, lastRequestedSegment: 225, startSegment: 224, request: 226,
		wantWait: true, wantReason: "near_produced_head",
		check: func(t *testing.T, d SegmentRecoveryDecision) {
			waitsWithoutRestart(t, d)
			if p := d.Progress; p.ProducedHead != 225 || !p.HasManifest {
				t.Fatalf("progress = %+v, want ready files ending at 225 with a manifest", p)
			}
		},
	},
	{
		name:    "uses longer wait for startup segment",
		running: true, startSegment: 0, request: 0,
		wantWait: true, wantReason: "startup_manifest_not_ready",
		check: waitsWithoutRestart,
	},
	{
		name:    "restarts for a forward seek when the first segment is stale and rate is unknown",
		setup:   producedRun(41, 41, 7*time.Second, 6*time.Second),
		running: true, startSegment: 41, requestFrontier: 41, request: 44,
		wantReason: "request_beyond_produced_window",
	},

	{
		name:    "waits for a repeated request while a slow encode keeps pace",
		setup:   producedRun(0, 3, 7*time.Second, 6*time.Second),
		running: true, waiting: []int{4}, request: 4,
		wantWait: true, wantReason: "near_produced_head", check: waitsWithoutRestart,
	},
	{
		name: "restarts when produced output is stale",
		setup: func(t *testing.T, dir string, now time.Time) {
			writeManifestRange(t, dir, 224, 226, ".ts")
			writeSegmentFile(t, dir, "seg_00224.ts", []byte("x"), now.Add(-12*time.Second))
			writeSegmentFile(t, dir, "seg_00225.ts", []byte("x"), now.Add(-10*time.Second))
		},
		running: true, lastRequestedSegment: 225, startSegment: 224, request: 226,
		wantReason: "produced_output_stale",
		check: func(t *testing.T, d SegmentRecoveryDecision) {
			if !d.RestartOnTimeout {
				t.Fatal("RestartOnTimeout = false, want true")
			}
		},
	},
	{
		name: "does not use stale request history as produced head",
		setup: func(t *testing.T, dir string, now time.Time) {
			writeManifestRange(t, dir, 833, 833, ".ts")
			writeSegmentFile(t, dir, "seg_00833.ts", []byte("x"), now.Add(-time.Second))
		},
		running: true, lastRequestedSegment: 2446, startSegment: 833, request: 1597,
		wantReason: "request_beyond_produced_window",
		check: func(t *testing.T, d SegmentRecoveryDecision) {
			if d.Progress.ProducedHead != 833 {
				t.Fatalf("ProducedHead = %d, want 833", d.Progress.ProducedHead)
			}
		},
	},
	// Half of issue #243's seek-freeze: while a restart is already in
	// flight, a concurrent segment request must WAIT for the restart's
	// output rather than trigger another restart. Without this, pipelined
	// HLS segment requests spawn dueling ffmpeg restarts that keep
	// preempting the segment the player is blocked on. A timed-out wait
	// must re-decide, not blindly restart.
	{
		name:       "waits while restarting",
		restarting: true, startSegment: 0, request: 10,
		wantWait: true, wantReason: "transcode_restarting",
		check: noRestart,
	},
	// A player sent this request with the one that restarted FFmpeg, but it
	// arrived later and the new run starts past it: it restarts FFmpeg
	// lower once that restart is done, rather than wait for a segment no
	// run writes.
	{
		name:       "restarts below the restart under way",
		restarting: true, restartStart: 14, request: 12,
		wantReason: "below_restart_start",
	},
	// A player fetching in order over parallel connections (Roku keeps up
	// to five requests open) asks past the two-segment window when the
	// encoder is behind it. Restarting FFmpeg at the farthest request
	// strands the nearer ones, so it waits.
	{
		name:    "waits behind a waiting request however slow the encoder",
		setup:   producedRun(0, 11, 3*time.Second, 0),
		running: true, requestFrontier: 15, waiting: []int{12, 13, 15}, request: 17,
		wantWait: true, wantReason: "parallel_prefetch", check: waitsWithoutRestart,
	},
	{
		name:    "restarts for a seek past the player's fetch",
		setup:   producedRun(0, 11, time.Second, 0),
		running: true, requestFrontier: 13, request: 40,
		wantReason: "request_beyond_produced_window",
	},

	{
		name:  "copy video keeps the two-segment window",
		setup: producedRun(0, 11, time.Second, 0),
		codec: "copy", running: true, requestFrontier: 13, request: 14,
		wantReason: "request_beyond_produced_window",
	},
}

func TestSegmentRecoveryDecision(t *testing.T) {
	for _, tt := range segmentRecoveryDecisionCases {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Now()
			if tt.setup != nil {
				tt.setup(t, dir, now)
			}
			codec := tt.codec
			if codec == "" {
				codec = "h264"
			}
			session := &TranscodeSession{
				outputDir:            dir,
				running:              tt.running,
				lastRequestedSegment: tt.lastRequestedSegment,
				requestFrontier:      tt.requestFrontier,
				opts: TranscodeOpts{
					TargetCodecVideo:   codec,
					CopyVideoMPEGTS:    codec == "copy",
					SegmentDuration:    2,
					StartSegmentNumber: tt.startSegment,
				},
			}
			for _, n := range tt.waiting {
				t.Cleanup(session.awaitSegment(n))
			}
			if tt.restarting {
				session.restarting = &restartFlight{done: make(chan struct{}), startSegment: tt.restartStart}
			}

			decision := session.SegmentRecoveryDecision(tt.request, now)
			if decision.Wait != tt.wantWait {
				t.Fatalf("Wait = %v, want %v (reason=%s)", decision.Wait, tt.wantWait, decision.Reason)
			}
			if decision.Reason != tt.wantReason {
				t.Fatalf("Reason = %q, want %s", decision.Reason, tt.wantReason)
			}
			if tt.check != nil {
				tt.check(t, decision)
			}
		})
	}
}

// fakeFFmpegSession is an encoded transcode of a 160 s file whose FFmpeg is
// a shell script: each run writes segments 72-74 when writeSegments is set,
// prints stderr and exits with exitCode.
func fakeFFmpegSession(t *testing.T, codec string, writeSegments bool, stderr string, exitCode int) *TranscodeSession {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(t.TempDir(), "ffmpeg")
	ext := hlsSegmentExtension(TranscodeOpts{TargetCodecVideo: codec})
	body := "#!/bin/sh\n"
	if writeSegments {
		body += "for n in 72 73 74; do printf x > seg_000$n" + ext + "; done\n" +
			"printf '#EXTM3U\\n#EXT-X-TARGETDURATION:2\\n#EXT-X-MEDIA-SEQUENCE:72\\n" +
			"#EXTINF:2.0,\\nseg_00072" + ext + "\\n#EXTINF:2.0,\\nseg_00073" + ext + "\\n#EXTINF:1.5,\\nseg_00074" + ext + "\\n#EXT-X-ENDLIST\\n' > stream.m3u8\n"
	}
	body += fmt.Sprintf("echo '%s' >&2\nexit %d\n", stderr, exitCode)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &TranscodeSession{
		outputDir: dir,
		opts: TranscodeOpts{
			SessionID:        "sess-eof",
			FFmpegPath:       script,
			OutputDir:        dir,
			TargetCodecVideo: codec,
			SegmentDuration:  2,
			TotalDuration:    160,
		},
	}
	t.Cleanup(func() {
		s.StopThrottler()
		_ = s.Close()
	})
	return s
}

// runFakeFFmpeg restarts s at segment and waits for its FFmpeg to exit.
func runFakeFFmpeg(t *testing.T, s *TranscodeSession, segment int) {
	t.Helper()
	if err := s.Restart(context.Background(), float64(segment*2), segment); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("fake FFmpeg did not exit")
	}
}

// A file whose container outlasts its streams lists segments FFmpeg never
// writes. FFmpeg finishing the input cleanly is the end of the stream: a
// request past its last segment must end playback rather than seek-restart
// FFmpeg past the end, which writes nothing and is requested again. A
// failed FFmpeg is a crash and still restarts, and so is one that exits 0
// after its input failed (a source read cut short), which ends its output
// early. Copy-video serves FFmpeg's own playlist, whose segments a seek
// re-cuts, and another audio track can run longer: neither uses the end.
func TestSegmentRecoveryAfterFFmpegExits(t *testing.T) {
	const demuxError = "[in#0/matroska,webm @ 0x1] Error during demuxing: Input/output error"
	for _, tt := range []struct {
		name        string
		codec       string
		exitCode    int
		stderr      string
		restarting  bool
		switchAudio bool
		request     int
		wantEnd     bool
		wantReason  string
	}{
		{"clean exit ends the stream past its last segment", "h264", 0, "", false, false, 75, true, "past_end_of_stream"},
		{"clean exit still restarts before its first segment", "h264", 0, "", false, false, 10, false, "transcode_not_running"},
		{"failed exit restarts past its last segment", "h264", 1, "", false, false, 75, false, "transcode_not_running"},
		{"exit after a demux error restarts past its last segment", "h264", 0, demuxError, false, false, 75, false, "transcode_not_running"},
		{"another audio track restarts past the end", "h264", 0, "", false, true, 75, false, "transcode_not_running"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := fakeFFmpegSession(t, tt.codec, true, tt.stderr, tt.exitCode)
			runFakeFFmpeg(t, s, 72)
			if tt.switchAudio {
				s.SetAudioTrackIndex(1)
			}
			if tt.restarting {
				// A backward seek's restart is in flight for another request.
				s.mu.Lock()
				s.restarting = &restartFlight{}
				s.mu.Unlock()
				t.Cleanup(func() {
					s.mu.Lock()
					s.restarting = nil
					s.mu.Unlock()
				})
			}

			decision := s.SegmentRecoveryDecision(tt.request, time.Now())
			if decision.Reason != tt.wantReason {
				t.Fatalf("Reason = %q, want %q", decision.Reason, tt.wantReason)
			}
			if decision.Wait {
				t.Fatalf("decision = %+v, want no wait", decision)
			}
			name := segmentFilename(tt.request, s.Opts())
			restarted := false
			_, err := OpenSegmentWithRecovery(context.Background(), s, name, SegmentRecoveryOptions{
				Restart: func(context.Context, int, time.Time) (SegmentRecoveryTarget, bool, error) {
					restarted = true
					return SegmentRecoveryTarget{}, false, nil
				},
			})
			if restarted == tt.wantEnd {
				t.Fatalf("restarted = %v, want a restart only when the stream has not ended", restarted)
			}
			rec := httptest.NewRecorder()
			served := s.ServePastEndOfStream(rec, name, err)
			if served != tt.wantEnd {
				t.Fatalf("ServePastEndOfStream(%d, %v) = %v, want %v", tt.request, err, served, tt.wantEnd)
			}
			if !served && !errors.Is(err, ErrSegmentNotFound) {
				t.Fatalf("err = %v, want ErrSegmentNotFound", err)
			}
			if served && (rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "video/mp2t" ||
				!bytes.Equal(rec.Body.Bytes(), genericTSProgramTables())) {
				t.Fatalf("end of stream = %d %q (% x), want 200 video/mp2t with a PAT and PMT", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes())
			}
			if end, ok := s.LearnedStreamEnd(); tt.wantEnd && (!ok || end.Seconds != 149.5 || end.PlannedSeconds != 160 || end.ReadSince.IsZero()) {
				t.Fatalf("LearnedStreamEnd() = %+v, %v; want 149.5 (the run from 144 s wrote 5.5 s), planned 160, read since the run started", end, ok)
			}
		})
	}
}

// A run that wrote nothing only shows that the media ends before the segment
// it started at. A seek straight into the tail learns the end that way, and
// the request answers the end of the stream rather than not found, which the
// player retries into another restart. Such a run never moves a known end
// later, and one that started at segment 0 shows nothing about the media.
// A request waiting on the restart lock checks the end again.
func TestEmptyRunsBoundTheStreamEnd(t *testing.T) {
	t.Run("a seek into the tail ends the stream", func(t *testing.T) {
		s := fakeFFmpegSession(t, "h264", false, "", 0)
		restarts := 0
		name := "seg_00076.ts"
		_, err := OpenSegmentWithRecovery(context.Background(), s, name, SegmentRecoveryOptions{
			Restart: func(ctx context.Context, segNum int, _ time.Time) (SegmentRecoveryTarget, bool, error) {
				restarts++
				return s.RestartSegmentSince(ctx, segNum, time.Time{})
			},
		})
		if restarts != 1 {
			t.Fatalf("restarts = %d, want 1", restarts)
		}
		rec := httptest.NewRecorder()
		if !s.ServePastEndOfStream(rec, name, err) || rec.Code != http.StatusOK {
			t.Fatalf("err = %v, answer %d; want the end of the stream", err, rec.Code)
		}
		if _, ok := s.LearnedStreamEnd(); ok {
			t.Fatal("LearnedStreamEnd() ok from a run that wrote nothing, want no seconds")
		}
		if _, _, err := s.RestartSegmentSince(context.Background(), 77, time.Time{}); !errors.Is(err, ErrPastEndOfStream) {
			t.Fatalf("RestartSegmentSince(77) = %v, want ErrPastEndOfStream without a restart", err)
		}
	})
}

type recordingWriteCloser struct {
	writes string
}

func (w *recordingWriteCloser) Write(p []byte) (int, error) {
	w.writes += string(p)
	return len(p), nil
}

func (w *recordingWriteCloser) Close() error {
	return nil
}

func writeManifestRange(t testing.TB, dir string, first int, last int, ext string) {
	t.Helper()

	lines := []string{
		"#EXTM3U",
		"#EXT-X-VERSION:3",
		"#EXT-X-TARGETDURATION:2",
		"#EXT-X-MEDIA-SEQUENCE:" + strconv.Itoa(first),
		"#EXT-X-INDEPENDENT-SEGMENTS",
	}
	for i := first; i <= last; i++ {
		lines = append(lines, "#EXTINF:2.000000,", fmt.Sprintf("seg_%05d%s", i, ext))
	}
	lines = append(lines, "")

	if err := os.WriteFile(filepath.Join(dir, "stream.m3u8"), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

func writeSegmentFile(t *testing.T, dir string, name string, data []byte, modTime time.Time) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatalf("write segment %s: %v", name, err)
	}
	if err := os.Chtimes(filepath.Join(dir, name), modTime, modTime); err != nil {
		t.Fatalf("chtimes segment %s: %v", name, err)
	}
}

func TestCleanStaleOutputForRestart_CopyToToneMapEncodeRemovesStaleOutput(t *testing.T) {
	tempDir := t.TempDir()

	files := map[string]bool{
		"something.txt": true,
		"init.mp4":      true,  // codec config is source-derived — survives
		"stream.m3u8":   false, // describes the copy stream — removed
		"seg_00005.m4s": true,  // before the restart point — survives
		"seg_00006.m4s": true,  // before the restart point — survives
		"seg_00007.m4s": false, // copy bitstream at/after restart — removed
		"seg_00120.m4s": false, // copy bitstream far ahead — removed
	}
	for name := range files {
		if err := os.WriteFile(filepath.Join(tempDir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	previous := TranscodeOpts{TargetCodecVideo: "copy", SegmentDuration: 2}
	next := TranscodeOpts{
		TargetCodecVideo: "h264",
		SegmentDuration:  2,
		HWAccel:          "qsv",
		ToneMapMode:      tonemap.ModeHardware,
		ToneMapFilter:    "tonemap_opencl",
	}

	session := &TranscodeSession{outputDir: tempDir, opts: previous}

	if !session.cleanStaleOutputForRestart(previous, next, 7) {
		t.Fatal("cleanStaleOutputForRestart = false, want true for a copy -> tone-map restart")
	}

	for name, shouldExist := range files {
		_, err := os.Stat(filepath.Join(tempDir, name))
		if exists := err == nil; exists != shouldExist {
			if shouldExist {
				t.Errorf("expected %s to survive cleanup, but it was removed", name)
			} else {
				t.Errorf("expected %s to be removed, but it still exists", name)
			}
		}
	}
}
