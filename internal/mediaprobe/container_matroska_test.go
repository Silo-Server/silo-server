package mediaprobe

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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
		if keyframe {
			// FFprobe has to describe the tracks when the opening can't be
			// read. The end still counts, so it only starts once.
			before, _, _ := bytes.Cut(file, opening)
			copy(file[len(before):], cluster(0, 0xF0))
			f.tracks[0] = mkvProbeTrack{entry: f.tracks[0].entry}
			if _, got := f.confirmTail(t.Context(), 12, true); !got || f.openingRead() {
				t.Fatalf("damaged opening: confirmTail = %v, opening read = %v", got, f.openingRead())
			}
		}
		// Model a longer cluster run without allocating the payload. The
		// index alone should rule out a native tail walk.
		if keyframe {
			f.clusterEnd += 10 << 20
			reader.reads = 0
			if _, got := f.confirmTail(t.Context(), 12, true); got || !f.handOver || reader.reads != 1 {
				t.Fatalf("oversized tail verified=%v with %d reads, want a combined seek after reading just the cues", got, reader.reads)
			}
			// A compact read from a distant keyframe can consume the
			// entire file even when ordinary packet output would be capped.
			if _, got := f.confirmTail(t.Context(), 180, true); got || f.handOver {
				t.Fatal("offered a combined seek from a keyframe 168 seconds early")
			}
			// Two TrueHD tracks can fill the packet limit even with
			// a keyframe less than 30 seconds before the seek.
			for _, n := range []uint64{2, 3} {
				f.tracks = append(f.tracks, mkvProbeTrack{entry: matroska.TrackEntry{
					Number: n, Type: matroska.TrackTypeAudio, CodecID: "A_TRUEHD",
				}})
			}
			if f.confirmTail(t.Context(), 41, true); f.handOver {
				t.Fatal("offered a combined seek through over 70,000 audio packets")
			}
			if f.confirmTail(t.Context(), 13, true); !f.handOver {
				t.Fatal("skipped a nearby cue with two TrueHD tracks")
			}
		}
	}
}

func TestMatroskaChaptersFollowFFmpeg(t *testing.T) {
	atom := func(uid, start uint64) []byte {
		return ebmlElement(0xB6, ebmlUintElement(0x73C4, uid), ebmlUintElement(0x91, start))
	}
	ended := func(uid, start, end uint64) []byte {
		return ebmlElement(0xB6, ebmlUintElement(0x73C4, uid), ebmlUintElement(0x91, start), ebmlUintElement(0x92, end))
	}
	for _, tc := range []struct {
		name  string
		atoms [][]byte
		want  []Chapter // nil when FFprobe has to settle the list
	}{
		{"no end times, one past the end", [][]byte{atom(1, 0), atom(2, 2e9), atom(3, 4e9)}, []Chapter{{Start: 0, End: 2}, {Start: 2, End: 3.5}, {Start: 4, End: 4}}},
		{"two at one time", [][]byte{ended(1, 0, 2e9), ended(2, 2e9, 3e9), ended(3, 2e9, 4e9)}, nil},
		{"no ID", [][]byte{ended(1, 0, 2e9), ended(0, 2e9, 4e9)}, nil},
		{"one ID twice", [][]byte{ended(1, 0, 2e9), ended(1, 2e9, 4e9)}, nil},
		{"a start that rounds to zero", [][]byte{ended(1, 1, 2e9), ended(2, 2e9, 4e9)}, nil},
	} {
		data := ebmlElement(0x45B9, tc.atoms...)
		f := mkvProbeFile{r: bytes.NewReader(data), elements: map[uint64]byteSpan{matroska.IDChapters: {end: int64(len(data))}}}
		p := ContainerProbe{Start: 0.5, Duration: 3}
		if ok := f.readChapters(&p); ok != (tc.want != nil) || ok && !slices.Equal(p.Chapters, tc.want) {
			t.Errorf("%s: read=%v %+v, want %+v", tc.name, ok, p.Chapters, tc.want)
		}
	}
}

