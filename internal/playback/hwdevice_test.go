package playback

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func fakeOpenableDevices(t *testing.T, devices ...string) {
	t.Helper()
	orig := hwDeviceOpenable
	hwDeviceOpenable = func(path string) bool { return slices.Contains(devices, path) }
	t.Cleanup(func() { hwDeviceOpenable = orig })
}

func resetDeviceLoad(t *testing.T) {
	t.Helper()
	hwDeviceLoad.mu.Lock()
	hwDeviceLoad.counts = map[string]int{}
	hwDeviceLoad.mu.Unlock()
}

func TestAcquireHWDeviceSkipsUnopenableNode(t *testing.T) {
	// A socket exists but cannot be opened as a file, even when tests run as root.
	t.Chdir(t.TempDir())
	listener, err := net.Listen("unix", "renderD129")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	for _, backend := range []string{"vaapi", "qsv"} {
		device, release := AcquireHWDevice("renderD129,"+os.DevNull, backend)
		release()
		if device != os.DevNull {
			t.Errorf("%s selected %q, want %q", backend, device, os.DevNull)
		}
	}
}

func TestAcquireHWDeviceConcurrentStartsBalanceExactly(t *testing.T) {
	resetDeviceLoad(t)
	fakeOpenableDevices(t, "/dev/dri/renderD128", "/dev/dri/renderD129")
	configured := "/dev/dri/renderD128,/dev/dri/renderD129"

	const workloads = 8
	var wg sync.WaitGroup
	devices := make([]string, workloads)
	releases := make([]func(), workloads)
	for i := range workloads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			devices[i], releases[i] = AcquireHWDevice(configured, "qsv")
		}()
	}
	wg.Wait()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()

	counts := map[string]int{}
	for _, device := range devices {
		counts[device]++
	}
	// Atomic select+reserve guarantees an exact split; a two-step selection
	// could pile concurrent starts onto one device.
	if counts["/dev/dri/renderD128"] != workloads/2 || counts["/dev/dri/renderD129"] != workloads/2 {
		t.Fatalf("concurrent workload split = %v, want exact %d/%d", counts, workloads/2, workloads/2)
	}
}

// An explicit backend skips the detection walk, so with no hw_device nothing
// has verified a render node. The workload still has to start on a GPU that can
// run the backend, not on another vendor's that sorts first (#5921), and has to
// keep a device when sysfs doesn't name the vendor.
func TestAcquireHWDeviceUnverifiedBackendUsesItsVendor(t *testing.T) {
	for _, tc := range []struct{ name, backend, first, second, want string }{
		{"qsv skips another vendor", transcodeHWQSV, "0x1002", "0x8086", "renderD129"},
		{"vaapi skips NVIDIA", transcodeHWVAAPI, "0x10de", "0x1002", "renderD129"},
		{"qsv with unknown vendors keeps the first", transcodeHWQSV, "", "", "renderD128"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupHWAccelTest(t)
			env.addRenderDevice(t, "renderD128", tc.first)
			env.addRenderDevice(t, "renderD129", tc.second)
			device, release := AcquireHWDevice("", tc.backend)
			release()
			if want := filepath.Join(env.driDir, tc.want); device != want {
				t.Fatalf("AcquireHWDevice = %q, want %q", device, want)
			}
		})
	}
}
