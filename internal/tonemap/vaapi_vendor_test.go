package tonemap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain keeps probe tests from depending on the GPU of the machine that
// runs them: without a fixture, no DRM device reports a vendor.
func TestMain(m *testing.M) {
	sysfsRoot = filepath.Join(os.TempDir(), "silo-tonemap-test-no-sysfs")
	os.Exit(m.Run())
}

func renderDeviceFixture(t *testing.T) func(string, string) {
	t.Helper()
	number, ok := charDeviceNumber(os.DevNull)
	if !ok {
		t.Skip("no character device number on this platform")
	}
	previous := sysfsRoot
	t.Cleanup(func() { sysfsRoot = previous })
	sysfsRoot = t.TempDir()
	dir := filepath.Join(sysfsRoot, "dev", "char", number, "device")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestArcA310RequiresTheSelectedDeviceRevision(t *testing.T) {
	write := renderDeviceFixture(t)
	write("vendor", intelPCIVendorID)
	write("device", "0x56A6")
	if IsArcA310(os.DevNull) {
		t.Fatal("missing revision admitted a shared workload")
	}
	write("revision", "0x05")
	if !IsArcA310(os.DevNull) || IsArcA310(os.DevNull+","+os.DevNull) {
		t.Fatal("only the concrete render device can qualify")
	}
	write("device", "0x4680")
	if IsArcA310(os.DevNull) {
		t.Fatal("enabled an integrated GPU")
	}
}

// TestProbeToneMapsAMDVAAPIHDROnVulkan covers the filter choice for a VAAPI
// device list of AMD GPUs: libplacebo when its smokes pass, tonemap_vaapi when
// they fail (a host without a Vulkan driver), and no libplacebo smoke at all
// for another vendor.
func TestProbeToneMapsAMDVAAPIHDROnVulkan(t *testing.T) {
	const device = "/dev/dri/renderD999"
	const filters = " .S. zscale V->V\n .S. tonemapx V->V\n .S. sidedata V->V\n .S. hwmap V->V\n .S. hwupload V->V\n .S. hwdownload V->V\n" +
		" .S. scale_vaapi V->V\n .S. tonemap_vaapi V->V\n ... libplacebo N->V\n"
	withVendor := func(t *testing.T, vendor string) {
		t.Helper()
		previous := sysfsRoot
		t.Cleanup(func() { sysfsRoot = previous })
		sysfsRoot = t.TempDir()
		dir := filepath.Join(sysfsRoot, "class", "drm", filepath.Base(device), "device")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(vendor+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	probe := func(t *testing.T, failVulkan bool) (Capabilities, []string) {
		t.Helper()
		resetProbeCache(t)
		var smokes []string
		runner := listingRunner(nil, filters, "libx264 h264_vaapi", func(args string) ([]byte, error) {
			smokes = append(smokes, args)
			if failVulkan && strings.Contains(args, "vulkan=") {
				return []byte("Failed to create Vulkan device"), errors.New("exit status 1")
			}
			return nil, nil
		})
		return ProbeWithRunner(context.Background(), "/ffmpeg", BackendVAAPI, device, runner), smokes
	}

	t.Run("each Vulkan surface needs its own encoded packet", func(t *testing.T) {
		withVendor(t, amdPCIVendorID)
		const extra = " .. split V->N\n .. setpts V->V\n .. concat N->N\n"
		for _, partial := range []bool{false, true} {
			groups, checks, sdr := 0, 0, 0
			runner := listingRunner(nil, filters+extra, "h264_vaapi", func(args string) ([]byte, error) {
				if strings.Contains(args, "-filter_complex") {
					groups++
					if !strings.Contains(args, "split=3") || strings.Count(args, "-map ") != 3 {
						t.Fatal("expected three separate Vulkan outputs")
					}
					if partial {
						return []byte("silo:0:0\nsilo:0:1\nsilo:0:2\n"), nil
					}
					return []byte("silo:1:0\nsilo:0:0\nsilo:2:0\n"), nil
				}
				if !strings.Contains(args, "vulkan=") {
					sdr++
					return nil, nil
				}
				checks++
				if partial && strings.Contains(args, "apply_dolbyvision=1") {
					return nil, errors.New("no RPU")
				}
				return nil, nil
			})
			got := ProbeWithRunner(t.Context(), "/ffmpeg", BackendVAAPI, device, runner)
			if groups != 1 || sdr != 2 || !got.Supports(ModeHardware, SourceSDRBT709) || got.Supports(ModeHardware, SourceDolbyVision) == partial || (!partial && checks != 1) {
				t.Fatalf("groups %d, individual Vulkan %d, SDR %d, partial %v: %v", groups, checks, sdr, partial, got)
			}
		}
	})

	t.Run("AMD", func(t *testing.T) {
		withVendor(t, amdPCIVendorID)
		got, smokes := probe(t, false)
		for _, kind := range append(StandardSourceKinds(), SourceDolbyVision) {
			if got.FilterFor(ModeHardware, kind) != HardwareFilterLibplacebo {
				t.Fatalf("hardware filter for %s = %q, want %q", kind, got.FilterFor(ModeHardware, kind), HardwareFilterLibplacebo)
			}
		}
		if got.Supports(ModeHardware, SourcePQFullRange) {
			t.Fatalf("capabilities = %#v, want no hardware full-range PQ", got)
		}
		for _, smoke := range smokes {
			hdr := strings.Contains(smoke, HardwareFilterLibplacebo+"=")
			if hdr != strings.Contains(smoke, "-init_hw_device drm=dr:"+device+" -init_hw_device vaapi=va@dr -init_hw_device vulkan=vk@dr -filter_hw_device vk") {
				t.Fatalf("smoke declares a Vulkan device without tone mapping on it, or the reverse: %s", smoke)
			}
		}
	})

	t.Run("AMD without a Vulkan driver", func(t *testing.T) {
		withVendor(t, amdPCIVendorID)
		got, _ := probe(t, true)
		if filter := got.FilterFor(ModeHardware, SourceSDRBT709); filter != HardwareFilterVAAPI {
			t.Fatalf("hardware filter = %q, want the %q fallback", filter, HardwareFilterVAAPI)
		}
	})

	t.Run("AMD keeps SDR bases validated by either candidate", func(t *testing.T) {
		withVendor(t, amdPCIVendorID)
		testVAAPISharedSDR(t, device, filters)
	})

	t.Run("Vulkan timeouts", func(t *testing.T) {
		withVendor(t, amdPCIVendorID)
		testVulkanTimeouts(t, device, filters)
	})

	t.Run("other vendor", func(t *testing.T) {
		withVendor(t, "0x1af4")
		got, smokes := probe(t, false)
		if filter := got.FilterFor(ModeHardware, SourcePQ); filter != HardwareFilterVAAPI {
			t.Fatalf("hardware filter = %q, want %q", filter, HardwareFilterVAAPI)
		}
		if slices.ContainsFunc(smokes, func(smoke string) bool { return strings.Contains(smoke, HardwareFilterLibplacebo) }) {
			t.Fatalf("probe smoke tested libplacebo on a GPU that is not AMD: %q", smokes)
		}
	})
}

func testVAAPISharedSDR(t *testing.T, device, filters string) {
	t.Helper()
	t.Run("the fallback keeps a successful SDR conversion without repeating it", func(t *testing.T) {
		resetProbeCache(t)
		checks := 0
		runner := listingRunner(nil, filters, "libx264 h264_vaapi", func(args string) ([]byte, error) {
			if strings.Contains(args, VulkanFilter(SourceHLG, 0)) {
				return nil, errors.New("unsupported")
			}
			if strings.Contains(args, VAAPIFilter(SourceSDRBT709)) {
				checks++
				if checks > 1 {
					return nil, context.DeadlineExceeded
				}
			}
			return nil, nil
		})
		got, err := probeCached(t.Context(), "/ffmpeg", BackendVAAPI, device, runner, time.Now)
		if err != nil || checks != 1 || got.FilterFor(ModeHardware, SourceHLG) != HardwareFilterVAAPI ||
			!got.Supports(ModeHardware, SourceSDRBT709) || !got.Supports(ModeSoftware, SourcePQ) {
			t.Fatalf("fallback after %d BT.709 checks: %v, %v", checks, got, err)
		}
	})

	t.Run("a complete fallback cannot displace Dolby Vision over shared SDR checks", func(t *testing.T) {
		fallback := false
		runner := listingRunner(nil, filters, "h264_vaapi", func(args string) ([]byte, error) {
			if strings.Contains(args, "tonemap_vaapi=") {
				fallback = true
			}
			if !fallback && strings.Contains(args, VAAPIFilter(SourceSDRBT709)) {
				return nil, context.DeadlineExceeded
			}
			if !fallback && !strings.Contains(args, "libplacebo=") {
				return nil, errors.New("temporary SDR failure")
			}
			return nil, nil
		})
		got := ProbeWithRunner(t.Context(), "/ffmpeg", BackendVAAPI, device, runner)
		for _, kind := range append([]SourceKind{SourceDolbyVision}, StandardSourceKinds()...) {
			if got.FilterFor(ModeHardware, kind) != HardwareFilterLibplacebo {
				t.Fatalf("want libplacebo for %s after fallback validated SDR: %#v", kind, got)
			}
		}
	})

	for _, tc := range []struct {
		filter       string
		hdr, refused SourceKind
	}{
		{HardwareFilterLibplacebo, SourcePQ, SourceHLG},
		{HardwareFilterVAAPI, SourceHLG, SourcePQ},
	} {
		t.Run(tc.filter, func(t *testing.T) {
			// Vulkan passes PQ. The fallback wins if it passes both HLG
			// variants. Only the losing candidate passes the BT.709 smoke.
			candidate := HardwareFilterLibplacebo
			runner := listingRunner(nil, filters, "h264_vaapi", func(args string) ([]byte, error) {
				if strings.Contains(args, "tonemap_vaapi=") {
					candidate = HardwareFilterVAAPI
				}
				if strings.Contains(args, VulkanFilter(SourcePQ, 0)) ||
					(candidate == HardwareFilterVAAPI && tc.hdr == SourceHLG && strings.Contains(args, ColorTransferHLG)) ||
					(candidate != tc.filter && strings.Contains(args, VAAPIFilter(SourceSDRBT709))) {
					return nil, nil
				}
				return nil, errors.New("conversion failed")
			})
			got := ProbeWithRunner(t.Context(), "/ffmpeg", BackendVAAPI, device, runner)
			if got.FilterFor(ModeHardware, tc.hdr) != tc.filter || !got.Supports(ModeHardware, SourceSDRBT709) ||
				got.Supports(ModeHardware, tc.refused) || got.Supports(ModeHardware, SourceSDRBT2020) {
				t.Fatalf("want %s with %s and BT.709 SDR, got %#v", tc.filter, tc.hdr, got)
			}
		})
	}
}

func testColdVulkanTimeout(t *testing.T, device, filters string) {
	t.Helper()
	resetProbeCache(t)
	now := time.Unix(100, 0)
	cold := true
	runner := listingRunner(nil, filters, "h264_vaapi", func(args string) ([]byte, error) {
		if !cold {
			return nil, nil
		}
		if strings.Contains(args, "libplacebo=") {
			return nil, context.DeadlineExceeded
		}
		return nil, errors.New("unsupported")
	})
	clock := func() time.Time { return now }
	got, err := probeCached(t.Context(), "/ffmpeg", BackendVAAPI, device, runner, clock)
	if err != nil || len(got.Capabilities) != 0 || !got.ProbePending(PolicyHardwareOnly, SourcePQ) ||
		!got.ProbePending(PolicyHardwareOnly, SourceDolbyVision) || got.ProbePending(PolicySoftwareOnly, SourcePQ) {
		t.Fatalf("want only pending hardware routes, got %v, %v", got, err)
	}
	cold = false
	now = now.Add(probeNegativeTTL)
	got, err = probeCached(t.Context(), "/ffmpeg", BackendVAAPI, device, runner, clock)
	if err != nil || got.VulkanTimedOut() || !got.Supports(ModeHardware, SourcePQ) {
		t.Fatalf("hardware did not recover on retry: %v, %v", got, err)
	}
}

func testVulkanTimeouts(t *testing.T, device, filters string) {
	t.Helper()
	t.Run("no tone map route passes before the retry", func(t *testing.T) {
		testColdVulkanTimeout(t, device, filters)
	})

	t.Run("opening PQ timeout with a complete VAAPI fallback", func(t *testing.T) {
		resetProbeCache(t)
		now := time.Unix(100, 0)
		cold := true
		runner := listingRunner(nil, filters, "libx264 h264_vaapi", func(args string) ([]byte, error) {
			if cold && strings.Contains(args, "libplacebo=") {
				cold = false
				return nil, context.DeadlineExceeded
			}
			return nil, nil
		})
		probe := func() ProbeResult {
			t.Helper()
			got, err := probeCached(t.Context(), "/ffmpeg", BackendVAAPI, device, runner, func() time.Time { return now })
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		// Even a fallback that covers every standard kind must expire.
		got := probe()
		if !got.Supports(ModeSoftware, SourcePQ) || got.FilterFor(ModeHardware, SourceSDRBT709) != HardwareFilterVAAPI {
			t.Fatalf("lost software or VAAPI fallback: %#v", got)
		}
		// The opening PQ deadline skipped the libplacebo RPU check. A
		// legacy PQ fallback can play PQ but cannot settle Dolby Vision.
		if got.ProbePending(PolicyHardwareOnly, SourcePQ) || !got.ProbePending(PolicyHardwareOnly, SourceDolbyVision) {
			t.Fatalf("want a retry for the skipped Dolby Vision check only, got %#v", got)
		}
		if retry, ok := ProbeRetryAt("/ffmpeg", BackendVAAPI, device); !ok || !retry.Equal(now.Add(probeNegativeTTL)) {
			t.Fatalf("Vulkan retry = %v, %v, want the short probe retry", retry, ok)
		}
		now = now.Add(probeNegativeTTL)
		if filter := probe().FilterFor(ModeHardware, SourcePQ); filter != HardwareFilterLibplacebo {
			t.Fatalf("hardware filter after retry = %q, want libplacebo", filter)
		}
	})

	t.Run("only the timed out HDR kind is pending", func(t *testing.T) {
		resetProbeCache(t)
		runner := listingRunner(nil, filters, "libx264 h264_vaapi", func(args string) ([]byte, error) {
			switch {
			case strings.Contains(args, VulkanFilter(SourceHLG, 0)):
				return nil, context.DeadlineExceeded
			case strings.Contains(args, VulkanFilter(SourceHLGBT709, 0)), strings.Contains(args, "tonemap_vaapi="):
				return nil, errors.New("unsupported")
			}
			return nil, nil
		})
		got, err := probeCached(t.Context(), "/ffmpeg", BackendVAAPI, device, runner, time.Now)
		if err != nil || !got.ProbePending(PolicyHardwareOnly, SourceHLG) || got.ProbePending(PolicyHardwareOnly, SourceHLGBT709) {
			t.Fatalf("want a retry for HLG only, got %#v, %v", got, err)
		}
	})

	t.Run("Dolby Vision alone times out on Vulkan", func(t *testing.T) {
		resetProbeCache(t)
		now := time.Unix(100, 0)
		runner := listingRunner(nil, filters, "libx264 h264_vaapi", func(args string) ([]byte, error) {
			if strings.Contains(args, "apply_dolbyvision=1") {
				return nil, context.DeadlineExceeded
			}
			return nil, nil
		})
		got, err := probeCached(t.Context(), "/ffmpeg", BackendVAAPI, device, runner, func() time.Time { return now })
		retry, ok := ProbeRetryAt("/ffmpeg", BackendVAAPI, device)
		if err != nil || !got.ProbePending(PolicyHardwareOnly, SourceDolbyVision) || !ok || !retry.Equal(now.Add(probeNegativeTTL)) {
			t.Fatalf("want a short Dolby Vision retry, got %#v, %v, %v", got, retry, err)
		}
	})
}

// The worker can retry Vulkan while starting a recipe from its last
// report. Keep those routes usable even when the refresh itself fails.
func TestProbeAvailableKeepsValidatedRoutesDuringVulkanRetry(t *testing.T) {
	for name, failure := range map[string]error{
		"listing deadline": context.DeadlineExceeded,
		"listing failed":   errors.New("FFmpeg exited"),
	} {
		t.Run(name, func(t *testing.T) {
			testFailedVulkanRefresh(t, failure)
		})
	}
}

func testFailedVulkanRefresh(t *testing.T, failure error) {
	t.Helper()
	resetProbeCache(t)
	const device = "/dev/dri/renderD999"
	caps := ProbeResult{Capabilities: Capabilities{
		{Mode: ModeSoftware, Backend: BackendSoftware, SourceKinds: []SourceKind{SourcePQ}},
		{Mode: ModeHardware, Backend: BackendVAAPI, SourceKinds: []SourceKind{SourceSDRBT709}},
	}}
	caps.MarkVulkanTimeout(SourcePQ)
	probeCache.Lock()
	key := probeCacheKey(probeCache.generation, "/ffmpeg-retry", BackendVAAPI, device)
	probeCache.entries[key] = probeCacheEntry{result: caps, retryAt: time.Now(), serveUntil: time.Now().Add(time.Minute)}
	probeCache.Unlock()

	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if slices.Contains(args, "-filters") {
				close(started)
				<-release
				return nil, failure
			}
			return nil, nil
		}
		_, err := probeCached(t.Context(), "/ffmpeg-retry", BackendVAAPI, device, run, time.Now)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("the expired probe was not retried: %v", err)
	}
	check := func(phase string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		got, err := ProbeAvailable(ctx, "/ffmpeg-retry", BackendVAAPI, device)
		if err != nil || !got.Supports(ModeSoftware, SourcePQ) || !got.Supports(ModeHardware, SourceSDRBT709) ||
			!got.ProbePending(PolicyHardwareOnly, SourcePQ) {
			t.Errorf("lost verified routes %s: %v, %v", phase, got, err)
		}
	}
	check("during retry")
	// Cancel during lookup, after the caller has entered the cache.
	canceled, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := func() time.Time {
		cancel()
		return time.Now()
	}
	got, err := probeCachedWithAccess(canceled, "/ffmpeg-retry", BackendVAAPI, device, runCommand, now, probeOptions{servePartial: true})
	if !errors.Is(err, context.Canceled) || len(got.Capabilities) != 0 {
		t.Errorf("canceled caller received a partial inventory: %v, %v", got, err)
	}
	close(release)
	if err := <-done; !errors.Is(err, failure) {
		t.Errorf("fresh probe returned %v, want %v", err, failure)
	}
	check("after failed retry")
}

func TestRadeon780MRequiresTheSelectedDeviceRevision(t *testing.T) {
	write := renderDeviceFixture(t)
	write("vendor", amdPCIVendorID)
	write("device", "0x1900")
	write("revision", "0xB3")
	if !IsRadeon780M(os.DevNull) || IsRadeon780M(os.DevNull+","+os.DevNull) {
		t.Fatal("only the concrete render device can qualify")
	}
	write("revision", "0xb2")
	if IsRadeon780M(os.DevNull) {
		t.Fatal("enabled an unverified revision")
	}
}
