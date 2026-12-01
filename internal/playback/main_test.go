package playback

import (
	"context"
	"os"
	"testing"
)

// TestMain stubs FFmpeg filter capability probes as supported: argument tests
// build graphs for fake FFmpeg paths the real probes cannot run. Tests that
// exercise probe behavior or fallbacks override the relevant seam and restore
// it.
func TestMain(m *testing.M) {
	scaleReferenceSupported = func(string) bool { return true }
	scale2RefSupported = func(string) bool { return false }
	overlayCUDASupported = func(context.Context, string, string) bool { return true }
	hardwareDeinterlaceFilter = defaultHardwareDeinterlaceFilterForTest
	os.Exit(m.Run())
}
