package mediaprobe

import (
	"io"
	"strconv"
)

// aacStream reads the codec header and, when it stops at the AAC-LC core,
// the first frame. HE-AAC can leave itself out of the header. FFmpeg then
// finds it in the first frame, doubles the rate and can turn mono into stereo.
func aacStream(r io.ReaderAt, first byteSpan, config []byte) (Stream, bool) {
	s, ok := aacConfig(config)
	if !ok || len(config) > 2 && s.Profile == aacLCProfile {
		return s, ok // The header rules HE-AAC out.
	}
	// A stereo frame is at most 1,536 bytes.
	if first.size() <= 0 || first.size() > 2048 {
		return Stream{}, false
	}
	frame := make([]byte, first.size())
	if !readAt(r, frame, first.start) {
		return Stream{}, false
	}
	header := codecBits{data: config, pos: 5} // Past the object type, to the core's rate
	silent, sbr := aacSilence(frame, s.Channels, header.bits(4))
	if !silent || !sbr && s.Profile == heAACProfile {
		return Stream{}, false
	}
	if sbr && s.Profile != heAACProfile {
		// The header leaves out that the track is HE-AAC, which doubles the
		// rate it gives. A mono track can be HE-AACv2 as well.
		rate, err := strconv.Atoi(s.SampleRate)
		if err != nil || rate > 24000 || s.Channels != 2 {
			return Stream{}, false
		}
		s.Profile, s.SampleRate = heAACProfile, strconv.Itoa(2*rate)
	}
	return s, true
}

// aacSilence reports whether a mono or stereo frame holds only AAC-LC silence,
// and whether the HE-AAC extension follows it. Encoders usually open a stream
// with silence, which has no coded samples to read past. Only a decoder can
// find an extension behind sound, so FFprobe gets those frames and anything
// unusual.
func aacSilence(frame []byte, channels int, rate uint64) (silent, sbr bool) {
	b := codecBits{data: frame}
	seen, extensible := false, false
	for !b.bad {
		element := b.bits(3)
		extends := extensible
		extensible = element < 2
		switch element {
		case 0, 1: // Single channel, channel pair
			if seen || int(element)+1 != channels || !b.silentAACElement(channels, rate) { //nolint:gosec // element is 0 or 1.
				return false, false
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
			switch extension := b.bits(4); {
			case extension == 13 || extension == 14: // HE-AAC, without or with a checksum
				if !extends { // FFmpeg ignores one that doesn't follow its channels.
					return false, false
				}
				sbr = true
			case extension >= 11: // Dynamic range, which HE-AAC can follow
				return false, false
			}
			b.skip(8*size - 4)
		case 7: // End
			return seen && !b.bad, sbr
		default:
			return false, false
		}
	}
	return false, false
}

func (b *codecBits) skip(n uint64) {
	if b.bad || n > uint64(len(b.data)*8-b.pos) { //nolint:gosec // pos never passes the end.
		b.bad = true
		return
	}
	b.pos += int(n) //nolint:gosec // Bounded by the frame above.
}

// silentAACElement reads one channel element without coded samples.
func (b *codecBits) silentAACElement(channels int, rate uint64) bool {
	b.bits(4) // Instance tag
	var w aacWindow
	shared := channels == 2 && b.bits(1) == 1
	if shared {
		if !b.aacWindow(&w, rate) {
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
		if !shared && !b.aacWindow(&w, rate) {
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

// How many scale factor bands a long and a short window have at each of
// aacRates. FFmpeg rejects a frame that claims more.
var (
	aacLongBands  = [len(aacRates)]uint64{41, 41, 47, 49, 49, 51, 47, 47, 43, 43, 43, 40, 40}
	aacShortBands = [len(aacRates)]uint64{12, 12, 12, 14, 14, 14, 15, 15, 15, 15, 15, 15, 15}
)

// aacWindow reads how the bands of a channel are grouped. rate is an index of
// aacRates.
func (b *codecBits) aacWindow(w *aacWindow, rate uint64) bool {
	b.bits(1)
	short := b.bits(2) == 2
	b.bits(1)
	if !short {
		*w = aacWindow{groups: 1, bands: b.bits(6), lengthBits: 5}
		return b.bits(1) == 0 && w.bands <= aacLongBands[rate] // Prediction is not part of AAC-LC.
	}
	*w = aacWindow{groups: 1, bands: b.bits(4), lengthBits: 3}
	for range 7 {
		w.groups += 1 - b.bits(1)
	}
	return w.bands <= aacShortBands[rate]
}
