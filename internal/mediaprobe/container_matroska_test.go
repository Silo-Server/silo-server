package mediaprobe

import (
	"bytes"
	"errors"
	"io"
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
