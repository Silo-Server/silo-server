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
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func TestStartupSegmentRequirementScopesFastHardwareWindowsToFreshGenerations(t *testing.T) {
	bitmap := TranscodeOpts{
		TargetCodecVideo:   "h264",
		SubtitleBurnIn:     true,
		SubtitleTrackIndex: 0,
		SubtitleCodec:      "hdmv_pgs_subtitle",
		FastStart:          true,
	}
	tests := []struct {
		name string
		opts TranscodeOpts
		want int
	}{
		{name: "fresh hardware bitmap burn in", opts: func() TranscodeOpts { o := bitmap; o.HWAccel = transcodeHWQSV; return o }(), want: 1},
		{name: "CPU bitmap burn in", opts: func() TranscodeOpts { o := bitmap; o.HWAccel = HWAccelNone; return o }(), want: 2},
		{name: "reconstructed hardware bitmap burn in", opts: func() TranscodeOpts { o := bitmap; o.HWAccel = transcodeHWQSV; o.FastStart = false; return o }(), want: 3},
		{name: "ordinary fresh hardware transcode", opts: TranscodeOpts{TargetCodecVideo: "h264", HWAccel: transcodeHWQSV, FastStart: true}, want: 1},
		{name: "ordinary hardware restart", opts: TranscodeOpts{TargetCodecVideo: "h264", HWAccel: transcodeHWQSV, FastStart: false}, want: 3},
		{name: "ordinary CPU transcode", opts: TranscodeOpts{TargetCodecVideo: "h264", HWAccel: HWAccelNone, FastStart: true}, want: 2},
		{name: "GPU tone map with a CPU encoder", opts: TranscodeOpts{TargetCodecVideo: "h264", HWAccel: transcodeHWQSV, EncoderHWAccel: HWAccelNone, FastStart: true}, want: 2},
		{name: "unknown backend falls back to CPU", opts: TranscodeOpts{TargetCodecVideo: "h264", HWAccel: "stale-backend", FastStart: true}, want: 2},
		{name: "copy video", opts: TranscodeOpts{TargetCodecVideo: "copy", HWAccel: transcodeHWQSV, FastStart: true}, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := startupSegmentRequirement(tt.opts); got != tt.want {
				t.Fatalf("startupSegmentRequirement() = %d, want %d", got, tt.want)
			}
		})
	}
}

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

// A wakeup should find complete output immediately. If the playlist
// arrives before its media, the original poll must still run on time.
func TestCopyPlaylistWakeup(t *testing.T) {
	for _, tc := range []struct {
		generation       bool
		mediaAt, readyAt time.Duration
	}{
		{false, 7 * time.Millisecond, 8 * time.Millisecond}, // ordinary playlist request
		{true, 7 * time.Millisecond, 8 * time.Millisecond},  // startup checks this generation
		{true, 9 * time.Millisecond, 10 * time.Millisecond}, // a regular poll finds the segment
	} {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			hint := make(chan struct{}, 1)
			s := &TranscodeSession{
				outputDir: dir, running: true, firstPlaylist: hint,
				opts: TranscodeOpts{TargetCodecVideo: "copy", FastStart: true},
			}
			start := time.Now()
			done := make(chan error, 1)
			wait := s.WaitForManifestContext
			if tc.generation {
				wait = s.WaitForGenerationManifestContext
			}
			go func() {
				_, err := wait(t.Context(), 11*time.Millisecond)
				done <- err
			}()
			synctest.Wait()
			writeManifestFixture(t, dir, copyFragmentTimelineManifest, "init.mp4")
			time.AfterFunc(8*time.Millisecond, func() { hint <- struct{}{} })
			select {
			case err := <-done:
				t.Fatalf("completed before media: %v", err)
			case <-time.After(tc.mediaAt):
			}
			if err := os.WriteFile(filepath.Join(dir, "seg_00009.m4s"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := time.Since(start); got != tc.readyAt {
				t.Fatalf("media at %v: wait took %v, want %v", tc.mediaAt, got, tc.readyAt)
			}
		})
	}
}

