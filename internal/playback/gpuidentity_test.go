package playback

import (
	"context"
	"path/filepath"
	"testing"
)

// stubNVIDIASMIQuery is stubNVIDIASMI for a query whose answer changes.
func stubNVIDIASMIQuery(t *testing.T, query func(context.Context) ([]byte, error)) {
	t.Helper()
	previous := nvidiaSMIQuery
	nvidiaSMIQuery = query
	resetNVIDIAUUIDCacheForTest()
	t.Cleanup(func() {
		nvidiaSMIQuery = previous
		resetNVIDIAUUIDCacheForTest()
	})
}

func resetNVIDIAUUIDCacheForTest() {
	resetNVIDIAGPUUUIDs()
}

func renderDeviceDetail(t *testing.T, info HWAccelInfo, path string) RenderDeviceInfo {
	t.Helper()
	for _, detail := range info.RenderDeviceDetails {
		if detail.Path == path {
			return detail
		}
	}
	t.Fatalf("no render device detail for %s in %+v", path, info.RenderDeviceDetails)
	return RenderDeviceInfo{}
}

// A device with no PCI symlink (virtual, or a restricted sysfs) reports no
// address rather than the literal directory name behind the lookup.
func TestDetectHWAccelOmitsPCIAddressWithoutSysfsLink(t *testing.T) {
	env := setupHWAccelTest(t)
	env.addRenderDevice(t, "renderD128", "0x8086")
	ffmpeg := writeFakeFFmpeg(t, fullyCapableProbe())

	detail := renderDeviceDetail(t, DetectHWAccelWithFFmpeg("auto", ffmpeg.path, ""), filepath.Join(env.driDir, "renderD128"))

	if detail.PCIAddress != "" {
		t.Fatalf("PCIAddress = %q, want empty", detail.PCIAddress)
	}
}
