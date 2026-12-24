package mediaprobe

import (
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
