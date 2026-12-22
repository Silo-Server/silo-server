package tonemap

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// sysfsRoot is where DRM device facts are read; tests point it at a fixture tree.
var sysfsRoot = "/sys"

const (
	intelPCIVendorID = "0x8086"
	amdPCIVendorID   = "0x1002"
)

// vaapiFilterForDevices returns the tone-map filter the VAAPI backend uses for
// devices. Intel's VAAPI tone mapper turns HLG teal and inverted and crushes PQ
// midtones (#2414), so when any device is an Intel GPU, VAAPI tone maps HDR on
// OpenCL with the graph QSV uses (IntelFilter). Other vendors keep
// tonemap_vaapi. One filter covers the whole device list, and FFmpeg maps VAAPI
// frames to OpenCL only on Intel, so a non-Intel device listed beside an Intel
// one fails the HDR smoke and HDR is offered on neither.
func vaapiFilterForDevices(devices []string) string {
	if slices.ContainsFunc(devices, isIntelDRMDevice) {
		return HardwareFilterOpenCL
	}
	return HardwareFilterVAAPI
}

// vaapiFilterCandidates returns the tone-map filters the VAAPI backend tries
// on devices, in preference order. AMD's VAAPI driver refuses HDR input to
// tonemap_vaapi, so when every device is an AMD GPU, libplacebo on Vulkan
// comes first (VulkanFilter) and tonemap_vaapi stays as the fallback that
// still converts SDR bases on a host without a Vulkan driver.
func vaapiFilterCandidates(devices []string) []string {
	if vaapiFilterForDevices(devices) == HardwareFilterOpenCL {
		return []string{HardwareFilterSiloOpenCL, HardwareFilterOpenCL}
	}
	if len(devices) > 0 && !slices.ContainsFunc(devices, func(device string) bool { return !IsAMDDRMDevice(device) }) {
		return []string{HardwareFilterLibplacebo, HardwareFilterVAAPI}
	}
	return []string{HardwareFilterVAAPI}
}

// IsAMDDRMDevice reports whether sysfs identifies the render node as an AMD GPU.
func IsAMDDRMDevice(device string) bool {
	return strings.EqualFold(drmVendor(device), amdPCIVendorID)
}

// IsRadeon780M checks the concrete render node, including the revision
// because other Radeon APUs share the device id. Never infer it from a name.
func IsRadeon780M(device string) bool {
	return matchesDRMRevision(device, amdPCIVendorID, "0x1900", "0xb3")
}

// IsIntelDRMDevice reports whether a DRM render device node belongs to an Intel
// GPU according to sysfs.
func IsIntelDRMDevice(device string) bool {
	return isIntelDRMDevice(device)
}

func isIntelDRMDevice(device string) bool {
	return strings.EqualFold(drmVendor(device), intelPCIVendorID)
}

// drmVendor returns the PCI vendor ID of a render device, or "" when sysfs
// doesn't give one. sysfs is not namespaced, so a device that exists is looked
// up by its device number, never by name: a container may give another GPU's
// node the name renderD128, and a link may take several hops. Only a
// /dev/dri path that doesn't exist falls back to its node name.
func drmVendor(device string) string {
	if number, ok := charDeviceNumber(device); ok {
		return readSysfsVendor("dev", "char", number)
	}
	if strings.HasPrefix(device, "/dev/dri/") {
		return readSysfsVendor("class", "drm", drmNodeName(device))
	}
	return ""
}

// drmVendorUnreadable reports whether device exists but sysfs doesn't give its
// GPU vendor.
func drmVendorUnreadable(device string) bool {
	_, exists := charDeviceNumber(device)
	return exists && drmVendor(device) == ""
}

// unreadableVendorWarned latches the unreadable-vendor warning to one line per
// device: an incomplete probe reruns every negative-cache interval.
var unreadableVendorWarned sync.Map

// readSysfsVendor reads the PCI vendor of the sysfs device directory at dir
// under sysfsRoot.
func readSysfsVendor(dir ...string) string {
	data, err := os.ReadFile(filepath.Join(sysfsRoot, filepath.Join(dir...), "device", "vendor"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// drmNodeName returns the DRM node a device path names. A /dev/dri/by-path
// link names none itself, so it follows the link to its renderD node.
func drmNodeName(device string) string {
	if target, err := os.Readlink(device); err == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(device), target)
		}
		device = target
	}
	return filepath.Base(device)
}

// SameDRMDevice reports whether two paths refer to the same render node,
// including separate device files with the same major and minor numbers.
func SameDRMDevice(a, b string) bool {
	number, ok := charDeviceNumber(a)
	if !ok {
		return false
	}
	other, ok := charDeviceNumber(b)
	return ok && other == number
}

// IsArcA310 identifies the tested Intel Arc A310 by its render device.
// A missing capability probe is not evidence of a discrete GPU.
func IsArcA310(device string) bool {
	return matchesDRMRevision(device, intelPCIVendorID, "0x56a6", "0x05")
}

func matchesDRMRevision(device, vendor, product, revision string) bool {
	number, ok := charDeviceNumber(device)
	if !ok {
		return false
	}
	dir, err := os.OpenRoot(filepath.Join(sysfsRoot, "dev", "char", number, "device"))
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	matches := func(key, value string) bool {
		data, err := dir.ReadFile(key)
		return err == nil && strings.EqualFold(strings.TrimSpace(string(data)), value)
	}
	return matches("vendor", vendor) && matches("device", product) && matches("revision", revision)
}
