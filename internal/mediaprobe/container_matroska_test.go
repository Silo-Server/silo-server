package mediaprobe

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"testing"

	"github.com/Silo-Server/silo-server/internal/matroska"
)

func TestMatroskaIndexedTailSkipsMiddleClusters(t *testing.T) {
	const tailTimestamp = 12000
	cluster := func(timestamp uint64, flags byte) []byte {
		return ebmlElement(matroska.IDCluster,
			ebmlUintElement(matroska.IDClusterTimestamp, timestamp),
			ebmlElement(matroska.IDSimpleBlock, []byte{0x81, 0, 0, flags, 1}),
		)
	}
	seekHead := func(cuesAt uint64) []byte {
		return ebmlElement(matroska.IDSeekHead, ebmlElement(matroska.IDSeek,
			ebmlUintElement(matroska.IDSeekID, matroska.IDCues),
			ebmlUintElement(matroska.IDSeekPosition, cuesAt),
		))
	}
	opening := cluster(0, 0x80)
	middle := bytes.Repeat(cluster(1, 0), 10_000)
	tailAt := uint64(len(seekHead(0)) + len(opening) + len(middle))
	cue := ebmlElement(matroska.IDCuePoint, ebmlUintElement(matroska.IDCueTime, tailTimestamp),
		ebmlElement(matroska.IDCueTrackPositions,
			ebmlUintElement(matroska.IDCueTrack, 1),
			ebmlUintElement(matroska.IDCueClusterPosition, tailAt),
			ebmlUintElement(matroska.IDCueRelativePosition, uint64(len(ebmlUintElement(matroska.IDClusterTimestamp, 0)))),
		))
	for _, keyframe := range []bool{true, false} {
		var flags byte
		if keyframe {
			flags = 0x80
		}
		tail := cluster(tailTimestamp, flags)
		file := append(ebmlHeader("matroska"), ebmlElement(matroska.IDSegment,
			seekHead(tailAt+uint64(len(tail))), opening, middle, tail, ebmlElement(matroska.IDCues, cue),
		)...)
		reader := &countedProbeReader{ReaderAt: bytes.NewReader(file)}
		f, ok := readMKVProbeFile(reader, int64(len(file)))
		if !ok {
			t.Fatal("indexing failed with 10,000 middle clusters")
		}
		if keyframe {
			// A complete index does not establish that the installed
			// demuxer can read a newer Matroska document.
			header := ebmlElement(matroska.IDEBML,
				ebmlElement(matroska.IDDocType, []byte("matroska")),
				ebmlUintElement(matroska.IDDocTypeReadVersion, 4))
			newer := append(header, file[len(ebmlHeader("matroska")):]...)
			if _, ok := readMKVProbeFile(bytes.NewReader(newer), int64(len(newer))); ok {
				t.Fatal("accepted a file that requires Matroska read version 4")
			}
		}
		f.tickSeconds = 0.001
		f.tracks = []mkvProbeTrack{{entry: matroska.TrackEntry{Number: 1, Type: matroska.TrackTypeVideo}}}
		if _, got := f.confirmTail(t.Context(), 12, true); got != keyframe {
			t.Fatalf("confirmTail = %v, want %v for keyframe flag %#x", got, keyframe, flags)
		}
		if reader.reads > 32 {
			t.Fatalf("read %d times to verify the opening and tail, want at most 32", reader.reads)
		}
		// Model a longer cluster run without allocating the payload. The
		// index alone should rule out a native tail walk.
		if keyframe {
			f.clusterEnd += 10 << 20
			reader.reads = 0
			if _, got := f.confirmTail(t.Context(), 12, true); got || !f.oversizedTail || reader.reads != 1 {
				t.Fatalf("oversized tail verified=%v with %d reads, want a combined seek after reading just the cues", got, reader.reads)
			}
			// A compact read from a distant keyframe can consume the
			// entire file even when ordinary packet output would be capped.
			if _, got := f.confirmTail(t.Context(), 180, true); got || f.oversizedTail {
				t.Fatal("offered a combined seek from a keyframe 168 seconds early")
			}
			// Two TrueHD tracks can fill the packet limit even with
			// a keyframe less than 30 seconds before the seek.
			for _, n := range []uint64{2, 3} {
				f.tracks = append(f.tracks, mkvProbeTrack{entry: matroska.TrackEntry{
					Number: n, Type: matroska.TrackTypeAudio, CodecID: "A_TRUEHD",
				}})
			}
			if f.confirmTail(t.Context(), 41, true); f.oversizedTail {
				t.Fatal("offered a combined seek through over 70,000 audio packets")
			}
			if f.confirmTail(t.Context(), 13, true); !f.oversizedTail {
				t.Fatal("skipped a nearby cue with two TrueHD tracks")
			}
		}
	}
}

