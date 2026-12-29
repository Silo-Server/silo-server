package mediaprobe

import (
	"bytes"
	"encoding/binary"
	"io"
	"strconv"
)

var be = binary.BigEndian

type codecBits struct {
	data []byte
	pos  int
	bad  bool
}

func (b *codecBits) bits(n int) uint64 {
	if b.bad || n < 0 || n > 64 || n > len(b.data)*8-b.pos {
		b.bad = true
		return 0
	}
	var value uint64
	for range n {
		value = value<<1 | uint64(b.data[b.pos/8]>>(7-b.pos%8)&1)
		b.pos++
	}
	return value
}

func (b *codecBits) ue() uint64 {
	zeros := 0
	for !b.bad && b.bits(1) == 0 {
		zeros++
		if zeros > 31 {
			b.bad = true
			return 0
		}
	}
	return (uint64(1)<<zeros - 1) + b.bits(zeros)
}

// rbsp removes the emulation prevention bytes from a bounded parameter set.
func rbsp(nal []byte) codecBits {
	data := make([]byte, 0, len(nal))
	for i := 0; i < len(nal); i++ {
		if i+2 < len(nal) && nal[i] == 0 && nal[i+1] == 0 && nal[i+2] == 3 {
			data = append(data, 0, 0)
			i += 2
			continue
		}
		data = append(data, nal[i])
	}
	return codecBits{data: data}
}

type videoConfig struct {
	width, height uint64
	sarW, sarH    uint64
	stream        Stream
	nalSize       int
	h264          bool
	reorder       int // pictures the decoder holds back, 0 when unknown for H.264
	parameterSets [][]byte
}

func avcConfig(data []byte) (videoConfig, bool) {
	if len(data) < 11 || data[0] != 1 || data[5] != 0xe1 || data[4]&0xfc != 0xfc {
		return videoConfig{}, false
	}
	spsLen := int(be.Uint16(data[6:8]))
	if spsLen < 5 || spsLen > min(len(data)-11, 1024) || data[8]&0x1f != 7 ||
		!bytes.Equal(data[1:4], data[9:12]) || data[8+spsLen] != 1 {
		return videoConfig{}, false
	}
	ppsLen := int(be.Uint16(data[9+spsLen:]))
	end := 11 + spsLen + ppsLen
	if ppsLen < 2 || end > len(data) || data[11+spsLen]&0x1f != 8 {
		return videoConfig{}, false
	}
	v, ok := avcSPS(data[9 : 8+spsLen])
	// The optional avcC extension for 4:2:0 H.264 High has no SPS extension.
	if !ok || end != len(data) && !bytes.Equal(data[end:], []byte{0xfd, 0xf8, 0xf8, 0}) {
		return videoConfig{}, false
	}
	v.nalSize, v.h264 = int(data[4]&3)+1, true
	v.parameterSets = [][]byte{data[8 : 8+spsLen], data[11+spsLen : end]}
	return v, v.nalSize != 3
}

func avcSPS(data []byte) (videoConfig, bool) {
	b := rbsp(data)
	profile, constraints, level := b.bits(8), b.bits(8), b.bits(8)
	s := Stream{CodecType: streamVideo, CodecName: "h264", CodecLongName: "H.264 / AVC / MPEG-4 AVC / MPEG-4 part 10",
		Level: int(level & 0xff), FieldOrder: "progressive", PixFmt: "yuv420p", BitsPerRawSample: "8"}
	if b.ue() != 0 || level == 0 {
		return videoConfig{}, false
	}
	switch profile {
	case 66:
		s.Profile = "Baseline"
		if constraints&0x40 != 0 {
			s.Profile = "Constrained Baseline"
		}
	case 77:
		s.Profile = "Main"
	case 100:
		s.Profile = "High"
		if b.ue() != 1 || b.ue() != 0 || b.ue() != 0 || b.bits(1) != 0 || b.bits(1) != 0 {
			return videoConfig{}, false
		}
	default:
		return videoConfig{}, false
	}
	if b.ue() > 12 {
		return videoConfig{}, false
	}
	switch b.ue() {
	case 0:
		if b.ue() > 12 {
			return videoConfig{}, false
		}
	case 2:
	default:
		return videoConfig{}, false
	}
	b.ue() // max_num_ref_frames: FFprobe reports its decoder default.
	b.bits(1)
	w, h := (b.ue()+1)*16, (b.ue()+1)*16
	if w > 16384 || h > 16384 || b.bits(1) != 1 {
		return videoConfig{}, false
	}
	b.bits(1)
	if b.bits(1) == 1 {
		cropW, cropH := 2*(b.ue()+b.ue()), 2*(b.ue()+b.ue())
		if cropW >= w || cropH >= h {
			return videoConfig{}, false
		}
		w, h = w-cropW, h-cropH
	}
	v := videoConfig{width: w, height: h, stream: s}
	if b.bits(1) == 1 {
		if !readVideoSignal(&b, &v) {
			return videoConfig{}, false
		}
		v.reorder = avcReorder(b)
	}
	return v, !b.bad
}

