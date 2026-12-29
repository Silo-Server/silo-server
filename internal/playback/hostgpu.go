package playback

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var (
	sysBusPCIDevicesDir = "/sys/bus/pci/devices"
	sysModuleNVIDIADir  = "/sys/module/nvidia"
)

// HostGPUAccess says whether this process can open a graphics card, and what
// stands in the way when it can't.
type HostGPUAccess string

const (
	HostGPUAvailable HostGPUAccess = "available"
	// HostGPUNotShared: the machine drives the card, but this container was not
	// given its device.
	HostGPUNotShared HostGPUAccess = "not_shared"
	// HostGPUNoPermission: the device is here and this account may not open it.
	HostGPUNoPermission HostGPUAccess = "no_permission"
	// HostGPUNoDriver: the machine has no video driver running for the card.
	HostGPUNoDriver HostGPUAccess = "no_driver"
)

// HostGPU is one Intel, NVIDIA or AMD graphics card in this machine, whether or
// not this process can use it. Access is about reaching the device only; the
// FFmpeg verification in DetectedBackends says whether it works.
type HostGPU struct {
	Vendor     string        `json:"vendor"`
	PCIAddress string        `json:"pci_address"`
	Access     HostGPUAccess `json:"access"`
}

// listHostGPUs reads the machine's graphics cards from the PCI bus.
//
// A container sees the bus of the machine it runs on even when it was given no
// device, which is how "this server has no graphics card" can be told from
// "Silo was not given the one it has". Best effort: a runtime that hides sysfs
// yields an empty list.
func listHostGPUs() []HostGPU {
	entries, err := os.ReadDir(sysBusPCIDevicesDir)
	if err != nil {
		return nil
	}
	var gpus []HostGPU
	for _, entry := range entries {
		dir := filepath.Join(sysBusPCIDevicesDir, entry.Name())
		// PCI base class 0x03: display controllers.
		if !strings.HasPrefix(readSysfsID(filepath.Join(dir, "class")), "0x03") {
			continue
		}
		// Others are server management chips and virtual screens.
		vendor := gpuVendor(readSysfsID(filepath.Join(dir, "vendor")))
		if vendor == "" {
			continue
		}
		access := renderNodeAccess(dir)
		if vendor == gpuVendorNVIDIA {
			access = nvidiaAccess()
		}
		gpus = append(gpus, HostGPU{Vendor: vendor, PCIAddress: entry.Name(), Access: access})
	}
	sort.Slice(gpus, func(i, j int) bool { return gpus[i].PCIAddress < gpus[j].PCIAddress })
	return gpus
}

// renderNodeAccess checks the render nodes the kernel made for one PCI device.
func renderNodeAccess(pciDir string) HostGPUAccess {
	nodes, err := filepath.Glob(filepath.Join(pciDir, "drm", "renderD*"))
	if err != nil || len(nodes) == 0 {
		return HostGPUNoDriver
	}
	return deviceAccess(filepath.Join(defaultDRIDir, filepath.Base(nodes[0])))
}

// nvidiaAccess ignores render nodes: NVENC needs NVIDIA's own driver and
// devices, and the open-source nouveau driver makes a render node without them.
func nvidiaAccess() HostGPUAccess {
	if hasNVIDIADevice() {
		return HostGPUAvailable
	}
	if _, err := os.Stat(sysModuleNVIDIADir); err != nil {
		return HostGPUNoDriver
	}
	return deviceAccess(defaultNVIDIAControlDevice)
}

func deviceAccess(device string) HostGPUAccess {
	f, err := os.Open(device) //nolint:gosec // G304: a device node under /dev that Silo named itself.
	if err == nil {
		_ = f.Close()
		return HostGPUAvailable
	}
	if errors.Is(err, fs.ErrNotExist) {
		return HostGPUNotShared
	}
	return HostGPUNoPermission
}
