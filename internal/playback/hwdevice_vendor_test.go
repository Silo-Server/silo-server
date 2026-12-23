package playback

import (
	"path/filepath"
	"testing"
)

// An explicit QSV or VAAPI backend with no hw_device never runs the detection
// walk, so nothing is verified until something like the admin hardware page
// walks. Until then the fallback has to pick a render node of the backend's
// vendor, as the walk does, and not whatever sorts first under /dev/dri. And
// the walk must then confirm that node, so the device doesn't change once
// someone opens the page (#5921).
func TestExplicitBackendWithNoDeviceUsesItsVendorsRenderNode(t *testing.T) {
	qsvProbe := fakeFFmpegProbe{qsvHWAccel: true, h264QSV: true, hevcQSV: true, smokeOK: true}
	for _, tc := range []struct {
		name    string
		backend string
		first   string // vendor of renderD128
		second  string // vendor of renderD129
		probe   fakeFFmpegProbe
		want    string
	}{
		{name: "qsv past an NVIDIA node", backend: transcodeHWQSV, first: "0x10de", second: "0x8086", probe: qsvProbe, want: "renderD129"},
		{name: "qsv past an AMD node", backend: transcodeHWQSV, first: "0x1002", second: "0x8086", probe: qsvProbe, want: "renderD129"},
		{name: "vaapi past an NVIDIA node", backend: transcodeHWVAAPI, first: "0x10de", second: "0x1002", probe: successfulVAAPIProbe(), want: "renderD129"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := setupHWAccelTest(t)
			env.addRenderDevice(t, "renderD128", tc.first)
			env.addRenderDevice(t, "renderD129", tc.second)
			want := filepath.Join(env.driDir, tc.want)

			if got := VerifiedHWDevice(tc.backend); got != "" {
				t.Fatalf("VerifiedHWDevice = %q, want nothing verified before a walk", got)
			}
			device, release := AcquireHWDevice("", tc.backend)
			release()
			if device != want {
				t.Fatalf("before a walk: AcquireHWDevice = %q, want %s", device, want)
			}
			if got := ToneMapProbeDevice("", tc.backend); got != want {
				t.Fatalf("before a walk: ToneMapProbeDevice = %q, want %s", got, want)
			}

			// The admin hardware page's walk.
			ffmpeg := writeFakeFFmpeg(t, tc.probe)
			DetectHWAccelWithFFmpeg(tc.backend, ffmpeg.path, "")
			if got := VerifiedHWDevice(tc.backend); got != want {
				t.Fatalf("after the walk: VerifiedHWDevice = %q, want %s", got, want)
			}
			device, release = AcquireHWDevice("", tc.backend)
			release()
			if device != want {
				t.Fatalf("after the walk: AcquireHWDevice = %q, want the same %s", device, want)
			}
		})
	}
}

// With no render node of the backend's vendor, the fallback keeps the first
// render node, so ffmpeg reports the failure on a device as before rather than
// running with none.
func TestExplicitBackendWithNoVendorNodeKeepsTheFirstRenderNode(t *testing.T) {
	env := setupHWAccelTest(t)
	env.addRenderDevice(t, "renderD128", "0x10de")
	env.addRenderDevice(t, "renderD129", "0x1002")

	device, release := AcquireHWDevice("", transcodeHWQSV)
	release()
	if want := filepath.Join(env.driDir, "renderD128"); device != want {
		t.Fatalf("AcquireHWDevice = %q, want the first render node %s", device, want)
	}
}
