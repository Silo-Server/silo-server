package dovirpu

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"
)

func mp4Box(typ string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	return append(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), append([]byte(typ), body...)...)
}

func nal(payload []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(payload))), payload...)
}

func TestConvertInitAndSegment(t *testing.T) {
	hvcC := make([]byte, 23)
	hvcC[21] = 0xFF // lengthSizeMinusOne 3
	// The DOVI record FFmpeg writes for this repo's Profile 7 test disc.
	dvcC := append([]byte{1, 0, 0x0e, 0x37, 0x60}, make([]byte, 19)...)
	init := mp4Box("moov", mp4Box("trak",
		mp4Box("tkhd", make([]byte, 12), []byte{0, 0, 0, 1}, make([]byte, 64)),
		mp4Box("mdia",
			mp4Box("hdlr", make([]byte, 8), []byte("vide"), make([]byte, 13)),
			mp4Box("minf", mp4Box("stbl", mp4Box("stsd", []byte{0, 0, 0, 0, 0, 0, 0, 1},
				mp4Box("hvc1", make([]byte, 78), mp4Box("hvcC", hvcC), mp4Box("dvcC", dvcC))))))))

	track, err := ConvertInit(init)
	if err != nil || track != (Track{ID: 1, NALLength: 4}) {
		t.Fatalf("ConvertInit = %+v, %v", track, err)
	}
	at := bytes.Index(init, []byte("dvvC"))
	if at < 0 || !bytes.Equal(init[at+4:at+9], []byte{1, 0, 0x10, 0x35, 0x10}) {
		t.Fatalf("DOVI record not relabelled as 8.1: % x", init[at:at+9])
	}

	slice := []byte{0x02, 0x01, 0xAA, 0xBB}
	sample := append(nal(slice), nal(append([]byte{0x7C, 0x01}, fixture(t, "mel_orig.bin")...))...)
	trun := []byte{0, 0, 0x02, 0x01, 0, 0, 0, 1, 0, 0, 0, 0} // data offset + sizes, 1 sample
	trun = binary.BigEndian.AppendUint32(trun, uint32(len(sample)))
	traf := mp4Box("traf", mp4Box("tfhd", []byte{0, 0x02, 0, 0, 0, 0, 0, 1}), mp4Box("trun", trun))
	moof := mp4Box("moof", traf)
	binary.BigEndian.PutUint32(moof[len(moof)-8:], uint32(len(moof)+8)) // data_offset: the mdat payload
	seg := append(moof, mp4Box("mdat", sample)...)
	size := len(seg)

	stats, _, err := ConvertSegment(seg, track)
	if err != nil || stats != (SegmentStats{Converted: 1}) || len(seg) != size {
		t.Fatalf("ConvertSegment = %+v, %v", stats, err)
	}
	got := seg[len(moof)+8:]
	want81 := append([]byte{0x7C, 0x01}, fixture(t, "mel_to_81.bin")...)
	filler := got[len(nal(slice)) : len(got)-len(nal(want81))]
	if !bytes.Equal(got[:len(nal(slice))], nal(slice)) ||
		!bytes.Equal(got[len(got)-len(nal(want81)):], nal(want81)) ||
		filler[4]>>1 != 38 || filler[len(filler)-1] != 0x80 ||
		int(binary.BigEndian.Uint32(filler)) != len(filler)-4 {
		t.Fatalf("sample = % x", got)
	}
	if stats, _, err := ConvertSegment(seg, track); err != nil || stats != (SegmentStats{}) {
		t.Fatalf("second pass = %+v, %v", stats, err)
	}
}

