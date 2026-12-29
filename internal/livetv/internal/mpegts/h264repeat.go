package mpegts

// A picture that shows the one before it again, for a stream that lost some: a P picture
// in which every macroblock is skipped. It is some twenty bytes, needs no encoder, and is
// written by the stream's own parameter sets, so that a decoder is told nothing new.

// H264Sequence is what of a sequence parameter set a slice header is written by.
type H264Sequence struct {
	id                    uint32
	frameNumBits, pocBits int
	pocType               uint32
	macroblocks           int
	frames, monochrome    bool
	gaps                  bool // frame_num may skip values, so a skip says nothing
}

// H264Picture is the same of a picture parameter set.
type H264Picture struct {
	sequence                                                 uint32
	arithmetic, bottomField, weighted, deblocking, redundant bool
	quantizer                                                int
}

// H264Slice is the start of a slice's header.
type H264Slice struct {
	IDR bool
	// First is one that begins with the picture's first macroblock.
	First bool
	// Reference is nal_ref_idc: 0 for a picture that no other refers to.
	Reference byte
	Set       uint32
	// Number is frame_num: how many reference pictures there were, in so many bits.
	Number uint32
	// Order is when it is shown, counted on in so many bits (H264Sequence.Orders).
	Order uint32
}

// ParseH264Sequence reads a sequence parameter set after its unit header. ok is false for
// one RepeatH264 can't write pictures by: with fields, or an order of pictures of type 1.
func ParseH264Sequence(payload []byte) (s H264Sequence, ok bool) {
	r := &BitReader{b: Unescape(payload)}
	profile := r.Bits(8)
	r.Bits(16) // constraints and level
	s.id = r.ue()
	if highProfiles[profile] {
		chroma := r.ue()
		s.monochrome = chroma == 0
		if chroma == 3 {
			return s, false
		}
		r.ue()
		r.ue()
		r.Bit()
		if r.Bit() == 1 {
			skipScalingLists(r, chroma)
		}
	} else if !baseProfiles[profile] {
		return s, false
	}
	s.frameNumBits = int(r.ue()) + 4
	switch s.pocType = r.ue(); s.pocType {
	case 0:
		s.pocBits = int(r.ue()) + 4
	case 2:
	default:
		return s, false
	}
	if r.ue() == 0 {
		return s, false // there is never one to repeat
	}
	s.gaps = r.Bit() == 1
	width, height := r.ue()+1, r.ue()+1
	s.frames = r.Bit() == 1
	if r.err != nil || !s.frames || s.frameNumBits > 16 || s.pocBits > 16 || width > 1024 || height > 1024 {
		return s, false
	}
	s.macroblocks = int(width * height)
	return s, true
}

// Has reports that a picture parameter set goes by this sequence's.
func (s H264Sequence) Has(p H264Picture) bool { return p.sequence == s.id }

// Next is the frame_num after n.
func (s H264Sequence) Next(n uint32) uint32 { return (n + 1) & (1<<s.frameNumBits - 1) }

// Orders is how far H264Slice.Order counts before it begins anew, 0 where it says nothing.
func (s H264Sequence) Orders() int64 {
	if s.pocType != 0 {
		return 0
	}
	return 1 << s.pocBits
}

// Numbers is how many values frame_num has.
func (s H264Sequence) Numbers() int64 { return 1 << s.frameNumBits }

// Gaps reports a stream whose frame_num may skip values with nothing lost.
func (s H264Sequence) Gaps() bool { return s.gaps }

// ParseH264Picture reads a picture parameter set after its unit header.
func ParseH264Picture(payload []byte) (id uint32, p H264Picture, ok bool) {
	r := &BitReader{b: Unescape(payload)}
	id = r.ue()
	p.sequence = r.ue()
	p.arithmetic, p.bottomField = r.Bit() == 1, r.Bit() == 1
	if r.ue() != 0 {
		return id, p, false // slice groups
	}
	r.ue()
	r.ue()
	p.weighted = r.Bit() == 1
	r.Bits(2)
	p.quantizer = 26 + int(r.se())
	r.se()
	r.se()
	p.deblocking = r.Bit() == 1
	r.Bit()
	p.redundant = r.Bit() == 1
	return id, p, r.err == nil
}

