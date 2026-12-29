package tonemap

import (
	"os"
	"strings"
)

// probeDeviceOpenable reports whether a DRM device path can be opened by this
// process. Tests override it to model hosts exposing a subset of a cluster-wide
// hw_device setting.
var probeDeviceOpenable = defaultProbeDeviceOpenable

func defaultProbeDeviceOpenable(device string) bool {
	f, err := os.Open(device) //nolint:gosec // device is an operator-configured DRM render node path
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// probeDevicesForHost narrows a cluster-wide DRM device list to the nodes this
// process can actually open, matching playback's hardware detection filter.
// Without that filter, a server exposing only renderD128 under a cluster-wide
// "renderD128,renderD129" setting fails every smoke on renderD129, discards the
// working renderD128 capabilities, and re-probes every probeNegativeTTL.
func probeDevicesForHost(value, backend string, checkDeviceAccess bool) []string {
	devices := probeDevices(value, backend)
	if !checkDeviceAccess || (backend != BackendQSV && backend != BackendVAAPI) {
		return devices
	}
	accessible := make([]string, 0, len(devices))
	for _, device := range devices {
		if !strings.ContainsRune(device, '/') || probeDeviceOpenable(device) {
			accessible = append(accessible, device)
		}
	}
	return accessible
}
