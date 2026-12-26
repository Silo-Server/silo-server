package ingest

import "bytes"

// A synthetic transport stream for the tests: tables, a video stream with
// its sequence header, and padding, built packet by packet.

const (
	pidPAT           = 0
	streamMPEG2Video = 0x02
	streamPrivate    = 0x06
	streamADTS       = 0x0F
	streamLATM       = 0x11
	streamH264       = 0x1B
	streamHEVC       = 0x24
	streamATSCAC3    = 0x81
	descCA           = 0x09
	descAC3          = 0x6A
	descExtension    = 0x7F
	extensionAC4     = 0x15

	testPMTPID   = 0x100
	testVideoPID = 0x101
	testAudioPID = 0x102
)

type tsStreamSpec struct {
	videoType, audioType byte
	audioDesc            []byte
	// secondAudio is another audio stream after the first: its type and
	// descriptors.
	secondAudio     byte
	secondAudioDesc []byte
	programDesc     []byte
	sps             []byte // a NAL unit, header byte included; nil for MPEG-2
	mpeg2           bool
	scrambled       bool
	captions        bool
	// audioES is the first audio stream's frames, sent as one packet unit.
	audioES []byte
	// lead is bytes sent before the first packet.
	lead []byte
	// padding is how many null packets follow the video.
	padding int
}

type packetWriter struct {
	out []byte
	cc  map[uint16]byte
}

func (w *packetWriter) packet(pid uint16, pusi, scrambled bool, payload []byte) []byte {
	for first := true; first || len(payload) > 0; first = false {
		pkt := make([]byte, 188)
		pkt[0] = 0x47
		pkt[1] = byte(pid>>8) & 0x1F
		if pusi && first {
			pkt[1] |= 0x40
		}
		pkt[2] = byte(pid)
		pkt[3] = 0x10 | w.cc[pid]&0x0F
		if scrambled {
			pkt[3] |= 0x80
		}
		w.cc[pid]++
		n := min(len(payload), 184)
		if n < 184 {
			// Pad with an adaptation field of stuffing.
			pkt[3] |= 0x20
			af := 184 - n - 1
			pkt[4] = byte(af)
			if af > 0 {
				pkt[5] = 0
				for i := 6; i < 5+af; i++ {
					pkt[i] = 0xFF
				}
			}
			copy(pkt[5+af:], payload[:n])
		} else {
			copy(pkt[4:], payload[:n])
		}
		payload = payload[n:]
		w.out = append(w.out, pkt...)
	}
	return w.out
}

func psi(tableID byte, idExt uint16, body []byte) []byte {
	length := 5 + len(body) + 4
	s := []byte{0, tableID, 0xB0 | byte(length>>8), byte(length), byte(idExt >> 8), byte(idExt), 0xC1, 0, 0}
	s = append(s, body...)
	return append(s, 0, 0, 0, 0) // no checksum, as some muxers write none
}

func patBody() []byte { return []byte{0, 1, 0xE0 | testPMTPID>>8, testPMTPID & 0xFF} }

func pmtBody(spec tsStreamSpec) []byte {
	b := []byte{0xE0 | testVideoPID>>8, testVideoPID & 0xFF, 0xF0 | byte(len(spec.programDesc)>>8), byte(len(spec.programDesc))}
	b = append(b, spec.programDesc...)
	b = append(b, spec.videoType, 0xE0|testVideoPID>>8, testVideoPID&0xFF, 0xF0, 0)
	if spec.audioType != 0 {
		b = append(b, spec.audioType, 0xE0|testAudioPID>>8, testAudioPID&0xFF, 0xF0|byte(len(spec.audioDesc)>>8), byte(len(spec.audioDesc)))
		b = append(b, spec.audioDesc...)
	}
	if spec.secondAudio != 0 {
		b = append(b, spec.secondAudio, 0xE0|testAudioPID>>8, (testAudioPID+1)&0xFF, 0xF0|byte(len(spec.secondAudioDesc)>>8), byte(len(spec.secondAudioDesc)))
		b = append(b, spec.secondAudioDesc...)
	}
	return b
}

