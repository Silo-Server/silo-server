package tonemap

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGPUCacheDirHonorsEnvOverrideAndPreCreatesDir(t *testing.T) {
	resetGPUCacheDirForTest()
	t.Cleanup(resetGPUCacheDirForTest)

	override := filepath.Join(t.TempDir(), "custom", "gpu-cache")
	t.Setenv(GPUCacheDirEnv, override)

	got := GPUCacheDir()
	if got != override {
		t.Fatalf("GPUCacheDir() = %q, want %q", got, override)
	}
	info, err := os.Stat(got)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected GPUCacheDir to be created on disk: %v", err)
	}
	plPath := LibplaceboShaderCachePath()
	wantPL := filepath.Join(override, "libplacebo") + string(os.PathSeparator)
	if plPath != wantPL {
		t.Fatalf("LibplaceboShaderCachePath() = %q, want %q", plPath, wantPL)
	}
	if info, err := os.Stat(filepath.Join(override, "libplacebo")); err != nil || !info.IsDir() {
		t.Fatalf("expected libplacebo subdir to be pre-created: %v", err)
	}
}

func TestGPUCacheDirFallsBackWhenHomeNonexistent(t *testing.T) {
	resetGPUCacheDirForTest()
	prevStateDir := defaultSiloStateDir
	missingStateDir := filepath.Join(t.TempDir(), "missing-state")
	defaultSiloStateDir = missingStateDir
	t.Cleanup(func() {
		defaultSiloStateDir = prevStateDir
		resetGPUCacheDirForTest()
	})

	t.Setenv(GPUCacheDirEnv, "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "/nonexistent")

	got := GPUCacheDir()
	if got == "" {
		t.Fatal("GPUCacheDir() returned empty path with HOME=/nonexistent")
	}
	if strings.HasPrefix(got, "/nonexistent") {
		t.Fatalf("GPUCacheDir() = %q, must not derive from /nonexistent HOME", got)
	}
	if _, err := os.Stat(missingStateDir); err == nil {
		t.Fatalf("GPUCacheDir() created missing state dir %q", missingStateDir)
	}
	if info, err := os.Stat(got); err != nil || !info.IsDir() {
		t.Fatalf("expected fallback GPUCacheDir %q to exist: %v", got, err)
	}
}

func TestGPUCacheDirPrefersPersistentStateDirWhenHomeUnwritable(t *testing.T) {
	prevStateDir := defaultSiloStateDir
	stateDir := t.TempDir()
	defaultSiloStateDir = stateDir
	t.Cleanup(func() {
		defaultSiloStateDir = prevStateDir
		resetGPUCacheDirForTest()
	})

	wantStateCache := filepath.Join(stateDir, gpuCacheStateSubdir)

	t.Run("HOME=/nonexistent uses persistent state dir", func(t *testing.T) {
		resetGPUCacheDirForTest()
		t.Setenv(GPUCacheDirEnv, "")
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("HOME", "/nonexistent")

		got := GPUCacheDir()
		if got != wantStateCache {
			t.Fatalf("GPUCacheDir() = %q, want %q", got, wantStateCache)
		}
		if info, err := os.Stat(got); err != nil || !info.IsDir() {
			t.Fatalf("expected %q to be pre-created: %v", got, err)
		}
	})

	t.Run("XDG_CACHE_HOME inside state gpu-cache/xdg does not nest", func(t *testing.T) {
		resetGPUCacheDirForTest()
		t.Setenv(GPUCacheDirEnv, "")
		t.Setenv("HOME", "/nonexistent")
		t.Setenv("XDG_CACHE_HOME", filepath.Join(wantStateCache, "xdg"))

		got := GPUCacheDir()
		if got != wantStateCache {
			t.Fatalf("GPUCacheDir() = %q, want %q", got, wantStateCache)
		}
	})

	t.Run("writable HOME still wins over state dir", func(t *testing.T) {
		resetGPUCacheDirForTest()
		home := t.TempDir()
		t.Setenv(GPUCacheDirEnv, "")
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("HOME", home)

		userCache, err := os.UserCacheDir()
		if err != nil {
			t.Fatalf("os.UserCacheDir(): %v", err)
		}
		want := filepath.Join(userCache, gpuCacheDirName)
		if got := GPUCacheDir(); got != want {
			t.Fatalf("GPUCacheDir() = %q, want %q", got, want)
		}
	})

	t.Run("SILO_GPU_CACHE_DIR still wins over everything", func(t *testing.T) {
		resetGPUCacheDirForTest()
		override := filepath.Join(t.TempDir(), "override-cache")
		t.Setenv(GPUCacheDirEnv, override)
		t.Setenv("HOME", "/nonexistent")

		if got := GPUCacheDir(); got != override {
			t.Fatalf("GPUCacheDir() = %q, want %q", got, override)
		}
	})
}

func TestGPUCacheDirUsesWritableHomeCache(t *testing.T) {
	resetGPUCacheDirForTest()
	t.Cleanup(resetGPUCacheDirForTest)

	home := t.TempDir()
	t.Setenv(GPUCacheDirEnv, "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", home)

	got := GPUCacheDir()
	userCache, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("os.UserCacheDir(): %v", err)
	}
	want := filepath.Join(userCache, gpuCacheDirName)
	if got != want {
		t.Fatalf("GPUCacheDir() = %q, want %q", got, want)
	}
}