type countedProbeReader struct {
	io.ReaderAt
	reads int
	bytes int
}

func (r *countedProbeReader) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	n, err := r.ReaderAt.ReadAt(p, off)
	r.bytes += n
	return n, err
}

func TestProbeReaderReusesPartialWindows(t *testing.T) {
	// Short block headers alternate with large packet payloads. Check
	// offsets as well as the total bytes read across window boundaries.
	data := bytes.Repeat([]byte("matroska-packet"), 10_000)
	source := &countedProbeReader{ReaderAt: bytes.NewReader(data)}
	reader := newProbeReader(source, int64(len(data)))
	defer reader.release()
	var buf [32 << 10]byte
	for off := 0; off < len(data); {
		for _, size := range []int{7, len(buf)} {
			end := min(off+size, len(data))
			dst := buf[:end-off]
			if !readAt(reader, dst, int64(off)) || !bytes.Equal(dst, data[off:end]) {
				t.Fatalf("wrong bytes at [%d,%d)", off, end)
			}
			off = end
		}
	}
	if source.bytes != len(data) {
		t.Fatalf("read %d bytes for %d sequential bytes", source.bytes, len(data))
	}
}

func TestMatroskaTagsMergeTrackGroups(t *testing.T) {
	const uid = 1
	tag := func(fields ...[]byte) []byte {
		target := ebmlElement(matroska.IDTargets, ebmlUintElement(matroska.IDTagTrackUID, uid))
		return ebmlElement(matroska.IDTag, append([][]byte{target}, fields...)...)
	}
	simple := func(key, value string, fields ...[]byte) []byte {
		values := [][]byte{ebmlElement(matroska.IDTagName, []byte(key)), ebmlElement(matroska.IDTagString, []byte(value))}
		return ebmlElement(matroska.IDSimpleTag, append(values, fields...)...)
	}
	data := bytes.Join([][]byte{
		tag(simple("DURATION", "00:00:30.023000000")),
		tag(simple("ENCODER", "Test muxer"), simple("_STATISTICS_TAGS", "BPS DURATION")),
		tag(simple("TITLE", "English title", ebmlElement(0x447A, []byte("eng")), ebmlElement(0x447B, []byte("en-US")), ebmlUintElement(0x4484, 1)),
			simple("TITLE", "French title", ebmlElement(0x447A, []byte("fre")), ebmlUintElement(0x4484, 0))),
	}, nil)
	f := mkvProbeFile{
		r:        bytes.NewReader(data),
		elements: map[uint64]byteSpan{matroska.IDTags: {end: int64(len(data))}},
		tracks:   []mkvProbeTrack{{entry: matroska.TrackEntry{UID: uid}}},
	}
	if !f.readTags(new(ContainerProbe)) {
		t.Fatal("could not read tag groups for the same track")
	}
	want := map[string]string{
		"duration": "00:00:30.023000000", "encoder": "Test muxer", "_statistics_tags": "BPS DURATION",
		"title": "English title", "title-eng": "English title", "title-fre": "French title",
	}
	if got := f.tracks[0].tags; !maps.Equal(got, want) {
		t.Fatalf("track tags = %v, want %v", got, want)
	}
}

func TestMatroskaSegmentTagTargetTypePrefix(t *testing.T) {
	segTag := ebmlElement(matroska.IDTag,
		ebmlElement(matroska.IDTargets, ebmlElement(0x63CA, []byte("MOVIE"))),
		ebmlElement(matroska.IDSimpleTag,
			ebmlElement(matroska.IDTagName, []byte("PART_NUMBER")),
			ebmlElement(matroska.IDTagString, []byte("2")),
		),
	)
	plainTag := ebmlElement(matroska.IDTag,
		ebmlElement(matroska.IDSimpleTag,
			ebmlElement(matroska.IDTagName, []byte("PART_NUMBER")),
			ebmlElement(matroska.IDTagString, []byte("1")),
		),
	)
	data := append(segTag, plainTag...)
	p := &ContainerProbe{Tags: make(map[string]string)}
	f := mkvProbeFile{
		r:        bytes.NewReader(data),
		elements: map[uint64]byteSpan{matroska.IDTags: {end: int64(len(data))}},
	}
	if !f.readTags(p) {
		t.Fatal("failed to read segment tag with TargetType")
	}
	want := map[string]string{"movie/part_number": "2", "track": "1"}
	if !maps.Equal(p.Tags, want) {
		t.Fatalf("segment tags = %v, want %v", p.Tags, want)
	}
}

