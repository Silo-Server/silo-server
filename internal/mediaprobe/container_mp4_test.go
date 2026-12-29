package mediaprobe

import (
	"bytes"
	"testing"
)

func TestMP4TailChecksPayloadBeforeFinalSample(t *testing.T) {
	tracks := []mp4ProbeTrack{{kind: streamVideo, end: 20}}
	const size = 512 << 10
	file := mp4ProbeFile{
		media:  byteSpan{end: size},
		reader: badMiddleReader{size: size, badStart: 384 << 10, badEnd: 385 << 10},
	}
	if file.verifyTail(t.Context(), tracks, 15).Whole {
		t.Fatal("verified an MP4 with an unreadable interval before its final sample")
	}
	file.reader = badMiddleReader{size: size}
	if !file.verifyTail(t.Context(), tracks, 15).Whole {
		t.Fatal("could not verify a readable MP4")
	}
	file.media.end = maxTailReadBytes + 1
	file.reader = badMiddleReader{size: file.media.end}
	if file.verifyTail(t.Context(), tracks, 15).Whole {
		t.Fatal("verified a payload above the MP4 read budget")
	}
}

func TestMP4AudioBehindLateEditGoesToFFprobe(t *testing.T) {
	frame := silentAACFrame("\x21\x11\x45\x00\x14\x50\x01\x46\xf8\xb1\x0a", "\x5a", "\x5e", 163)
	entry := []byte("\x00\x00\x00\x00\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x10\x00\x00\x00\x00\x5d\xc0\x00\x00" +
		"\x00\x00\x00\x27esds\x00\x00\x00\x00\x03\x19\x00\x00\x00\x04\x11\x40\x15\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x05\x02\x13\x10\x06\x01\x02")
	for _, tc := range []struct {
		name string
		skip uint64
		want bool
	}{{"encoder delay", 2112, true}, {"two seconds", 48_000, false}} {
		track := mp4ProbeTrack{kind: streamAudio, timescale: 24_000, mediaTicks: 240_000,
			first: byteSpan{end: 163}, latestPresentation: byteSpan{end: 163}}
		w := mp4Samples{track: &track, clock: 240_000, edit: mp4Edit{skip: tc.skip}, displayStart: tc.skip, displayEnd: 240_000}
		if !w.finish() {
			t.Fatalf("%s: sample table refused", tc.name)
		}
		if _, ok := (mp4ProbeFile{reader: bytes.NewReader(frame)}).audioStream(mp4AAC, entry, track); ok != tc.want {
			t.Errorf("%s: settled in Go = %v, want %v", tc.name, ok, tc.want)
		}
	}
}