func TestEscapeFFmpegFilterOptionValue(t *testing.T) {
	input := `/tmp/cache:v1/a'b,c;d[e]f\g/`
	got := escapeFFmpegFilterOptionValue(input)
	want := `/tmp/cache\\:v1/a\\\'b\,c\;d\[e\]f\\\\g/`
	if got != want {
		t.Fatalf("escapeFFmpegFilterOptionValue(%q) = %q, want %q", input, got, want)
	}
}

func TestLibplaceboShaderCacheGatedOnSupport(t *testing.T) {
	resetProbeCache(t)
	resetGPUCacheDirForTest()
	t.Cleanup(func() {
		resetProbeCache(t)
		resetGPUCacheDirForTest()
	})

	cacheRoot := filepath.Join(t.TempDir(), "gpu:cache")
	t.Setenv(GPUCacheDirEnv, cacheRoot)

	// Stock FFmpeg without shader_cache must never receive shader_cache=.
	stockFilter := VulkanFilter(SourcePQ, 1080)
	if strings.Contains(stockFilter, "shader_cache=") {
		t.Fatalf("VulkanFilter unexpectedly included shader_cache before support was confirmed: %s", stockFilter)
	}

	// Observing help output without shader_cache keeps it disabled.
	if ObserveLibplaceboHelp([]byte("  apply_dolbyvision <boolean>  Apply Dolby Vision metadata\n")) {
		t.Fatal("ObserveLibplaceboHelp matched unrelated option")
	}
	if strings.Contains(VulkanFilter(SourcePQ, 1080), "shader_cache=") {
		t.Fatal("VulkanFilter enabled shader_cache without option present")
	}

	// Observing silo-ffmpeg help output with shader_cache enables it with proper escaping.
	const helpWithCache = "Filter libplacebo\nlibplacebo AVOptions:\n   shader_cache      <string>     ..FV....... Set shader cache path\n   silo_amd_queue    <boolean>    ..FV.......\n"
	if !ObserveLibplaceboHelp([]byte(helpWithCache)) {
		t.Fatal("ObserveLibplaceboHelp failed to detect shader_cache <string>")
	}
	wantOpt := ":shader_cache=" + escapeFFmpegFilterOptionValue(filepath.Join(cacheRoot, "libplacebo")+string(os.PathSeparator))
	gotPlayback := VulkanPlaybackFilter(SourcePQ, VulkanSize{Height: 1080}, true)
	if !strings.Contains(gotPlayback, wantOpt+":silo_amd_queue=1,format=vulkan") {
		t.Fatalf("VulkanPlaybackFilter = %q, want %q before :silo_amd_queue=1", gotPlayback, wantOpt)
	}
	gotDownload := VulkanDownloadFilter(SourceDolbyVision, VulkanSize{Height: 1080})
	if !strings.Contains(gotDownload, wantOpt+",format=nv12") {
		t.Fatalf("VulkanDownloadFilter = %q, want %q before ,format=nv12", gotDownload, wantOpt)
	}

	// InvalidateProbeCache clears shader_cache enablement.
	InvalidateProbeCache()
	if strings.Contains(VulkanFilter(SourcePQ, 1080), "shader_cache=") {
		t.Fatal("InvalidateProbeCache did not clear libplacebo shader_cache state")
	}
}

func TestProbeUsesLibplaceboShaderCacheWhenSupported(t *testing.T) {
	resetProbeCache(t)
	resetGPUCacheDirForTest()
	t.Cleanup(func() {
		resetProbeCache(t)
		resetGPUCacheDirForTest()
	})

	cacheRoot := t.TempDir()
	t.Setenv(GPUCacheDirEnv, cacheRoot)

	const device = "/dev/dri/renderD998"
	previousSysfs := sysfsRoot
	t.Cleanup(func() { sysfsRoot = previousSysfs })
	sysfsRoot = t.TempDir()
	dir := filepath.Join(sysfsRoot, "class", "drm", filepath.Base(device), "device")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vendor"), []byte(amdPCIVendorID+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const filters = " .S. zscale V->V\n .S. tonemapx V->V\n .S. sidedata V->V\n .S. hwmap V->V\n .S. hwupload V->V\n .S. hwdownload V->V\n" +
		" .S. scale_vaapi V->V\n .S. tonemap_vaapi V->V\n ... libplacebo N->V\n"

	var sawShaderCacheInSmoke bool
	runner := listingRunner(nil, filters, "libx264 h264_vaapi", func(args string) ([]byte, error) {
		if strings.Contains(args, "-h filter=libplacebo") {
			return []byte("   shader_cache      <string>     ..FV....... Set shader cache path\n"), nil
		}
		if strings.Contains(args, "libplacebo=") && strings.Contains(args, ":shader_cache=") {
			sawShaderCacheInSmoke = true
		}
		return nil, nil
	})

	got := ProbeWithRunner(context.Background(), "/ffmpeg", BackendVAAPI, device, runner)
	if got.FilterFor(ModeHardware, SourcePQ) != HardwareFilterLibplacebo {
		t.Fatalf("hardware filter = %q, want %q", got.FilterFor(ModeHardware, SourcePQ), HardwareFilterLibplacebo)
	}
	if !sawShaderCacheInSmoke {
		t.Fatal("ProbeWithRunner did not pass :shader_cache= during libplacebo smoke conversions")
	}
}
