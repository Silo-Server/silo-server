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
	overlayCUDASupported = func(context.Context, string, string) bool { return true }
	siloSubtitlesCUDASupported = func(context.Context, string, string) bool { return false }
	siloSubtitlesVTSupported = func(context.Context, string) bool { return false }
	siloScaleSupported = func(context.Context, string) bool { return false }
	siloScaleCUDASupported = func(context.Context, string) bool { return false }
	siloScaleVTSupported = func(context.Context, string) bool { return false }
	vtVBRSupported = func(context.Context, string) bool { return false }
	isAMDDRMDevice = func(string) bool { return false }
	qsvSupportsVME = func(context.Context, string, string) bool { return false }
	intelLowPowerSupported = func(context.Context, string, string, string, string, string) bool { return true }
	qsvNativeDecoderSupported = func(context.Context, string, string) bool { return true }
	qsvVPPCapabilities = func(context.Context, string) (bool, bool) { return true, true }
	nvencH264TFSupported = func(context.Context, string, string) bool { return false }
	nvencHEVCQualityTFSupported = func(context.Context, string, string) bool { return false }
	nvencHEVCSplitEncodeSupported = func(context.Context, string, string) bool { return false }
	hardwareDeinterlaceFilter = defaultHardwareDeinterlaceFilterForTest
	os.Exit(m.Run())
}
