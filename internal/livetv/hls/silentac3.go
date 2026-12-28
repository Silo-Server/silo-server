package hls

import (
	"encoding/binary"
	"slices"
)

// FFmpeg passes on with each frame of AC-3 how it is to become stereo, and begins its
// filters anew when that changes. So silence says all that the sound said of it. ATSC
// A/52 is the standard, with E-AC-3 in annex E.

// ac3Rates are sampling frequencies by their codes.
var ac3Rates = [3]int{48000, 44100, 32000}

// ac3Kind is what the headers of AC-3 and E-AC-3 say of the layout, and of how it
// becomes stereo.
type ac3Kind struct {
	version, mode, low uint // mode is the audio coding mode, and low is for low frequencies
	levels, mix        ac3Bits
}

// ac3Bits are bits of a header as they are there.
type ac3Bits struct {
	value uint
	size  int
}

// channels is how many a layout has, but for the low frequencies.
func (a ac3Kind) channels() int { return [8]int{2, 1, 2, 3, 3, 4, 4, 5}[a.mode] }

func (a ac3Kind) hasCenter() bool   { return a.mode&1 != 0 && a.mode > 2 }
func (a ac3Kind) hasSurround() bool { return a.mode&4 != 0 }

// levelBits is how much AC-3 says right behind its mode: the levels of a center and
// of surround channels, or how a pair of channels was made.
func (a ac3Kind) levelBits() int {
	return 2 * (b2i(a.hasCenter()) + b2i(a.hasSurround()) + b2i(a.mode == 2))
}

// readAC3 reads the header of a frame of AC-3 or E-AC-3 (ATSC A/52, annex D for
// version 6 and annex E for those above 10) up to what it says of its mix. It tells how
// many bytes the frame has, 0 for none we can read, and what it holds of the sound.
func (k *soundKind) readAC3(b *bitField) (size int, part soundPart) {
	if b.get(16) != 0x0B77 {
		return 0, part
	}
	a := ac3Kind{version: b.peek(40, 5)}
	enhanced := a.version > 10
	if a.version > 16 {
		return 0, part // there is no such version
	}
	var rate uint
	if enhanced {
		stream, number := b.get(2), b.get(3)
		switch {
		case stream == 3:
			return 0, part
		case stream == 1:
			part = moreChannels
		case number > 0:
			part = otherProgram
		}
		size = 2 * int(b.get(11)+1)
		rate = b.get(2)
		b.get(2)
		a.mode, a.low = b.get(3), b.get(1)
		b.get(5)
	} else {
		b.get(16)
		rate = b.get(2)
		size = ac3Size(rate, b.get(6))
		b.get(5 + 3)
		a.mode = b.get(3)
		a.levels = b.take(a.levelBits())
		a.low = b.get(1)
		if a.version > 8 {
			part = lowRate // or a quarter
		}
	}
	for range 1 + b2i(a.mode == 0) { // two programs in one have these twice
		b.get(5)
		b.skipIf(8)
		if !enhanced {
			b.skipIf(8)
			b.skipIf(7)
		}
	}
	switch {
	case enhanced:
		a.mix = b.take(a.mixBits(b))
	case a.version == 6:
		b.get(2)
		a.mix = b.take(1 + 14*int(b.peek(b.at, 1)))
	}
	if rate == 3 || b.at > 8*len(b.bytes) {
		return 0, part
	}
	k.rate, k.ac3 = ac3Rates[rate], a
	return size, part
}

// ac3Size is how many bytes a frame of AC-3 has by the codes of its rates, 0 for ones
// there aren't.
func ac3Size(rate, code uint) int {
	bitrates := [19]int{32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 448, 512, 576, 640}
	if rate == 3 || int(code/2) >= len(bitrates) {
		return 0
	}
	words := bitrates[code/2] * 1000 * ac3Samples / 16 / ac3Rates[rate]
	if rate == 1 {
		words += int(code % 2)
	}
	return 2 * words
}

// mixBits is how much E-AC-3 says next of its mix: whether it says anything, which way
// is preferred, two levels each for the center and for surround, and one for low
// frequencies.
func (a ac3Kind) mixBits(b *bitField) int {
	if b.peek(b.at, 1) == 0 {
		return 1
	}
	size := 1
	if a.mode > 2 {
		size += 2 + 6*(b2i(a.hasCenter())+b2i(a.hasSurround()))
	}
	if a.low == 1 {
		size += 1 + 5*int(b.peek(b.at+size, 1))
	}
	return size
}

const (
	ac3Blocks  = 6
	ac3Samples = 256 * ac3Blocks
)

// silence is a frame of AC-3 or of E-AC-3 whose channels all have no bits: with the
// lowest signal to noise ratio nothing is allocated.
func (a ac3Kind) silence(rate uint) []byte {
	w := bitField{}
	w.put(16, 0x0B77)
	size := 128
	if a.version > 10 {
		a.enhanced(&w, rate, size)
	} else {
		size = [3]int{64, 69, 96}[rate] * 2 // 32 kbit/s
		a.plain(&w, rate)
	}
	frame := make([]byte, size)
	copy(frame, w.bytes)
	head := 2
	if a.version <= 10 {
		// There is a checksum for the first five eighths too, and it comes before them.
		// So it is what a register that ends at zero had to begin with.
		head = (size/4 + size/16) * 2
		binary.BigEndian.PutUint16(frame[2:], uncheck(uncheck(0, frame[4:head]), []byte{0, 0}))
	}
	binary.BigEndian.PutUint16(frame[size-2:], check(0, frame[head:size-2]))
	return frame
}

