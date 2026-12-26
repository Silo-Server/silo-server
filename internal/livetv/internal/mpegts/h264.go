package mpegts

import (
	"bytes"
	"errors"
	"iter"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Unescape removes emulation prevention bytes.
func Unescape(b []byte) []byte {
	if !bytes.Contains(b, []byte{0, 0, 3}) {
		return b
	}
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, c)
	}
	return out
}

// SEIHasRecoveryPoint reports an SEI unit carrying a recovery point message
// (payload type 6).
func SEIHasRecoveryPoint(b []byte) bool {
	for kind := range seiMessages(b) {
		if kind == 6 {
			return true
		}
	}
	return false
}

// seiMessages are the messages of an SEI unit, by payload type, up to one
// that is not whole. H.264 and H.265 write them alike.
func seiMessages(b []byte) iter.Seq2[int, []byte] {
	return func(yield func(int, []byte) bool) {
		// number reads a sum of bytes, which goes on past each 255.
		number := func() (n int, ok bool) {
			for len(b) > 0 {
				v := b[0]
				n, b = n+int(v), b[1:]
				if v != 0xff {
					return n, true
				}
			}
			return 0, false
		}
		for len(b) > 0 && b[0] != 0x80 { // rbsp trailing bits
			kind, ok := number()
			size, sized := number()
			if !ok || !sized || size > len(b) {
				return
			}
			message := b[:size]
			b = b[size:]
			if !yield(kind, message) {
				return
			}
		}
	}
}

var errShortBits = errors.New("mpegts: header cut short")

// BitReader reads a header's bits, the most significant of each byte first.
// Past the end it reads zeros, and err is set.
type BitReader struct {
	b   []byte
	pos int
	err error
}

// NewBitReader reads b.
func NewBitReader(b []byte) *BitReader { return &BitReader{b: b} }

// Pos is how many bits were read, and Err is set once more were than there are.
func (r *BitReader) Pos() int   { return r.pos }
func (r *BitReader) Err() error { return r.err }

func (r *BitReader) Bit() uint32 {
	if r.pos >= len(r.b)*8 {
		r.err = errShortBits
		return 0
	}
	v := uint32(r.b[r.pos/8]>>(7-uint(r.pos%8))) & 1
	r.pos++
	return v
}

func (r *BitReader) Bits(n int) uint32 {
	var v uint32
	for range n {
		v = v<<1 | r.Bit()
	}
	return v
}

// ue reads an unsigned Exp-Golomb code.
func (r *BitReader) ue() uint32 {
	zeros := 0
	for r.Bit() == 0 && r.err == nil {
		zeros++
		if zeros > 31 {
			r.err = errShortBits
			return 0
		}
	}
	return (1 << uint(zeros)) - 1 + r.Bits(zeros)
}

// se reads a signed Exp-Golomb code.
func (r *BitReader) se() int64 {
	v := int64(r.ue())
	if v&1 == 1 {
		return (v + 1) / 2
	}
	return -v / 2
}

// highProfiles carry the chroma and scaling fields in their sequence
// parameter set.
// baseProfiles have no chroma or bit-depth fields: 8-bit 4:2:0 always.
var baseProfiles = map[uint32]bool{66: true, 77: true, 88: true}

var highProfiles = map[uint32]bool{100: true, 110: true, 122: true, 244: true, 44: true, 83: true, 86: true, 118: true, 128: true,
	138: true, 139: true, 134: true, 135: true}

