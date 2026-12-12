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

func TestMP4SampleBudgetAcrossTracks(t *testing.T) {
	table := func(words ...uint32) []byte {
		data := make([]byte, 4*len(words))
		for i, word := range words {
			be.PutUint32(data[i*4:], word)
		}
		return data
	}
	samples := mp4SampleTables{
		stsd: table(1, 16, 0, 0, 1), stts: table(1, 2, 1), stsz: table(2, 2),
		stsc: table(1, 1, 2, 1), offsets: table(1, 0), offsetWidth: 4,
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