func TestAC3AlternateSyntax(t *testing.T) {
	frame := make([]byte, 768) // 192 kb/s stereo at 48 kHz, bitstream ID 6
	copy(frame, "\x0b\x77\x00\x00\x14\x30\x40")
	s, ok := ac3Sample(bytes.NewReader(frame), byteSpan{end: int64(len(frame))})
	if !ok || s.BitRate != "192000" || s.ChannelLayout != "stereo" {
		t.Fatalf("bitstream ID 6 read=%v %+v, want 192 kb/s stereo", ok, s)
	}
	if !matchesAC3Box([]byte{0x0c, 0x11, 0x40}, s) {
		t.Error("the MP4 box of the same stream doesn't match it")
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

// Beside AC-3 the opening pass looks at up to 40 video packets, and the scanner
// gives a file two seconds.
func TestMatroskaOpeningIsQuick(t *testing.T) {
	audio := ebmlElement(matroska.IDSimpleBlock, []byte{0x82, 0, 0, 0x80, 1})
	video := ebmlElement(matroska.IDSimpleBlock, append([]byte{0x81, 0, 0, 0x80}, make([]byte, 20<<10)...))
	file := ebmlElement(matroska.IDCluster, ebmlUintElement(matroska.IDClusterTimestamp, 0), audio, bytes.Repeat(video, 40))
	for _, tt := range []struct {
		name           string
		packets        int
		readable       int
		perRead, perKB time.Duration
		want           time.Duration
	}{
		{"distant storage", 40, len(file), 10 * time.Millisecond, 0, 80 * time.Millisecond},
		{"slow storage", 40, len(file), 0, time.Millisecond, 200 * time.Millisecond},
		{"damage after the last packet needed", 4, 100 << 10, 10 * time.Millisecond, 0, 160 * time.Millisecond},
	} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			f := mkvProbeFile{
				r:          slowReader{bytes.NewReader(file[:tt.readable]), tt.perRead, tt.perKB},
				clusterEnd: int64(len(file)), tickSeconds: 0.001,
				tracks: []mkvProbeTrack{
					{entry: matroska.TrackEntry{Number: 1, Type: matroska.TrackTypeVideo}, needPackets: tt.packets},
					{entry: matroska.TrackEntry{Number: 2, Type: matroska.TrackTypeAudio, CodecID: codecAC3}},
				},
			}
			f.readOpeningClusters(t.Context())
			if took := time.Since(start); !f.openingRead() || took > tt.want {
				t.Errorf("%s: opening read = %v after %v, want at most %v", tt.name, f.openingRead(), took, tt.want)
			}
		})
	}
}

type slowReader struct {
	io.ReaderAt
	perRead, perKB time.Duration
}

func (r slowReader) ReadAt(p []byte, off int64) (int, error) {
	time.Sleep(r.perRead + time.Duration(len(p))*r.perKB/1000) //nolint:forbidigo // Models storage on synctest's clock.
	return r.ReaderAt.ReadAt(p, off)
}

