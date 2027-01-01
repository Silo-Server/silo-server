package tonemap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// resetProbeCache clears shared probe state between tests. It delegates to the
// exported invalidation so tests exercise the same seam the operator-facing
// re-probe action uses.
func resetProbeCache(t *testing.T) {
	t.Helper()
	InvalidateProbeCache()
}

// listingRunner answers FFmpeg's -filters and -encoders listings with the given
// text and hands every other command, its arguments joined by spaces, to smoke
// (a nil smoke succeeds). A non-nil calls counts every command, listings
// included.
func listingRunner(calls *int, filters, encoders string, smoke func(args string) ([]byte, error)) CommandRunner {
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if calls != nil {
			*calls++
		}
		switch {
		case len(args) > 0 && args[len(args)-1] == "-filters":
			return []byte(filters), nil
		case len(args) > 0 && args[len(args)-1] == "-encoders":
			return []byte(encoders), nil
		case smoke == nil:
			return nil, nil
		}
		return smoke(strings.Join(args, " "))
	}
}

// TestProbeSmokesOptionalKindsOnlyOnCapableExecutors verifies the Dolby Vision
// kind is tried and advertised only where the filter can apply an RPU, and the
// full-range PQ kind only on the software executor, whose filters read each
// frame's range.
func TestProbeSmokesOptionalKindsOnlyOnCapableExecutors(t *testing.T) {
	tests := []struct {
		name         string
		backend      string
		filters      string
		encoders     string
		wantSoftware bool
		wantHardware bool
	}{
		{name: "tonemapx and QSV OpenCL", backend: BackendQSV, filters: " .S. zscale V->V\n .S. tonemapx V->V\n .S. sidedata V->V\n .S. tonemap_opencl V->V\n .S. hwmap V->V\n .S. scale_vaapi V->V\n .S. overlay_opencl VV->V\n .S. scale_opencl V->V\n", encoders: "libx264 h264_qsv", wantSoftware: true, wantHardware: true},
		{name: "tonemapx and NVENC CUDA", backend: BackendNVENC, filters: " .S. zscale V->V\n .S. tonemapx V->V\n .S. sidedata V->V\n .S. tonemap_cuda V->V\n .S. scale_cuda V->V\n", encoders: "libx264 h264_nvenc", wantSoftware: true, wantHardware: true},
		{name: "Hable and VAAPI", backend: BackendVAAPI, filters: " .S. zscale V->V\n .S. tonemap V->V\n .S. sidedata V->V\n .S. tonemap_vaapi V->V\n .S. scale_vaapi V->V\n", encoders: "libx264 h264_vaapi"},
		{name: "tonemapx and VideoToolbox", backend: BackendVideoToolbox, filters: " .S. zscale V->V\n .S. tonemapx V->V\n .S. sidedata V->V\n .S. scale_vt V->V\n .S. hwdownload V->V\n", encoders: "libx264 h264_videotoolbox", wantSoftware: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dolbyVisionSmokes []string
			runner := listingRunner(nil, tt.filters, tt.encoders, func(args string) ([]byte, error) {
				if strings.Contains(args, "apply_dovi=1") {
					dolbyVisionSmokes = append(dolbyVisionSmokes, args)
				}
				return nil, nil
			})
			got := ProbeWithRunner(context.Background(), "/ffmpeg", tt.backend, "", runner)
			if got.Supports(ModeSoftware, SourceDolbyVision) != tt.wantSoftware || got.Supports(ModeHardware, SourceDolbyVision) != tt.wantHardware {
				t.Fatalf("capabilities = %#v, want software %t hardware %t", got, tt.wantSoftware, tt.wantHardware)
			}
			for _, kind := range StandardSourceKinds() {
				if !got.Supports(ModeSoftware, kind) || !got.Supports(ModeHardware, kind) {
					t.Fatalf("capabilities = %#v, lost standard kind %q", got, kind)
				}
			}
			if !got.Supports(ModeSoftware, SourcePQFullRange) || got.Supports(ModeHardware, SourcePQFullRange) {
				t.Fatalf("capabilities = %#v, want full-range PQ on software only", got)
			}
			wantSmokes := 0
			if tt.wantSoftware {
				wantSmokes++
			}
			if tt.wantHardware {
				wantSmokes++
			}
			if len(dolbyVisionSmokes) != wantSmokes {
				t.Fatalf("Dolby Vision smokes = %q, want %d", dolbyVisionSmokes, wantSmokes)
			}
		})
	}
}