// A stray byte in an audio traf must not prevent conversion of the video
// track. The same padding is an error if we cannot rule out the video track.
func TestConvertSegmentSkipsOnlyUnrelatedTrack(t *testing.T) {
	tfhd := func(id byte) []byte {
		return mp4Box("tfhd", []byte{0, 2, 0, 0, 0, 0, 0, id})
	}
	sample := nal(append([]byte{0x7c, 1}, fixture(t, "mel_orig.bin")...))
	trun := mp4Box("trun", []byte{0, 0, 2, 1, 0, 0, 0, 1, 0, 0, 0, 0}, binary.BigEndian.AppendUint32(nil, uint32(len(sample))))
	video := mp4Box("traf", tfhd(1), trun)
	// Track ID zero is reserved, so it cannot identify another track.
	for _, tc := range []struct {
		name   string
		header []byte
		skip   bool
	}{
		{"missing header", nil, false},
		{"reserved ID", tfhd(0), false},
		{"video", tfhd(1), false},
		{"audio", tfhd(2), true},
	} {
		padded := mp4Box("traf", tc.header, []byte{0})
		moof := mp4Box("moof", padded, video)
		binary.BigEndian.PutUint32(moof[len(moof)-8:], uint32(len(moof)+8))
		seg := append(moof, mp4Box("mdat", sample)...)
		stats, _, err := ConvertSegment(seg, Track{ID: 1, NALLength: 4})
		if tc.skip {
			if err != nil || stats != (SegmentStats{Converted: 1}) {
				t.Errorf("padded audio: %+v, %v", stats, err)
			}
		} else if err == nil {
			t.Errorf("accepted malformed fragment with %s", tc.name)
		}
	}
}

type segmentFile struct {
	*os.File
	read   int
	failAt int64
	size   int64
}

func (f *segmentFile) ReadAt(b []byte, off int64) (int, error) {
	if f.failAt > 0 && off <= f.failAt && off+int64(len(b)) > f.failAt {
		return 0, io.ErrUnexpectedEOF
	}
	n, err := f.File.ReadAt(b, off)
	f.read += n
	// ReaderAt may return EOF alongside a complete final read.
	if err == nil && off+int64(n) == f.size {
		return n, io.EOF
	}
	return n, err
}

// Only the NAL headers and RPUs are needed for conversion. A late read
// failure must leave even the first fragment ready to retry.
func TestConvertSegmentFileSkipsVideo(t *testing.T) {
	track := Track{ID: 1, NALLength: 4}
	rpu := nal(append([]byte{0x7c, 1}, fixture(t, "mel_orig.bin")...))
	video := nal(append([]byte{2, 1}, make([]byte, 1<<20)...))
	padded := nal(append([]byte{0x7C, 1}, escape(append(unescape(rpu[6:]), make([]byte, 8192)...))...))
	sample := bytes.Join([][]byte{rpu, video, padded}, nil)
	trun := []byte{0, 0, 2, 1, 0, 0, 0, 1, 0, 0, 0, 0}
	trun = binary.BigEndian.AppendUint32(trun, uint32(len(sample)))
	traf := mp4Box("traf", mp4Box("tfhd", []byte{0, 2, 0, 0, 0, 0, 0, 1}), mp4Box("trun", trun))
	moof := append(binary.BigEndian.AppendUint64([]byte{0, 0, 0, 1, 'm', 'o', 'o', 'f'}, uint64(16+len(traf))), traf...)
	binary.BigEndian.PutUint32(moof[len(moof)-8:], uint32(len(moof)+8))
	fragment := append(moof, mp4Box("mdat", sample)...)
	original := append(fragment, fragment...)
	lastRPU := len(original) - 1
	// Force a separate read after the unrelated track has been identified.
	audio := mp4Box("traf", mp4Box("tfhd", []byte{0, 2, 0, 0, 0, 0, 0, 2}),
		mp4Box("free", make([]byte, 1024)), mp4Box("free"))
	original = append(original, mp4Box("moof", audio)...)
	fd, err := os.CreateTemp(t.TempDir(), "*.m4s")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fd.Close() }()
	if _, err = fd.Write(original); err != nil {
		t.Fatal(err)
	}
	f := &segmentFile{File: fd, size: int64(len(original))}
	got := make([]byte, len(original))
	for _, at := range []int{lastRPU, len(original) - 1} {
		f.failAt = int64(at)
		if stats, err := ConvertSegmentFile(f, track); !errors.Is(err, io.ErrUnexpectedEOF) || stats != (SegmentStats{}) {
			t.Fatalf("late read at %d: %+v, %v", at, stats, err)
		}
		if _, err = fd.ReadAt(got, 0); err != nil || !bytes.Equal(got, original) {
			t.Fatalf("file changed before retry: %v", err)
		}
	}

	f.failAt, f.read = 0, 0
	stats, err := ConvertSegmentFile(f, track)
	if err != nil || stats != (SegmentStats{Converted: 4}) {
		t.Fatalf("conversion = %+v, %v", stats, err)
	}
	if f.read >= len(video) {
		t.Errorf("read %d bytes for four RPUs and two large video NALs", f.read)
	}
	if _, _, err = ConvertSegment(original, track); err != nil {
		t.Fatal(err)
	}
	if _, err = fd.ReadAt(got, 0); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("file differs from in-memory conversion: %v", err)
	}
}