// avcReorder reads max_num_reorder_frames from the rest of the VUI. It takes a
// copy because a damaged ending doesn't affect the fields before it.
func avcReorder(b codecBits) int {
	if b.bits(1) == 1 { // chroma sample location
		b.ue()
		b.ue()
	}
	if b.bits(1) == 1 { // timing: units, scale and fixed rate
		b.bits(32)
		b.bits(33)
	}
	hasHRD := false
	for range 2 { // NAL and VCL buffering
		if b.bits(1) == 0 {
			continue
		}
		hasHRD = true
		count := b.ue() + 1
		b.bits(8)
		for range min(count, 32) {
			b.ue()
			b.ue()
			b.bits(1)
		}
		b.bits(20)
	}
	if hasHRD {
		b.bits(1) // low_delay_hrd_flag
	}
	b.bits(1) // pic_struct_present_flag
	if b.bits(1) == 0 {
		return 0
	}
	b.bits(1) // motion_vectors_over_pic_boundaries_flag
	for range 4 {
		b.ue() // picture size and motion vector limits
	}
	reorder := b.ue()
	b.ue() // max_dec_frame_buffering
	if b.bad || reorder > 16 {
		return 0
	}
	return int(reorder)
}

// readVideoSignal reads the common AVC and HEVC VUI aspect ratio and
// color fields. Other VUI fields don't populate scanner stream facts.
func readVideoSignal(b *codecBits, v *videoConfig) bool {
	if b.bits(1) == 1 {
		idc := b.bits(8)
		switch idc {
		case 0:
		case 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16:
			ratios := [...][2]uint64{{}, {1, 1}, {12, 11}, {10, 11}, {16, 11}, {40, 33}, {24, 11}, {20, 11}, {32, 11}, {80, 33}, {18, 11}, {15, 11}, {64, 33}, {160, 99}, {4, 3}, {3, 2}, {2, 1}}
			v.sarW, v.sarH = ratios[idc][0], ratios[idc][1]
		case 255:
			v.sarW, v.sarH = b.bits(16), b.bits(16)
			if v.sarW == 0 || v.sarH == 0 {
				return false
			}
		default:
			return false
		}
	}
	if b.bits(1) == 1 {
		b.bits(1) // overscan_appropriate_flag
	}
	if b.bits(1) == 0 {
		return !b.bad
	}
	b.bits(3) // video_format
	v.stream.ColorRange = "tv"
	if b.bits(1) == 1 {
		v.stream.ColorRange = "pc"
		if v.stream.CodecName == "h264" {
			v.stream.PixFmt = "yuvj420p"
		}
	}
	if b.bits(1) == 1 && !setVideoColors(&v.stream, b.bits(8), b.bits(8), b.bits(8)) {
		return false
	}
	return !b.bad
}

const (
	bt709     = "bt709"
	smpte170m = "smpte170m"
	smpte240m = "smpte240m"
)

var colorPrimaries = map[uint64]string{1: bt709, 2: "", 4: "bt470m", 5: "bt470bg", 6: smpte170m, 7: smpte240m, 8: "film", 9: "bt2020", 10: "smpte428", 11: "smpte431", 12: "smpte432", 22: "ebu3213"}
var colorTransfers = map[uint64]string{1: bt709, 2: "", 4: "gamma22", 5: "gamma28", 6: smpte170m, 7: smpte240m, 8: "linear", 9: "log", 10: "log_sqrt", 11: "iec61966-2-4", 12: "bt1361e", 13: "iec61966-2-1", 14: "bt2020-10", 15: "bt2020-12", 16: "smpte2084", 17: "smpte428", 18: "arib-std-b67"}
var colorMatrices = map[uint64]string{0: "gbr", 1: bt709, 2: "", 4: "fcc", 5: "bt470bg", 6: smpte170m, 7: smpte240m, 8: "ycgco", 9: "bt2020nc", 10: "bt2020c", 11: "smpte2085", 12: "chroma-derived-nc", 13: "chroma-derived-c", 14: "ictcp"}

