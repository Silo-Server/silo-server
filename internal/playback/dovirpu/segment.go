package dovirpu

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
)

// ErrUnsupportedInit reports an init segment that parsed completely but
// cannot be relabelled as Profile 8.1: no video track, no Dolby Vision record,
// or a profile other than 7 or 8. A partly written one fails differently.
var ErrUnsupportedInit = errors.New("dovirpu: init segment cannot carry Profile 8.1")

// ErrNoRPUConverted reports a media segment that has RPUs but none of them
// converted: served, it would carry no Dolby Vision metadata at all.
var ErrNoRPUConverted = errors.New("dovirpu: no RPU in the segment could be converted")

// Track describes the video track of a fragmented MP4 init segment.
type Track struct {
	ID        uint32
	NALLength int // bytes in each NAL length prefix, from hvcC
}

// SegmentStats counts what ConvertSegment did to a media segment.
type SegmentStats struct {
	Converted int // RPUs converted to Profile 8.1
	Dropped   int // RPUs replaced by filler because they could not be converted
}

type box struct {
	typ         string
	start, body int // offsets of the header and the payload
	end         int
}

func boxes(b []byte, start, end int) ([]box, error) {
	return (&segmentReader{window: b, size: len(b)}).boxes(start, end)
}

// A segment in memory is its own read window. For files, keep just enough
// lookahead for adjacent box fields and short NALs. A video NAL may span
// megabytes: the next read jumps directly to the following length prefix.
type segmentReader struct {
	file    io.ReaderAt
	readErr error
	size    int
	window  []byte
	offset  int
	runs    [][2]int // disjoint video runs, sorted by file offset
}

// read returns a view valid until the next read. Only an RPU can exceed
// the lookahead window. All offsets are absolute within the segment.
func (r *segmentReader) read(at, n int) ([]byte, error) {
	if at < 0 || n < 0 || n > r.size-at {
		return nil, io.ErrUnexpectedEOF
	}
	if i := at - r.offset; i >= 0 && i <= len(r.window)-n {
		return r.window[i : i+n], nil
	}
	var buf []byte
	if n > cap(r.window) {
		buf = make([]byte, n)
	} else {
		r.offset = at
		r.window = r.window[:min(cap(r.window), r.size-at)]
		buf = r.window
	}
	if err := readFullAt(r.file, buf, int64(at)); err != nil {
		r.readErr = err
		return nil, err
	}
	return buf[:n], nil
}

// boxes returns the complete boxes before a malformed header. A read
// failure always discards the prefix.
func (r *segmentReader) boxes(start, end int) ([]box, error) {
	var out []box
	for i := start; i < end; {
		if end-i < 8 {
			return out, errors.New("dovirpu: truncated MP4 box")
		}
		b, err := r.read(i, min(16, end-i))
		if err != nil {
			return nil, err
		}
		size, hdr := int(binary.BigEndian.Uint32(b)), 8
		if size == 1 {
			if end-i < 16 {
				return out, errors.New("dovirpu: truncated MP4 box")
			}
			wide := binary.BigEndian.Uint64(b[8:])
			if wide > math.MaxInt {
				return out, errors.New("dovirpu: bad MP4 box size")
			}
			size, hdr = int(wide), 16
		}
		if size < hdr || size > end-i {
			return out, errors.New("dovirpu: bad MP4 box size")
		}
		out = append(out, box{typ: string(b[4:8]), start: i, body: i + hdr, end: i + size})
		i += size
	}
	return out, nil
}

func child(b []byte, parent box, path ...string) (box, bool) {
	for _, typ := range path {
		kids, err := boxes(b, parent.body, parent.end)
		if err != nil {
			return box{}, false
		}
		found := false
		for _, k := range kids {
			if k.typ == typ {
				parent, found = k, true
				break
			}
		}
		if !found {
			return box{}, false
		}
	}
	return parent, true
}

