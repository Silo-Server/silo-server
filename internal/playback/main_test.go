package playback

import (
	"os"
	"testing"
)

// TestMain reports scale's reference input and overlay_cuda as supported:
// argument tests build graphs for fake FFmpeg paths the real probes cannot run.
// A test that needs a fallback overrides the relevant seam and restores it.
func TestMain(m *testing.M) {
	scaleReferenceSupported = func(string) bool { return true }
	scale2RefSupported = func(string) bool { return false }
	overlayCUDASupported = func(string, string) bool { return true }
	os.Exit(m.Run())
}