func TestMatroskaTailUsesBlocksFromIndexedWalk(t *testing.T) {
	cluster := func(blocks ...[]byte) []byte {
		return bytes.Join(append([][]byte{ebmlUintElement(matroska.IDClusterTimestamp, 12000)}, blocks...), nil)
	}
	video := func(relative byte, size int) []byte {
		payload := append([]byte{0x81, 0, relative, 0x80}, make([]byte, size)...)
		return ebmlElement(matroska.IDSimpleBlock, payload)
	}
	// Fixed-size lacing with two frames of two bytes each.
	audio := ebmlElement(matroska.IDSimpleBlock, []byte{0x82, 0, 0, 0x84, 1, 1, 2, 3, 4})
	malformed := ebmlElement(matroska.IDSimpleBlock, []byte{0x82, 0, 0, 0x84, 1, 1, 2, 3})
	opening := cluster(video(0, 1), audio)
	for _, tc := range []struct {
		name string
		tail []byte
		want bool
	}{
		{"both tracks in tail", cluster(video(0, 1), audio), true},
		{"audio only in opening cluster", cluster(video(0, 1)), false},
		{"invalid fixed lace after first sample", cluster(video(0, 1), malformed), false},
		{"oversized keyframe before latest sample", cluster(video(0, maxTailVerifyBytes+1), video(1, 1), audio), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			position := uint64(len(ebmlUintElement(matroska.IDClusterTimestamp, 12000)))
			cue := ebmlElement(matroska.IDCuePoint, ebmlUintElement(matroska.IDCueTime, 12000),
				ebmlElement(matroska.IDCueTrackPositions,
					ebmlUintElement(matroska.IDCueTrack, 1),
					ebmlUintElement(matroska.IDCueClusterPosition, uint64(len(ebmlElement(matroska.IDCluster, opening)))),
					ebmlUintElement(matroska.IDCueRelativePosition, position),
				))
			openingCluster := ebmlElement(matroska.IDCluster, opening)
			data := bytes.Join([][]byte{openingCluster, ebmlElement(matroska.IDCluster, tc.tail), cue}, nil)
			tailEnd := int64(len(data) - len(cue))
			f := mkvProbeFile{
				r:           bytes.NewReader(data),
				clusterEnd:  tailEnd,
				opening:     byteSpan{int64(len(openingCluster) - len(opening)), int64(len(openingCluster))},
				elements:    map[uint64]byteSpan{matroska.IDCues: {tailEnd, int64(len(data))}},
				tickSeconds: 0.001,
				tracks: []mkvProbeTrack{
					{entry: matroska.TrackEntry{Number: 1, Type: matroska.TrackTypeVideo}},
					{entry: matroska.TrackEntry{Number: 2, Type: matroska.TrackTypeAudio}},
				},
			}
			if _, got := f.confirmTail(t.Context(), 12, true); got != tc.want {
				t.Fatalf("confirmTail = %v, want %v", got, tc.want)
			}
			if f.tracks[1].first.size() != 2 {
				t.Fatalf("opening audio frame size = %d, want 2", f.tracks[1].first.size())
			}
		})
	}
}

type badMiddleReader struct {
	size             int64
	badStart, badEnd int64
}

func (r badMiddleReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > r.size {
		return 0, io.EOF
	}
	if off < r.badEnd && off+int64(len(p)) > r.badStart {
		return 0, errors.New("simulated mid-packet I/O error")
	}
	clear(p)
	return len(p), nil
}

