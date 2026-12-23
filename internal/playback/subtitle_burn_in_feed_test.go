package playback

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
)

// A start inside an open bitmap cue gets the track from that cue to the end,
// each packet once, though it is read in windows; a start with nothing on
// screen leaves the track to FFmpeg, and a source that fails later ends the
// captions.
func TestBitmapSubtitleFeedStartsAtTheOpenCue(t *testing.T) {
	pgs := func(id int, state, objects byte) []byte {
		return fmt.Appendf([]byte{0x16, 0, 11, 7, 128, 4, 56, 16, 0, 1, state, 0, 0, objects}, "<%d>", id)
	}
	// At 1:00 an update of the picture from 0:50 is on screen. The later cues
	// lie on both sides of a window's end, and past an empty window.
	packets := []embeddedsub.Packet{
		{PTS: 10 * time.Second, Data: pgs(0, 0x80, 1)},
		{PTS: 20 * time.Second, Data: pgs(1, 0, 0)},
		{PTS: 50 * time.Second, Data: pgs(2, 0x80, 1)},
		{PTS: 55 * time.Second, Data: pgs(3, 0, 1)},
		{PTS: 70 * time.Second, Data: pgs(4, 0, 0)},
		{PTS: time.Minute + bitmapFeedFirst + bitmapFeedWindow - time.Second, Data: pgs(5, 0x80, 1)},
		{PTS: time.Minute + bitmapFeedFirst + bitmapFeedWindow, Data: pgs(6, 0, 1)},
		// Together these are over one read's memory limit.
		{PTS: time.Minute + 4*bitmapFeedWindow, Data: append(pgs(7, 0x80, 1), make([]byte, 3<<20)...)},
		{PTS: 90*time.Second + 4*bitmapFeedWindow, Data: append(pgs(8, 0x80, 1), make([]byte, 3<<20)...)},
		{PTS: 2*time.Minute + 4*bitmapFeedWindow, Data: append(pgs(9, 0x80, 1), make([]byte, 3<<20)...)},
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte("#!/bin/sh\necho 0.000000\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	opts := TranscodeOpts{InputPath: filepath.Join(dir, "movie.mkv"), FFmpegPath: filepath.Join(dir, "ffmpeg"), TargetCodecVideo: "h264", SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle"}
	f, err := os.Create(opts.InputPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := embeddedsub.WriteKept(f, &embeddedsub.Index{Container: embeddedsub.ContainerMatroska, TimestampScale: int64(time.Millisecond)},
		&embeddedsub.Track{Number: 1, CodecID: "S_HDMV/PGS"}, packets); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	opts.SeekSeconds = 30
	if feed, err := openBitmapSubtitleFeed(t.Context(), opts); feed != nil || err != nil {
		t.Fatalf("a start between cues reads the track apart: %v %v", feed, err)
	}
	opts.SeekSeconds = 60
	feed, err := openBitmapSubtitleFeed(t.Context(), opts)
	if feed == nil || err != nil {
		t.Fatalf("no feed for an open cue: %v", err)
	}
	var out bytes.Buffer
	if err := feed.write(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	var got []int
	for id := range packets {
		got = append(got, bytes.Count(out.Bytes(), fmt.Appendf(nil, "<%d>", id)))
	}
	if want := []int{0, 0, 1, 1, 1, 1, 1, 1, 1, 1}; !slices.Equal(got, want) {
		t.Fatalf("times each packet was written = %v, want %v", got, want)
	}

	// FFmpeg holds the video back until the pipe gives it a cue or ends, so a
	// source that can't be read any more must end it.
	if err := os.Remove(opts.InputPath); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		if err := feed.write(t.Context(), io.Discard); err == nil || time.Since(began) > time.Minute {
			t.Fatalf("an unreadable source ended after %v: %v", time.Since(began), err)
		}
	})
}

// A DVB page may reuse regions an earlier packet defined. Fed from there on, a
// decoder draws nothing, where the media file might still have shown it.
func TestStartsAtOpenCueNeedsAWholeDVBPage(t *testing.T) {
	page := func(at time.Duration, state byte, regions int) embeddedsub.Packet {
		return embeddedsub.Packet{PTS: at, Data: append([]byte{0x0f, 0x10, 0, 1, 0, byte(2 + 6*regions), 5, state << 2}, make([]byte, 6*regions)...)}
	}
	track := &embeddedsub.Track{CodecID: "S_DVBSUB"}
	for name, tc := range map[string]struct {
		packets []embeddedsub.Packet
		want    bool
	}{
		"whole page":                {[]embeddedsub.Packet{page(1, 1, 1)}, true},
		"reuses unread regions":     {[]embeddedsub.Packet{page(1, 0, 1), page(9, 1, 1)}, false},
		"reuses regions it follows": {[]embeddedsub.Packet{page(1, 2, 1), page(2, 0, 1)}, true},
		"cleared":                   {[]embeddedsub.Packet{page(1, 1, 0)}, false},
	} {
		if got := startsAtOpenCue(track, tc.packets, 5); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
