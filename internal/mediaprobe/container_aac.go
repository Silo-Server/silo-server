package mediaprobe

import "io"

// aacStream reads the codec header and, when it stops at the AAC-LC core,
// the first frame. HE-AAC can leave itself out of the header. FFmpeg then
// finds it in the first frame, doubles the rate and can turn mono into stereo.
func aacStream(r io.ReaderAt, first byteSpan, config []byte) (Stream, bool) {
	s, ok := aacConfig(config)
	if !ok || len(config) > 2 {
		return s, ok
	}
	// A stereo frame is at most 1,536 bytes.
	if first.size() <= 0 || first.size() > 2048 {
		return Stream{}, false
	}
	frame := make([]byte, first.size())
	return s, readAt(r, frame, first.start) && plainAACSilence(frame, s.Channels)
}

// plainAACSilence reports whether a mono or stereo frame holds AAC-LC silence
// and no HE-AAC extension. Encoders usually open a stream with silence, which
// has no coded samples to read past. Only a decoder can find an extension
// behind sound, so FFprobe gets those frames and anything unusual.
func plainAACSilence(frame []byte, channels int) bool {
	b := codecBits{data: frame}
	seen := false
	for !b.bad {
		switch element := b.bits(3); element {
		case 0, 1: // Single channel, channel pair
			if seen || int(element)+1 != channels || !b.silentAACElement(channels) { //nolint:gosec // element is 0 or 1.
				return false
			}
			seen = true
		case 4: // Data
			b.bits(4)
			align := b.bits(1) == 1
			size := b.bits(8)
			if size == 255 {
				size += b.bits(8)
			}
			if align {
				b.skip(uint64(-b.pos & 7)) // To the next byte
			}
			b.skip(8 * size)
		case 6: // Fill
			size := b.bits(4)
			if size == 15 {
				size += b.bits(8) - 1
			}
			if size == 0 {
				continue
			}
			if b.bits(4) >= 11 { // Dynamic range, which HE-AAC can follow, or HE-AAC
				return false
			}
			b.skip(8*size - 4)
		case 7: // End
			return seen && !b.bad
		default:
			return false
		}
	}
	return false
}

func (b *codecBits) skip(n uint64) {
	if b.bad || n > uint64(len(b.data)*8-b.pos) { //nolint:gosec // pos never passes the end.
		b.bad = true
		return
	}
	b.pos += int(n) //nolint:gosec // Bounded by the frame above.
}

// silentAACElement reads one channel element without coded samples.
func (b *codecBits) silentAACElement(channels int) bool {
	b.bits(4) // Instance tag
	var w aacWindow
	shared := channels == 2 && b.bits(1) == 1
	if shared {
		if !b.aacWindow(&w) {
			return false
		}
		switch b.bits(2) { // Mid/side stereo: none, by band, everywhere
		case 1:
			b.skip(w.groups * w.bands)
		case 3:
			return false
		}
	}
	for range channels {
		b.bits(8) // Global gain
		if !shared && !b.aacWindow(&w) {
			return false
		}
		for range w.groups {
			for band := uint64(0); band < w.bands; {
				if b.bits(4) != 0 || b.bad { // A codebook, so there are samples
					return false
				}
				for more := true; more; {
					length := b.bits(w.lengthBits)
					band += length
					more = length == 1<<w.lengthBits-1
				}
				if band > w.bands {
					return false
				}
			}
		}
		if b.bits(3) != 0 { // Pulse, noise shaping, gain control
			return false
		}
	}
	return !b.bad
}

type aacWindow struct {
	groups, bands uint64
	lengthBits    int
}

func (b *codecBits) aacWindow(w *aacWindow) bool {
	b.bits(1)
	short := b.bits(2) == 2
	b.bits(1)
	if !short {
		*w = aacWindow{groups: 1, bands: b.bits(6), lengthBits: 5}
		return b.bits(1) == 0 // Prediction is not part of AAC-LC.
	}
	*w = aacWindow{groups: 1, bands: b.bits(4), lengthBits: 3}
	for range 7 {
		w.groups += 1 - b.bits(1)
	}
	return true
}