// ConvertInit relabels the video track's Dolby Vision record in an fMP4 init
// segment from Profile 7 (dvcC, EL present, compatibility id 6) to Profile
// 8.1 (dvvC, no EL, compatibility id 1), in place. A record that is already
// Profile 8 is left alone. It returns the video track for ConvertSegment.
func ConvertInit(b []byte) (Track, error) {
	top, err := boxes(b, 0, len(b))
	if err != nil {
		return Track{}, err
	}
	sawMoov := false
	for _, moov := range top {
		if moov.typ != "moov" {
			continue
		}
		sawMoov = true
		traks, err := boxes(b, moov.body, moov.end)
		if err != nil {
			return Track{}, err
		}
		for _, trak := range traks {
			hdlr, ok := child(b, trak, "mdia", "hdlr")
			if trak.typ != "trak" || !ok || hdlr.end-hdlr.body < 12 || string(b[hdlr.body+8:hdlr.body+12]) != "vide" {
				continue
			}
			return convertVideoTrak(b, trak)
		}
	}
	if !sawMoov {
		// FFmpeg is still writing it, e.g. recreated empty after a restart.
		return Track{}, errors.New("dovirpu: init segment has no moov yet")
	}
	return Track{}, fmt.Errorf("%w: no video track", ErrUnsupportedInit)
}

func convertVideoTrak(b []byte, trak box) (Track, error) {
	tkhd, ok := child(b, trak, "tkhd")
	stsd, ok2 := child(b, trak, "mdia", "minf", "stbl", "stsd")
	if !ok || !ok2 || stsd.end-stsd.body < 16 {
		return Track{}, errors.New("dovirpu: incomplete video track")
	}
	idAt := tkhd.body + 12 // version 0: flags, creation and modification times
	if b[tkhd.body] == 1 {
		idAt = tkhd.body + 20
	}
	if idAt+4 > tkhd.end {
		return Track{}, errors.New("dovirpu: short tkhd")
	}
	track := Track{ID: binary.BigEndian.Uint32(b[idAt:])}

	// stsd: version/flags, entry count, then the visual sample entry, whose
	// child boxes start after its 78 bytes of fixed fields.
	entries, err := boxes(b, stsd.body+8, stsd.end)
	if err != nil || len(entries) == 0 || entries[0].end-entries[0].body < 78 {
		return Track{}, errors.New("dovirpu: bad sample entry")
	}
	kids, err := boxes(b, entries[0].body+78, entries[0].end)
	if err != nil {
		return Track{}, err
	}
	var dv *box
	for i, k := range kids {
		switch k.typ {
		case "hvcC":
			if k.end-k.body < 23 {
				return Track{}, errors.New("dovirpu: short hvcC")
			}
			track.NALLength = int(b[k.body+21]&3) + 1
		case "dvcC", "dvvC":
			dv = &kids[i]
		}
	}
	if track.NALLength == 0 || dv == nil || dv.end-dv.body < 5 {
		return Track{}, fmt.Errorf("%w: no hvcC or Dolby Vision record", ErrUnsupportedInit)
	}
	p := b[dv.body:]
	switch profile := p[2] >> 1; profile {
	case 8:
		return track, nil
	case 7:
		level := (p[2]&1)<<5 | p[3]>>3
		copy(b[dv.start+4:], "dvvC")
		p[2] = 8<<1 | level>>5
		p[3] = (level&31)<<3 | 0b101 // rpu present, no EL, bl present
		p[4] = 1<<4 | p[4]&0x0F      // compatibility id 1
		return track, nil
	default:
		return Track{}, fmt.Errorf("%w: Dolby Vision profile %d", ErrUnsupportedInit, profile)
	}
}

// ConvertSegment converts every Profile 7 RPU of track in an fMP4 media
// segment to Profile 8.1, in place and without changing any size: each
// converted RPU is preceded by a filler-data NAL that takes up the bytes it
// saved. An RPU that cannot be converted becomes filler entirely, so that
// frame plays its HDR10 base layer. It returns the byte ranges it changed.
func ConvertSegment(b []byte, track Track) (SegmentStats, [][2]int, error) {
	r := segmentReader{window: b, size: len(b)}
	stats, changes, err := r.convert(track)
	var dirty [][2]int
	for _, c := range changes {
		dirty = append(dirty, [2]int{c.at, c.at + len(c.data)})
	}
	return stats, dirty, err
}

type change struct {
	at   int
	data []byte
}