// ParseH264Slice reads the start of a slice from its unit header on.
func ParseH264Slice(unit []byte, s H264Sequence) (h H264Slice, ok bool) {
	if len(unit) < 2 {
		return h, false
	}
	r := &BitReader{b: Unescape(unit[1:min(len(unit), 64)])}
	h.IDR, h.Reference = unit[0]&0x1F == 5, unit[0]>>5&3
	h.First = r.ue() == 0
	r.ue()
	h.Set = r.ue()
	h.Number = r.Bits(s.frameNumBits)
	if h.IDR {
		r.ue()
	}
	h.Order = r.Bits(s.pocBits)
	return h, r.err == nil
}

// KeptForGood reports a keyframe that is a long-term reference picture, from its first
// slice. It stays where RepeatH264's pictures need room, until one says that it goes.
func KeptForGood(unit []byte, s H264Sequence, p H264Picture) bool {
	r := &BitReader{b: Unescape(unit[1:min(len(unit), 64)])}
	r.ue()
	r.ue()
	r.ue()
	r.Bits(s.frameNumBits)
	r.ue()
	if s.pocType == 0 {
		r.Bits(s.pocBits)
		if p.bottomField {
			r.se()
		}
	}
	if p.redundant {
		r.ue()
	}
	r.Bit() // what is still to be shown
	return r.Bit() == 1
}

// RepeatH264 is a picture in the place of another, shown when that was to be and referred
// to if that was, that repeats the newest reference picture. number is its frame_num.
func RepeatH264(s H264Sequence, p H264Picture, instead H264Slice, number uint32) []byte {
	w := &bitWriter{}
	w.ue(0) // from the first macroblock on
	w.ue(0) // a P slice
	w.ue(instead.Set)
	w.bits(number, s.frameNumBits)
	if s.pocType == 0 {
		w.bits(instead.Order, s.pocBits)
		if p.bottomField {
			w.ue(0)
		}
	}
	if p.redundant {
		w.ue(0)
	}
	w.bits(1, 1) // one reference picture, whatever the set says
	w.ue(0)
	w.bits(0, 1)
	if p.weighted {
		w.ue(0)
		if !s.monochrome {
			w.ue(0)
			w.bits(0, 1)
		}
		w.bits(0, 1)
	}
	if instead.Reference > 0 {
		w.bits(0, 1)
	}
	if p.arithmetic {
		w.ue(0)
	}
	w.ue(0) // the set's quantizer
	if p.deblocking {
		w.ue(1) // none
	}
	if p.arithmetic {
		for w.n%8 != 0 {
			w.bits(1, 1)
		}
		w.b = append(w.b, skippedMacroblocks(s.macroblocks, p.quantizer)...)
	} else {
		w.ue(uint32(s.macroblocks)) //nolint:gosec // G115: 1<<20 at most
		w.bits(1, 1)
	}
	return append([]byte{0, 0, 0, 1, instead.Reference<<5 | 1}, escape(w.b)...)
}

// escape is a unit's payload with no start code in it.
func escape(b []byte) []byte {
	out, zeros := make([]byte, 0, len(b)+4), 0
	for _, v := range b {
		if zeros >= 2 && v <= 3 {
			out, zeros = append(out, 3), 0
		}
		if v == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, v)
	}
	return out
}

// skippedMacroblocks is the arithmetic code of a slice of so many skipped macroblocks
// (H.264, 9.3.4). They take one context, mb_skip_flag's first, for no neighbor of theirs
// is other than skipped.
func skippedMacroblocks(n, quantizer int) []byte {
	pre := min(max(23*min(max(quantizer, 0), 51)>>4+33, 1), 126)
	c := context{state: 63 - pre}
	if pre > 63 {
		c = context{state: pre - 64, likely: 1}
	}
	e := &arithmeticCoder{span: 510, first: true}
	for i := range n {
		e.code(&c, 1)
		e.end(i == n-1)
	}
	return e.w.b
}

type context struct{ state, likely int }

type arithmeticCoder struct {
	low, span   uint32
	outstanding int
	first       bool
	w           bitWriter
}

func (e *arithmeticCoder) put(b uint32) {
	if e.first {
		e.first = false
	} else {
		e.w.bits(b, 1)
	}
	for ; e.outstanding > 0; e.outstanding-- {
		e.w.bits(1-b, 1)
	}
}