// plain writes a frame of AC-3 from behind its first word on.
func (a ac3Kind) plain(w *bitField, rate uint) {
	channels, dual := a.channels(), b2i(a.mode == 0)
	w.put(16, 0) // the first checksum
	w.put(2, rate)
	w.put(6, 0)
	w.put(5, a.version)
	w.put(3, 0)
	w.put(3, a.mode)
	w.put(a.levels.size, a.levels.value)
	w.put(1, a.low)
	for range 1 + dual {
		w.put(5, 31) // dialog level
		w.put(3, 0)
	}
	w.put(2, 1) // an original
	if a.version == 6 {
		w.put(a.mix.size, a.mix.value)
	} else {
		w.put(1, 0)
	}
	w.put(2, 0)
	for block := range ac3Blocks {
		first := uint(b2i(block == 0))
		w.put(2*channels, 0) // no block switching and no dither
		w.put(1+dual, 0)
		w.put(1, first) // coupling is given, and off
		w.put(b2i(block == 0), 0)
		if a.mode == 2 {
			w.put(1, first) // and so is rematrixing
			w.put(4*b2i(block == 0), 0)
		}
		for range channels {
			w.put(2, 3*first) // exponents for four at a time, or those from before
		}
		w.put(int(a.low), first)
		if block > 0 {
			w.put(4, 0) // allocation, ratios, corrections and padding stay
			continue
		}
		a.exponents(w)
		w.put(12, 1<<11) // how bits are allocated
		w.put(7, 1<<6)   // the lowest ratio for all, and none better for one
		w.put(7*(channels+int(a.low))+2, 0)
	}
}

// enhanced writes a frame of E-AC-3 from behind its first word on.
func (a ac3Kind) enhanced(w *bitField, rate uint, size int) {
	channels, dual := a.channels(), b2i(a.mode == 0)
	w.put(5, 0)
	w.put(11, uint(size/2-1))
	w.put(2, rate)
	w.put(2, 3) // six blocks
	w.put(3, a.mode)
	w.put(1, a.low)
	w.put(5, a.version)
	for range 1 + dual {
		w.put(6, 31<<1) // dialog level
	}
	w.put(a.mix.size, a.mix.value)
	if a.mix.value>>(a.mix.size-1) == 1 {
		w.put(1+dual+1+2+1, 0) // nothing on a mix with other programs
		w.put(b2i(a.mode < 2)+dual, 0)
	}
	w.put(2, 0)

	// What holds for the whole frame: exponents are given block by block, dither is
	// told, and all else is as usual.
	w.put(6, 0b100000)
	w.put(6, 0b100000)
	if a.mode > 1 {
		w.put(ac3Blocks, 0) // no coupling
	}
	for block := range ac3Blocks {
		for range channels {
			w.put(2, 3*uint(b2i(block == 0)))
		}
	}
	if a.low == 1 {
		w.put(ac3Blocks, 1<<(ac3Blocks-1))
	}
	w.put(5*channels, 0)
	w.put(6+4+1, 0) // the lowest ratio

	for block := range ac3Blocks {
		w.put(channels+1+dual+1, 0) // no dither, and no spectral extension
		if a.mode == 2 {
			w.put(1+3*b2i(block == 0), 0) // no rematrixing
		}
		if block == 0 {
			a.exponents(w)
		}
		w.put(1, 0)
	}
}

// exponents writes those of all channels, for the narrowest band: the highest, and no
// change from one to the next.
func (a ac3Kind) exponents(w *bitField) {
	const flat, groups = 62, 6 // three to a group
	w.put(6*a.channels(), 0)
	for range a.channels() {
		w.put(4, 15)
		for range groups {
			w.put(7, flat)
		}
		w.put(2, 0)
	}
	if a.low == 1 {
		w.put(4, 15)
		w.put(14, flat<<7|flat)
	}
}

// check and uncheck run AC-3's checksum over data, and back.
func check(sum uint16, data []byte) uint16 {
	for _, b := range data {
		sum ^= uint16(b) << 8
		for range 8 {
			if sum&0x8000 != 0 {
				sum = sum<<1 ^ 0x8005
			} else {
				sum <<= 1
			}
		}
	}
	return sum
}

func uncheck(sum uint16, data []byte) uint16 {
	for _, b := range slices.Backward(data) {
		for range 8 {
			if sum&1 != 0 {
				sum = (sum^0x8005)>>1 | 0x8000
			} else {
				sum >>= 1
			}
		}
		sum ^= uint16(b) << 8
	}
	return sum
}

// bitField is numbers of so many bits, one after another.
type bitField struct {
	bytes []byte
	at    int
}

func (b *bitField) put(size int, value uint) {
	for i := size - 1; i >= 0; i-- {
		if b.at%8 == 0 {
			b.bytes = append(b.bytes, 0)
		}
		b.bytes[b.at/8] |= byte(value>>i&1) << (7 - b.at%8)
		b.at++
	}
}

// get reads the next number. What lies behind the end is 0.
func (b *bitField) get(size int) uint {
	value := b.peek(b.at, size)
	b.at += size
	return value
}

func (b *bitField) peek(at, size int) (value uint) {
	for i := at; i < at+size; i++ {
		value <<= 1
		if i < 8*len(b.bytes) {
			value |= uint(b.bytes[i/8]>>(7-i%8)) & 1
		}
	}
	return value
}

func (b *bitField) take(size int) ac3Bits { return ac3Bits{b.get(size), size} }

// skipIf goes past a number that is there when the bit before it says so.
func (b *bitField) skipIf(size int) {
	if b.get(1) == 1 {
		b.get(size)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
