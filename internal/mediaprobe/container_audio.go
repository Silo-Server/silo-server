package mediaprobe

import (
	"io"
	"strconv"
)

const (
	mp4AAC  = "mp4a"
	mp4Opus = "Opus"
	mp4FLAC = "fLaC"
)

func opusStream(channels byte) (Stream, bool) {
	if channels != 1 && channels != 2 {
		return Stream{}, false
	}
	return Stream{CodecType: streamAudio, CodecName: "opus", CodecLongName: "Opus (Opus Interactive Audio Codec)",
		Channels: int(channels), ChannelLayout: aacLayouts[channels], SampleRate: "48000"}, true
}

func mkvOpus(data []byte, codecDelay, seekPreRoll uint64) (Stream, bool) {
	if len(data) != 19 || string(data[:8]) != "OpusHead" || data[8] != 1 || data[18] != 0 || seekPreRoll != 80_000_000 {
		return Stream{}, false
	}
	// The Opus identification packet and Matroska CodecDelay should agree.
	skip := uint64(data[10]) | uint64(data[11])<<8
	if (skip*1e9+24000)/48000 != codecDelay {
		return Stream{}, false
	}
	return opusStream(data[9])
}

func mp4OpusStream(data []byte) (Stream, bool) {
	if len(data) != 11 || data[0] != 0 || data[10] != 0 {
		return Stream{}, false
	}
	return opusStream(data[1])
}

func flacStream(r io.ReaderAt, first byteSpan, data []byte) (Stream, bool) {
	// The standard FLAC STREAMINFO block. Additional metadata can override
	// the channel assignment, so only a sole STREAMINFO block is supported.
	if len(data) != 38 || be.Uint32(data) != 0x80000022 || be.Uint16(data[4:]) < 16 ||
		be.Uint16(data[6:]) < be.Uint16(data[4:]) {
		return Stream{}, false
	}
	info := be.Uint32(data[14:])
	channels, rate, depth := int(info>>9&7)+1, info>>12, (info>>4&31)+1
	if channels > 2 || rate == 0 || rate > 384000 || depth != 16 && depth != 24 {
		return Stream{}, false
	}
	var start [2]byte
	if first.size() < 6 || !readAt(r, start[:], first.start) || start[0] != 0xff || start[1]&0xfe != 0xf8 {
		return Stream{}, false
	}
	return Stream{CodecType: streamAudio, CodecName: "flac", CodecLongName: "FLAC (Free Lossless Audio Codec)",
		Channels: channels, ChannelLayout: aacLayouts[channels], SampleRate: strconv.FormatUint(uint64(rate), 10),
		BitsPerRawSample: ScalarString(strconv.FormatUint(uint64(depth), 10))}, true
}
