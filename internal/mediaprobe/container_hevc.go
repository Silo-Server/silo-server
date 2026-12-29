package mediaprobe

import "github.com/Silo-Server/silo-server/internal/models"

func hevcConfig(data []byte) (videoConfig, bool) {
	var v videoConfig
	if len(data) < 24 || len(data) > 32<<10 || data[0] != 1 || data[1]&0xe0 != 0 ||
		data[1]&31 < 1 || data[1]&31 > 2 || data[16]&3 != 1 {
		return v, false
	}
	profile, level := data[1]&31, data[12]
	nalSize, arrays := int(data[21]&3)+1, int(data[22])
	data = data[23:]
	var sets [3][]byte
	for range arrays {
		if len(data) < 3 {
			return v, false
		}
		kind := data[0] & 63
		count := be.Uint16(data[1:])
		data = data[3:]
		if kind < 32 || kind > 34 && kind != 39 || count != 1 || len(data) < 2 {
			return v, false
		}
		n := int(be.Uint16(data))
		data = data[2:]
		if n < 3 || n > len(data) || data[0]>>1 != kind || data[1]&7 != 1 {
			return v, false
		}
		// Supplemental info includes x265's encoder description. The stream
		// codec facts here come from the parameter sets and container.
		if kind != 39 {
			if sets[kind-32] != nil || n > 1024 {
				return v, false
			}
			sets[kind-32] = data[:n]
		}
		data = data[n:]
	}
	if len(data) != 0 || sets[0] == nil || sets[1] == nil || sets[2] == nil || nalSize == 3 {
		return v, false
	}
	v, ok := hevcSPS(sets[1][2:], uint64(profile), uint64(level))
	v.nalSize, v.parameterSets = nalSize, sets[:]
	if v.stream.MaxDecPicBuffering != nil && HEVCMayUseTiles(sets[2][2:]) {
		*v.stream.MaxDecPicBuffering = 0
	}
	return v, ok
}

func hevcSPS(data []byte, profile, level uint64) (videoConfig, bool) {
	b := rbsp(data)
	if !readHEVCProfileTierLevel(&b, profile, level) {
		return videoConfig{}, false
	}
	w, h := b.ue(), b.ue()
	if w == 0 || h == 0 || w > 16384 || h > 16384 {
		return videoConfig{}, false
	}
	codedWidth, codedHeight := w, h
	if b.bits(1) == 1 {
		cropW, cropH := 2*(b.ue()+b.ue()), 2*(b.ue()+b.ue())
		if cropW >= w || cropH >= h {
			return videoConfig{}, false
		}
		w, h = w-cropW, h-cropH
	}
	depth := b.ue()
	if depth != b.ue() || depth != 0 && depth != 2 || depth == 2 && profile != 2 {
		return videoConfig{}, false
	}
	orderBits := b.ue() + 4
	if orderBits > 16 {
		return videoConfig{}, false
	}
	b.bits(1)                // sub_layer_ordering_info_present_flag, only layer zero exists
	bufferMinusOne := b.ue() // sps_max_dec_pic_buffering_minus1
	reorder := b.ue()        // sps_max_num_reorder_pics
	for range 7 {
		b.ue() // latency and coding/transform block sizes
	}
	scalingList := b.bits(1) == 1
	if scalingList && b.bits(1) == 1 {
		return videoConfig{}, false // Explicit scaling list.
	}
	b.bits(2) // AMP and SAO
	if b.bits(1) == 1 {
		return videoConfig{}, false // PCM blocks.
	}
	if !skipHEVCReferenceSets(&b, int(orderBits)) {
		return videoConfig{}, false
	}
	b.bits(2) // temporal MVP and strong intra smoothing
	s := Stream{CodecType: streamVideo, CodecName: "hevc", CodecLongName: "H.265 / HEVC (High Efficiency Video Coding)",
		Profile: "Main", Level: int(level & 0xff), FieldOrder: "progressive", PixFmt: "yuv420p", BitsPerRawSample: "8"}
	if models.HEVCLevelNeedsDecPicBuffering(s.CodecName, s.Level) {
		// As on the FFprobe path, a crop beyond block padding or an
		// implausible buffer records zero so repair won't retry the read.
		pictures := 0
		if bufferMinusOne < 16 && int(codedWidth) <= models.HEVCCodedDimension(int(w)) &&
			int(codedHeight) <= models.HEVCCodedDimension(int(h)) {
			pictures = int(bufferMinusOne) + 1
		}
		s.MaxDecPicBuffering = &pictures
	}
	if profile == 2 {
		s.Profile = "Main 10"
	}
	if depth == 2 {
		s.PixFmt, s.BitsPerRawSample = "yuv420p10le", "10"
	}
	v := videoConfig{width: w, height: h, stream: s, reorder: int(min(reorder, 16))}
	if b.bits(1) == 1 && !readHEVCVideoSignal(&b, &v) {
		return videoConfig{}, false
	}
	if v.stream.ColorRange == "" {
		v.stream.ColorRange = "tv"
	}
	return v, !b.bad
}

func readHEVCProfileTierLevel(b *codecBits, profile, level uint64) bool {
	if b.bits(4) != 0 || b.bits(3) != 0 || b.bits(1) != 1 ||
		b.bits(2) != 0 || b.bits(1) != 0 || b.bits(5) != profile {
		return false
	}
	b.bits(32) // profile compatibility
	progressive, interlaced := b.bits(1), b.bits(1)
	b.bits(46) // constraint indicator flags
	return progressive == 1 && interlaced == 0 && b.bits(8) == level && level > 0 && b.ue() == 0 && b.ue() == 1 && !b.bad
}

func readHEVCVideoSignal(b *codecBits, v *videoConfig) bool {
	if !readVideoSignal(b, v) {
		return false
	}
	if b.bits(1) == 1 {
		b.ue()
		b.ue() // chroma sample location
	}
	b.bits(1) // neutral chroma indication
	// Fields, frame/field information or a display window.
	return b.bits(3) == 0 && !b.bad
}

func skipHEVCReferenceSets(b *codecBits, orderBits int) bool {
	count := b.ue()
	if count > 64 {
		return false
	}
	var previous uint64
	for i := range count {
		if i > 0 && b.bits(1) == 1 {
			b.bits(1)
			b.ue()
			var current uint64
			for range previous + 1 {
				used := b.bits(1) == 1
				if used || b.bits(1) == 1 {
					current++
				}
			}
			previous = current
			if previous > 32 {
				return false
			}
			continue
		}
		negative, positive := b.ue(), b.ue()
		previous = negative + positive
		if previous > 32 {
			return false
		}
		for range previous {
			b.ue()
			b.bits(1)
		}
	}
	if b.bits(1) == 1 {
		count := b.ue()
		if count > 32 {
			return false
		}
		for range count {
			b.bits(orderBits + 1)
		}
	}
	return !b.bad
}
