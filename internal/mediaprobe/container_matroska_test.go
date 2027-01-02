package mediaprobe

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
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
	commentary := bytes.Clone(frame)
	commentary[5] |= 5
	if _, ok := ac3Sample(bytes.NewReader(commentary), byteSpan{end: int64(len(frame))}); ok {
		t.Error("read a commentary service, whose flags FFmpeg changes")
	}
	if !matchesAC3Box([]byte{0x0c, 0x11, 0x40}, s) {
		t.Error("the MP4 box of the same stream doesn't match it")
	}
	if matchesAC3Box([]byte{0x0c, 0x91, 0x40}, s) {
		t.Error("matched a box for the visually impaired, whose flags FFmpeg changes")
	}
}

func TestMatroskaAC3ThatChangesLater(t *testing.T) {
	cluster := func(bitrate byte) []byte {
		data := ebmlUintElement(matroska.IDClusterTimestamp, 0)
		for i := range byte(ac3OpeningBlocks) {
			frame := make([]byte, 768)
			copy(frame, "\x0b\x77\x00\x00")
			copy(frame[4:], []byte{bitrate, 0x40, 0x40}) // stereo at 48 kHz, bitstream ID 8
			data = append(data, ebmlElement(matroska.IDSimpleBlock, append([]byte{0x81, 0, i, 0x80}, frame...))...)
		}
		return data
	}
	for last, want := range map[byte]bool{0x14: false, 0x1c: true} { // 192 and 384 kb/s
		opening, tail := cluster(0x14), cluster(last)
		f := mkvProbeFile{r: bytes.NewReader(append(bytes.Clone(opening), tail...)), tickSeconds: 0.001, tracks: []mkvProbeTrack{
			{entry: matroska.TrackEntry{Number: 1, Type: matroska.TrackTypeAudio, CodecID: "A_AC3"}}}}
		n := int64(len(opening))
		if !f.readCluster(t.Context(), byteSpan{0, n}, nil, true, nil) || !f.readCluster(t.Context(), byteSpan{n, n + int64(len(tail))}, nil, false, make([]byte, 4096)) {
			t.Fatal("clusters were refused")
		}
		if f.tracks[0].ac3Changes != want {
			t.Errorf("last bitrate code %#x: changes=%v, want %v", last, f.tracks[0].ac3Changes, want)
		}
	}
}

