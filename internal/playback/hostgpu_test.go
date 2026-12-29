package playback

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func writeSysfsFile(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// addPCIDevice puts a device on the fake bus. renderNode is the DRM node its
// driver made, or empty when no driver runs.
func addPCIDevice(t *testing.T, address, class, vendor, renderNode string) {
	t.Helper()
	dir := filepath.Join(sysBusPCIDevicesDir, address)
	writeSysfsFile(t, filepath.Join(dir, "class"), class)
	writeSysfsFile(t, filepath.Join(dir, "vendor"), vendor)
	if renderNode != "" {
		if err := os.MkdirAll(filepath.Join(dir, "drm", renderNode), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// A container that was given no device still sees the machine's cards. Setup
// tells the admin what to fix from this, so each cause needs its own answer.
func TestDetectionNamesCardsSiloCannotReach(t *testing.T) {
	env := setupHWAccelTest(t)
	addPCIDevice(t, "0000:00:02.0", "0x030000", "0x8086", "renderD128")
	addPCIDevice(t, "0000:01:00.0", "0x030200", "0x10de", "")
	addPCIDevice(t, "0000:02:00.0", "0x030000", "0x1002", "")
	addPCIDevice(t, "0000:03:00.0", "0x038000", "0x1002", "renderD129")
	addPCIDevice(t, "0000:04:00.0", "0x030000", "0x1a03", "renderD130") // server management chip
	addPCIDevice(t, "0000:05:00.0", "0x020000", "0x8086", "")           // network card
	if err := os.MkdirAll(sysModuleNVIDIADir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A device this account may not open.
	if err := os.Symlink("renderD129", filepath.Join(env.driDir, "renderD129")); err != nil {
		t.Fatal(err)
	}

	info := DetectHWAccelWithFFmpeg("auto", writeFakeFFmpeg(t, fullyCapableProbe()).path, "")
	want := []HostGPU{
		{Vendor: "intel", PCIAddress: "0000:00:02.0", Access: HostGPUNotShared},
		{Vendor: "nvidia", PCIAddress: "0000:01:00.0", Access: HostGPUNotShared},
		{Vendor: "amd", PCIAddress: "0000:02:00.0", Access: HostGPUNoDriver},
		{Vendor: "amd", PCIAddress: "0000:03:00.0", Access: HostGPUNoPermission},
	}
	if info.Resolved != HWAccelNone || !slices.Equal(info.HostGPUs, want) {
		t.Fatalf("resolved %q with cards\n%+v\nwant\n%+v", info.Resolved, info.HostGPUs, want)
	}
	hash := ComputeCapabilityHash(info)
	info.HostGPUs = nil
	if ComputeCapabilityHash(info) != hash {
		t.Error("cards Silo cannot use changed the capability hash")
	}
}

// Nouveau gives an NVIDIA card a render node, but NVENC needs NVIDIA's driver.
func TestNVIDIACardNeedsItsOwnDriver(t *testing.T) {
	env := setupHWAccelTest(t)
	addPCIDevice(t, "0000:01:00.0", "0x030000", "0x10de", "renderD128")
	env.addRenderDevice(t, "renderD128", "0x10de")
	if got := listHostGPUs(); len(got) != 1 || got[0].Access != HostGPUNoDriver {
		t.Fatalf("with nouveau: %+v", got)
	}
	if err := os.WriteFile(defaultNVIDIAControlDevice, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := listHostGPUs(); len(got) != 1 || got[0].Access != HostGPUAvailable {
		t.Fatalf("with the NVIDIA device: %+v", got)
	}
}
