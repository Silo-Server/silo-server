package ingest

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// HE-AAC signaled in the configuration is named, at the rate it plays at:
// its LC core runs at half that rate. HE-AAC v2 codes stereo as one channel
// and its parametric stereo.
func TestTheLATMConfigurationNamesHEAAC(t *testing.T) {
	for _, c := range []struct {
		aot, config uint32
		profile     string
		channels    int
	}{
		{aotSBR, 2, livetv.AudioProfileHE, 2},
		{aotPS, 1, livetv.AudioProfileHEv2, 2},
	} {
		w := &bitWriter{}
		w.bits(1, 0)     // useSameStreamMux
		w.bits(1, 0)     // audioMuxVersion
		w.bits(1, 1)     // allStreamsSameTimeFraming
		w.bits(6, 0)     // numSubFrames
		w.bits(4, 0)     // numProgram
		w.bits(3, 0)     // numLayer
		w.bits(5, c.aot) // audioObjectType
		w.bits(4, 6)     // 24 kHz core
		w.bits(4, c.config)
		w.bits(4, 3)     // 48 kHz with SBR
		w.bits(5, aotLC) // the core
		w.bits(16, 0)    // the rest of the element
		var info livetv.StreamInfo
		if !streamMuxConfig(mpegts.NewBitReader(w.out), &info) {
			t.Fatalf("object type %d: no configuration read", c.aot)
		}
		if info.AudioProfile != c.profile || info.AudioCoreProfile != livetv.AudioProfileLC || info.AudioSampleRate != 48000 ||
			info.AudioChannels != c.channels {
			t.Errorf("object type %d read as %+v", c.aot, info)
		}
	}
}

// A frame that uses the configuration before it says nothing.
func TestALATMFrameWithoutItsConfigurationSaysNothing(t *testing.T) {
	var info livetv.StreamInfo
	if streamMuxConfig(mpegts.NewBitReader([]byte{0x80, 0, 0, 0}), &info) || info != (livetv.StreamInfo{}) {
		t.Errorf("read %+v from a frame that names no configuration", info)
	}
}

// loas is a LOAS frame around payload.
func loas(payload []byte) []byte {
	return append([]byte{0x56, 0xE0 | byte(len(payload)>>8), byte(len(payload))}, payload...)
}

// lcStereoConfig is an AudioMuxElement carrying the configuration of AAC-LC
// stereo at 48 kHz (mux version 0), padded to whole bytes.
func lcStereoConfig() []byte {
	w := &bitWriter{}
	w.bits(1, 0)     // useSameStreamMux
	w.bits(1, 0)     // audioMuxVersion
	w.bits(1, 1)     // allStreamsSameTimeFraming
	w.bits(6, 0)     // numSubFrames
	w.bits(4, 0)     // numProgram
	w.bits(3, 0)     // numLayer
	w.bits(5, aotLC) // audioObjectType
	w.bits(4, 3)     // 48 kHz
	w.bits(4, 2)     // stereo
	w.bits(16, 0)    // the rest of the element
	return w.out
}

// A frame passed over (it uses the configuration before it) that ends just
// short of what has arrived is not searched again: a sync word inside its
// payload, which would claim a long frame and hold the read, is behind the
// scan, and the configuration in the frame after it is read once that
// arrives.
func TestAPassedOverLATMFrameIsNotSearchedAgain(t *testing.T) {
	// The first frame's payload holds a false sync word claiming 8191 bytes.
	first := loas([]byte{0x80, 0, 0, 0, 0, 0x56, 0xFF, 0xFF, 0, 0})
	stream := append(append(append([]byte{}, first...), loas(lcStereoConfig())...), loas([]byte{0x80, 0})...)
	var whole livetv.StreamInfo
	if !(&audioScanner{}).scan(codecAACLATM, stream, &whole) || whole.AudioSampleRate != 48000 {
		t.Fatalf("the whole stream at once read %+v", whole)
	}
	for cut := len(first) + 2; cut <= len(first)+7; cut++ {
		s, info := &audioScanner{}, livetv.StreamInfo{}
		if s.scan(codecAACLATM, stream[:cut], &info) {
			t.Fatalf("cut at %d: read a configuration from the first frame alone", cut)
		}
		if s.from < len(first) && cut >= len(first)+2 {
			t.Errorf("cut at %d: the next search starts at %d, inside the frame passed over (it ends at %d)", cut, s.from, len(first))
		}
		if !s.scan(codecAACLATM, stream, &info) || info.AudioSampleRate != 48000 || info.AudioChannels != 2 {
			t.Errorf("cut at %d: then the whole stream read %+v", cut, info)
		}
	}
}

// muxConfig builds an AudioMuxElement with a StreamMuxConfig around asc,
// the AudioSpecificConfig's fields; for version 1 ascLen is written as
// given (bits), and versionA sets the reserved audioMuxVersionA.
type muxConfig struct {
	version, versionA uint32
	ascLen            int // -1: the configuration's own length
	asc               func(w *bitWriter)
}