func (e *arithmeticCoder) renormalize() {
	for ; e.span < 256; e.span, e.low = e.span<<1, e.low<<1 {
		switch {
		case e.low < 256:
			e.put(0)
		case e.low >= 512:
			e.low -= 512
			e.put(1)
		default:
			e.low -= 256
			e.outstanding++
		}
	}
}

func (e *arithmeticCoder) code(c *context, bin int) {
	unlikely := uint32(unlikelySpan[c.state][e.span>>6&3])
	e.span -= unlikely
	switch {
	case bin != c.likely:
		e.low, e.span = e.low+e.span, unlikely
		if c.state == 0 {
			c.likely = 1 - c.likely
		}
		c.state = int(afterUnlikely[c.state])
	case c.state < 62:
		c.state++
	}
	e.renormalize()
}

// end codes whether the slice ends here, and what is left when it does. The last bit is
// the stop bit of the unit.
func (e *arithmeticCoder) end(last bool) {
	if e.span -= 2; last {
		e.low, e.span = e.low+e.span, 2
	}
	e.renormalize()
	if last {
		e.put(e.low >> 9 & 1)
		e.w.bits(e.low>>7&3|1, 2)
	}
}

// bitWriter writes bits, the last byte filled up with zeros.
type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) bits(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[w.n/8] |= byte(v>>i&1) << (7 - w.n%8)
		w.n++
	}
}

func (w *bitWriter) ue(v uint32) {
	n := 0
	for x := v + 1; x > 1; x >>= 1 {
		n++
	}
	w.bits(0, n)
	w.bits(v+1, n+1)
}

// H.264, table 9-45 and 9-44.
var afterUnlikely = [64]byte{0, 0, 1, 2, 2, 4, 4, 5, 6, 7, 8, 9, 9, 11, 11, 12, 13, 13, 15, 15, 16, 16, 18, 18, 19, 19, 21, 21, 22, 22, 23, 24,
	24, 25, 26, 26, 27, 27, 28, 29, 29, 30, 30, 30, 31, 32, 32, 33, 33, 33, 34, 34, 35, 35, 35, 36, 36, 36, 37, 37, 37, 38, 38, 63}

var unlikelySpan = [64][4]byte{{128, 176, 208, 240}, {128, 167, 197, 227}, {128, 158, 187, 216}, {123, 150, 178, 205}, {116, 142, 169, 195}, {111, 135, 160, 185}, {105, 128, 152, 175}, {100, 122, 144, 166},
	{95, 116, 137, 158}, {90, 110, 130, 150}, {85, 104, 123, 142}, {81, 99, 117, 135}, {77, 94, 111, 128}, {73, 89, 105, 122}, {69, 85, 100, 116}, {66, 80, 95, 110},
	{62, 76, 90, 104}, {59, 72, 86, 99}, {56, 69, 81, 94}, {53, 65, 77, 89}, {51, 62, 73, 85}, {48, 59, 69, 80}, {46, 56, 66, 76}, {43, 53, 63, 72},
	{41, 50, 59, 69}, {39, 48, 56, 65}, {37, 45, 54, 62}, {35, 43, 51, 59}, {33, 41, 48, 56}, {32, 39, 46, 53}, {30, 37, 43, 50}, {29, 35, 41, 48},
	{27, 33, 39, 45}, {26, 31, 37, 43}, {24, 30, 35, 41}, {23, 28, 33, 39}, {22, 27, 32, 37}, {21, 26, 30, 35}, {20, 24, 29, 33}, {19, 23, 27, 31},
	{18, 22, 26, 30}, {17, 21, 25, 28}, {16, 20, 23, 27}, {15, 19, 22, 25}, {14, 18, 21, 24}, {14, 17, 20, 23}, {13, 16, 19, 22}, {12, 15, 18, 21},
	{12, 14, 17, 20}, {11, 14, 16, 19}, {11, 13, 15, 18}, {10, 12, 15, 17}, {10, 12, 14, 16}, {9, 11, 13, 15}, {9, 11, 12, 14}, {8, 10, 12, 14},
	{8, 9, 11, 13}, {7, 9, 11, 12}, {7, 9, 10, 12}, {7, 8, 10, 11}, {6, 8, 9, 11}, {6, 7, 9, 10}, {6, 7, 8, 9}, {2, 2, 2, 2}}