func TestMatroskaAudioStartsWithItsPriming(t *testing.T) {
	block := ebmlElement(matroska.IDSimpleBlock, []byte{0x81, 0, 100, 0x80, 0})
	cluster := append(ebmlUintElement(matroska.IDClusterTimestamp, 0), block...)
	f := mkvProbeFile{r: bytes.NewReader(cluster), tickSeconds: 0.001, tracks: []mkvProbeTrack{
		{entry: matroska.TrackEntry{Number: 1, Type: matroska.TrackTypeAudio, CodecDelay: 21_333_333}}}}
	if !f.readCluster(t.Context(), byteSpan{end: int64(len(cluster))}, nil, true, nil) || math.Abs(f.tracks[0].start-0.1) > 1e-9 {
		t.Fatalf("audio starts at %v s, want 0.1 s as in the bundled FFprobe", f.tracks[0].start)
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

// sealEAC3 ends a frame with the checksum of what follows its sync word.
func sealEAC3(frame []byte) {
	var crc uint16
	for _, v := range frame[2 : len(frame)-2] {
		crc ^= uint16(v) << 8
		for range 8 {
			carry := crc&0x8000 != 0
			if crc <<= 1; carry {
				crc ^= 0x8005
			}
		}
	}
	binary.BigEndian.PutUint16(frame[len(frame)-2:], crc)
}

func TestEAC3SampleTellsAtmosFromPlainDDP(t *testing.T) {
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
	// addbsie (0x04), then six bits of size less one and the additional bytes, the first of which ends in the Atmos flag.
	for _, tc := range []struct {
		name, profile string
		info          [3]byte
		settled       bool
	}{
		{"Atmos", "Dolby Digital Plus + Dolby Atmos", [3]byte{0x04, 0x10, 0x10}, true},
		{"additional bytes without Atmos", "", [3]byte{0x04, 0x10, 0x00}, false},
		{"an Atmos flag without its object count", "", [3]byte{0x04, 0x00, 0x10}, false},
		{"Atmos in a damaged frame", "", [3]byte{0x04, 0x10, 0x10}, false},
	} {
		copy(frame[6:], tc.info[:])
		sealEAC3(frame)
		if strings.Contains(tc.name, "damaged") {
			frame[100] ^= 1
		}
		s, ok := eac3Sample(bytes.NewReader(frame), byteSpan{0, int64(len(frame))})
		if ok != tc.settled || s.Profile != tc.profile {
			t.Errorf("%s: settled=%v as %q, want %v %q", tc.name, ok, s.Profile, tc.settled, tc.profile)
		}
	}
	// Intact frames of 12 bytes that announce 64 additional ones, and 4.
	for _, short := range []string{"\x0b\x77\x00\x05\x3f\x87\xc7\xf0\x10\xc0\x00\x00", "\x0b\x77\x00\x05\x3f\x87\xc4\x30\x10\xc0\x21\x66"} {
		frame := []byte(short)
		sealEAC3(frame)
		if _, ok := eac3Sample(bytes.NewReader(frame), byteSpan{0, int64(len(frame))}); ok {
			t.Errorf("Atmos accepted from the frame %x, which has no room for sound", frame)
		}
	}
	frame[7], frame[8] = 0, 0
	// Info metadata (0x08) names the service in its first three bits. FFmpeg changes the track's flags for commentary (5).
	for service, want := range map[byte]bool{0: true, 5: false} {
		frame[6] = 0x08 | service
		if _, ok := eac3Sample(bytes.NewReader(frame), byteSpan{0, int64(len(frame))}); ok != want {
			t.Fatalf("E-AC-3 service %d read=%v, want %v", service, ok, want)
		}
	}
}

// silentAACFrame rebuilds a frame of silence from FDK AAC, whose padding is
// a repeated byte.
func silentAACFrame(start, padding, end string, size int) []byte {
	return []byte(start + strings.Repeat(padding, size-len(start)-1) + end)
}

func TestAACStreamTellsHEAACByItsFirstFrame(t *testing.T) {
	lc := silentAACFrame("\x21\x11\x45\x00\x14\x50\x01\x46\xf8\xb1\x0a", "\x5a", "\x5e", 163)
	he24 := silentAACFrame("\x21\x11\x45\x00\x14\x50\x01\x46\xdd\xf2\x41\x5d\x08\x00\x00\x00\x00\x70\x60\x00\xc0\x0d\xfa\x62\x14", "\xb4", "\xbc", 249)
	he48 := silentAACFrame("\x21\x11\x45\x00\x14\x50\x01\x46\xf0\x2d\xde\x41\x5d\x08\x00\x00\x00\x00\x00\x00\x70\x18\x00\x00\xc0\x0d\xef\x22\x14", "\xb4", "\xbc", 163)
	// The 24 kHz core has 47 bands, and FFmpeg rejects a frame with more.
	bands47 := silentAACFrame("\x21\x1b\xc5\x00\x7e\x02\x80\x3f\x01\xb7\x7c\x90\x57\x42\x00\x00\x00\x00\x1c\x18\x00\x30\x03\x80", "\x00", "\x00", 249)
	bands48 := silentAACFrame("\x21\x1c\x05\x00\x7e\x22\x80\x3f\x11\xb7\x7c\x90\x57\x42\x00\x00\x00\x00\x1c\x18\x00\x30\x03\x80", "\x00", "\x00", 249)
	for _, tc := range []struct {
		name   string
		config string
		frame  []byte
		rate   string // empty when FFprobe has to decide
	}{
		{"AAC-LC", "\x13\x10", lc, "24000"},
		{"HE-AAC the header leaves out", "\x13\x10", he24, "48000"},
		{"HE-AAC in every band", "\x13\x10", bands47, "48000"},
		{"HE-AAC in more bands than there are", "\x13\x10", bands48, ""},
		{"HE-AAC over a 48 kHz core", "\x11\x90", he48, ""},
		{"HE-AAC with a byte after the frame", "\x13\x10", append(he24[:len(he24):len(he24)], 0), "48000"},
		{"HE-AAC the header denies, which FFmpeg ignores", "\x13\x10\x56\xe5\x00", he24, "24000"},
		{"a frame with sound", "\x13\x10", []byte("\x21\x11\x45\x00\x14\x50\x81\x46"), ""},
		{"declared HE-AAC", "\x13\x10\x56\xe5\x98", he24, "48000"},
		{"HE-AAC declared as its own object", "\x2b\x92\x08\x00", he24, "44100"},
		{"HE-AAC in the header and AAC-LC in the sound", "\x13\x10\x56\xe5\x98", lc, ""},
		{"an extension before the sound it extends", "\x13\x10", []byte("\xc3\xbe\x42\x20\x08\xc1\x18\x38"), ""},
		{"declared HE-AAC that opens with sound", "\x13\x10\x56\xe5\x98", []byte("\x21\x11\x45\x00\x14\x50\x81\x46"), ""},
		{"mono declared HE-AAC, which can be HE-AACv2", "\x13\x08\x56\xe5\x98", he24, ""},
		{"5.1 without a marker", "\x11\xb0", lc, ""},
	} {
		s, ok := aacStream(bytes.NewReader(tc.frame), byteSpan{end: int64(len(tc.frame))}, []byte(tc.config))
		profile := "LC"
		if len(tc.frame) >= len(he24) && !strings.Contains(tc.name, "denies") {
			profile = "HE-AAC"
		}
		if ok != (tc.rate != "") || ok && (s.SampleRate != tc.rate || s.Profile != profile) {
			t.Errorf("%s: settled=%v as %s at %q Hz, want %q", tc.name, ok, s.Profile, s.SampleRate, tc.rate)
		}
	}
}