func TestByteSpanReadableChecksMiddleBytesAndBudget(t *testing.T) {
	span := byteSpan{start: 0, end: 128 << 10}
	if !span.readable(badMiddleReader{size: span.end, badStart: span.end, badEnd: span.end}) {
		t.Fatal("healthy 128 KiB span reported unreadable")
	}
	if span.readable(badMiddleReader{size: span.end, badStart: 60 << 10, badEnd: 64 << 10}) {
		t.Fatal("span with mid-packet I/O error reported readable")
	}
	oversized := byteSpan{start: 0, end: maxTailVerifyBytes + 1}
	if oversized.readable(badMiddleReader{size: oversized.end, badStart: oversized.end, badEnd: oversized.end}) {
		t.Fatal("oversized span exceeded tail verify budget instead of falling back")
	}
}

func TestFirstLacedFrameModes(t *testing.T) {
	// Fixed-size lacing: 3 frames of 4 bytes each -> [numFramesMinus1=2, f0(4), f1(4), f2(4)]
	fixed := append([]byte{2}, bytes.Repeat([]byte{0xAA, 0xBB, 0xCC, 0xDD}, 3)...)
	span, ok := firstLacedFrame(bytes.NewReader(fixed), byteSpan{0, int64(len(fixed))}, 2)
	if !ok || span != (byteSpan{1, 5}) {
		t.Fatalf("fixed lace = (%+v, %v), want ({1 5}, true)", span, ok)
	}
	if _, ok := firstLacedFrame(bytes.NewReader(fixed[:len(fixed)-1]), byteSpan{0, int64(len(fixed) - 1)}, 2); ok {
		t.Fatal("non-divisible fixed lace accepted")
	}

	// Xiph lacing: 3 frames of sizes 3, 2, 4 -> [2, 3, 2, f0(3), f1(2), f2(4)]
	xiph := []byte{2, 3, 2, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	span, ok = firstLacedFrame(bytes.NewReader(xiph), byteSpan{0, int64(len(xiph))}, 1)
	if !ok || span != (byteSpan{3, 6}) {
		t.Fatalf("xiph lace = (%+v, %v), want ({3 6}, true)", span, ok)
	}

	// EBML lacing: 3 frames of sizes 4, 6 (+2 -> 63+2=65 -> 0xC1), 5 -> [2, 0x84, 0xC1, f0(4), f1(6), f2(5)]
	ebml := append([]byte{2, 0x84, 0xC1}, make([]byte, 15)...)
	span, ok = firstLacedFrame(bytes.NewReader(ebml), byteSpan{0, int64(len(ebml))}, 3)
	if !ok || span != (byteSpan{3, 7}) {
		t.Fatalf("ebml lace = (%+v, %v), want ({3 7}, true)", span, ok)
	}
}

func TestEAC3SampleRejectsAddbsiAtmosAndAcceptsPlainDDP(t *testing.T) {
	// Build a minimal 6-block 48kHz 5.1 (acmod=7, lfe=1) 640kbps E-AC-3 frame (2560 bytes, frmsiz=1279=0x4FF).
	// Bits after 0x0b77: strmtyp=0(2), substreamid=0(3), frmsiz=1279(11) -> 0x04 0xFF
	// fscod=0(2), numblkscod=3(2), acmod=7(3), lfeon=1(1) -> 0x3F
	// bsid=16(5), dialnorm=0(5), compre=0(1), mixmdate=0(1), infomdate=0(1), addbsie=0(1) -> 0x80 0x00
	frame := make([]byte, 2560)
	frame[0], frame[1] = 0x0b, 0x77
	frame[2], frame[3] = 0x04, 0xFF
	frame[4] = 0x3F
	frame[5], frame[6] = 0x80, 0x00
	s, ok := eac3Sample(bytes.NewReader(frame), byteSpan{0, int64(len(frame))})
	if !ok {
		t.Fatal("plain 640kbps 5.1 E-AC-3 frame rejected")
	}
	if s.CodecName != "eac3" || s.Channels != 6 || s.ChannelLayout != "5.1(side)" || s.SampleRate != "48000" || s.BitRate != "640000" {
		t.Fatalf("unexpected plain E-AC-3 stream: %+v", s)
	}
	// Flip addbsie=1 (bit 13 of bytes[5:7], i.e. 0x04 in byte[6]): must fall back to FFprobe for Atmos JOC.
	frame[6] = 0x04
	if _, ok := eac3Sample(bytes.NewReader(frame), byteSpan{0, int64(len(frame))}); ok {
		t.Fatal("E-AC-3 frame with addbsie=1 (Atmos extension) was not deferred to FFprobe")
	}
}