func TestAC3LeavesOtherServicesToFFprobe(t *testing.T) {
	frame := make([]byte, 768) // 192 kb/s stereo at 48 kHz
	copy(frame, "\x0b\x77\x00\x00\x14\x40\x40")
	s, ok := ac3Sample(bytes.NewReader(frame), byteSpan{end: int64(len(frame))})
	if !ok || !matchesAC3Box([]byte{0x10, 0x11, 0x40}, s) {
		t.Fatalf("main service read=%v %+v, want it to match its MP4 box", ok, s)
	}
	frame[5] |= 5
	if _, ok := ac3Sample(bytes.NewReader(frame), byteSpan{end: int64(len(frame))}); ok {
		t.Error("read a commentary service, whose flags FFmpeg changes")
	}
	if matchesAC3Box([]byte{0x10, 0x91, 0x40}, s) {
		t.Error("matched a box for the visually impaired, whose flags FFmpeg changes")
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
	// Info metadata (0x08) names the service in its first three bits. FFmpeg changes the track's flags for commentary (5).
	for service, want := range map[byte]bool{0: true, 5: false} {
		frame[6] = 0x08 | service
		if _, ok := eac3Sample(bytes.NewReader(frame), byteSpan{0, int64(len(frame))}); ok != want {
			t.Fatalf("E-AC-3 service %d read=%v, want %v", service, ok, want)
		}
	}
	// FFmpeg takes the service and sample rate from every packet it reads.
	frame[6] = 0x08
	commentary, lowerRate := bytes.Clone(frame), bytes.Clone(frame)
	commentary[6] |= 5
	lowerRate[4] |= 0x40
	for name, last := range map[string][]byte{"": frame, "commentary": commentary, "44.1 kHz": lowerRate} {
		f := mkvProbeFile{r: bytes.NewReader(slices.Concat(frame, last)), tracks: []mkvProbeTrack{
			{entry: matroska.TrackEntry{Type: matroska.TrackTypeVideo}},
			{entry: matroska.TrackEntry{Type: matroska.TrackTypeAudio, CodecID: codecEAC3}},
		}}
		for at := int64(0); at < 2; at++ {
			block := byteSpan{at * int64(len(frame)), (at + 1) * int64(len(frame))}
			f.readOpening(&f.tracks[1], block, block, 0, 0)
		}
		if ok := f.tracks[1].ac3.CodecName != ""; ok != (name == "") {
			t.Fatalf("E-AC-3 changing to %q read=%v", name, ok)
		}
	}
}

// silentAACFrame rebuilds a frame of silence from FDK AAC, whose padding is
// a repeated byte.
func silentAACFrame(start, padding, end string, size int) []byte {
	return []byte(start + strings.Repeat(padding, size-len(start)-1) + end)
}

func TestAACStreamLeavesHiddenHEAACToFFprobe(t *testing.T) {
	lc := silentAACFrame("\x21\x11\x45\x00\x14\x50\x01\x46\xf8\xb1\x0a", "\x5a", "\x5e", 163)
	he24 := silentAACFrame("\x21\x11\x45\x00\x14\x50\x01\x46\xdd\xf2\x41\x5d\x08\x00\x00\x00\x00\x70\x60\x00\xc0\x0d\xfa\x62\x14", "\xb4", "\xbc", 249)
	he48 := silentAACFrame("\x21\x11\x45\x00\x14\x50\x01\x46\xf0\x2d\xde\x41\x5d\x08\x00\x00\x00\x00\x00\x00\x70\x18\x00\x00\xc0\x0d\xef\x22\x14", "\xb4", "\xbc", 163)
	for _, tc := range []struct {
		name   string
		config string
		frame  []byte
		rate   string // empty when FFprobe has to decide
	}{
		{"AAC-LC", "\x13\x10", lc, "24000"},
		{"HE-AAC over a 24 kHz core", "\x13\x10", he24, ""},
		{"HE-AAC over a 48 kHz core", "\x11\x90", he48, ""},
		{"HE-AAC with a byte after the frame", "\x13\x10", append(he24[:len(he24):len(he24)], 0), ""},
		{"HE-AAC the header denies, which FFmpeg ignores", "\x13\x10\x56\xe5\x00", he24, "24000"},
		{"a frame with sound", "\x13\x10", []byte("\x21\x11\x45\x00\x14\x50\x81\x46"), ""},
		{"5.1 without a marker", "\x11\xb0", lc, ""},
	} {
		s, ok := aacStream(bytes.NewReader(tc.frame), byteSpan{end: int64(len(tc.frame))}, []byte(tc.config))
		if ok != (tc.rate != "") || ok && s.SampleRate != tc.rate {
			t.Errorf("%s: settled=%v at %q Hz, want %q", tc.name, ok, s.SampleRate, tc.rate)
		}
	}
}