func TestConvertSegmentFileRejectsOverlappingRuns(t *testing.T) {
	sample := nal(append([]byte{0x7c, 1}, fixture(t, "mel_orig.bin")...))
	trun := mp4Box("trun", []byte{0, 0, 2, 1, 0, 0, 0, 1, 0, 0, 0, 0}, binary.BigEndian.AppendUint32(nil, uint32(len(sample))))
	tfhd := mp4Box("tfhd", []byte{0, 2, 0, 0, 0, 0, 0, 1})
	binary.BigEndian.PutUint32(trun[16:], uint32(8+8+len(tfhd)+2*len(trun)+8))
	seg := append(mp4Box("moof", mp4Box("traf", tfhd, trun, trun)), mp4Box("mdat", sample)...)
	f, err := os.CreateTemp(t.TempDir(), "*.m4s")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Write(seg); err != nil {
		t.Fatal(err)
	}
	if _, err := ConvertSegmentFile(f, Track{ID: 1, NALLength: 4}); err == nil {
		t.Fatal("accepted two runs sharing a sample")
	}
	got := make([]byte, len(seg))
	if _, err = f.ReadAt(got, 0); err != nil || !bytes.Equal(got, seg) {
		t.Fatalf("overlap changed the segment: %v", err)
	}
}

// An RPU that reuses the previous mapping keeps its length when converted,
// so it is rewritten in place with no filler rather than dropped.
func TestConvertSampleKeepsSameLengthRPU(t *testing.T) {
	// Rebuild dovi_tool's MEL RPU with use_prev_vdr_rpu_flag set and the
	// mapping removed.
	mel := fixture(t, "mel_orig.bin")
	d := unescape(mel)
	crcAt := len(d) - 5
	for d[crcAt+4] == 0 { // trailing zero bytes
		crcAt--
	}
	c := converter{r: bitReader{data: d[:crcAt], pos: 8}}
	_, _, compressed := c.header()
	usePrev := c.r.pos - 1
	c.mapping()
	dmStart := c.r.pos
	c.dm(compressed)
	if c.err != nil {
		t.Fatal(c.err)
	}
	var w bitWriter
	w.copyBits(d, 8, usePrev)
	w.bits(1, 1) // use_prev_vdr_rpu_flag
	w.ue(0)      // prev_vdr_rpu_id
	w.copyBits(d, dmStart, c.r.pos)
	w.align()
	w.copyBits(d, c.r.pos, crcAt*8)
	body := append([]byte{0x19}, w.out...)
	body = binary.BigEndian.AppendUint32(body, crc32MPEG2(w.out))
	rpu := escape(append(body, 0x80))

	if out, err := ConvertRPU(rpu); err != nil || len(out) != len(rpu) || bytes.Equal(out, rpu) {
		t.Fatalf("ConvertRPU = %d bytes, %v; want a converted RPU of %d bytes", len(out), err, len(rpu))
	}
	sample := nal(append([]byte{0x7C, 0x01}, rpu...))
	var stats SegmentStats
	r := segmentReader{window: sample, size: len(sample)}
	var changes []change
	if err := r.convertSample(0, len(sample), 4, &stats, &changes); err != nil || stats != (SegmentStats{Converted: 1}) || sample[4]>>1 != 62 {
		t.Fatalf("convertSample = %+v, %v, NAL type %d", stats, err, sample[4]>>1)
	}
}