// TestExecutorAppliesRPUNeedsCurrentEvidence covers the lookup a start makes for
// one device, or for software, after the configured list was probed. A wrong yes
// runs a graph the executor fails; a wrong "don't know" probes on every start.
func TestExecutorAppliesRPUNeedsCurrentEvidence(t *testing.T) {
	const filters = " .S. sidedata V->V\n .S. silo_tonemap V->V\n .S. silo_tonemap_opencl V->V\n .S. hwmap V->V\n" +
		" .S. scale_vaapi V->V\n .S. overlay_opencl VV->V\n .S. scale_opencl V->V\n"
	clock, calls, rpuFailsOn := time.Unix(1_000, 0), 0, ""
	duringProbe := func() {}
	now := func() time.Time { return clock }
	run := listingRunner(&calls, filters, "libx264 h264_qsv", func(args string) ([]byte, error) {
		duringProbe()
		if rpuFailsOn != "" && strings.Contains(args, rpuFailsOn) && strings.Contains(args, "apply_dovi=1") {
			return []byte("conversion failed"), errors.New("exit status 1")
		}
		return nil, nil
	})
	probe := func(backend, device string) {
		t.Helper()
		if _, err := probeCachedWithAccess(t.Context(), "/ffmpeg", backend, device, run, now, probeOptions{checkDeviceAccess: true}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(executor rpuExecutor, want, wantProbe bool) {
		t.Helper()
		before := calls
		got, err := executor.appliesRPU(t.Context(), run, now)
		if err != nil || got != want || (calls > before) != wantProbe {
			t.Fatalf("appliesRPU(%s %s) = %t, %v after %d commands, want %t and a probe %t", executor.filter, executor.device, got, err, calls-before, want, wantProbe)
		}
	}
	resetProbeCache(t)
	openable := probeDeviceOpenable
	t.Cleanup(func() { probeDeviceOpenable = openable })
	probeDeviceOpenable = func(device string) bool { return device == "/dev/dri/a" }

	// The list's inventory covers the GPU it could open. The other one appears
	// later and fails.
	probe("QSV", "/dev/dri/a,/dev/dri/b")
	probeDeviceOpenable = func(string) bool { return true }
	rpuFailsOn = "/dev/dri/b"
	gpu := rpuExecutor{ffmpegPath: "/ffmpeg", mode: ModeHardware, backend: BackendQSV, device: "/dev/dri/a", filter: HardwareFilterSiloOpenCL}
	check(gpu, true, false)
	gpu.device = "/dev/dri/b"
	check(gpu, false, true)

	// A probe that passed on a driver replaced meanwhile proves nothing.
	InvalidateProbeCache()
	rpuFailsOn, duringProbe = "", InvalidateProbeCache
	check(gpu, false, true)
	duringProbe = func() {}

	// Software passes, but the GPU is missing, so the result is good for
	// probeNegativeTTL. After that a failure counts, until it expires too.
	InvalidateProbeCache()
	probeDeviceOpenable = func(string) bool { return false }
	probe(BackendQSV, "/dev/dri/a")
	rpuFailsOn = "silo_tonemap="
	software := rpuExecutor{ffmpegPath: "/ffmpeg", mode: ModeSoftware, backend: "none", filter: SoftwareFilterSilo}
	check(software, true, false)
	clock = clock.Add(probeNegativeTTL)
	check(software, false, true)
	clock = clock.Add(probeUnsettledDolbyVisionTTL)
	rpuFailsOn = ""
	probe("", "")
	check(software, true, false)
}

func TestProbePrefersSiloFiltersAndFallsBackWhenSmokeFails(t *testing.T) {
	const siloFullFilters = " .S. zscale V->V\n" +
		" .S. sidedata V->V\n" +
		" .S. hwdownload V->V\n" +
		" .S. hwmap V->V\n" +
		" .S. scale_vaapi V->V\n" +
		" .S. scale_cuda V->V\n" +
		" .S. scale_opencl V->V\n" +
		" .S. overlay_opencl VV->V\n" +
		" .S. silo_tonemap V->V\n" +
		" .S. tonemapx V->V\n" +
		" .S. tonemap V->V\n" +
		" .S. silo_tonemap_cuda V->V\n" +
		" .S. tonemap_cuda V->V\n" +
		" .S. silo_tonemap_opencl V->V\n" +
		" .S. tonemap_opencl V->V\n" +
		" .S. silo_tonemap_vt V->V\n" +
		" .S. scale_vt V->V\n"

	tests := []struct {
		name       string
		backend    string
		encoders   string
		wantHW     string
		fallbackHW string
		failToken  string
	}{
		{name: "NVENC prefers silo_tonemap_cuda", backend: BackendNVENC, encoders: "libx264 h264_nvenc", wantHW: HardwareFilterSiloCUDA, fallbackHW: HardwareFilterCUDA, failToken: "silo_tonemap_cuda="},
		{name: "QSV prefers silo_tonemap_opencl", backend: BackendQSV, encoders: "libx264 h264_qsv", wantHW: HardwareFilterSiloOpenCL, fallbackHW: HardwareFilterOpenCL, failToken: "silo_tonemap_opencl="},
		{name: "VideoToolbox prefers silo_tonemap_vt", backend: BackendVideoToolbox, encoders: "libx264 h264_videotoolbox", wantHW: HardwareFilterSiloVideoToolbox, fallbackHW: HardwareFilterVideoToolbox, failToken: "silo_tonemap_vt="},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetProbeCache(t)
			runner := listingRunner(nil, siloFullFilters, tt.encoders, nil)
			got := ProbeWithRunner(context.Background(), "/silo-ffmpeg", tt.backend, "", runner)
			if got.FilterFor(ModeSoftware, SourcePQ) != SoftwareFilterSilo {
				t.Fatalf("software filter = %q, want %q", got.FilterFor(ModeSoftware, SourcePQ), SoftwareFilterSilo)
			}
			if got.FilterFor(ModeHardware, SourcePQ) != tt.wantHW {
				t.Fatalf("hardware filter = %q, want %q", got.FilterFor(ModeHardware, SourcePQ), tt.wantHW)
			}
			for _, kind := range AllSourceKinds() {
				if !got.Supports(ModeSoftware, kind) || !got.Supports(ModeHardware, kind) {
					t.Fatalf("capabilities = %#v, missing kind %q", got, kind)
				}
			}

			// When silo_tonemap and the preferred hardware Silo filter fail smoke,
			// probe falls back to tonemapx and the legacy hardware filter.
			fallbackRunner := listingRunner(nil, siloFullFilters, tt.encoders, func(args string) ([]byte, error) {
				if strings.Contains(args, "silo_tonemap=") || strings.Contains(args, tt.failToken) {
					return []byte("init failed"), errors.New("exit status 1")
				}
				return nil, nil
			})
			fb := ProbeWithRunner(context.Background(), "/silo-ffmpeg-fb", tt.backend, "", fallbackRunner)
			if fb.FilterFor(ModeSoftware, SourcePQ) != SoftwareFilterBT2390 {
				t.Fatalf("fallback software filter = %q, want %q", fb.FilterFor(ModeSoftware, SourcePQ), SoftwareFilterBT2390)
			}
			if fb.FilterFor(ModeHardware, SourcePQ) != tt.fallbackHW {
				t.Fatalf("fallback hardware filter = %q, want %q", fb.FilterFor(ModeHardware, SourcePQ), tt.fallbackHW)
			}
		})
	}
}