// A fast remux can publish after the first poll, with less than a whole
// interval left on the request. Wait for the actual media file.
func TestCopyManifestFindsMediaInTheSecondInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s := &TranscodeSession{outputDir: dir, running: true, opts: TranscodeOpts{TargetCodecVideo: "copy"}}
		writeManifestFixture(t, dir, copyFragmentTimelineManifest, "init.mp4")
		done := make(chan error, 1)
		go func() {
			_, err := s.WaitForGenerationManifestContext(t.Context(), 19*time.Millisecond)
			done <- err
		}()
		select {
		case err := <-done:
			t.Fatalf("ready without a segment: %v", err)
		case <-time.After(11 * time.Millisecond):
		}
		if err := os.WriteFile(filepath.Join(dir, "seg_00009.m4s"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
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
	keyframeDurations := slices.Repeat([]float64{2.002}, 7200)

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
			name: "copy remux, complete keyframe playlist",
			render: func(t *testing.T) []byte {
				return buildManifestForTest(t, &TranscodeSession{opts: copyOpts, copyPlan: &copySegmentPlan{durations: keyframeDurations}}, rawQuery)
			},
			want: literalSegmentURIs(7200, "segment/", ext, "?"+rawQuery, videoUsesFMP4(copyOpts)),
		},
		{
			name: "copy remux, EVENT playlist first fetch, duration unknown",
			render: func(t *testing.T) []byte {
				return buildManifestForTest(t, realPlaylistSession(t, growing, ffmpegPlaylistFixture(3, ext, false)), rawQuery)
			},
			want: literalSegmentURIs(3, "segment/", ext, "?"+rawQuery, true),
		},
		{
			name: "node playlist relayed by the API",
			render: func(t *testing.T) []byte {
				node := relayedNodePlaylist(t, ffmpegPlaylistFixture(7200, ext, true))
				return AppendManifestQueryParamWithSubstitution(node, "st", strings.TrimPrefix(rawQuery, "st="))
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

// TestLongTitleSubtitleRenditionPlaylistsCarryTheSignedQueryOnce covers the
// subtitle media playlist of a session with an HLS subtitle rendition, for a
// client that negotiated hls_variable_substitution_v1. The subtitle playlist
// is derived from the video playlist (an encode's synthetic grid, a copy
// remux's keyframe plan or FFmpeg's EVENT playlist, or a node playlist the API
// relays), so it must keep that playlist's definition wherever it keeps a
// reference, and every subtitle segment URI must resolve to the literal URL.
// The multivariant playlist keeps the literal query: a multivariant playlist's
// definitions would not reach the media playlists it names.
func TestLongTitleSubtitleRenditionPlaylistsCarryTheSignedQueryOnce(t *testing.T) {
	const (
		fourHours = 4 * 60 * 60.0
		maxBytes  = 1 << 20
		segments  = 7200
	)
	token := strings.Repeat("eyJzaWQiOi", 165)
	rawQuery := "st=" + token
	rendition := func(opts TranscodeOpts) TranscodeOpts {
		opts.SegmentDuration, opts.TotalDuration = 2, fourHours
		opts.HLSVariableSubstitution = true
		return opts
	}
	encoded := rendition(subtitleRenditionTestOpts(""))
	copyOpts := rendition(copyRemuxRenditionOpts("", false))
	ext := hlsSegmentExtension(copyOpts)
	subtitles := func(t *testing.T, session *TranscodeSession, query string) []byte {
		t.Helper()
		if !session.HasSubtitleRendition() {
			t.Fatal("session publishes no subtitle rendition")
		}
		return buildManifestForTest(t, session, joinQuery(SubtitleRenditionQueryParam+"="+subtitleRenditionSubtitles, query))
	}
	literal := func(n int) []string {
		uris := make([]string, 0, n)
		for i := range n {
			uris = append(uris, fmt.Sprintf("segment/%s%05d%s?%s", subtitleSegmentPrefix, i, subtitleSegmentExt, rawQuery))
		}
		return uris
	}

	tests := []struct {
		name    string
		session *TranscodeSession
		render  func(t *testing.T, session *TranscodeSession) []byte
		want    []string
	}{
		{
			name:    "encoded transcode, synthetic VOD",
			session: &TranscodeSession{opts: encoded},
			want:    literal(segments),
		},
		{
			name:    "copy remux, complete keyframe playlist",
			session: &TranscodeSession{opts: copyOpts, copyPlan: &copySegmentPlan{durations: slices.Repeat([]float64{2.002}, segments)}},
			want:    literal(segments),
		},
		{
			name:    "copy remux, EVENT playlist first fetch",
			session: realPlaylistSession(t, copyOpts, ffmpegPlaylistFixture(3, ext, false)),
			want:    literal(3),
		},
		{
			name:    "node playlist relayed by the API",
			session: realPlaylistSession(t, copyOpts, ffmpegPlaylistFixture(segments, ext, true)),
			// The node strips "st", so it renders without a query and the
			// API's relay appends the token.
			render: func(t *testing.T, session *TranscodeSession) []byte {
				return AppendManifestQueryParamWithSubstitution(subtitles(t, session, ""), "st", token)
			},
			want: literal(segments),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var manifest []byte
			if tt.render != nil {
				manifest = tt.render(t, tt.session)
			} else {
				manifest = subtitles(t, tt.session, rawQuery)
			}
			if len(manifest) >= maxBytes {
				t.Fatalf("subtitle playlist is %d bytes, want under %d", len(manifest), maxBytes)
			}
			if !bytes.Contains(manifest, []byte("#EXT-X-DEFINE:")) {
				t.Fatal("subtitle playlist carries no variable definition")
			}
			got := resolvePlaylistURIs(t, string(manifest))
			if !slices.Equal(got, tt.want) {
				t.Fatalf("subtitle playlist resolves %d URIs, want %d; first %q, want %q", len(got), len(tt.want), got[0], tt.want[0])
			}

			master := buildManifestForTest(t, tt.session, rawQuery)
			if bytes.Contains(master, []byte("#EXT-X-DEFINE:")) || !bytes.Contains(master, []byte("master.m3u8?"+SubtitleRenditionQueryParam+"="+subtitleRenditionSubtitles+"&"+rawQuery+"\"")) {
				t.Fatal("multivariant playlist must name its media playlists with the literal query")
			}
		})
	}
}

func joinQuery(a, b string) string {
	if b == "" {
		return a
	}
	return a + "&" + b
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
	relayed := AppendManifestQueryParam(relayedNodePlaylist(t, fixture), "st", token)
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

func realPlaylistSession(t *testing.T, opts TranscodeOpts, playlist string) *TranscodeSession {
	t.Helper()
	dir := t.TempDir()
	writeManifestFixture(t, dir, playlist)
	return &TranscodeSession{outputDir: dir, opts: opts}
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

// TestPlaybackManifestRefusesAnOversizedQuery covers both entry points the API
// and the transcode node serve playlists through: a query that every URI would
// repeat is refused past maxManifestQueryBytes instead of multiplied.
func TestPlaybackManifestRefusesAnOversizedQuery(t *testing.T) {
	session := &TranscodeSession{opts: TranscodeOpts{TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TotalDuration: 4 * 60 * 60}}
	for _, query := range []string{
		"st=" + strings.Repeat("a", maxManifestQueryBytes),
		// Under the bound as sent, over it once each quote is escaped.
		"st=" + strings.Repeat(`"`, maxManifestQueryBytes/2),
	} {
		for name, build := range map[string]func(string, string) ([]byte, error){
			"BuildPlaybackManifest":              session.BuildPlaybackManifest,
			"BuildSourceAlignedPlaybackManifest": session.BuildSourceAlignedPlaybackManifest,
		} {
			if _, err := build("segment/", query); !errors.Is(err, ErrManifestQueryTooLong) {
				t.Errorf("%s(%d-byte query) error = %v, want ErrManifestQueryTooLong", name, len(query), err)
			}
		}
	}
}

func TestCanGenerateSyntheticManifestBoundsSegmentCount(t *testing.T) {
	if !CanGenerateSyntheticManifest(100_000, 2) {
		t.Fatal("historical 50,000-segment manifest should remain supported")
	}
	if CanGenerateSyntheticManifest(100_001, 2) {
		t.Fatal("manifest above 50,000 segments should use the real playlist")
	}
}

func TestHEVCTranscodeManifestAndProgressUseFMP4Segments(t *testing.T) {
	dir := t.TempDir()
	opts := TranscodeOpts{
		OutputDir: dir, TargetCodecVideo: "hevc", TargetCodecAudio: "aac",
		SourceVideoCodec: "av1", SegmentDuration: 2, TotalDuration: 8,
	}
	session := &TranscodeSession{outputDir: dir, opts: opts, running: true}
	manifest := session.GenerateFullManifest("", "")
	text := string(manifest)
	for _, want := range []string{`#EXT-X-MAP:URI="init.mp4"`, "seg_00000.m4s", "seg_00003.m4s"} {
		if !strings.Contains(text, want) {
			t.Fatalf("HEVC manifest missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, ".ts") {
		t.Fatalf("HEVC manifest exposed MPEG-TS segment: %s", text)
	}
	if err := os.WriteFile(filepath.Join(dir, "stream.m3u8"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "seg_00000.m4s"), []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	progress := session.SegmentProgress(time.Now())
	if progress.ProducedHead != 0 || progress.LastProducedAt.IsZero() {
		t.Fatalf("HEVC segment progress = %#v, want one produced fMP4 segment", progress)
	}
}

func TestBuildPlaybackManifest_UnknownDurationRejectsBrokenManifest(t *testing.T) {
	tempDir := t.TempDir()
	manifest := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-TARGETDURATION:0",
		"#EXT-X-MEDIA-SEQUENCE:1390",
		"#EXT-X-MAP:URI=\"init.mp4\"",
		"#EXTINF:0.000000,",
		"seg_01390.m4s",
		"#EXTINF:0.000000,",
		"seg_01391.m4s",
		"",
	}, "\n")
	writeManifestFixture(t, tempDir, manifest, "init.mp4", "seg_01390.m4s", "seg_01391.m4s")

	session := &TranscodeSession{
		outputDir: tempDir,
		running:   true,
		opts: TranscodeOpts{
			TargetCodecVideo: "copy",
			TargetCodecAudio: "aac",
			SegmentDuration:  2,
			TotalDuration:    0, // unknown duration — forces real manifest path
		},
	}

	if _, err := session.BuildPlaybackManifest("segment/", "token=test"); err == nil {
		t.Fatal("expected BuildPlaybackManifest to reject zero-duration manifest")
	} else if !strings.Contains(err.Error(), "invalid copy playback manifest") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRewriteManifestPaths_RejectsInvalidManifest(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
	}{
		{name: "empty", manifest: ""},
		{name: "missing header", manifest: "#EXTINF:2.0,\nseg_00000.m4s\n"},
		{name: "bad map", manifest: "#EXTM3U\n#EXT-X-MAP:BYTERANGE=\"720@0\"\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RewriteManifestPaths([]byte(tc.manifest), "segment/", ""); err == nil {
				t.Fatalf("expected RewriteManifestPaths to fail for %s", tc.name)
			}
		})
	}
}

func TestSegmentProgressRefreshesReplacedPlaylistAndTail(t *testing.T) {
	dir := t.TempDir()
	opts := TranscodeOpts{TargetCodecVideo: "copy"}
	session := &TranscodeSession{outputDir: dir, opts: opts}
	path := filepath.Join(dir, "stream.m3u8")
	stamp := time.Unix(1000, 0)
	publish := func(data string) {
		t.Helper()
		writePrunerTestFile(t, path+".tmp", []byte(data), stamp)
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int) {
		t.Helper()
		if got := session.SegmentProgress(time.Now()); !got.HasManifest || got.ProducedHead != want || !got.ManifestModTime.Equal(stamp) {
			t.Fatalf("segment progress = %+v, want head %d", got, want)
		}
	}
	const last = 1023
	for n := last - 1; n <= last+1; n++ {
		writePrunerTestFile(t, filepath.Join(dir, segmentFilename(n, opts)), []byte("x"), stamp)
	}
	manifest := copyPrunerManifest(opts, 0, last)
	publish(manifest)
	// Repeated checks should allocate by playlist, not by line.
	if allocations := testing.AllocsPerRun(3, func() { check(last) }); allocations > 64 {
		t.Fatalf("checking %d segments allocated %.0f objects", last+1, allocations)
	}
	if err := os.Truncate(filepath.Join(dir, segmentFilename(last, opts)), 0); err != nil {
		t.Fatal(err)
	}
	check(last - 1)
	// Keep the length and timestamp while changing both the head and
	// an earlier duration used by copy recovery.
	changed := strings.Replace(manifest, "#EXTINF:2.0,", "#EXTINF:3.0,", 1)
	changed = strings.Replace(changed, segmentFilename(last, opts), segmentFilename(last+1, opts), 1)
	publish(changed)
	check(last + 1)
	if got, ok, err := session.SegmentStartTime(1); err != nil || !ok || got != 3 {
		t.Fatalf("segment 1 starts at %g, found=%v, err=%v", got, ok, err)
	}
	publish(strings.Replace(changed, "#EXTINF:3.0,", "#EXTINF:x.0,", 1))
	check(-1)
	if _, _, err := session.SegmentStartTime(1); err == nil {
		t.Fatal("accepted corrupt replacement")
	}
}

func TestSubtitlePlaylistRangeIgnoresCommentPaths(t *testing.T) {
	manifest := []byte(copyFragmentTimelineManifest + "# omitted /seg_00088.m4s\n")
	if first, head, ok := playlistSegmentRange(manifest); !ok || first != 9 || head != 11 {
		t.Fatalf("range = %d..%d, found = %v", first, head, ok)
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
		name:    "restarts for a distant seek even with another seek waiting after a restart",
		setup:   producedRun(900, 900, 2*time.Second, 7*time.Second),
		running: true, startSegment: 900, requestFrontier: 950, waiting: []int{950}, request: 951,
		wantReason: "request_beyond_produced_window",
	},
	{
		name:    "protects a waiting request when a slow encoder is 3 segments behind",
		setup:   producedRun(48, 52, 10*time.Second, 6*time.Second),
		running: true, startSegment: 48, requestFrontier: 52, waiting: []int{53}, request: 55,
		wantWait: true, wantReason: "parallel_prefetch", check: waitsWithoutRestart,
	},
	{
		name:    "protects a waiting request when a slow encoder is 2 segments behind",
		setup:   producedRun(48, 52, 10*time.Second, 6*time.Second),
		running: true, startSegment: 48, requestFrontier: 52, waiting: []int{53}, request: 54,
		wantWait: true, wantReason: "near_produced_head", check: waitsWithoutRestart,
	},
	{
		name:    "restarts for a two-segment seek beyond a slow encoder's reach",
		setup:   producedRun(48, 52, 10*time.Second, 6*time.Second),
		running: true, startSegment: 48, requestFrontier: 52, request: 54,
		wantReason: "produced_output_stale",
	},
	{
		name:    "waits for a duplicate during a sudden slow segment",
		setup:   producedRun(0, 4, 2*time.Second, 6*time.Second),
		running: true, waiting: []int{5, 5}, request: 5,
		wantWait: true, wantReason: "near_produced_head", check: waitsWithoutRestart,
	},
	{
		name:    "waits for the second segment before a production rate is known",
		setup:   producedRun(41, 41, 7*time.Second, 6*time.Second),
		running: true, startSegment: 41, waiting: []int{42}, request: 42,
		wantWait: true, wantReason: "near_produced_head", check: waitsWithoutRestart,
	},
	{
		name:    "waits for a repeated request while a slow encode keeps pace",
		setup:   producedRun(0, 3, 7*time.Second, 6*time.Second),
		running: true, waiting: []int{4}, request: 4,
		wantWait: true, wantReason: "near_produced_head", check: waitsWithoutRestart,
	},
	{
		name:    "restarts a slow encode after a full wait without output",
		setup:   producedRun(0, 3, 7*time.Second, 13*time.Second),
		running: true, waiting: []int{4}, request: 4,
		wantReason: "produced_output_stale",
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
		name:    "waits for a prefetch before a new run's first segment",
		running: true, startSegment: 20, requestFrontier: 21, request: 23,
		wantWait: true, wantReason: "parallel_prefetch", check: waitsWithoutRestart,
	},
	{
		name:    "restarts for a seek past the player's fetch",
		setup:   producedRun(0, 11, time.Second, 0),
		running: true, requestFrontier: 13, request: 40,
		wantReason: "request_beyond_produced_window",
	},
	// At 3 s a segment, FFmpeg needs 15 s to reach segment 16, longer than
	// the wait: a restart there is faster.
	{
		name:    "restarts for a near skip the encoder won't reach within the wait",
		setup:   producedRun(0, 11, 3*time.Second, 0),
		running: true, requestFrontier: 13, request: 16,
		wantReason: "request_beyond_produced_window",
	},
	{
		name:    "restarts for a prefetch when the encoder is stuck",
		setup:   producedRun(0, 11, time.Second, 10*time.Second),
		running: true, requestFrontier: 13, request: 14,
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

// A backward seek keeps the previous playlist until the new run writes
// its first segment. A retry at the old position needs a seek back there.
func TestSegmentRecoveryAfterBackwardSeek(t *testing.T) {
	s := encodedFakeFFmpegSession(t)
	now := time.Now()
	producedRun(96, 100, 2*time.Second, 7*time.Second)(t, s.outputDir, now)
	old := now.Add(-7 * time.Second)
	if err := os.Chtimes(filepath.Join(s.outputDir, "stream.m3u8"), old, old); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.awaitSegment(101))
	if err := s.Restart(t.Context(), 0, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.awaitSegment(101))
	if d := s.SegmentRecoveryDecision(101, time.Now()); d.Wait || !d.RestartOnTimeout {
		t.Fatalf("retry at the previous position would wait for the new run: %+v", d)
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
		{"clean exit ends the stream during another request's restart", "h264", 0, "", true, false, 75, true, "past_end_of_stream"},
		{"clean exit still restarts before its first segment", "h264", 0, "", false, false, 10, false, "transcode_not_running"},
		{"failed exit restarts past its last segment", "h264", 1, "", false, false, 75, false, "transcode_not_running"},
		{"exit after a demux error restarts past its last segment", "h264", 0, demuxError, false, false, 75, false, "transcode_not_running"},
		{"copy video restarts past its last segment", "copy", 0, "", false, false, 75, false, "transcode_not_running"},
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
	t.Run("a run that listed only an empty segment ends the stream", func(t *testing.T) {
		// What FFmpeg writes when it starts past the end: a playlist
		// listing one empty segment.
		s := fakeFFmpegSession(t, "h264", false, "", 0)
		if err := os.WriteFile(s.Opts().FFmpegPath, []byte("#!/bin/sh\n: > seg_00076.ts\n"+
			"printf '#EXTM3U\\n#EXT-X-TARGETDURATION:0\\n#EXT-X-MEDIA-SEQUENCE:76\\n#EXTINF:0.000000,\\nseg_00076.ts\\n#EXT-X-ENDLIST\\n' > stream.m3u8\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		runFakeFFmpeg(t, s, 76)
		if !s.pastEndOfStream(76) || s.pastEndOfStream(75) {
			t.Fatal("the end after a run that listed only an empty segment at 76 is not 75")
		}
	})
	t.Run("a run from a seek inside a segment ends where it started plus what it wrote", func(t *testing.T) {
		// An audio-track switch restarts at the player's position, which
		// need not fall on a segment boundary.
		s := fakeFFmpegSession(t, "h264", true, "", 0)
		if err := s.Restart(context.Background(), 145.3, 72); err != nil {
			t.Fatal(err)
		}
		<-s.Done()
		if end, ok := s.LearnedStreamEnd(); !ok || math.Abs(end.Seconds-150.8) > 1e-9 {
			t.Fatalf("LearnedStreamEnd() = %v, %v; want 150.8 (145.3 s plus 5.5 s written)", end.Seconds, ok)
		}
	})
	t.Run("a run from segment 0 that wrote nothing learns nothing", func(t *testing.T) {
		s := fakeFFmpegSession(t, "h264", false, "", 0)
		runFakeFFmpeg(t, s, 0)
		if s.pastEndOfStream(1) {
			t.Fatal("segment 1 past the end after a run from segment 0 wrote nothing")
		}
	})
	t.Run("a run that wrote nothing keeps a known end", func(t *testing.T) {
		s := fakeFFmpegSession(t, "h264", true, "", 0)
		runFakeFFmpeg(t, s, 72)
		// The next run writes nothing.
		if err := os.WriteFile(s.Opts().FFmpegPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		runFakeFFmpeg(t, s, 78)
		if !s.pastEndOfStream(75) {
			t.Fatal("segment 75 not past the end after a run from 78 wrote nothing, want the end kept at 74")
		}
	})
}

// A check already past its progress read when Stop runs must not pause
// FFmpeg: the throttler that replaced this one never saw the pause, so it
// would not resume it.
func TestStoppedTranscodeThrottlerSendsNoCommands(t *testing.T) {
	tempDir := t.TempDir()
	writeManifestRange(t, tempDir, 225, 293, ".ts")
	// Far enough ahead of the client that a live throttler would pause.
	for _, i := range []int{225, 293} {
		writeSegmentFile(t, tempDir, segmentFilename(i, TranscodeOpts{TargetCodecVideo: "h264"}), []byte("x"), time.Now())
	}
	session := &TranscodeSession{
		outputDir:            tempDir,
		running:              true,
		lastRequestedSegment: 225,
		opts: TranscodeOpts{
			TargetCodecVideo:   "h264",
			SegmentDuration:    2,
			StartSegmentNumber: 225,
		},
	}
	writer := &recordingWriteCloser{}
	throttler := NewTranscodeThrottler(session, writer, 60, 2)

	throttler.Stop()
	throttler.CheckOnce()

	if writer.writes != "" {
		t.Fatalf("writes after Stop = %q, want none", writer.writes)
	}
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

func TestCleanStaleOutputForRestart_EncodedRecipe(t *testing.T) {
	hardware := TranscodeOpts{TargetCodecVideo: "h264", HWAccel: "qsv", ToneMapMode: tonemap.ModeHardware, ToneMapFilter: "tonemap_opencl"}
	tests := []struct {
		name      string
		next      TranscodeOpts
		wantClean bool
	}{
		{
			name:      "tone-map mode change removes stale output",
			next:      TranscodeOpts{TargetCodecVideo: "h264", HWAccel: HWAccelNone, ToneMapMode: tonemap.ModeSoftware, ToneMapFilter: "tonemap"},
			wantClean: true,
		},
		// A backward seek within one generation keeps its segments reusable.
		{name: "same encoded recipe keeps segments", next: hardware},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			writeManifestRange(t, tempDir, 7, 9, ".ts")
			if err := os.WriteFile(filepath.Join(tempDir, "seg_00008.ts"), []byte("x"), 0o644); err != nil {
				t.Fatalf("write segment: %v", err)
			}
			session := &TranscodeSession{outputDir: tempDir, opts: hardware}

			if got := session.cleanStaleOutputForRestart(hardware, tt.next, 7); got != tt.wantClean {
				t.Fatalf("cleanStaleOutputForRestart = %v, want %v", got, tt.wantClean)
			}
			for _, name := range []string{"stream.m3u8", "seg_00008.ts"} {
				_, err := os.Stat(filepath.Join(tempDir, name))
				if tt.wantClean && err == nil {
					t.Errorf("expected the previous generation's %s to be removed", name)
				}
				if !tt.wantClean && err != nil {
					t.Errorf("expected %s to survive: %v", name, err)
				}
			}
		})
	}
}

func TestSourceAlignedCopyStartHintSurvivesReload(t *testing.T) {
	for _, tc := range []struct {
		name              string
		requested, origin float64
		segment           int
	}{
		{"forward", 900, 898.125, 449},
		{"backward", 300, 298.125, 149},
		{"origin at zero", 0.5, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := TranscodeOpts{TargetCodecVideo: "copy", SegmentDuration: 2, TotalDuration: 3600, SeekSeconds: tc.requested, StreamOriginSeconds: tc.origin, CopySeekAnchorResolved: true, StartSegmentNumber: tc.segment}
			raw := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2.700000,\nseg_%05d.m4s\n", tc.segment, tc.segment)
			for reload := range 3 {
				manifest := stabilizeCopyHLSRemountTimeline([]byte(raw), opts)
				if !bytes.Contains(manifest, []byte("#EXT-X-START:TIME-OFFSET=0.001,")) {
					t.Fatal("fixture lacks generation-relative start")
				}
				aligned, err := AlignRealManifestToSourceTimeline(manifest, opts, "gap.m4s")
				if err != nil {
					t.Fatal(err)
				}
				expected := fmt.Sprintf("#EXT-X-START:TIME-OFFSET=%.6f,PRECISE=YES", tc.requested)
				if !bytes.Contains(aligned, []byte(expected)) || bytes.Count(aligned, []byte("#EXT-X-START:")) != 1 {
					t.Fatalf("reload %d wrong source-time start:\n%s", reload, aligned)
				}
				if bytes.Contains(aligned, []byte("#EXT-X-START:TIME-OFFSET=0.001,")) {
					t.Fatal("start still points into unavailable gap prefix")
				}
				raw += fmt.Sprintf("#EXTINF:1.700000,\nseg_%05d.m4s\n", tc.segment+reload+1)
			}
		})
	}
}

func TestTranscodeThrottlerIgnoresOutputFromAnEarlierGeneration(t *testing.T) {
	tempDir := t.TempDir()
	now := time.Now()
	staleTime := now.Add(-time.Minute)

	// A previous copy generation raced hundreds of segments ahead and left its
	// manifest behind; the current process has produced nothing yet.
	writeManifestRange(t, tempDir, 225, 293, ".ts")
	if err := os.Chtimes(filepath.Join(tempDir, "stream.m3u8"), staleTime, staleTime); err != nil {
		t.Fatalf("chtimes manifest: %v", err)
	}
	for _, i := range []int{225, 293} {
		writeSegmentFile(t, tempDir, segmentFilename(i, TranscodeOpts{TargetCodecVideo: "h264"}), []byte("x"), staleTime)
	}

	session := &TranscodeSession{
		outputDir:            tempDir,
		running:              true,
		lastRequestedSegment: 225,
		generationStartedAt:  now,
		opts: TranscodeOpts{
			TargetCodecVideo:   "h264",
			SegmentDuration:    2,
			StartSegmentNumber: 225,
		},
	}
	writer := &recordingWriteCloser{}
	throttler := NewTranscodeThrottler(session, writer, 60, 2)

	throttler.CheckOnce()
	if throttler.paused {
		t.Fatal("throttler paused on output produced before the current generation started")
	}
	if writer.writes != "" {
		t.Fatalf("writes = %q, want no command", writer.writes)
	}

	// A throttler that already paused on stale output must let ffmpeg go again.
	throttler.paused = true
	throttler.CheckOnce()
	if throttler.paused {
		t.Fatal("throttler stayed paused on stale output")
	}
	if writer.writes != "u" {
		t.Fatalf("writes = %q, want u", writer.writes)
	}

	// Once this generation writes its own manifest, throttling works normally.
	//
	// The mtime is set rather than inherited from the write. Staleness is
	// decided by ManifestModTime.Before(GenerationStartedAt), and a filesystem
	// with coarse mtime granularity — which a CI runner's overlay can have and a
	// developer's APFS does not — truncates a write made at `now` back below it,
	// so the fresh manifest reads as older than the generation that produced it.
	fresh := now.Add(time.Second)
	writeManifestRange(t, tempDir, 225, 293, ".ts")
	if err := os.Chtimes(filepath.Join(tempDir, "stream.m3u8"), fresh, fresh); err != nil {
		t.Fatalf("chtimes manifest: %v", err)
	}
	throttler.CheckOnce()
	if !throttler.paused {
		t.Fatal("expected throttler to pause on this generation's own produced head")
	}
	if writer.writes != "up" {
		t.Fatalf("writes = %q, want up", writer.writes)
	}
}

// A header-authenticated plan's URL carries no credential, only the short
// silo_transport marker. However long the title, the playlists the server
// builds keep that query literal on every URI, even for a client that
// negotiated hls_variable_substitution_v1: substituting it saves nothing worth
// a version 8 playlist.
func TestShortQueryStaysLiteralOnLongSyntheticPlaylists(t *testing.T) {
	rawQuery := TransportQueryParam + "=0123456789ab-89abcdef"
	session := &TranscodeSession{opts: TranscodeOpts{TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, TotalDuration: 4 * 60 * 60, HLSVariableSubstitution: true}}
	manifest, err := session.BuildPlaybackManifest("segment/", rawQuery)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(manifest, []byte("#EXT-X-DEFINE")) || bytes.Contains(manifest, []byte("#EXT-X-VERSION:8")) {
		t.Fatal("a short query switched a synthetic playlist to EXT-X-DEFINE")
	}
	if got := bytes.Count(manifest, []byte("?"+rawQuery+"\n")); got != 7200 {
		t.Fatalf("%d segment URIs carry the literal query, want 7200", got)
	}
}

// A client that has fetched all but at most one produced segment is waiting
// on the encoder: its stall says nothing about the link. A running encoder
// that is ahead of the client, or one that has finished, is not. A segment
// counts as fetched once its download completed, so a restart's first
// segment still in flight on a slow link is not.
func TestTranscodeOutputBoundsClient(t *testing.T) {
	for _, tc := range []struct {
		name      string
		running   bool
		start     int
		produced  int
		completed int
		// stale writes the manifest before the running FFmpeg started: it is
		// an earlier generation's, and this one has produced nothing yet.
		stale bool
		// restarting is a restart between FFmpeg processes: nothing runs, and
		// the client waits on the server.
		restarting bool
		// failed is an FFmpeg that exited with an error: the client waits on
		// a server fault, not the link.
		failed bool
		want   bool
	}{
		{name: "client at produced head", running: true, produced: 4, completed: 4, want: true},
		{name: "head segment not yet fetched", running: true, produced: 5, completed: 4, want: true},
		{name: "encoder ahead of the client", running: true, produced: 40, completed: 4, want: false},
		{name: "encoder finished", running: false, produced: 4, completed: 4, want: false},
		{name: "encoder failed with the client at its output", running: false, failed: true, produced: 4, completed: 4, want: true},
		{name: "encoder failed far ahead of the client", running: false, failed: true, produced: 40, completed: 4, want: false},
		{name: "restart with both new segments still undelivered", running: true, start: 100, produced: 101, completed: 99, want: false},
		{name: "restart whose first segment is still being encoded", running: true, start: 100, produced: -1, completed: 99, want: true},
		{name: "restart in flight", restarting: true, produced: 40, completed: 9, want: true},
		{name: "restart still stopping the old encoder", running: true, restarting: true, produced: 40, completed: 9, want: true},
		{name: "earlier generation's output far ahead of a restart", running: true, start: 10, produced: 40, completed: 9, stale: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			opts := TranscodeOpts{TargetCodecVideo: "h264", SegmentDuration: 2, StartSegmentNumber: tc.start}
			if tc.produced >= 0 {
				writeManifestRange(t, dir, 0, tc.produced, ".ts")
				writeSegmentFile(t, dir, segmentFilename(tc.produced, opts), []byte("x"), time.Now())
			}
			session := &TranscodeSession{outputDir: dir, running: tc.running, lastRequestedSegment: max(tc.completed, tc.start), lastCompletedSegment: tc.completed, opts: opts}
			if tc.stale {
				session.generationStartedAt = time.Now().Add(time.Minute)
			}
			if tc.restarting {
				session.restarting = &restartFlight{}
			}
			if tc.failed {
				session.waitErr = errors.New("exit status 1")
			}
			if got := session.OutputBoundsClient(); got != tc.want {
				t.Fatalf("OutputBoundsClient() = %v, want %v", got, tc.want)
			}
		})
	}
}
