package hls

import (
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

func TestFFmpegPlaylistNamesOnlyItsOwnSegments(t *testing.T) {
	got := parseFFmpegPlaylist(strings.NewReader(`#EXTM3U
#EXT-X-TARGETDURATION:4
#EXTINF:4.004000,
#EXT-X-PROGRAM-DATE-TIME:2026-12-07T01:55:49.067+0000
seg_000007.ts
#EXTINF:4.000000,
../../etc/passwd
#EXTINF:4.000000,
seg_000008.ts/../x
#EXTINF:3.5,
seg_000009.ts
`))
	if len(got) != 2 || got[0].seq != 7 || got[1].seq != 9 || got[1].duration != 3.5 {
		t.Fatalf("%+v", got)
	}
}

func TestWindowsAreCutFromTheLiveEdge(t *testing.T) {
	var segs []segment
	for i := range 20 {
		segs = append(segs, segment{seq: int64(i + 1), name: "x", duration: 4})
	}
	for _, tc := range []struct {
		window time.Duration
		want   int
	}{
		{0, livetv.LiveEdgeSegments},
		{8 * time.Second, livetv.LiveEdgeSegments},
		{40 * time.Second, 10},
		{time.Hour, 20},
	} {
		if got := windowOf(segs, tc.window, 4); len(got) != tc.want || got[len(got)-1].seq != 20 {
			t.Fatalf("window %s: %d segments", tc.window, len(got))
		}
	}
	var short []segment
	for i := range 40 {
		short = append(short, segment{seq: int64(i + 1), name: "x", duration: 2.002})
	}
	if got := len(windowOf(short, 0, 4)); got != 12 && got != 11 {
		t.Fatalf("the live edge of two-second segments is %d of them, not 24 seconds", got)
	}
	var long []segment
	for i := range 5 {
		long = append(long, segment{seq: int64(i + 1), name: "x", duration: 13})
	}
	if got := len(windowOf(long, 0, 4)); got < livetv.ReadySegments {
		t.Fatalf("a live edge of long segments holds %d, fewer than a player begins on", got)
	}
	body := string(renderPlaylist(windowOf(segs, 0, 5), 5, 0))
	for _, want := range []string{"#EXT-X-TARGETDURATION:5\n", "#EXT-X-MEDIA-SEQUENCE:15\n"} {
		if !strings.Contains(body, want) {
			t.Fatalf("playlist lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "ENDLIST") {
		t.Fatal("a live playlist has no end")
	}
}

// Players count discontinuities. A run that is left out between two segments has one too,
// or the count is another once the segments before it have left.
func TestARunLeftOutIsADiscontinuityToo(t *testing.T) {
	segs := []segment{{seq: 4, name: "a", duration: 2, splice: 1}, {seq: 6, name: "b", duration: 2, splice: 3, tails: 1}}
	for from, want := range []string{
		"#EXT-X-MEDIA-SEQUENCE:4\n#EXT-X-DISCONTINUITY-SEQUENCE:1\n#EXTINF:2.000,\na\n#EXT-X-DISCONTINUITY\n#EXT-X-DISCONTINUITY\n#EXTINF:2.000,\nb\n",
		"#EXT-X-MEDIA-SEQUENCE:5\n#EXT-X-DISCONTINUITY-SEQUENCE:3\n#EXTINF:2.000,\nb\n",
	} {
		if body := string(renderPlaylist(segs[from:], 2, 0)); !strings.HasSuffix(body, want) {
			t.Errorf("from segment %d on:\n%s\nwant\n%s", from, body, want)
		}
	}
}

func TestMasterDeclaresCaptionsOnlyWhenThereAreSome(t *testing.T) {
	var plan livetv.RenditionPlan
	with := string(masterPlaylist(3, segmentFormat{codecs: "avc1.640028,mp4a.40.2", width: 1920, height: 1080, rate: 29.97}, 8_192_000, plan, []string{"CC1"}))
	without := string(masterPlaylist(3, segmentFormat{codecs: "avc1.640028", rate: 29.97}, 8_192_000, plan, nil))
	for _, want := range []string{`TYPE=CLOSED-CAPTIONS,GROUP-ID="cc",NAME="CC1",INSTREAM-ID="CC1"`, `CLOSED-CAPTIONS="cc"`,
		`CODECS="avc1.640028,mp4a.40.2"`, "RESOLUTION=1920x1080", "FRAME-RATE=29.970", "\ne/3/index.m3u8\n"} {
		if !strings.Contains(with, want) {
			t.Fatalf("master lacks %s:\n%s", want, with)
		}
	}
	if strings.Contains(without, "CLOSED-CAPTIONS") {
		t.Fatalf("captions declared without any:\n%s", without)
	}
	// A transcode starts each segment with an IDR frame; a copy may not.
	plan.VideoCopy = true
	if !strings.Contains(with, "#EXT-X-INDEPENDENT-SEGMENTS") ||
		strings.Contains(string(masterPlaylist(3, segmentFormat{codecs: "avc1.640028"}, 1, plan, nil)), "INDEPENDENT-SEGMENTS") {
		t.Fatal("independent segments declared wrongly")
	}
}
