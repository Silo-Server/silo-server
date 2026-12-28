package ingest

import (
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// AAC object types the audio's configuration names (ISO/IEC 14496-3).
const (
	aotLC   = 2
	aotSBR  = 5  // HE-AAC
	aotPS   = 29 // HE-AAC v2
	aotFull = 31 // an escape: the type is 32 and six bits more
)

// aacObjectTypeName names the object types 1 to 4 as adtsProfiles do (an
// ADTS profile is its object type less one); "" for another.
func aacObjectTypeName(aot uint32) string {
	if aot >= 1 && aot <= 4 {
		return adtsProfiles[aot-1]
	}
	return ""
}

// loasFrame reads AAC in the multiplexed framing at b[i:], a LOAS frame
// (AudioSyncStream: an 11-bit sync word and a 13-bit length): next is where
// the frame after it starts; more is set when that frame has not arrived, so
// that the frame is looked at again; found reports a frame whose length led
// to the next one's sync word and that carried its configuration, read into
// info. A frame that uses the configuration before it is passed over.
func loasFrame(b []byte, i int, info *livetv.StreamInfo) (next int, more, found bool) {
	if b[i] != 0x56 || b[i+1]&0xE0 != 0xE0 {
		return i + 1, false, false
	}
	length := int(b[i+1]&0x1F)<<8 | int(b[i+2])
	end := i + 3 + length
	if length == 0 {
		return i + 1, false, false
	}
	if end+2 > len(b) {
		return i, true, false
	}
	if b[end] != 0x56 || b[end+1]&0xE0 != 0xE0 {
		return i + 1, false, false
	}
	if streamMuxConfig(mpegts.NewBitReader(b[i+3:end]), info) {
		return end, false, true
	}
	return end, false, false
}

// streamMuxConfig reads an AudioMuxElement's StreamMuxConfig, when the
// element carries one, as far as its first AudioSpecificConfig.
func streamMuxConfig(r *mpegts.BitReader, info *livetv.StreamInfo) bool {
	if r.Bit() == 1 { // useSameStreamMux: the configuration came before
		return false
	}
	version := r.Bit()
	if version == 1 {
		if r.Bit() == 1 { // audioMuxVersionA: reserved
			return false
		}
		latmValue(r) // taraBufferFullness
	}
	r.Bit()   // allStreamsSameTimeFraming
	r.Bits(6) // numSubFrames
	r.Bits(4) // numProgram
	r.Bits(3) // numLayer
	// Version 1 gives the configuration's length in bits: it must hold
	// what is read of it.
	ascLen := -1
	if version == 1 {
		ascLen = int(latmValue(r))
		if ascLen == 0 {
			return false
		}
	}
	start := r.Pos()
	var facts livetv.StreamInfo
	if !audioSpecificConfig(r, &facts) || r.Err() != nil || (ascLen >= 0 && r.Pos()-start > ascLen) {
		return false
	}
	info.AudioProfile, info.AudioCoreProfile = facts.AudioProfile, facts.AudioCoreProfile
	info.AudioSampleRate, info.AudioChannels = facts.AudioSampleRate, facts.AudioChannels
	return true
}

// audioSpecificConfig reads the object type, sample rate and channels.
// AAC-LC names its LC core only, as ADTS does: HE-AAC may be signaled
// implicitly, inside the coded audio, so AudioProfile is set only for
// HE-AAC signaled here, at the rate it plays at.
func audioSpecificConfig(r *mpegts.BitReader, info *livetv.StreamInfo) bool {
	aot := aacObjectType(r)
	rate := aacSampleRate(r)
	config := r.Bits(4)
	core := aot
	if aot == aotSBR || aot == aotPS {
		// The core's own rate, reserved or not, is replaced by the rate
		// HE-AAC plays at, so it is checked first.
		if rate == 0 {
			return false
		}
		rate = aacSampleRate(r)
		core = aacObjectType(r)
		info.AudioProfile = livetv.AudioProfileHE
		if aot == aotPS {
			info.AudioProfile = livetv.AudioProfileHEv2
		}
	}
	// Object type 0 is reserved (a null object), for the audio and its core.
	if r.Err() != nil || rate == 0 || aot == 0 || core == 0 {
		return false
	}
	info.AudioCoreProfile = aacObjectTypeName(core)
	info.AudioSampleRate = rate
	// Configurations 1 to 6 have as many channels (6 is 5.1); 7 is 7.1; 0 is
	// described further on and stays unknown. HE-AAC v2 codes stereo as one
	// channel and its parametric stereo.
	switch {
	case aot == aotPS && config == 1:
		info.AudioChannels = 2
	case config >= 1 && config <= 6:
		info.AudioChannels = int(config)
	case config == 7:
		info.AudioChannels = 8
	}
	return true
}

func aacObjectType(r *mpegts.BitReader) uint32 {
	t := r.Bits(5)
	if t == aotFull {
		t = 32 + r.Bits(6)
	}
	return t
}

// aacSampleRate is a sampling frequency index's rate, or the rate written
// out after index 15; 0 for a reserved index.
func aacSampleRate(r *mpegts.BitReader) int {
	index := r.Bits(4)
	if index == 15 {
		return int(r.Bits(24))
	}
	return aacSampleRates[index]
}

// latmValue is LatmGetValue: a count of bytes less one, then the value.
func latmValue(r *mpegts.BitReader) uint32 {
	var v uint32
	for range r.Bits(2) + 1 {
		v = v<<8 | r.Bits(8)
	}
	return v
}