// A successful exit alone doesn't prove that every branch encoded a frame.
// An incomplete check must still find a partial executor and its fallback.
func TestProbeGroupedConversions(t *testing.T) {
	const filters = " .. split V->N\n .. setpts V->V\n .. concat N->N\n .. scale_cuda V->V\n .. silo_tonemap_cuda V->V\n .. tonemap_cuda V->V\n .. silo_tonemap V->V\n .. sidedata V->V\n"
	const all = "silo:0:0\nsilo:0:1\nsilo:0:2\nsilo:0:3\nsilo:0:4\nsilo:0:5\n"
	checkHardware := func(args string) {
		t.Helper()
		if !strings.Contains(args, "cuda=cu:1") {
			t.Fatal("wrong CUDA device")
		}
		for _, kind := range AllSourceKinds()[1:] {
			if !strings.Contains(args, hardwareSmokeFilter(BackendNVENC, HardwareFilterSiloCUDA, kind, decodeProbeFixtureBitDepth)) {
				t.Fatalf("missing %s", kind)
			}
		}
	}
	for _, partial := range []bool{false, true} {
		attempts, groups := 0, 0
		runner := listingRunner(nil, filters, "libx264 h264_nvenc", func(args string) ([]byte, error) {
			attempts++
			if strings.Contains(args, "split=") {
				groups++
				if strings.Contains(args, "h264_nvenc") {
					checkHardware(args)
				}
				if partial {
					return []byte(strings.Replace(all, "0:5", "0:4", 1)), nil
				}
				return []byte(all), nil
			}
			if partial && strings.Contains(args, "arib-std-b67") && strings.Contains(args, "silo_tonemap") {
				return nil, errors.New("no HLG")
			}
			return nil, nil
		})
		got := ProbeWithRunner(t.Context(), "/ffmpeg", BackendNVENC, "1", runner)
		if groups != 2 {
			t.Fatalf("got %d groups, want software and CUDA", groups)
		}
		if partial {
			if got.Supports(ModeSoftware, SourceHLG) || got.FilterFor(ModeHardware, SourceHLG) != HardwareFilterCUDA {
				t.Fatalf("credited a missing conversion: %v", got)
			}
		} else if attempts != 4 || !got.Supports(ModeSoftware, SourceHLG) || got.FilterFor(ModeHardware, SourceHLG) != HardwareFilterSiloCUDA || !got.Supports(ModeHardware, SourceDolbyVision) {
			t.Fatalf("got %d conversions for %v, want four commands for full coverage", attempts, got)
		}
	}
}
