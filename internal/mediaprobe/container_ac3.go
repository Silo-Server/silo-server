package mediaprobe

import (
	"io"
	"strconv"
)

var ac3Rates = [...]int{48000, 44100, 32000}
var ac3Bitrates = [...]int{32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 448, 512, 576, 640}
var ac3Layouts = [...]string{"", "mono", "stereo", "3.0", "3.0(back)", "4.0", "quad(side)", "5.0(side)"}
var ac3LFELay = [...]string{"", "2 channels (FC+LFE)", "2.1", "3.1", "4 channels (FL+FR+LFE+BC)", "4.1", "5 channels (FL+FR+LFE+SL+SR)", "5.1(side)"}
var ac3Channels = [...]int{0, 1, 2, 3, 3, 4, 4, 5}

func ac3Layout(mode uint64, lfe bool) string {
	if lfe {
		return ac3LFELay[mode]
	}
	return ac3Layouts[mode]
}

// ac3BitstreamID accepts the standard syntax (8) and the alternate one (6),
// which only adds mixing hints after the fields read here.
func ac3BitstreamID(id uint64) bool { return id == 8 || id == 6 }

func ac3Sample(r io.ReaderAt, sample byteSpan) (Stream, bool) {
	var header [8]byte
	if sample.size() < int64(len(header)) || !readAt(r, header[:], sample.start) || be.Uint16(header[:]) != 0x0b77 {
		return Stream{}, false
	}
	b := codecBits{data: header[4:]}
	freq, frmsize, id, service, mode := b.bits(2), b.bits(6), b.bits(5), b.bits(3), b.bits(3)
	if mode&1 != 0 && mode != 1 {
		b.bits(2)
	}
	if mode&4 != 0 {
		b.bits(2)
	}
	if mode == 2 {
		b.bits(2)
	}
	lfe := b.bits(1) == 1
	// FFmpeg changes the track's flags for other services, such as commentary.
	if b.bad || !ac3BitstreamID(id) || service != 0 || mode == 0 || freq >= uint64(len(ac3Rates)) || frmsize/2 >= uint64(len(ac3Bitrates)) {
		return Stream{}, false
	}
	bitrate, rate := ac3Bitrates[frmsize/2], ac3Rates[freq]
	words := bitrate * 96000 / rate
	if freq == 1 {
		words += int(frmsize & 1)
	}
	if int64(words*2) != sample.size() {
		return Stream{}, false
	}
	return Stream{CodecType: streamAudio, CodecName: "ac3", CodecLongName: "ATSC A/52A (AC-3)",
		SampleRate: strconv.Itoa(rate), BitRate: strconv.Itoa(bitrate * 1000),
		ChannelLayout: ac3Layout(mode, lfe), Channels: ac3Channels[mode] + flag(lfe)}, true
}

// A recording can open with a few frames of another layout, and FFprobe reports
// the last one it reads. So the first frame has to match these blocks, about a
// quarter of a second, and those near the end, in case FFprobe reads further.
const ac3OpeningBlocks = 8

// checkAC3 compares a block with the track's first one.
func (t *mkvProbeTrack) checkAC3(r io.ReaderAt, block byteSpan) {
	s, ok := ac3Sample(r, block)
	if t.ac3Blocks++; t.ac3Blocks == 1 {
		t.ac3 = s
	}
	t.ac3Changes = t.ac3Changes || !ok || s.ChannelLayout != t.ac3.ChannelLayout || s.BitRate != t.ac3.BitRate || s.SampleRate != t.ac3.SampleRate
}

// eac3AtmosProfile is FFprobe's name for E-AC-3 that carries Dolby Atmos.
const eac3AtmosProfile = "Dolby Digital Plus + Dolby Atmos"

// eac3AtmosMinBitrate is the lowest bitrate Dolby encodes Atmos at. FFprobe
// reports no Atmos for a frame too short to hold its sound.
const eac3AtmosMinBitrate = 384000