func (r *segmentReader) convert(track Track) (SegmentStats, []change, error) {
	var stats SegmentStats
	var changes []change
	if track.NALLength < 1 || track.NALLength > 4 {
		return stats, nil, errors.New("dovirpu: bad NAL length size")
	}
	top, err := r.boxes(0, r.size)
	if err != nil {
		return stats, nil, err
	}
	for _, moof := range top {
		if moof.typ != "moof" {
			continue
		}
		samples, err := r.videoSamples(moof, track.ID)
		if err != nil {
			return stats, changes, err
		}
		for _, s := range samples {
			before := len(changes)
			if err := r.convertSample(s[0], s[1], track.NALLength, &stats, &changes); err != nil {
				return stats, changes[:before], err
			}
		}
	}
	return stats, changes, nil
}

// videoSamples returns the [start, end) file offsets of track's samples in
// one moof's runs.
func (r *segmentReader) videoSamples(moof box, trackID uint32) ([][2]int, error) {
	trafs, err := r.boxes(moof.body, moof.end)
	if err != nil {
		return nil, err
	}
	var out [][2]int
	for _, traf := range trafs {
		if traf.typ != "traf" {
			continue
		}
		runs, boxErr := r.boxes(traf.body, traf.end)
		var tfhd box
		for _, run := range runs {
			if run.typ == "tfhd" {
				tfhd = run
				break
			}
		}
		if tfhd.end-tfhd.body < 8 {
			if boxErr != nil {
				return nil, boxErr
			}
			continue
		}
		// The largest tfhd contains 8 fixed bytes, an 8-byte base and
		// four optional 4-byte fields.
		b, err := r.read(tfhd.body, min(32, tfhd.end-tfhd.body))
		if err != nil {
			return nil, err
		}
		// Ignore a malformed tail only when a complete tfhd identifies
		// another track, e.g. padding after the audio run.
		id := binary.BigEndian.Uint32(b[4:])
		if boxErr != nil && (id == 0 || id == trackID) {
			return nil, boxErr
		}
		if id != trackID {
			continue
		}
		base, defaultSize, err := tfhdDefaults(b, moof.start)
		if err != nil {
			return nil, err
		}
		next := base // a run with no data offset continues where the last one ended
		for _, trun := range runs {
			if trun.typ != "trun" {
				continue
			}
			first := len(out)
			out, err = r.trunSamples(out, trun, base, next, defaultSize)
			if err != nil {
				return nil, err
			}
			if len(out) > first {
				next = out[len(out)-1][1]
				if err := r.addRun(out[first][0], next); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// A staged patch must never be reapplied to the same bytes. Check the
// contiguous extent of each trun, including across moofs. An explicit data
// offset can put a disjoint run earlier in the file.
func (r *segmentReader) addRun(start, end int) error {
	if start == end {
		return nil
	}
	i, _ := slices.BinarySearchFunc(r.runs, start, func(run [2]int, offset int) int { return cmp.Compare(run[0], offset) })
	if i > 0 && start < r.runs[i-1][1] || i < len(r.runs) && end > r.runs[i][0] {
		return errors.New("dovirpu: overlapping sample runs")
	}
	r.runs = slices.Insert(r.runs, i, [2]int{start, end})
	return nil
}

func tfhdDefaults(b []byte, moofStart int) (base int, defaultSize uint32, err error) {
	flags := binary.BigEndian.Uint32(b) & 0xFFFFFF
	at := 8
	base = moofStart
	field := func(n int) uint64 {
		if at+n > len(b) {
			err = errors.New("dovirpu: short tfhd")
			return 0
		}
		v := b[at : at+n]
		at += n
		if n == 8 {
			return binary.BigEndian.Uint64(v)
		}
		return uint64(binary.BigEndian.Uint32(v))
	}
	if flags&0x1 != 0 { // base-data-offset-present
		v := field(8)
		if v > math.MaxInt {
			return 0, 0, errors.New("dovirpu: bad data offset")
		}
		base = int(v)
	} else if flags&0x20000 == 0 { // not default-base-is-moof
		return 0, 0, errors.New("dovirpu: fragment without default-base-is-moof")
	}
	if flags&0x2 != 0 { // sample-description-index-present
		field(4)
	}
	if flags&0x8 != 0 { // default-sample-duration-present
		field(4)
	}
	if flags&0x10 != 0 { // default-sample-size-present
		defaultSize = uint32(field(4)) //nolint:gosec // a 32-bit field
	}
	return base, defaultSize, err
}

func (r *segmentReader) trunSamples(out [][2]int, trun box, base, next int, defaultSize uint32) ([][2]int, error) {
	if trun.end-trun.body < 8 {
		return nil, errors.New("dovirpu: short trun")
	}
	b, err := r.read(trun.body, min(16, trun.end-trun.body))
	if err != nil {
		return nil, err
	}
	flags := binary.BigEndian.Uint32(b) & 0xFFFFFF
	count := int(binary.BigEndian.Uint32(b[4:]))
	at := trun.body + 8
	off := next
	if flags&0x200 == 0 && defaultSize == 0 {
		// shortcut: sizes from trex are not read; FFmpeg writes them in tfhd or trun.
		return nil, errors.New("dovirpu: fragment has no sample sizes")
	}
	if flags&0x1 != 0 { // data-offset-present
		if trun.end-at < 4 {
			return nil, errors.New("dovirpu: short trun")
		}
		off = base + int(int32(binary.BigEndian.Uint32(b[8:]))) //nolint:gosec // a signed 32-bit field
		at += 4
	}
	if flags&0x4 != 0 { // first-sample-flags-present
		if trun.end-at < 4 {
			return nil, errors.New("dovirpu: short trun")
		}
		at += 4
	}
	per := 0
	for _, bit := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&bit != 0 {
			per += 4
		}
	}
	if count < 0 || per > 0 && count > (trun.end-at)/per {
		return nil, errors.New("dovirpu: short trun")
	}
	if count > 0 && (off < 0 || off > r.size) {
		return nil, errors.New("dovirpu: sample outside the segment")
	}
	// With a default size, even a tiny trun can claim billions of samples.
	if count > 0 && flags&0x200 == 0 && (int(defaultSize) <= 0 || count > (r.size-off)/int(defaultSize)) {
		return nil, errors.New("dovirpu: sample outside the segment")
	}
	for range count {
		size := defaultSize
		p := at
		if flags&0x100 != 0 {
			p += 4
		}
		if flags&0x200 != 0 {
			v, err := r.read(p, 4)
			if err != nil {
				return nil, err
			}
			size = binary.BigEndian.Uint32(v)
		}
		at += per
		end := off + int(size)
		if end < off || end > r.size {
			return nil, errors.New("dovirpu: sample outside the segment")
		}
		out = append(out, [2]int{off, end})
		off = end
	}
	return out, nil
}

// convertSample rewrites the RPU NALs of one length-prefixed HEVC sample.
// File-backed changes own their data until the whole segment validates.
func (r *segmentReader) convertSample(start, end, nalLength int, stats *SegmentStats, changes *[]change) error {
	for at := start; at < end; {
		if end-at < nalLength+2 {
			return errors.New("dovirpu: truncated NAL length")
		}
		header, err := r.read(at, nalLength+2)
		if err != nil {
			return err
		}
		n := 0
		for _, c := range header[:nalLength] {
			n = n<<8 | int(c)
		}
		if n < 2 || n > end-at-nalLength {
			return errors.New("dovirpu: bad NAL length")
		}
		pos := at
		at += nalLength + n
		if header[nalLength]>>1&0x3f != 62 {
			continue
		}
		s, err := r.read(pos, at-pos)
		if err != nil {
			return err
		}
		rpu, err := ConvertRPU(s[nalLength+2:])
		if errors.Is(err, ErrProfile8) {
			continue
		}
		// A file read larger than the lookahead already owns its storage.
		if r.file != nil && len(s) <= cap(r.window) {
			s = bytes.Clone(s)
		}
		// The filler takes the bytes the conversion saved: its length prefix,
		// a 2-byte header and the 0x80 trailing byte at minimum. An RPU that
		// reuses the previous mapping converts to the same length and needs
		// none.
		gap := len(s) - (nalLength + 2 + len(rpu))
		if err != nil || gap != 0 && gap < nalLength+3 {
			writeFiller(s, nalLength)
			stats.Dropped++
		} else {
			if gap > 0 {
				writeFiller(s[:gap], nalLength)
			}
			dst := s[gap:]
			putLength(dst, nalLength, 2+len(rpu))
			dst[nalLength], dst[nalLength+1] = 0x7C, 0x01
			copy(dst[nalLength+2:], rpu)
			stats.Converted++
		}
		*changes = append(*changes, change{pos, s})
	}
	return nil
}

// writeFiller fills b with one length-prefixed HEVC filler-data NAL (type 38).
func writeFiller(b []byte, nalLength int) {
	putLength(b, nalLength, len(b)-nalLength)
	b[nalLength], b[nalLength+1] = 0x4C, 0x01
	for i := nalLength + 2; i < len(b)-1; i++ {
		b[i] = 0xFF
	}
	b[len(b)-1] = 0x80
}

func putLength(b []byte, nalLength, n int) {
	for i := nalLength - 1; i >= 0; i-- {
		b[i] = byte(n & 0xFF)
		n >>= 8
	}
}

// File is the part of *os.File the file converters use.
type File interface {
	ReadFile
	io.WriterAt
}

// ReadFile is the part of *os.File InitTrack uses.
type ReadFile interface {
	io.ReaderAt
	Stat() (os.FileInfo, error)
}

// ConvertInitFile applies ConvertInit to an init segment file, writing back
// only the bytes that changed.
func ConvertInitFile(f File) (Track, error) {
	b, err := readAll(f)
	if err != nil {
		return Track{}, err
	}
	orig := bytes.Clone(b)
	t, err := ConvertInit(b)
	if err != nil {
		return t, err
	}
	first, last := 0, len(b)
	for first < last && b[first] == orig[first] {
		first++
	}
	for last > first && b[last-1] == orig[last-1] {
		last--
	}
	if first < last {
		_, err = f.WriteAt(b[first:last], int64(first))
	}
	return t, err
}

// InitTrack returns the video track of an init segment file without
// changing the file.
func InitTrack(f ReadFile) (Track, error) {
	b, err := readAll(f)
	if err != nil {
		return Track{}, err
	}
	return ConvertInit(b)
}

// ConvertSegmentFile applies ConvertSegment to a media segment file, writing
// back only the bytes that changed. The file is left untouched when
// ConvertSegment fails or when the segment has RPUs and none converted
// (ErrNoRPUConverted), so a retry fails the same way instead of finding the
// RPUs already turned into filler.
func ConvertSegmentFile(f File, track Track) (SegmentStats, error) {
	info, err := f.Stat()
	if err != nil {
		return SegmentStats{}, err
	}
	if info.Size() < 0 || info.Size() > math.MaxInt {
		return SegmentStats{}, errors.New("dovirpu: invalid segment size")
	}
	r := segmentReader{file: f, size: int(info.Size()), window: make([]byte, 0, 512)}
	stats, changes, err := r.convert(track)
	// An I/O failure means the file could not be read, even if some
	// earlier RPUs have already been processed in memory.
	if r.readErr != nil {
		return SegmentStats{}, r.readErr
	}
	if err == nil && stats.Converted == 0 && stats.Dropped > 0 {
		err = ErrNoRPUConverted
	}
	if err != nil {
		return stats, err
	}
	if len(changes) == 0 {
		return stats, nil
	}
	// A writer could have truncated or extended skipped video data. Do
	// not let a stale patch extend a truncated segment back out.
	latest, err := f.Stat()
	if err != nil {
		return SegmentStats{}, err
	}
	if latest.Size() != int64(r.size) {
		return SegmentStats{}, errors.New("dovirpu: segment size changed during conversion")
	}
	for _, c := range changes {
		n, err := f.WriteAt(c.data, int64(c.at))
		if err != nil {
			return stats, err
		}
		if n != len(c.data) {
			return stats, io.ErrShortWrite
		}
	}
	return stats, nil
}

func readAll(f ReadFile) ([]byte, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	b := make([]byte, info.Size())
	return b, readFullAt(f, b, 0)
}

func readFullAt(f io.ReaderAt, b []byte, off int64) error {
	n, err := f.ReadAt(b, off)
	// ReaderAt permits a full read ending at the end of the file to report EOF.
	if n == len(b) && err == io.EOF {
		return nil
	}
	if n != len(b) && err == nil {
		return io.ErrUnexpectedEOF
	}
	return err
}
