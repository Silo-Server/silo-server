package hls

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// soundKind is all that FFmpeg sets up its filters for. Where that changes, it begins
// them anew, and fills no hole before it.
type soundKind struct {
	codec          string
	rate, channels int
	// ac3 is what more AC-3 says.
	ac3 ac3Kind
}

const codecMP2 = "mp2"

// mpegRates are the sampling frequencies of MPEG-1 audio by their codes, and then
// those of MPEG-2, and mpegBitrates the kbit/s of each layer by theirs.
var (
	mpegRates    = [6]int{44100, 48000, 32000, 22050, 24000, 16000}
	mpegBitrates = [2][3][15]int{{
		{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448},
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384},
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},
	}, {
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
	}}
)

// soundOfStream is the kind of a program's sound as far as is known before its first
// packet, and false for one there is no silence for.
func soundOfStream(audio mpegts.Track, rate, channels int) (soundKind, bool) {
	k := soundKind{codec: audio.Codec, rate: rate, channels: channels}
	switch k.codec {
	case codecAAC:
		if audio.Type != mpegts.ADTS {
			return k, false
		}
		if !slices.Contains(adtsRates[:], k.rate) {
			k.rate = 48000
		}
		if silentAAC[k.channels] == nil {
			k.channels = 2
		}
	case codecAC3, codecEAC3:
		if k.channels > 6 {
			return k, false // they are in more than one frame (moreChannels)
		}
		if !slices.Contains(ac3Rates[:], k.rate) {
			k.rate = 48000
		}
		mode, ok := map[int]uint{1: 1, 3: 3, 4: 6, 5: 7, 6: 7}[k.channels]
		if !ok {
			mode = 2
		}
		k.ac3 = ac3Kind{version: 8, mode: mode, low: uint(b2i(k.channels == 6))}
		k.ac3.levels.size = k.ac3.levelBits()
		if k.codec == codecEAC3 {
			k.ac3.version, k.ac3.levels.size, k.ac3.mix.size = 16, 0, 1
		}
	case codecMP2:
		if !slices.Contains(mpegRates[:], k.rate) {
			k.rate = 48000
		}
		if k.channels != 1 {
			k.channels = 2
		}
	default:
		return k, false
	}
	return k, true
}

// read takes the kind from the frame a PES packet of the sound begins with. It
// reports false when none does, or when silence can't be made for it.
func (k *soundKind) read(pes []byte) bool {
	if k.codec == codecAAC {
		facts, ok := readADTS(pes)
		if ok {
			k.rate, k.channels = facts.rate, facts.channels
			if silentAAC[k.channels] == nil {
				k.channels = 2
			}
		}
		return ok
	}
	if len(pes) < 9 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 {
		return false
	}
	next := *k
	size, part := next.frame(pes[min(9+int(pes[8]), len(pes)):])
	if size == 0 || part != wholeSound {
		return false
	}
	// Frames that fill the packet are no chance. At 44.1 kHz some are a word longer. One
	// of E-AC-3 can have more channels behind it, if it isn't alone and the probe didn't
	// tell.
	sound := (int(pes[4])<<8 | int(pes[5])) - 3 - int(pes[8])
	frames := (sound + size/2) / size
	apart := sound - frames*size
	if frames < 1 || max(apart, -apart) > 2*frames || frames > 1 && k.codec == codecEAC3 && k.channels == 0 {
		return false
	}
	*k = next
	return true
}

// soundPart is what a frame holds of a sound.
type soundPart int

const (
	wholeSound   soundPart = iota
	moreChannels           // for the frame before it
	otherProgram
	lowRate // all of it, at a rate there is no silence for
)

// said is what some sound says of its kind.
type said int

const (
	saidNothing said = iota
	saidKind
	saidOther // there can be no silence like it
)

// frame reads the header of a frame that isn't AAC, and tells how many bytes the frame
// has: 0 for what is no header, or one we can't read.
func (k *soundKind) frame(b []byte) (size int, part soundPart) {
	if k.codec == codecMP2 {
		return k.readMPEG(b), wholeSound
	}
	return k.readAC3(&bitField{bytes: b})
}

// last is the kind of the last whole frame in some sound. Frames can begin anywhere in
// it, and what looks like a header can be in the middle of one. So a frame counts only
// if another begins where it ends, or the sound ends there. One that brings more
// channels for the frame before it tells of all the sound: silence has none of those.
func (k *soundKind) last(sound []byte) (last soundKind, says said) {
	for at := 0; at < len(sound); {
		this, next := *k, *k
		size, part := this.frame(sound[at:])
		end := at + size
		whole := size > 0 && end <= len(sound)
		if whole && end < len(sound) {
			behind, its := next.frame(sound[end:])
			whole = behind > 0
			if whole && its == moreChannels {
				part = its
			}
		}
		if !whole {
			at++
			continue
		}
		at = end
		switch part {
		case moreChannels:
			return *k, saidOther
		case lowRate:
			says = saidOther
		case wholeSound:
			last, says = this, saidKind
		}
	}
	return last, says
}