func (c muxConfig) bytes() []byte {
	asc := &bitWriter{}
	c.asc(asc)
	w := &bitWriter{}
	w.bits(1, 0) // useSameStreamMux
	w.bits(1, c.version)
	if c.version == 1 {
		w.bits(1, c.versionA)
		w.bits(2, 0) // taraBufferFullness: one byte
		w.bits(8, 0xFF)
	}
	w.bits(1, 1) // allStreamsSameTimeFraming
	w.bits(6, 0) // numSubFrames
	w.bits(4, 0) // numProgram
	w.bits(3, 0) // numLayer
	if c.version == 1 {
		n := c.ascLen
		if n < 0 {
			n = asc.nbit
		}
		w.bits(2, 1) // two bytes
		w.bits(16, uint32(n))
	}
	for i := range asc.nbit {
		w.bit(uint32(asc.out[i/8] >> (7 - i%8)))
	}
	w.bits(16, 0) // the rest of the element
	return w.out
}

// asc writes an AudioSpecificConfig: object type, rate index (15 writes
// rate in full), channel configuration, and for HE-AAC the extension rate
// index and core object type.
func asc(aot, index, rate, config uint32, ext ...uint32) func(w *bitWriter) {
	return func(w *bitWriter) {
		if aot >= 32 {
			w.bits(5, aotFull)
			w.bits(6, aot-32)
		} else {
			w.bits(5, aot)
		}
		w.bits(4, index)
		if index == 15 {
			w.bits(24, rate)
		}
		w.bits(4, config)
		if len(ext) == 2 {
			w.bits(4, ext[0])
			w.bits(5, ext[1])
		}
	}
}

// The configuration is read in each form the framing allows, and refused
// where its fields are reserved, its length does not hold it, or the input
// is short.
func TestTheLATMConfigurationIsReadOrRefused(t *testing.T) {
	type want struct {
		ok       bool
		rate     int
		channels int
		core     string
		profile  string
	}
	for name, c := range map[string]struct {
		in   []byte
		want want
	}{
		"mux version 0":                    {muxConfig{ascLen: -1, asc: asc(aotLC, 3, 0, 2)}.bytes(), want{true, 48000, 2, "lc", ""}},
		"mux version 1":                    {muxConfig{version: 1, ascLen: -1, asc: asc(aotLC, 4, 0, 1)}.bytes(), want{true, 44100, 1, "lc", ""}},
		"mux version 1, length too short":  {muxConfig{version: 1, ascLen: 8, asc: asc(aotLC, 3, 0, 2)}.bytes(), want{}},
		"mux version 1, no length":         {muxConfig{version: 1, ascLen: 0, asc: asc(aotLC, 3, 0, 2)}.bytes(), want{}},
		"mux version A":                    {muxConfig{version: 1, versionA: 1, ascLen: -1, asc: asc(aotLC, 3, 0, 2)}.bytes(), want{}},
		"escaped object type":              {muxConfig{ascLen: -1, asc: asc(42, 3, 0, 2)}.bytes(), want{true, 48000, 2, "", ""}},
		"rate written out":                 {muxConfig{ascLen: -1, asc: asc(aotLC, 15, 44100, 2)}.bytes(), want{true, 44100, 2, "lc", ""}},
		"channels described further on":    {muxConfig{ascLen: -1, asc: asc(aotLC, 3, 0, 0)}.bytes(), want{true, 48000, 0, "lc", ""}},
		"7.1":                              {muxConfig{ascLen: -1, asc: asc(aotLC, 3, 0, 7)}.bytes(), want{true, 48000, 8, "lc", ""}},
		"HE-AAC":                           {muxConfig{ascLen: -1, asc: asc(aotSBR, 6, 0, 2, 3, aotLC)}.bytes(), want{true, 48000, 2, "lc", "he"}},
		"object type 0":                    {muxConfig{ascLen: -1, asc: asc(0, 3, 0, 2)}.bytes(), want{}},
		"reserved rate":                    {muxConfig{ascLen: -1, asc: asc(aotLC, 13, 0, 2)}.bytes(), want{}},
		"HE-AAC with a reserved core rate": {muxConfig{ascLen: -1, asc: asc(aotSBR, 13, 0, 2, 3, aotLC)}.bytes(), want{}},
		"HE-AAC with core object type 0":   {muxConfig{ascLen: -1, asc: asc(aotSBR, 6, 0, 2, 3, 0)}.bytes(), want{}},
		"all zero":                         {[]byte{0, 0, 0, 0}, want{}},
		"one byte":                         {[]byte{0x20}, want{}},
		"empty":                            {nil, want{}},
	} {
		var info livetv.StreamInfo
		ok := streamMuxConfig(mpegts.NewBitReader(c.in), &info)
		got := want{ok, info.AudioSampleRate, info.AudioChannels, info.AudioCoreProfile, info.AudioProfile}
		if got != c.want {
			t.Errorf("%s: read %+v, want %+v", name, got, c.want)
		}
	}
}
