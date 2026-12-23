package mediaprobe

import (
	"bytes"
	"testing"
)

func TestAC3SampleAndBoxLayouts(t *testing.T) {
	frame := make([]byte, 128) // 48 kHz, 32 kbps
	copy(frame, []byte{0x0b, 0x77, 0, 0, 0, 8 << 3})
	for _, tc := range []struct {
		name        string
		mode, flags byte
		channels    int
		layout      string
	}{
		{"3.0", 3, 0, 3, "3.0"},
		{"side with LFE", 6, 4, 5, "5 channels (FL+FR+LFE+SL+SR)"},
		{"5.1 side", 7, 1, 6, "5.1(side)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame[6] = tc.mode<<5 | tc.flags
			s, ok := ac3Sample(bytes.NewReader(frame), byteSpan{end: int64(len(frame))})
			if !ok || s.ChannelLayout != tc.layout || s.Channels != tc.channels {
				t.Fatalf("sample layout = %q with %d channels, want %q with %d", s.ChannelLayout, s.Channels, tc.layout, tc.channels)
			}
			lfe := flag(tc.flags != 0)
			if !matchesAC3Box([]byte{8 << 1, tc.mode<<3 | byte(lfe)<<2, 0}, s) {
				t.Fatal("matching dac3 box rejected")
			}
			if tc.mode == 3 && matchesAC3Box([]byte{8 << 1, 2<<3 | 1<<2, 0}, s) {
				t.Fatal("accepted a 2.1 dac3 box for a 3.0 sample")
			}
		})
	}
}