func setVideoColors(s *Stream, primaries, transfer, matrix uint64) bool {
	var p, t, m bool
	s.ColorPrimaries, p = colorPrimaries[primaries]
	s.ColorTransfer, t = colorTransfers[transfer]
	s.ColorSpace, m = colorMatrices[matrix]
	return p && t && m && matrix != 0
}

func (v *videoConfig) firstSample(r io.ReaderAt, sample byteSpan) bool {
	if sample.size() <= 0 || v.nalSize == 0 {
		return false
	}
	var header [6]byte
	keyframe := false
	for at, count := sample.start, 0; at < sample.end; count++ {
		if count == 64 || sample.end-at < int64(v.nalSize+2) ||
			!readAt(r, header[:v.nalSize+2], at) {
			return false
		}
		var n int64
		for _, b := range header[:v.nalSize] {
			n = 256*n + int64(b)
		}
		at += int64(v.nalSize)
		if n < 2 || n > sample.end-at || header[v.nalSize]&0x80 != 0 {
			return false
		}
		switch v.classifyNAL(header[v.nalSize]) {
		case nalKeyframe:
			keyframe = true
		case nalParameterSet:
			if !v.matchesParameterSet(r, at, n) {
				return false
			}
		case nalAuxiliary:
		default:
			return false
		}
		at += n
	}
	return keyframe && sample.readable(r)
}

type probeNALKind uint8

const (
	nalUnhandled probeNALKind = iota
	nalKeyframe
	nalParameterSet
	nalAuxiliary
)

func (v *videoConfig) classifyNAL(header byte) probeNALKind {
	if v.h264 {
		switch header & 0x1f {
		case 5:
			return nalKeyframe
		case 7, 8:
			return nalParameterSet
		case 6, 9:
			return nalAuxiliary
		}
		return nalUnhandled
	}
	switch header >> 1 & 0x3f {
	case 16, 17, 18, 19, 20, 21:
		return nalKeyframe
	case 32, 33, 34:
		return nalParameterSet
	case 35, 39, 40:
		return nalAuxiliary
	case 62: // Dolby Vision RPU
		if len(v.stream.SideDataList) == 1 {
			return nalAuxiliary
		}
	}
	return nalUnhandled
}

func (v *videoConfig) matchesParameterSet(r io.ReaderAt, at, n int64) bool {
	var buf [1024]byte
	if n > int64(len(buf)) || !readAt(r, buf[:n], at) {
		return false
	}
	for _, set := range v.parameterSets {
		if bytes.Equal(buf[:n], set) {
			return true
		}
	}
	return false
}

var aacRates = [...]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
var aacLayouts = [...]string{"", "mono", "stereo", "3.0", "4.0", "5.0", "5.1", "7.1"}

func aacConfig(data []byte) (Stream, bool) {
	b := codecBits{data: data}
	object, freq, config := b.bits(5), b.bits(4), b.bits(4)
	// AAC-LC with a standard layout and no frame-length/dependency override.
	if object != 2 || freq >= uint64(len(aacRates)) || config == 0 || config > 6 || b.bits(3) != 0 {
		return Stream{}, false
	}
	if len(data) > 2 {
		// The usual explicit "SBR absent" sync extension, plus zero padding.
		if b.bits(11) != 0x2b7 || b.bits(5) != 5 || b.bits(1) != 0 || len(data) > 6 ||
			b.bits(len(data)*8-b.pos) != 0 {
			return Stream{}, false
		}
	}
	return Stream{CodecType: streamAudio, CodecName: "aac", CodecLongName: "AAC (Advanced Audio Coding)", Profile: "LC",
		Channels: int(config), ChannelLayout: aacLayouts[config], SampleRate: strconv.Itoa(aacRates[freq])}, !b.bad
}