// ParseSPS reads an H.264 sequence parameter set (ITU-T H.264 7.3.2.1.1)
// after its NAL header for the picture size, scan type and frame rate.
func ParseSPS(payload []byte, info *livetv.StreamInfo) error {
	r := &BitReader{b: Unescape(payload)}
	profile := r.Bits(8)
	r.Bits(8) // constraint flags
	level := r.Bits(8)
	r.ue() // seq_parameter_set_id
	// Baseline, Main and Extended are 8-bit 4:2:0 by definition; a profile
	// with the fields says; any other leaves both unknown (0).
	chroma, depth := uint32(0), uint32(0)
	if baseProfiles[profile] {
		chroma, depth = 1, 8
	}
	if highProfiles[profile] {
		chroma = r.ue()
		if chroma == 3 {
			r.Bit()
		}
		// The greater of luma's and chroma's: either above 8 bits is a
		// stream a planner must not copy as 8-bit.
		extra := max(r.ue(), r.ue())
		if extra > 8 || chroma > 3 {
			return errShortBits
		}
		depth = 8 + extra
		r.Bit()
		if r.Bit() == 1 {
			skipScalingLists(r, chroma)
		}
	}
	r.ue() // log2_max_frame_num_minus4
	switch r.ue() {
	case 0:
		r.ue()
	case 1:
		r.Bit()
		r.se()
		r.se()
		n := r.ue()
		if n > 255 {
			return errShortBits
		}
		for range n {
			r.se()
		}
	}
	r.ue() // max_num_ref_frames
	r.Bit()
	widthMBs := r.ue() + 1
	heightUnits := r.ue() + 1
	frameMBsOnly := r.Bit()
	if frameMBsOnly == 0 {
		r.Bit()
	}
	r.Bit()
	var cropL, cropR, cropT, cropB uint32
	if r.Bit() == 1 {
		cropL, cropR, cropT, cropB = r.ue(), r.ue(), r.ue(), r.ue()
	}
	if r.err != nil {
		return r.err
	}
	unitX, unitY := uint32(1), 2-frameMBsOnly
	switch chroma {
	case 1:
		unitX, unitY = 2, 2*(2-frameMBsOnly)
	case 2:
		unitX = 2
	}
	if widthMBs > 1024 || heightUnits > 1024 || max(cropL, cropR, cropT, cropB) > 16384 {
		return errShortBits
	}
	width := int(widthMBs*16) - int(unitX*(cropL+cropR))
	height := int((2-frameMBsOnly)*heightUnits*16) - int(unitY*(cropT+cropB))
	if width <= 0 || height <= 0 || width > 8192 || height > 8192 {
		return errShortBits
	}
	info.Width, info.Height, info.Interlaced = width, height, frameMBsOnly == 0
	info.VideoProfile, info.VideoLevel = h264ProfileName(profile), int(level)
	info.BitDepth = int(depth)
	if depth > 0 {
		info.Chroma = Chroma(chroma)
	}
	if r.Bit() == 1 {
		if rate, ok := vuiFrameRate(r); ok {
			info.FrameRate = rate
		}
	}
	return nil
}

// skipScalingLists reads past the scaling matrices of a sequence parameter
// set.
func skipScalingLists(r *BitReader, chroma uint32) {
	lists := 8
	if chroma == 3 {
		lists = 12
	}
	for i := range lists {
		if r.Bit() == 0 {
			continue
		}
		size := 16
		if i >= 6 {
			size = 64
		}
		last, next := int64(8), int64(8)
		for range size {
			if next != 0 {
				next = (last + r.se() + 256) % 256
			}
			if next != 0 {
				last = next
			}
		}
	}
}

// vuiFrameRate reads the frame rate from the VUI parameters, when they give
// timing.
func vuiFrameRate(r *BitReader) (float64, bool) {
	if r.Bit() == 1 { // aspect_ratio_info_present_flag
		if r.Bits(8) == 255 {
			r.Bits(32)
		}
	}
	if r.Bit() == 1 { // overscan_info_present_flag
		r.Bit()
	}
	if r.Bit() == 1 { // video_signal_type_present_flag
		r.Bits(4)
		if r.Bit() == 1 {
			r.Bits(24)
		}
	}
	if r.Bit() == 1 { // chroma_loc_info_present_flag
		r.ue()
		r.ue()
	}
	if r.Bit() == 0 || r.err != nil {
		return 0, false
	}
	units, scale := r.Bits(32), r.Bits(32)
	if r.err != nil || units == 0 || scale == 0 {
		return 0, false
	}
	return float64(scale) / (2 * float64(units)), true
}

// Chroma maps chroma_format_idc (H.264) and chroma_format (MPEG-2);
// 0, monochrome, has no name and is transcoded.
func Chroma(id uint32) livetv.ChromaFormat {
	switch id {
	case 1:
		return livetv.Chroma420
	case 2:
		return livetv.Chroma422
	case 3:
		return livetv.Chroma444
	}
	return ""
}

// h264ProfileName names an H.264 profile_idc as FFmpeg does, in lower case;
// a number for one it does not name.
func h264ProfileName(profile uint32) string {
	switch profile {
	case 66:
		return "baseline"
	case 77:
		return "main"
	case 88:
		return "extended"
	case 100:
		return "high"
	case 110:
		return "high10"
	case 122:
		return "high422"
	case 244:
		return "high444"
	}
	return strconv.FormatUint(uint64(profile), 10)
}