// escapeRBSP adds emulation prevention bytes.
func escapeRBSP(b []byte) []byte {
	out := []byte{}
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func videoES(spec tsStreamSpec) []byte {
	start := []byte{0, 0, 0, 1}
	var es []byte
	if spec.videoType == streamHEVC {
		// An access unit delimiter, the set as an encoder wrote it, a slice
		// and the start of the next unit.
		return bytes.Join([][]byte{start, {35 << 1, 1, 0x50}, start, spec.sps, start, {19 << 1, 1, 0xAF, 0x15}, start}, nil)
	}
	if spec.mpeg2 {
		// 720x480, 29.97, an interlaced sequence.
		es = append(es, 0, 0, 1, 0xB3, 0x2D, 0x01, 0xE0, 0x24, 0xFF, 0xFF, 0xE0, 0x18)
		es = append(es, 0, 0, 1, 0xB5, 0x14, 0x82, 0x00, 0x01, 0x00, 0x00)
		es = append(es, 0, 0, 1, 0x00, 0x00, 0x0F, 0xFF, 0xF8)
		if spec.captions {
			es = append(es, 0, 0, 1, 0xB2)
			es = append(es, []byte("GA94\x03\xc1\xff\xfc\x94\x20\xff")...)
		}
		es = append(es, 0, 0, 1, 0x01, 0x22, 0x33, 0x44)
		return es
	}
	es = append(es, start...)
	es = append(es, 0x09, 0xF0)
	es = append(es, start...)
	es = append(es, escapeRBSP(spec.sps)...)
	if spec.captions {
		es = append(es, start...)
		es = append(es, 0x06, 0x04, 0x0E, 0xB5, 0x00, 0x31)
		es = append(es, []byte("GA94\x03\xc1\xff\xfc\x94\x20\xff")...)
		es = append(es, 0x80)
	}
	es = append(es, start...)
	es = append(es, 0x65, 0x88, 0x84, 0x21, 0x00)
	return es
}

func pes(es []byte) []byte {
	return append([]byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}, es...)
}

// makeTS builds a stream: the tables, a video access unit, the tables and
// the video again, and padding.
func makeTS(spec tsStreamSpec) []byte {
	w := &packetWriter{cc: map[uint16]byte{}}
	w.out = append(w.out, spec.lead...)
	for range 2 {
		w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
		w.packet(testPMTPID, true, false, psi(0x02, 1, pmtBody(spec)))
		w.packet(testVideoPID, true, spec.scrambled, pes(videoES(spec)))
		if spec.audioES != nil {
			w.packet(testAudioPID, true, false, audioPES(spec.audioES))
		}
		w.packet(testVideoPID, true, spec.scrambled, pes(videoES(spec)))
	}
	for range spec.padding {
		w.packet(0x1FFF, false, false, nil)
	}
	return w.out
}

type bitWriter struct {
	out  []byte
	nbit int
}

func (w *bitWriter) bit(v uint32) {
	if w.nbit%8 == 0 {
		w.out = append(w.out, 0)
	}
	if v&1 == 1 {
		w.out[len(w.out)-1] |= 1 << (7 - uint(w.nbit%8))
	}
	w.nbit++
}

func (w *bitWriter) bits(n int, v uint32) {
	for i := n - 1; i >= 0; i-- {
		w.bit(v >> uint(i))
	}
}

func (w *bitWriter) ue(v uint32) {
	v++
	n := 0
	for x := v; x > 1; x >>= 1 {
		n++
	}
	w.bits(n, 0)
	w.bits(n+1, v)
}

// spsInterlaced1080 is a Main profile sequence parameter set for 1920x1080
// interlaced at 29.97 frames a second.
func spsInterlaced1080() []byte {
	w := &bitWriter{}
	w.bits(8, 0x67)
	w.bits(8, 77)
	w.bits(16, 40)
	w.ue(0) // id
	w.ue(0) // log2_max_frame_num_minus4
	w.ue(0) // poc type
	w.ue(0)
	w.ue(1) // refs
	w.bit(0)
	w.ue(119) // width in macroblocks - 1
	w.ue(33)  // height in map units - 1
	w.bit(0)  // frame_mbs_only: interlaced
	w.bit(1)
	w.bit(1)
	w.bit(1) // cropping
	w.ue(0)
	w.ue(0)
	w.ue(0)
	w.ue(2)  // bottom: 2 * 4 rows
	w.bit(1) // vui
	w.bit(0)
	w.bit(0)
	w.bit(0)
	w.bit(0)
	w.bit(1) // timing
	w.bits(32, 1001)
	w.bits(32, 60000)
	w.bit(1)
	w.bits(8, 0x80)
	return w.out
}

// spsProgressive720 is a High profile sequence parameter set for 1280x720
// progressive, without timing.
func spsProgressive720() []byte {
	w := &bitWriter{}
	w.bits(8, 0x67)
	w.bits(8, 100)
	w.bits(16, 31)
	w.ue(0)
	w.ue(1) // chroma 4:2:0
	w.ue(0)
	w.ue(0)
	w.bit(0)
	w.bit(0) // no scaling matrix
	w.ue(0)
	w.ue(2) // poc type 2
	w.ue(1)
	w.bit(0)
	w.ue(79)
	w.ue(44)
	w.bit(1) // progressive
	w.bit(1)
	w.bit(0)
	w.bit(0) // no vui
	w.bits(8, 0x80)
	return w.out
}

func h264Stream(padding int) []byte {
	return makeTS(tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsInterlaced1080(), captions: true, padding: padding})
}

func audioPES(es []byte) []byte {
	return append([]byte{0, 0, 1, 0xC0, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}, es...)
}

