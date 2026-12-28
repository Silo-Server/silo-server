package ingest

import (
	"bytes"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// The video's own headers, read once while a stream is validated: picture
// size, scan type, frame rate, and whether captions travel in the video.
// What is not found within the probe's bounds stays unknown.

// maxProbeUnits is how many units of the video a probe examines for its
// headers. A stream whose headers are not in the first this many is valid
// with its info partial: no stream is costly to validate because of what
// its video holds.
const maxProbeUnits = 4096

// maxSPS and maxPPS are how many H.264 parameter sets there can be at once.
const (
	maxSPS = 32
	maxPPS = 256
)

// esScanner reads an elementary stream's headers as its bytes arrive, each
// byte once: from is where the unit not yet complete begins, and only a
// unit whose end has arrived is examined.
type esScanner struct {
	from      int
	units     int
	headerSet bool
	// sps and pps are H.264 parameter sets by id: what each sequence set holds, and
	// which of them each picture set names.
	sps map[int][]byte
	pps map[int]int
	// extension is set once an MPEG-2 sequence extension was read.
	extension bool
	// preferred is the dynamic range an H.265 stream asks for in place of its
	// parameter set's, nil for none.
	preferred *string
	// searched counts the bytes the start-code search went over, by which the
	// tests hold it to one pass, and next is where the search for the end of
	// the unit at from resumes.
	searched int
	next     int
}

// scan examines the complete units of es from where the last scan stopped
// and reports done once the codec's unit handler says so or the unit bound
// is reached.
func (s *esScanner) scan(es []byte, unit func(u []byte) bool) bool {
	for {
		start := bytes.Index(es[s.from:], startCode)
		if start < 0 {
			s.searched += len(es) - s.from
			// Keep the last two bytes, which may begin a start code.
			s.from = max(s.from, len(es)-2)
			return false
		}
		s.searched += start + 3
		start += s.from
		// The search for the unit's end resumes where the last one gave up,
		// less two bytes that may begin a start code split across packets.
		searchAt := max(start+3, s.next)
		next := bytes.Index(es[searchAt:], startCode)
		if next < 0 {
			s.searched += len(es) - searchAt
			// The unit is not complete yet: it is examined when it is.
			s.from, s.next = start, max(start+3, len(es)-2)
			return false
		}
		end := searchAt + next
		s.searched += next + 3
		s.next = 0
		s.from = end
		s.units++
		if s.units > maxProbeUnits {
			return true
		}
		if u := bytes.TrimRight(es[start+3:end], "\x00"); len(u) > 0 && unit(u) {
			return true
		}
	}
}

// forget lets go of what was scanned of es, and gives the rest.
func (s *esScanner) forget(es []byte) []byte {
	rest := append(es[:0], es[s.from:]...)
	s.next = max(0, s.next-s.from)
	s.from = 0
	return rest
}

var startCode = []byte{0, 0, 1}

// h264Unit reads the sequence parameter set of an H.264
// stream: the one its first picture names, or the first where that cannot be
// told. It reports done once a picture follows a parsed sequence
// parameter set: by then the SEI messages of that access unit, which carry
// captions, have passed.
func (s *esScanner) h264Unit(info *livetv.StreamInfo) func([]byte) bool {
	return func(unit []byte) bool {
		kind := unit[0] & 0x1F
		id, names, named := mpegts.SetIDs(kind, unit[1:])
		switch kind {
		case 7:
			if !s.headerSet && mpegts.ParseSPS(unit[1:], info) == nil {
				s.headerSet = true
			}
			if named && id < maxSPS {
				if s.sps == nil {
					s.sps = map[int][]byte{}
				}
				s.sps[id] = bytes.Clone(unit[1:])
			}
		case 8:
			if named && id < maxPPS { // a stream is joined anywhere: it can come first
				if s.pps == nil {
					s.pps = map[int]int{}
				}
				s.pps[id] = names
			}
		case 1, 5:
			if set, ok := s.pps[names]; ok && named && s.headerSet {
				used := *info
				used.FrameRate, used.Chroma = 0, "" // not every set gives them
				if mpegts.ParseSPS(s.sps[set], &used) == nil {
					*info = used
				}
			}
			return s.headerSet
		}
		return false
	}
}

// h265Unit is h264Unit for an H.265 stream.
func (s *esScanner) h265Unit(info *livetv.StreamInfo) func([]byte) bool {
	return func(unit []byte) bool {
		switch t := mpegts.HEVCUnitType(unit[0]); {
		case t == mpegts.HEVCSPS && len(unit) > 2:
			if !s.headerSet {
				_, err := mpegts.ParseHEVCSPS(unit[2:], info)
				s.headerSet = err == nil
			}
		case t == mpegts.HEVCPrefixSEI && len(unit) > 2:
			if preferred, ok := mpegts.HEVCPreferredRange(unit[2:]); ok {
				s.preferred = &preferred
			}
		case t < mpegts.HEVCVPS:
			if s.headerSet && s.preferred != nil {
				info.DynamicRange = *s.preferred
			}
			return s.headerSet
		}
		return false
	}
}

// mpeg2FrameRates are the frame rates of frame_rate_code 1 to 8.
var mpeg2FrameRates = []float64{0, 24000.0 / 1001, 24, 25, 30000.0 / 1001, 30, 50, 60000.0 / 1001, 60}

// mpeg2Unit reads the sequence header and sequence extension of an MPEG-2
// (or MPEG-1) video stream. It reports done at the
// first slice after a sequence header: a picture's user data, which carries
// captions, comes before its slices.
func (s *esScanner) mpeg2Unit(info *livetv.StreamInfo) func([]byte) bool {
	return func(unit []byte) bool {
		switch unit[0] {
		case 0xB3:
			if len(unit) >= 5 && !s.headerSet {
				info.Width = int(unit[1])<<4 | int(unit[2])>>4
				info.Height = int(unit[2]&0x0F)<<8 | int(unit[3])
				if code := int(unit[4] & 0x0F); code < len(mpeg2FrameRates) {
					info.FrameRate = mpeg2FrameRates[code]
				}
				// MPEG-2 video is 8-bit; its chroma format is in the
				// sequence extension, which MPEG-1 has none of.
				info.BitDepth = 8
				s.headerSet = true
			}
		case 0xB5:
			// Sequence extension: progressive_sequence. Without one the
			// stream is MPEG-1, which is progressive.
			if len(unit) >= 3 && unit[1]>>4 == 1 {
				info.Interlaced = (unit[2]>>3)&1 == 0
				if chroma := mpegts.Chroma(uint32(unit[2]>>1) & 3); chroma != "" {
					info.Chroma = chroma
				}
				s.extension = true
			}
		default:
			slice := unit[0] >= 0x01 && unit[0] <= 0xAF && s.headerSet
			if slice && !s.extension {
				// A picture with no sequence extension before it: MPEG-1,
				// which is 4:2:0.
				info.Chroma = livetv.Chroma420
			}
			return slice
		}
		return false
	}
}

// maxProbeAudioBytes is how much of the audio is gathered for its first
// frame header; past it the audio's channels and profile stay unknown.
const maxProbeAudioBytes = 64 << 10

// ac3Channels are the full-band channels of each AC-3 and E-AC-3 audio
// coding mode.
var ac3Channels = [8]int{2, 1, 2, 3, 3, 4, 4, 5}

// audioScanner reads the first frame header of the gathered audio as its
// bytes arrive, each byte once: from is where the next search starts, and
// examined counts the offsets looked at, by which the tests hold it to that.
type audioScanner struct {
	from     int
	examined int
}

// scan reads the channel count, sample rate and (for ADTS) core profile from
// the first frame header in b, and reports whether it found one. ADTS never
// sets AudioProfile: its header names the LC core even when the frames carry
// HE-AAC, which signals itself only inside the coded audio. It sets
// AudioCoreProfile, which the planner copies only at a sample rate HE-AAC's
// core does not use. An ADTS frame, or a frame of the multiplexed framing
// (whose configuration is read, see loasFrame), counts only where its length
// leads to the next frame's sync word, so random bytes that look like a
// header are not one.
func (s *audioScanner) scan(codec string, b []byte, info *livetv.StreamInfo) bool {
	for i := s.from; i+8 <= len(b); i++ {
		s.examined++
		switch codec {
		case codecAAC:
			if b[i] != 0xFF || b[i+1]&0xF6 != 0xF0 {
				continue
			}
			sampleIndex := (b[i+2] >> 2) & 0x0F
			length := int(b[i+3]&3)<<11 | int(b[i+4])<<3 | int(b[i+5]>>5)
			// The header is seven bytes, nine with its CRC
			// (protection_absent 0).
			header := 7
			if b[i+1]&1 == 0 {
				header = 9
			}
			if sampleIndex > 12 || length < header {
				continue
			}
			if i+length+2 > len(b) {
				// The next frame has not arrived: look here again when
				// more has.
				s.from = i
				return false
			}
			if b[i+length] != 0xFF || b[i+length+1]&0xF6 != 0xF0 {
				continue
			}
			info.AudioSampleRate = aacSampleRates[sampleIndex]
			// The profile the header names is the audio's core: LC for
			// HE-AAC as well, so it is kept apart from AudioProfile.
			info.AudioCoreProfile = adtsProfiles[b[i+2]>>6]
			// Configurations 1 to 6 have as many channels (6 is 5.1); 7 is
			// 7.1; 0 is described in the payload and stays unknown.
			info.AudioChannels = int(b[i+2]&1)<<2 | int(b[i+3]>>6)
			if info.AudioChannels == 7 {
				info.AudioChannels = 8
			}
			return true
		case codecAACLATM:
			next, more, found := loasFrame(b, i, info)
			switch {
			case found:
				return true
			case more:
				s.from = i
				return false
			}
			// A frame passed over is behind the scan for good: the next
			// search starts where the frame after it does, never in its
			// payload, however little of that frame has arrived.
			s.examined += next - i - 1
			s.from = max(s.from, next)
			i = next - 1
		case codecAC3, codecEAC3:
			if b[i] != 0x0B || b[i+1] != 0x77 {
				continue
			}
			bsid := b[i+5] >> 3
			if (codec == codecAC3 && (bsid > 10 || b[i+4]>>6 == 3)) || (codec == codecEAC3 && (bsid < 11 || bsid > 16)) {
				continue
			}
			info.AudioChannels = ac3FrameChannels(b[i:])
			if fscod := b[i+4] >> 6; fscod < 3 {
				info.AudioSampleRate = [3]int{48000, 44100, 32000}[fscod]
			}
			return true
		case codecMP2:
			if b[i] != 0xFF || b[i+1]&0xE0 != 0xE0 || (b[i+1]>>1)&3 == 0 || b[i+2]>>4 == 0x0F {
				continue
			}
			if index := (b[i+2] >> 2) & 3; index < 3 {
				// MPEG-1's rates; MPEG-2 and 2.5 halve and quarter them.
				rate := [3]int{44100, 48000, 32000}[index]
				switch (b[i+1] >> 3) & 3 {
				case 2:
					rate /= 2
				case 0:
					rate /= 4
				}
				info.AudioSampleRate = rate
			}
			info.AudioChannels = 2
			if b[i+3]>>6 == 3 {
				info.AudioChannels = 1
			}
			return true
		default:
			return true
		}
	}
	s.from = max(s.from, len(b)-7)
	return false
}

// adtsProfiles are the profiles an ADTS header names (its object type less
// one).
var adtsProfiles = [4]string{"main", livetv.AudioProfileLC, "ssr", "ltp"}

// aacSampleRates are ADTS's sampling frequency indexes (0 to 12).
var aacSampleRates = [16]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// ac3FrameChannels reads an AC-3 or E-AC-3 sync frame's channel count, its
// low-frequency channel included. Which of the two it is, its bsid says.
func ac3FrameChannels(f []byte) int {
	bsid := f[5] >> 3
	if bsid > 10 {
		// E-AC-3: strmtyp, substreamid, frmsiz, then fscod, numblkscod,
		// acmod and lfeon in the fifth byte.
		return ac3Channels[(f[4]>>1)&7] + int(f[4]&1)
	}
	r := mpegts.NewBitReader(f[6:])
	acmod := r.Bits(3)
	if acmod&1 == 1 && acmod != 1 {
		r.Bits(2) // cmixlev
	}
	if acmod&4 != 0 {
		r.Bits(2) // surmixlev
	}
	if acmod == 2 {
		r.Bits(2) // dsurmod
	}
	return ac3Channels[acmod] + int(r.Bit())
}

// probeAudioWaitBytes is how far past the video's header the probe reads for
// the audio's first frame: a silent or late audio stream does not hold an
// open whose video is known.
const probeAudioWaitBytes = 256 << 10