// eac3Sample parses a standard independent 6-block E-AC-3 syncframe header
// (ETSI TS 102 366 section E.1.2.2). Any stream carrying dependent substreams
// or custom channel maps returns false, so FFprobe describes it.
func eac3Sample(r io.ReaderAt, sample byteSpan) (Stream, bool) {
	if sample.size() < 12 || sample.size() > 65536 {
		return Stream{}, false
	}
	var header [64]byte
	n := min(sample.size(), int64(len(header)))
	if !readAt(r, header[:n], sample.start) || be.Uint16(header[:2]) != 0x0b77 {
		return Stream{}, false
	}
	b := codecBits{data: header[2:n]}
	strmtyp := b.bits(2)
	substreamID := b.bits(3)
	frmsiz := b.bits(11)
	fscod := b.bits(2)
	numblkscod := b.bits(2)
	acmod := b.bits(3)
	lfeon := b.bits(1) == 1
	bsid := b.bits(5)
	if b.bad || strmtyp != 0 || substreamID != 0 || fscod >= uint64(len(ac3Rates)) ||
		numblkscod != 3 || acmod == 0 || bsid < 11 || bsid > 16 || int64(frmsiz+1)*2 != sample.size() { //nolint:gosec // frmsiz is an 11-bit field.
		return Stream{}, false
	}
	b.bits(5) // dialnorm
	if b.bits(1) == 1 {
		b.bits(8) // compr
	}
	if !skipEAC3MixMetadata(&b, acmod, lfeon) {
		return Stream{}, false
	}
	if !skipEAC3InfoMetadata(&b, acmod) {
		return Stream{}, false
	}
	var profile string
	if b.bits(1) == 1 { // addbsie
		// The last bit of the first additional byte marks Dolby Atmos, which
		// says how many objects it mixes in the byte after it. Trust that only
		// in an intact frame that holds all the bytes it announces. FFprobe
		// settles any other use of these bytes.
		size := int64(b.bits(6)) + 1 //nolint:gosec // A 6-bit field.
		end := int64(b.pos) + 8*size
		b.bits(7)
		atmos := b.bits(1) == 1
		frame := make([]byte, sample.size())
		if !atmos || size < 2 || end > 8*(sample.size()-2) || !readAt(r, frame, sample.start) || !validEAC3CRC(frame) {
			return Stream{}, false
		}
		profile = eac3AtmosProfile
	}
	if b.bad {
		return Stream{}, false
	}
	rate := ac3Rates[fscod]
	bitrate := int(sample.size()) * 8 * rate / 1536
	if profile != "" && bitrate < eac3AtmosMinBitrate {
		return Stream{}, false
	}
	return Stream{
		CodecType:     streamAudio,
		CodecName:     "eac3",
		CodecLongName: "ATSC A/52B (AC-3, E-AC-3)",
		Profile:       profile,
		SampleRate:    strconv.Itoa(rate),
		BitRate:       strconv.Itoa(bitrate),
		ChannelLayout: ac3Layout(acmod, lfeon),
		Channels:      ac3Channels[acmod] + flag(lfeon),
	}, true
}

func skipEAC3MixMetadata(b *codecBits, acmod uint64, lfeon bool) bool {
	if b.bits(1) == 0 {
		return true
	}
	if acmod > 2 {
		b.bits(2) // dmixmod
	}
	if acmod&1 != 0 && acmod > 2 {
		b.bits(6) // ltrtcmixlev + lorocmixlev
	}
	if acmod&4 != 0 {
		b.bits(6) // ltrtsurmixlev + lorosurmixlev
	}
	if lfeon && b.bits(1) == 1 {
		b.bits(5) // lfemixlevcod
	}
	if b.bits(1) == 1 {
		b.bits(6) // pgmscl
	}
	if b.bits(1) == 1 {
		b.bits(6) // extpgmscl
	}
	switch b.bits(2) { // mixdef
	case 0:
	case 1:
		b.bits(5)
	case 2:
		b.bits(12)
	default:
		return false
	}
	if acmod < 2 && b.bits(1) == 1 {
		b.bits(14) // paninfo
	}
	if b.bits(1) == 1 { // frmmixcfginfoe (6 blocks)
		for range 6 {
			if b.bits(1) == 1 {
				b.bits(5)
			}
		}
	}
	return !b.bad
}

// skipEAC3InfoMetadata refuses every service but the main one, as ac3Sample does.
func skipEAC3InfoMetadata(b *codecBits, acmod uint64) bool {
	if b.bits(1) == 0 {
		return true
	}
	service := b.bits(3)
	b.bits(2) // copyrightb + origbs
	if acmod == 2 {
		b.bits(4) // dsurmod + dheadphonmod
	}
	if acmod >= 6 {
		b.bits(2) // dsurexmod
	}
	if b.bits(1) == 1 {
		b.bits(8) // audprodi
	}
	b.bits(1) // sourcefscod (fscod < 3)
	return service == 0
}

// Check the opening frame before trusting its header. The ANSI CRC-16
// in EAC3 covers the frame after the sync word.
func validEAC3CRC(frame []byte) bool {
	var crc uint16
	for _, v := range frame[2:] {
		crc ^= uint16(v) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	return crc == 0
}

func matchesEAC3Box(data []byte, stream Stream) bool {
	// Older FFmpeg muxers pad the five-byte dec3 box with a zero.
	if len(data) == 6 && data[5] == 0 {
		data = data[:5]
	}
	if len(data) != 5 {
		return false
	}
	b := codecBits{data: data}
	bitrate, independent := b.bits(13), b.bits(3)
	freq, id, service := b.bits(2), b.bits(5), b.bits(5)
	mode, lfe := b.bits(3), b.bits(1) != 0
	return independent == 0 && id == 16 && service == 0 && b.bits(8) == 0 && bitrate >= 32 &&
		freq < uint64(len(ac3Rates)) && stream.SampleRate == strconv.Itoa(ac3Rates[freq]) &&
		stream.BitRate == strconv.FormatUint(bitrate*1000, 10) && stream.ChannelLayout == ac3Layout(mode, lfe)
}

func matchesAC3Box(data []byte, stream Stream) bool {
	if len(data) != 3 {
		return false
	}
	b := codecBits{data: data}
	freq, id, service := b.bits(2), b.bits(5), b.bits(3)
	mode, lfe, bitrate := b.bits(3), b.bits(1), b.bits(5)
	return ac3BitstreamID(id) && service == 0 && freq < uint64(len(ac3Rates)) && mode > 0 && bitrate < uint64(len(ac3Bitrates)) &&
		stream.SampleRate == strconv.Itoa(ac3Rates[freq]) && stream.BitRate == strconv.Itoa(ac3Bitrates[bitrate]*1000) &&
		stream.ChannelLayout == ac3Layout(mode, lfe != 0) && stream.Channels == ac3Channels[mode]+flag(lfe != 0) && b.bits(5) == 0
}