// readMPEG reads the header of a frame of MPEG-1 or MPEG-2 audio, of any layer.
func (k *soundKind) readMPEG(b []byte) (size int) {
	if len(b) < 4 || b[0] != 0xFF || b[1]&0xF0 != 0xF0 {
		return 0
	}
	half, layer := 1-int(b[1]>>3&1), 3-int(b[1]>>1&3) // MPEG-2 has half the rates
	bitrate, rate, padding := int(b[2]>>4), int(b[2]>>2&3), int(b[2]>>1&1)
	if layer == 3 || bitrate == 0 || bitrate == 15 || rate == 3 {
		return 0
	}
	k.rate, k.channels = mpegRates[3*half+rate], 2
	if b[3]>>6 == 3 {
		k.channels = 1
	}
	bits := 1000 * mpegBitrates[half][layer][bitrate]
	switch {
	case layer == 0:
		return 4 * (12*bits/k.rate + padding)
	case layer == 2 && half == 1:
		return 72*bits/k.rate + padding
	}
	return 144*bits/k.rate + padding
}

// silentSound is a frame of silence.
type silentSound struct {
	frame         []byte
	samples, rate int
	stream        byte // the id of its PES packets
}

// frames is how many make up about a tenth of a second.
func (s silentSound) frames() int { return max(1, (s.rate/10+s.samples/2)/s.samples) }

// length is how long some frames are, by the program's clock.
func (s silentSound) length(frames int) int64 {
	return int64(frames*s.samples) * pcrHz / int64(s.rate)
}

// packets are transport stream packets with some frames of silence that begin at a
// time. The first is flagged as a discontinuity, and the last has the counter of the
// sound's last packet, so nothing seems to be missing here or where the sound goes on.
func (s silentSound) packets(pid uint16, counter byte, pts int64, frames int) []byte {
	const first, rest, header = 182, 184, 14 // bytes in a packet, and before the sound
	media := bytes.Repeat(s.frame, frames)
	more := max(0, header+len(media)-first+rest-1) / rest
	pad := first + more*rest - header - len(media) // in the header, to fill the last
	size := header - 6 + pad + len(media)
	//nolint:gosec // G115: small numbers, and only the low 33 bits of the time count
	pes := slices.Concat([]byte{
		0, 0, 1, s.stream, byte(size >> 8), byte(size), 0x80, 0x80, byte(5 + pad),
		0x21 | byte(pts>>29)&0x0E, byte(pts >> 22), byte(pts>>14) | 1, byte(pts >> 7), byte(pts<<1) | 1,
	}, bytes.Repeat([]byte{0xFF}, pad), media)

	var out []byte
	for i := range 1 + more {
		counter := (counter - byte(more-i)) & 0xF //nolint:gosec // G115: a few packets
		n := rest
		if i == 0 {
			n = first
			out = append(binary.BigEndian.AppendUint16([]byte{tsSync}, 0x4000|pid), 0x30|counter, 1, 0x80)
		} else {
			out = append(binary.BigEndian.AppendUint16(append(out, tsSync), pid), 0x10|counter)
		}
		out, pes = append(out, pes[:n]...), pes[n:]
	}
	return out
}

// silence makes a frame of silence of a kind, to go ahead of a run's first sound or
// after it.
func (k *soundKind) silence(ahead bool) silentSound {
	s := silentSound{samples: aacFrame, rate: k.rate, stream: 0xC0}
	switch k.codec {
	case codecAC3, codecEAC3:
		rate := uint(slices.Index(ac3Rates[:], k.rate))
		s.frame, s.samples, s.stream = k.ac3.silence(rate), ac3Samples, 0xBD
	case codecMP2:
		s.frame, s.samples = silentMP2(k.rate, k.channels), 1152
	default:
		raw := silentAAC[k.channels]
		if ahead && k.rate < minCoreCopyRate {
			raw = silentCore[k.channels]
		}
		size := 7 + len(raw)
		//nolint:gosec // G115: small numbers
		s.frame = append([]byte{
			0xFF, 0xF1, 1<<6 | byte(slices.Index(adtsRates[:], k.rate))<<2 | byte(k.channels>>2),
			byte(k.channels) << 6, byte(size >> 3), byte(size<<5) | 0x1F, 0xFC,
		}, raw...)
	}
	return s
}

// silentMP2 is a frame of layer II whose bands all have no bits. FFmpeg decodes all
// layers alike.
func silentMP2(rate, channels int) []byte {
	bitrate, mode := 64, byte(0)
	if channels == 1 {
		bitrate, mode = 32, 3
	}
	half, code := slices.Index(mpegRates[:], rate)/3, slices.Index(mpegRates[:], rate)%3
	frame := make([]byte, 144_000*bitrate/rate)
	//nolint:gosec // G115: small numbers
	copy(frame, []byte{0xFF, 0xFD - byte(half)<<3, byte(slices.Index(mpegBitrates[half][1][:], bitrate))<<4 | byte(code)<<2, mode << 6})
	return frame
}
