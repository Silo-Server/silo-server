package hub

import (
	"bytes"
	"slices"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// startScanner finds where a decoder can begin a transport stream: the
// first video stream the program map names, at an access unit that a
// decoder can decode with nothing before it. For H.264 that is an IDR
// picture or a recovery point whose access unit carries the picture
// parameter set the picture names and the sequence parameter set that one
// names; for H.265 a picture the standard lets a decoder start at, with the
// parameter sets; for MPEG-2 video, a sequence header followed by an I
// picture. An
// access unit begins at the first PES after the previous picture: a muxer
// may send the parameter sets or the sequence header in PES packets of their
// own, ahead of the picture's. It reads the program tables and that one
// stream's elementary stream; the random access flag of the transport layer,
// which muxers set on audio and broadcasters set seldom, is not used.
//
// The ring feeds it every packet it stores, with the sequence number of the
// block the packet is in, and asks it for the starts it found.
type startScanner struct {
	tables    mpegts.Tables
	videoPID  int // -1 until the PMT names a video stream we can scan
	videoType byte
	// hevc is set for H.265, which more than one stream type can carry.
	hevc      bool
	audioOnly bool
	// A new program or track invalidates starts held under the old map.
	changed bool
	// remapped is set when the program map becomes another or is lost, until the
	// ring takes it.
	remapped bool
	// resized is set by a picture of another size or format, until the ring
	// takes it.
	resized bool

	// The access unit being read on the video stream.
	unit      bool
	unitStart start
	inPES     bool
	pesHead   []byte // the fixed PES header read so far, which may span packets
	skip      int
	zeros     int
	code      int // what the byte after a start code is to be read as
	sei       []byte
	// nal is the start of the H.264 unit being read (nalType), for the
	// parameter set ids it holds.
	nal      []byte
	nalType  byte
	nalMax   int
	idr      bool
	recovery bool
	// spsIDs and ppsIDs are the parameter sets the unit carries (a PPS with
	// the SPS it names); slicePPS is the PPS its picture names, -1 until read.
	width, height int
	// format is that of the pictures that come now, none until one is known.
	format pictureFormat
	// formats are those of the H.264 parameter sets by id, and ppsSPS the one each
	// picture parameter set names. A picture can use sets that came long before it,
	// and a stream can send sets that no picture uses.
	formats map[int]pictureFormat
	ppsSPS  map[int]int
	// interlaced is set once a picture was, and stays.
	interlaced bool
	spsIDs     []int
	ppsIDs     [][2]int
	slicePPS   int
	// sets are the H.265 parameter sets the unit carries, and lastSets those
	// of the last start: a set that one did not have ends what was held.
	sets, lastSets [][]byte
	sequence       bool
	iPicture       bool
	picture        bool // the unit holds a coded picture yet
	picHeader      int  // MPEG-2 picture header bytes still to read
}

const (
	streamTypeMPEG1 = 0x01
	streamTypeMPEG2 = 0x02
	streamTypeH264  = 0x1B
	streamTypeHEVC  = 0x24
	codecHEVC       = "hevc"
	// transportError is the bit with which a tuner marks a packet it could not
	// put right.
	transportError = 0x80
	// codeNAL and the like say what the byte after a start code is.
	codeNone    = 0
	codeHeader  = 1
	codeSEI     = 2
	codeNAL     = 3
	maxSEIBytes = 256
	// maxNALBytes is what is read of a parameter set or a slice: enough for
	// the ids at its start.
	maxNALBytes = 16
	// maxSetBytes is what is read of an H.264 sequence parameter set, for
	// its picture size, and maxHEVCSetBytes of an H.265 parameter set.
	maxSetBytes     = 512
	maxHEVCSetBytes = 4096
	maxHEVCSets     = 64
	// maxHEVCSEIBytes is what is read of a unit of H.265 messages: an encoder's
	// notes can come before the one that counts (prefer).
	maxHEVCSEIBytes = 64 << 10
	// maxSPS and maxPPS are how many H.264 parameter sets there can be at once.
	maxSPS = 32
	maxPPS = 256
	// pesHeaderBytes is the fixed part of a PES header, up to and with its
	// optional header's length.
	pesHeaderBytes = 9
)

// start is where a reader can begin: the access unit's first packet, at
// offset in block seq, and the program tables to give before it.
type start struct {
	seq    uint64
	offset int
	head   []byte
}

func newStartScanner() *startScanner {
	return &startScanner{videoPID: -1, formats: map[int]pictureFormat{}, ppsSPS: map[int]int{}}
}

// packet reads the packet at offset in block seq, and answers a start it
// concluded. An access unit is concluded when the next one begins.
func (s *startScanner) packet(seq uint64, offset int, p []byte) (at start, found bool) {
	pid := uint16(p[1]&0x1f)<<8 | uint16(p[2])
	pusi := p[1]&0x40 != 0
	if p[1]&transportError != 0 {
		if int(pid) == s.videoPID {
			// Nothing it holds is to be believed, nor what its unit goes on with.
			s.inPES, s.code, s.zeros, s.picHeader, s.nal, s.sei = false, codeNone, 0, 0, s.nal[:0], s.sei[:0]
		}
		return start{}, false
	}
	control := p[3] >> 4 & 0x3
	payload := 4
	if control&0x2 != 0 {
		payload = 5 + int(p[4])
	}
	if control&0x1 == 0 || payload >= len(p) {
		return start{}, false
	}
	body := p[payload:]
	before := s.tables.Current
	if s.tables.Read(pid, pusi, p, body) {
		if program := s.tables.Current; !program.SameStreams(before) {
			s.changed, s.remapped, s.unit, s.inPES = true, true, false, false
			s.width, s.height, s.format, s.lastSets = 0, 0, pictureFormat{}, nil
			clear(s.formats)
			clear(s.ppsSPS)
			s.videoPID, s.videoType, s.hevc = -1, program.Video.Type, program.Video.Codec == codecHEVC
			s.audioOnly = program.Number != 0 && program.Video.Codec == ""
			switch {
			case s.hevc, s.videoType == streamTypeH264, s.videoType == streamTypeMPEG1, s.videoType == streamTypeMPEG2:
				s.videoPID = int(program.Video.PID)
			}
		}
	} else if int(pid) == s.videoPID {
		switch {
		case pusi && s.unit && !s.picture:
			// What came so far (parameter sets, a sequence header) is
			// the start of the picture this PES carries.
			s.zeros = 0
		case pusi:
			at, found = s.unitStart, s.conclude()
			s.begin(seq, offset)
		}
		s.payload(pusi, body)
	}
	return at, found
}

// conclude ends the access unit being read and says whether it was a start. A
// decoder that starts at an H.264 recovery point shows correct pictures after a
// few frames.
func (s *startScanner) conclude() bool {
	if !s.unit {
		return false
	}
	s.endCode()
	if s.hevc {
		if !s.idr || !s.hevcSetsCarried() {
			return false
		}
		s.lastSets = s.sets
		return true
	}
	switch s.videoType {
	case streamTypeH264:
		return (s.idr || s.recovery) && s.setsCarried()
	case streamTypeMPEG1, streamTypeMPEG2:
		return s.sequence && s.iPicture
	}
	return false
}

// setsCarried reports that the unit carries the PPS its picture names and
// the SPS that PPS names.
func (s *startScanner) setsCarried() bool {
	for _, pps := range s.ppsIDs {
		if pps[0] == s.slicePPS {
			for _, sps := range s.spsIDs {
				if sps == pps[1] {
					return true
				}
			}
		}
	}
	return false
}

// hevcSetsCarried reports that the unit carries each kind of H.265
// parameter set.
func (s *startScanner) hevcSetsCarried() bool {
	if len(s.sets) > maxHEVCSets {
		return false
	}
	kinds := 0
	for _, set := range s.sets {
		kinds |= 1 << (mpegts.HEVCUnitType(set[0]) - mpegts.HEVCVPS)
	}
	return kinds == 0b111
}

// begin starts an access unit at the PES start at offset in block seq, with
// the program tables as they are now.
func (s *startScanner) begin(seq uint64, offset int) {
	s.unit = true
	s.unitStart = start{seq: seq, offset: offset, head: s.tables.Head()}
	s.idr, s.recovery, s.sequence, s.iPicture, s.picture = false, false, false, false, false
	s.spsIDs, s.ppsIDs, s.slicePPS, s.sets = s.spsIDs[:0], s.ppsIDs[:0], -1, nil
	s.zeros, s.code, s.picHeader, s.sei, s.nal = 0, codeNone, 0, s.sei[:0], s.nal[:0]
}

// payload scans the video stream's bytes for start codes.
func (s *startScanner) payload(pusi bool, data []byte) {
	if pusi {
		s.inPES, s.pesHead = true, s.pesHead[:0]
	}
	if !s.inPES {
		return
	}
	if len(s.pesHead) < pesHeaderBytes {
		// An adaptation field can leave the first packet too little room
		// for the fixed header; it continues in the next.
		n := min(pesHeaderBytes-len(s.pesHead), len(data))
		s.pesHead, data = append(s.pesHead, data[:n]...), data[n:]
		if len(s.pesHead) < pesHeaderBytes {
			return
		}
		if !bytes.HasPrefix(s.pesHead, []byte{0, 0, 1}) {
			s.inPES = false
			return
		}
		s.skip = int(s.pesHead[8])
	}
	for _, b := range data {
		if s.skip > 0 {
			s.skip--
			continue
		}
		if s.code == codeHeader {
			// The byte after a start code says what follows; for MPEG-2 a
			// picture's is 0x00, so it is read before zeros are counted.
			s.code, s.zeros = codeNone, 0
			s.header(b)
			continue
		}
		switch {
		case s.code == codeSEI && (len(s.sei) < maxSEIBytes || s.hevc && len(s.sei) < maxHEVCSEIBytes):
			s.sei = append(s.sei, b)
		case s.code == codeNAL && len(s.nal) < s.nalMax:
			s.nal = append(s.nal, b)
			if s.videoType == streamTypeH264 && (s.nalType == 1 || s.nalType == 5) {
				// A picture can be one slice: its sets are looked up before it is over.
				if _, _, named := mpegts.SetIDs(s.nalType, s.nal); named {
					s.endCode()
				}
			}
		}
		if s.picHeader > 0 {
			// The second byte of an MPEG-2 picture header holds its type.
			if s.picHeader--; s.picHeader == 0 && b>>3&0x7 == 1 && s.sequence {
				s.iPicture = true
			}
		}
		switch {
		case b == 0:
			s.zeros++
		case b == 1 && s.zeros >= 2:
			// What was read of the unit ends with this start code.
			trim := min(s.zeros, 3) + 1
			switch s.code {
			case codeSEI:
				s.sei = s.sei[:max(0, len(s.sei)-trim)]
			case codeNAL:
				s.nal = s.nal[:max(0, len(s.nal)-trim)]
			}
			s.endCode()
			s.code, s.zeros = codeHeader, 0
		default:
			s.zeros = 0
		}
	}
}

// header reads the byte after a start code.
func (s *startScanner) header(b byte) {
	if s.hevc {
		s.hevcHeader(b)
		return
	}
	if s.videoType != streamTypeH264 {
		switch b {
		case 0xB3:
			s.sequence = true
			s.code, s.nal, s.nalType, s.nalMax = codeNAL, s.nal[:0], 0, maxNALBytes
		case 0xB5:
			s.code, s.nal, s.nalType, s.nalMax = codeNAL, s.nal[:0], mpeg2Extension, maxNALBytes
		case 0x00:
			s.picHeader, s.picture = 2, true
			if s.sequence && s.format.depth == 0 {
				// A header without an extension: MPEG-1's format, as the probe has it.
				s.reformat(pictureFormat{depth: 8, chroma: livetv.Chroma420})
			}
		}
		return
	}
	if b&0x80 != 0 {
		return // not a unit header
	}
	switch t := b & 0x1f; t {
	case 1, 5, 7, 8:
		s.code, s.nal, s.nalType, s.nalMax = codeNAL, s.nal[:0], t, maxNALBytes
		if t == 7 {
			s.nalMax = maxSetBytes
		}
		if t == 5 {
			s.idr = true
		}
		if t == 1 || t == 5 {
			s.picture = true
		}
	case 6:
		s.code, s.sei = codeSEI, s.sei[:0]
	}
}

// hevcHeader is header for H.265: b begins a unit's two-byte header.
func (s *startScanner) hevcHeader(b byte) {
	if b&0x80 != 0 {
		return // not a unit header
	}
	switch t := mpegts.HEVCUnitType(b); {
	case t < mpegts.HEVCVPS:
		s.picture = true
		s.idr = s.idr || mpegts.HEVCIsIRAP(t)
	case t == mpegts.HEVCPrefixSEI:
		s.code, s.sei = codeSEI, s.sei[:0]
	case t <= mpegts.HEVCPPS:
		s.code, s.nal, s.nalMax = codeNAL, append(s.nal[:0], b), maxHEVCSetBytes
	}
}

// hevcSet takes a parameter set just read. The packager begins again as soon
// as it sees one its output does not have, before the picture that brings it
// is complete: it must not find an older start then.
//
// A unit keeps each set once and maxHEVCSets of them at most, whatever a
// stream sends between two pictures. One with more is no start.
func (s *startScanner) hevcSet(set []byte) {
	same := func(held []byte) bool { return bytes.Equal(held, set) }
	if s.lastSets != nil && !slices.ContainsFunc(s.lastSets, same) {
		s.changed, s.resized, s.lastSets = true, true, nil
	}
	if len(s.sets) <= maxHEVCSets && !slices.ContainsFunc(s.sets, same) {
		s.sets = append(s.sets, bytes.Clone(set))
	}
}

// mpeg2Extension is nalType for an extension of MPEG-2's headers.
const mpeg2Extension = 1

// pictureFormat is what of its pictures a decoder may not take. The size is left
// out for MPEG-2, whose header is judged by itself (mpeg2Size).
type pictureFormat struct {
	width, height, depth int
	chroma               livetv.ChromaFormat
	interlaced           bool
	// preferred is the dynamic range an H.265 stream asks for in messages of its
	// own, once it does. The rest of its format is in its parameter sets (hevcSet).
	preferred string
	prefers   bool
}

// is reports the format a stream was found to have, whatever its scan. One that
// is not known yet, or never is, is no other.
func (f pictureFormat) is(found livetv.StreamInfo) bool {
	if f.prefers && f.preferred != found.DynamicRange {
		return false
	}
	return f.depth == 0 || f.depth == found.BitDepth && f.chroma == found.Chroma &&
		(f.width == 0 || f.width == found.Width && f.height == found.Height)
}

// reformat takes the format of the pictures that come now. Broadcasters go from
// interlaced pictures to whole ones and back: that alone changes nothing for a
// player that takes both.
func (s *startScanner) reformat(now pictureFormat) {
	s.interlaced = s.interlaced || now.interlaced
	before := s.format
	before.interlaced = now.interlaced
	s.resized = s.resized || s.format.depth != 0 && before != now
	s.format = now
}

// setsRange is the dynamic range that H.265 parameter sets name.
func setsRange(sets [][]byte) string {
	var info livetv.StreamInfo
	for _, set := range sets {
		if len(set) > 2 && mpegts.HEVCUnitType(set[0]) == mpegts.HEVCSPS {
			_, _ = mpegts.ParseHEVCSPS(set[2:], &info)
		}
	}
	return info.DynamicRange
}

// prefer takes the dynamic range that an H.265 stream asks for, if it does.
func (s *startScanner) prefer(wanted string, asks bool) {
	if !asks {
		return
	}
	before, known := s.format.preferred, s.format.prefers
	if !known && s.lastSets != nil {
		// Keyframes came without it: their range was that of the parameter sets.
		before, known = setsRange(s.lastSets), true
	}
	s.resized = s.resized || known && before != wanted
	s.format.preferred, s.format.prefers = wanted, true
}

// mpeg2Size reads the picture's size, which a sequence header begins with.
func (s *startScanner) mpeg2Size(header []byte) {
	if len(header) < 3 {
		return
	}
	width, height := int(header[0])<<4|int(header[1])>>4, int(header[1]&0xf)<<8|int(header[2])
	if s.width != 0 && (s.width != width || s.height != height) {
		s.changed, s.resized = true, true
	}
	s.width, s.height = width, height
}

// endCode ends the unit after a start code: an SEI read so far is checked
// for a recovery point, and a parameter set or a slice for its ids.
func (s *startScanner) endCode() {
	switch s.code {
	case codeSEI:
		if s.hevc {
			if len(s.sei) > 1 { // behind the header's second byte
				s.prefer(mpegts.HEVCPreferredRange(s.sei[1:]))
			}
		} else if mpegts.SEIHasRecoveryPoint(mpegts.Unescape(s.sei)) {
			s.recovery = true
		}
		s.sei = s.sei[:0]
	case codeNAL:
		if s.hevc {
			s.hevcSet(s.nal)
			s.nal = s.nal[:0]
			break
		}
		if s.videoType != streamTypeH264 {
			if s.nalType != mpeg2Extension {
				s.mpeg2Size(s.nal)
			} else if len(s.nal) > 1 && s.nal[0]>>4 == 1 { // of the sequence
				if chroma := mpegts.Chroma(uint32(s.nal[1]>>1) & 3); chroma != "" {
					s.reformat(pictureFormat{depth: 8, chroma: chroma, interlaced: s.nal[1]&0x8 == 0})
				}
			}
			s.nal = s.nal[:0]
			break
		}
		// The packager can detect a new size before the first picture
		// using it is complete. Drop the old start as soon as it does.
		var picture livetv.StreamInfo
		if s.nalType == 7 {
			if mpegts.ParseSPS(s.nal, &picture) == nil {
				if s.width != 0 && (s.width != picture.Width || s.height != picture.Height) {
					s.changed = true
				}
				s.width, s.height = picture.Width, picture.Height
			}
		}
		id, names, ok := mpegts.SetIDs(s.nalType, s.nal)
		switch {
		case !ok:
		case s.nalType == 7:
			s.spsIDs = append(s.spsIDs, id)
			if picture.Width > 0 && id < maxSPS {
				s.formats[id] = pictureFormat{width: picture.Width, height: picture.Height, depth: picture.BitDepth, chroma: picture.Chroma, interlaced: picture.Interlaced}
			}
		case s.nalType == 8:
			s.ppsIDs = append(s.ppsIDs, [2]int{id, names})
			if id < maxPPS {
				s.ppsSPS[id] = names
			}
		case s.slicePPS < 0:
			s.slicePPS = names
			if set, ok := s.ppsSPS[names]; ok {
				if used, ok := s.formats[set]; ok {
					s.reformat(used)
				}
			}
		}
		s.nal = s.nal[:0]
	}
	s.code = codeNone
}