// adtsFrame is two consecutive AAC frames with ADTS headers at 44.1 kHz:
// profile is the object type less one (1 for LC), channels the channel
// configuration.
func adtsFrame(profile, channels byte) []byte { return adtsFrames(profile, 4, channels) }

// adtsFrames is two consecutive ADTS frames at sampling frequency index sfi.
func adtsFrames(profile, sfi, channels byte) []byte {
	var out []byte
	for range 2 {
		payload := make([]byte, 16)
		n := 7 + len(payload)
		h := []byte{0xFF, 0xF1, profile<<6 | sfi<<2 | channels>>2, (channels&3)<<6 | byte(n>>11), byte(n >> 3), byte(n&7)<<5 | 0x1F, 0xFC}
		out = append(append(out, h...), payload...)
	}
	return out
}

// headerOnlyAudio writes the audio's packet unit header alone in one packet
// and its frames in the packets after it.
func headerOnlyAudio(w *packetWriter, es []byte) {
	w.packet(testAudioPID, true, false, audioPES(nil))
	w.packet(testAudioPID, false, false, es)
}

// ac3Frame is the start of an AC-3 sync frame with the given audio coding
// mode and low-frequency channel.
func ac3Frame(acmod byte, lfe bool) []byte {
	w := &bitWriter{}
	w.bits(16, 0x0B77)
	w.bits(16, 0) // crc1
	w.bits(2, 0)  // fscod: 48 kHz
	w.bits(6, 0x10)
	w.bits(5, 8) // bsid
	w.bits(3, 0)
	w.bits(3, uint32(acmod))
	if acmod&1 == 1 && acmod != 1 {
		w.bits(2, 0)
	}
	if acmod&4 != 0 {
		w.bits(2, 0)
	}
	if acmod == 2 {
		w.bits(2, 0)
	}
	if lfe {
		w.bit(1)
	} else {
		w.bit(0)
	}
	return append(w.out, make([]byte, 32)...)
}

// spsWith is a sequence parameter set of profile for 1280x720 progressive
// with the given chroma format and luma bit depth.
func spsWith(profile, chroma, bitDepth uint32) []byte {
	w := &bitWriter{}
	w.bits(8, 0x67)
	w.bits(8, profile)
	w.bits(16, 31)
	w.ue(0)
	w.ue(chroma)
	if chroma == 3 {
		w.bit(0)
	}
	w.ue(bitDepth - 8)
	w.ue(bitDepth - 8)
	w.bit(0)
	w.bit(0)
	w.ue(0)
	w.ue(2)
	w.ue(1)
	w.bit(0)
	w.ue(79)
	w.ue(44)
	w.bit(1)
	w.bit(1)
	w.bit(0)
	w.bit(0)
	w.bits(8, 0x80)
	return w.out
}

// spsMixedDepth is High 10 4:2:0 with 8-bit luma and 10-bit chroma.
func spsMixedDepth() []byte {
	w := &bitWriter{}
	w.bits(8, 0x67)
	w.bits(8, 110)
	w.bits(16, 31)
	w.ue(0)
	w.ue(1)
	w.ue(0) // luma 8
	w.ue(2) // chroma 10
	w.bit(0)
	w.bit(0)
	spsTail(w)
	return w.out
}

// spsProfile is a sequence parameter set of a profile this code does not
// know, laid out as one without chroma fields.
func spsProfile(profile uint32) []byte {
	w := &bitWriter{}
	w.bits(8, 0x67)
	w.bits(8, profile)
	w.bits(16, 31)
	w.ue(0)
	spsTail(w)
	return w.out
}

// spsTiming is a Main profile sequence parameter set with the given VUI
// timing.
func spsTiming(units, scale uint32) []byte {
	w := &bitWriter{}
	w.bits(8, 0x67)
	w.bits(8, 77)
	w.bits(16, 31)
	w.ue(0)
	w.ue(0)
	w.ue(2)
	w.ue(1)
	w.bit(0)
	w.ue(79)
	w.ue(44)
	w.bit(1)
	w.bit(1)
	w.bit(0)
	w.bit(1) // vui
	w.bit(0)
	w.bit(0)
	w.bit(0)
	w.bit(0)
	w.bit(1)
	w.bits(32, units)
	w.bits(32, scale)
	w.bit(1)
	w.bits(8, 0x80)
	return w.out
}

// spsTail writes a 1280x720 progressive tail from log2_max_frame_num on.
func spsTail(w *bitWriter) {
	w.ue(0)
	w.ue(2)
	w.ue(1)
	w.bit(0)
	w.ue(79)
	w.ue(44)
	w.bit(1)
	w.bit(1)
	w.bit(0)
	w.bit(0)
	w.bits(8, 0x80)
}

// psiNext is a table section announced for later: current_next_indicator
// clear.
func psiNext(tableID byte, idExt uint16, body []byte) []byte {
	s := psi(tableID, idExt, body)
	s[6] = 0xC0
	return s
}
