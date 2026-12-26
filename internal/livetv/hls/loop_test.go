package hls

import (
	"testing"
)

// ticks is a clock sample at seconds.
func ticks(seconds float64) int64 { return (int64(seconds*pcrHz) + pcrWrap) % pcrWrap }

// seam is a jump of the clock from one sample to the next, in seconds.
func seam(from, to float64) clockJump {
	return clockJump{seconds: to - from, from: ticks(from), to: ticks(to)}
}

// Two jumps back of about one size, between a second and two minutes, look
// like a clip in a loop, wherever the clock was read either side of each
// seam, however the stream began, and across the clock's wrap. Anything
// else does not. The answer explains a failure; it ends nothing
// (loop_rendition_test.go).
func TestTwoJumpsBackOfOneSizeLookLikeAClip(t *testing.T) {
	wrap := float64(pcrWrap) / pcrHz
	for _, c := range []struct {
		name  string
		jumps []clockJump
		want  bool
	}{
		{"a 3 s clip", []clockJump{seam(2.9, 0), seam(2.9, 0)}, true},
		// The clock read every 0.73 s: the last sample before a seam and
		// the first after it fall anywhere within that of the clip's ends.
		{"a 10 s clip read every 0.73 s, at both ends of the spacing", []clockJump{seam(9.99, 0.01), seam(9.28, 0.72)}, true},
		{"a 1.5 s clip", []clockJump{seam(1.4, 0), seam(1.45, 0.05)}, true},
		{"a 65 s clip", []clockJump{seam(64.6, 0.1), seam(64.9, 0)}, true},
		{"a clip after a stretch of the channel", []clockJump{seam(50001, 0), seam(2.9, 0), seam(2.9, 0)}, true},
		{"a clip after a step back the clock is allowed", []clockJump{seam(2.95, 2.9), seam(2.9, 0), seam(2.9, 0)}, true},
		{"a clip across the clock's wrap", []clockJump{seam(wrap-0.1, wrap-3.1), seam(2.9, wrap-0.1)}, true},
		{"one jump back", []clockJump{seam(2.9, 0)}, false},
		{"jumps back of different sizes", []clockJump{seam(5, 0), seam(9, 0), seam(13, 0)}, false},
		{"jumps ahead", []clockJump{seam(10, 70), seam(80, 140)}, false},
		{"jumps back longer than two minutes", []clockJump{seam(150, 0), seam(150, 0)}, false},
		{"steps back under a second", []clockJump{seam(10, 9.5), seam(20, 19.5)}, false},
		{"a flag with no clock either side", []clockJump{{flagged: true, from: -1, to: -1}, {flagged: true, from: -1, to: -1}}, false},
	} {
		var w loopWatch
		for _, j := range c.jumps {
			w.saw(j)
		}
		if _, got := w.clip(); got != c.want {
			t.Errorf("%s: looks like a clip %v, want %v", c.name, got, c.want)
		}
	}
}
