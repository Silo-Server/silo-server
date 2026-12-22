package mediaprobe

import (
	"context"
	"math"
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

func mp4Words(words ...uint32) []byte {
	data := make([]byte, 4*len(words))
	for i, word := range words {
		be.PutUint32(data[i*4:], word)
	}
	return data
}

func TestMP4SeekNeedsAPacketInTheInterval(t *testing.T) {
	// One long sample spans the entire interval [5, 6). Its duration
	// proves reachability on a full read but the compact read needs a PTS.
	samples := mp4SampleTables{
		stsd: mp4Words(1, 16, 0, 0, 1), stts: mp4Words(3, 16, 1, 1, 10, 14, 1), stsz: mp4Words(2, 31),
		stsc: mp4Words(1, 1, 31, 1), offsets: mp4Words(1, 0), offsetWidth: 4,
	}
	read := func(kind string, ticks uint64) mp4ProbeTrack {
		track := mp4ProbeTrack{kind: kind, timescale: 4, mediaTicks: ticks}
		left := uint32(31)
		if !samples.readSamples(t.Context(), &track, byteSpan{end: 62}, nil, 1, &left) {
			t.Fatal("invalid sample table")
		}
		return track
	}
	video := read(streamVideo, 40)
	if boundedMP4Seek([]mp4ProbeTrack{video}, 5) {
		t.Fatal("offered a combined seek in a gap between video timestamps")
	}
	samples.stts = mp4Words(1, 31, 1)
	audio := read(streamAudio, 31)
	if !boundedMP4Seek([]mp4ProbeTrack{video, audio}, 5) {
		t.Fatal("skipped a combined seek with continuous audio across the gap")
	}
	// A reordered frame can stop the demuxer before it returns that
	// audio. At DTS 4.75 the next video PTS jumps to 6.25.
	samples.ctts = mp4Words(3, 19, 0, 1, 6, 11, 0)
	if boundedMP4Seek([]mp4ProbeTrack{read(streamVideo, 31), audio}, 5) {
		t.Fatal("offered a combined seek past a reordered picture spanning the interval")
	}
}

func TestMP4SampleDependenciesMatchSyncTable(t *testing.T) {
	read := func(box []byte) bool {
		tables, ok := readMP4SampleTables(box)
		if !ok {
			return false
		}
		// Four samples in one chunk, with the first and last marked for sync.
		tables.stsd = mp4Words(1, 16, 0, 0, 1)
		tables.stts = mp4Words(1, 4, 1)
		tables.stsz = mp4Words(2, 4)
		tables.stss = mp4Words(2, 1, 4)
		tables.stsc = mp4Words(1, 1, 4, 1)
		tables.offsets, tables.offsetWidth = mp4Words(1, 0), 4
		track := mp4ProbeTrack{kind: streamVideo, timescale: 1, mediaTicks: 4}
		left := uint32(4)
		return tables.readSamples(t.Context(), &track, byteSpan{end: 8}, nil, 1, &left)
	}
	box := []byte{0, 0, 0, 16, 's', 'd', 't', 'p', 0, 0, 0, 0, 0x20, 0x10, 0x18, 0x20}
	if !read(box) {
		t.Fatal("rejected a disposable picture between two sync samples")
	}
	if read(append(box, box...)) {
		t.Fatal("accepted duplicate dependency tables")
	}
	extra := append(box, 0x10)
	extra[3]++
	if read(extra) {
		t.Fatal("accepted a dependency past the last sample")
	}
	for i, flags := range map[int]byte{8: 1, 11: 1, 12: 0x10, 13: 0x20, 14: 0xff} {
		changed := append([]byte(nil), box...)
		changed[i] = flags
		if read(changed) {
			t.Fatalf("accepted dependency table with byte %d changed to %#x", i, flags)
		}
	}
}

func TestMP4SampleBudgetAcrossTracks(t *testing.T) {
	samples := mp4SampleTables{
		stsd: mp4Words(1, 16, 0, 0, 1), stts: mp4Words(1, 2, 1), stsz: mp4Words(2, 2),
		stsc: mp4Words(1, 1, 2, 1), offsets: mp4Words(1, 0), offsetWidth: 4,
	}
	read := func(ctx context.Context, left *uint32) bool {
		track := mp4ProbeTrack{kind: streamSubtitle, timescale: 1, mediaTicks: 2}
		return samples.readSamples(ctx, &track, byteSpan{end: 4}, nil, 1, left)
	}
	left := uint32(3)
	if !read(t.Context(), &left) || read(t.Context(), &left) || left != 1 {
		t.Fatalf("the first track should consume two of the three available samples, remaining = %d", left)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	left = 2
	if read(ctx, &left) || left != 2 {
		t.Fatal("canceled sample walk used the budget")
	}
}

func TestMP4HeaderTimescaleFitsSignedRange(t *testing.T) {
	for _, version := range []struct{ size, offset int }{{20, 12}, {32, 20}} {
		header := make([]byte, version.size)
		if version.offset == 20 {
			header[0] = 1
		}
		be.PutUint32(header[version.offset:], math.MaxInt32)
		if scale, _, _ := mp4MovieHeaderTimes(header); scale != math.MaxInt32 {
			t.Fatalf("valid timescale = %d, want %d", scale, math.MaxInt32)
		}
		be.PutUint32(header[version.offset:], math.MaxInt32+1)
		if scale, _, _ := mp4MovieHeaderTimes(header); scale != 0 {
			t.Fatalf("accepted timescale outside the signed range: %d", scale)
		}
	}
}

func TestMP4ChaptersUseMovieEndpoint(t *testing.T) {
	data := []byte{1, 0, 0, 0, 0, 0, 0, 0, 2}
	for _, start := range []uint64{9, 11} {
		data = be.AppendUint64(data, start*10_000_000)
		data = append(data, 1, 'A')
	}
	probe := ContainerProbe{Start: 2, Duration: 10}
	if !readMP4Chapters(&probe, data) || len(probe.Chapters) != 2 {
		t.Fatalf("could not read chapters at 9 and 11 seconds: %v", probe.Chapters)
	}
	if probe.Chapters[0].End != 11 || probe.Chapters[1].End != 12 {
		t.Fatalf("chapter endpoints = %v, want 11 and 12 seconds", probe.Chapters)
	}
}
